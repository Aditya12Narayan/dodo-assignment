// Package webhooks implements the webhook endpoint CRUD and the delivery
// worker. Signing and retry policy are in worker.go.
package webhooks

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/adityansusarla/dodo-assignment/internal/auth"
	"github.com/adityansusarla/dodo-assignment/internal/middleware"
	"github.com/adityansusarla/dodo-assignment/internal/problem"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Handler struct {
	Pool *pgxpool.Pool
}

func (h *Handler) Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/webhook_endpoints", h.create)
	mux.HandleFunc("GET /v1/webhook_endpoints", h.listEndpoints)
	mux.HandleFunc("GET /v1/webhook_deliveries", h.listDeliveries)
}

type createReq struct {
	URL string `json:"url"`
}

type createResp struct {
	ID            uuid.UUID `json:"id"`
	URL           string    `json:"url"`
	Active        bool      `json:"active"`
	SigningSecret string    `json:"signing_secret"`
	CreatedAt     time.Time `json:"created_at"`
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	rid := middleware.GetRequestID(r.Context())
	businessID, _ := auth.BusinessID(r.Context())

	var req createReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		problem.Write(w, problem.Validation("invalid json body"), rid)
		return
	}
	req.URL = strings.TrimSpace(req.URL)
	if !strings.HasPrefix(req.URL, "http://") && !strings.HasPrefix(req.URL, "https://") {
		problem.Write(w, problem.Validation("url must be absolute http(s)"), rid)
		return
	}

	secretBytes := make([]byte, 32)
	if _, err := rand.Read(secretBytes); err != nil {
		problem.Write(w, problem.Internal("randomness"), rid)
		return
	}
	secret := "whsec_" + hex.EncodeToString(secretBytes)

	var out createResp
	err := h.Pool.QueryRow(r.Context(), `
		INSERT INTO webhook_endpoints (business_id, url, signing_secret, active)
		VALUES ($1, $2, $3, TRUE)
		RETURNING id, url, active, created_at
	`, businessID, req.URL, secret).Scan(&out.ID, &out.URL, &out.Active, &out.CreatedAt)
	if err != nil {
		problem.Write(w, problem.Internal("create endpoint"), rid)
		return
	}
	out.SigningSecret = secret // returned once; never again
	writeJSON(w, http.StatusCreated, out)
}

type endpointRow struct {
	ID        uuid.UUID `json:"id"`
	URL       string    `json:"url"`
	Active    bool      `json:"active"`
	CreatedAt time.Time `json:"created_at"`
}

func (h *Handler) listEndpoints(w http.ResponseWriter, r *http.Request) {
	rid := middleware.GetRequestID(r.Context())
	businessID, _ := auth.BusinessID(r.Context())
	rows, err := h.Pool.Query(r.Context(), `
		SELECT id, url, active, created_at
		FROM webhook_endpoints WHERE business_id = $1
		ORDER BY created_at DESC
	`, businessID)
	if err != nil {
		problem.Write(w, problem.Internal("list endpoints"), rid)
		return
	}
	defer rows.Close()
	out := []endpointRow{}
	for rows.Next() {
		var e endpointRow
		if err := rows.Scan(&e.ID, &e.URL, &e.Active, &e.CreatedAt); err != nil {
			problem.Write(w, problem.Internal("scan endpoint"), rid)
			return
		}
		out = append(out, e)
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

type deliveryRow struct {
	ID               uuid.UUID  `json:"id"`
	EndpointID       uuid.UUID  `json:"endpoint_id"`
	EventID          uuid.UUID  `json:"event_id"`
	EventType        string     `json:"event_type"`
	Status           string     `json:"status"`
	Attempts         int        `json:"attempts"`
	LastResponseCode *int       `json:"last_response_code,omitempty"`
	LastError        *string    `json:"last_error,omitempty"`
	NextAttemptAt    time.Time  `json:"next_attempt_at"`
	DeliveredAt      *time.Time `json:"delivered_at,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
}

func (h *Handler) listDeliveries(w http.ResponseWriter, r *http.Request) {
	rid := middleware.GetRequestID(r.Context())
	businessID, _ := auth.BusinessID(r.Context())
	status := r.URL.Query().Get("status")

	args := []any{businessID}
	q := `
		SELECT id, endpoint_id, event_id, event_type, status, attempts,
		       last_response_code, last_error, next_attempt_at, delivered_at, created_at
		FROM webhook_deliveries
		WHERE business_id = $1`
	if status != "" {
		q += ` AND status = $2`
		args = append(args, status)
	}
	q += ` ORDER BY created_at DESC LIMIT 100`

	rows, err := h.Pool.Query(r.Context(), q, args...)
	if err != nil {
		problem.Write(w, problem.Internal("list deliveries"), rid)
		return
	}
	defer rows.Close()
	out := []deliveryRow{}
	for rows.Next() {
		var d deliveryRow
		var code *int32
		var lastErr *string
		var deliveredAt *time.Time
		if err := rows.Scan(&d.ID, &d.EndpointID, &d.EventID, &d.EventType, &d.Status, &d.Attempts,
			&code, &lastErr, &d.NextAttemptAt, &deliveredAt, &d.CreatedAt); err != nil {
			problem.Write(w, problem.Internal("scan delivery"), rid)
			return
		}
		if code != nil {
			i := int(*code)
			d.LastResponseCode = &i
		}
		d.LastError = lastErr
		d.DeliveredAt = deliveredAt
		out = append(out, d)
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

// unused, but here so the var doesn't drift
var _ = pgx.ErrNoRows
var _ = errors.New

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
