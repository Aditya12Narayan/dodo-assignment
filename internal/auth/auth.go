// Package auth handles API key generation, hashing, and the request-scoping
// middleware.
//
// Wire format:
//
//	dk_<prefix12>_<secret24>
//
// where prefix12 and secret24 are base32-encoded random bytes. The prefix is
// what we index on; the secret is hashed (sha256) and constant-time compared.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/adityansusarla/dodo-assignment/internal/middleware"
	"github.com/adityansusarla/dodo-assignment/internal/problem"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	keyVersion  = "dk"
	prefixBytes = 8  // -> 13 base32 chars
	secretBytes = 16 // -> 26 base32 chars
)

// Generated represents a newly-minted API key. The Plaintext field is what
// the client sees ONCE; only Prefix and SecretHash are persisted.
type Generated struct {
	Plaintext  string
	Prefix     string
	SecretHash []byte
}

// Generate creates a new API key. Use the returned Plaintext immediately; we
// don't keep it server-side.
func Generate() (*Generated, error) {
	prefixRaw := make([]byte, prefixBytes)
	if _, err := rand.Read(prefixRaw); err != nil {
		return nil, fmt.Errorf("auth: read prefix randomness: %w", err)
	}
	secretRaw := make([]byte, secretBytes)
	if _, err := rand.Read(secretRaw); err != nil {
		return nil, fmt.Errorf("auth: read secret randomness: %w", err)
	}
	enc := base32.StdEncoding.WithPadding(base32.NoPadding)
	prefix := strings.ToLower(enc.EncodeToString(prefixRaw))
	secret := strings.ToLower(enc.EncodeToString(secretRaw))
	plaintext := fmt.Sprintf("%s_%s_%s", keyVersion, prefix, secret)
	hash := sha256.Sum256([]byte(secret))
	return &Generated{Plaintext: plaintext, Prefix: prefix, SecretHash: hash[:]}, nil
}

// parse splits a wire key into (prefix, secret). Returns an error if the
// shape is wrong; constant-time hash comparison happens later.
func parse(key string) (prefix, secret string, err error) {
	parts := strings.Split(key, "_")
	if len(parts) != 3 || parts[0] != keyVersion || parts[1] == "" || parts[2] == "" {
		return "", "", errors.New("auth: malformed key")
	}
	return parts[1], parts[2], nil
}

// Middleware authenticates every request. On success it attaches the
// business_id to the request context.
type ctxKey string

const businessIDKey ctxKey = "business_id"

func BusinessID(ctx context.Context) (uuid.UUID, bool) {
	v, ok := ctx.Value(businessIDKey).(uuid.UUID)
	return v, ok
}

func WithBusinessID(ctx context.Context, id uuid.UUID) context.Context {
	return context.WithValue(ctx, businessIDKey, id)
}

func Middleware(pool *pgxpool.Pool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rid := middleware.GetRequestID(r.Context())
			header := r.Header.Get("Authorization")
			const bearer = "Bearer "
			if !strings.HasPrefix(header, bearer) {
				problem.Write(w, problem.Unauthorized("missing or malformed Authorization header"), rid)
				return
			}
			key := strings.TrimPrefix(header, bearer)
			prefix, secret, err := parse(key)
			if err != nil {
				problem.Write(w, problem.Unauthorized("invalid api key"), rid)
				return
			}

			var (
				businessID uuid.UUID
				storedHash []byte
				revoked    bool
			)
			err = pool.QueryRow(r.Context(), `
				SELECT business_id, secret_hash, (revoked_at IS NOT NULL)
				FROM api_keys
				WHERE prefix = $1
			`, prefix).Scan(&businessID, &storedHash, &revoked)
			if err != nil {
				// We deliberately don't distinguish "no row" from "wrong hash"
				// in the response — leaks fewer bits to an attacker probing.
				problem.Write(w, problem.Unauthorized("invalid api key"), rid)
				return
			}
			if revoked {
				problem.Write(w, problem.Unauthorized("api key revoked"), rid)
				return
			}
			gotHash := sha256.Sum256([]byte(secret))
			if subtle.ConstantTimeCompare(gotHash[:], storedHash) != 1 {
				problem.Write(w, problem.Unauthorized("invalid api key"), rid)
				return
			}

			ctx := WithBusinessID(r.Context(), businessID)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
