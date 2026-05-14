// Integration tests assume `docker compose up` is running:
//   * Postgres at  $DATABASE_URL   (default postgres://dodo:dodo@localhost:5432/dodo?sslmode=disable)
//   * API        at $API_BASE_URL  (default http://localhost:8080)
//   * Mock PSP   at $PSP_BASE_URL  (default http://localhost:9090)
//
// Each test creates its own business + API key + customer + invoice via
// direct DB inserts so the tests don't depend on each other or on the
// demo-seeded business.
package integration

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/adityansusarla/dodo-assignment/internal/auth"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const defaultDB = "postgres://dodo:dodo@localhost:5432/dodo?sslmode=disable"
const defaultAPI = "http://localhost:8080"
const defaultPSP = "http://localhost:9090"

func dbURL() string {
	if v := os.Getenv("DATABASE_URL"); v != "" {
		return v
	}
	return defaultDB
}

func apiBase() string {
	if v := os.Getenv("API_BASE_URL"); v != "" {
		return v
	}
	return defaultAPI
}

func pspBase() string {
	if v := os.Getenv("PSP_BASE_URL"); v != "" {
		return v
	}
	return defaultPSP
}

type fixture struct {
	t          *testing.T
	pool       *pgxpool.Pool
	businessID uuid.UUID
	apiKey     string
	customerID uuid.UUID
	invoiceID  uuid.UUID
	cleanup    func()
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL())
	if err != nil {
		t.Fatalf("connect db: %v", err)
	}

	// Mint a business + key.
	g, err := auth.Generate()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	var businessID uuid.UUID
	if err := pool.QueryRow(ctx, `
		INSERT INTO businesses (name) VALUES ($1) RETURNING id
	`, "Test-"+uuid.NewString()[:8]).Scan(&businessID); err != nil {
		t.Fatalf("insert business: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO api_keys (business_id, prefix, secret_hash) VALUES ($1, $2, $3)
	`, businessID, g.Prefix, g.SecretHash); err != nil {
		t.Fatalf("insert key: %v", err)
	}

	// Sanity: verify the auth path actually accepts the key. (The auth path
	// hashes secret -> matches secret_hash. We mirror it here.)
	hashCheck := sha256.Sum256([]byte(strings.TrimPrefix(g.Plaintext, fmt.Sprintf("dk_%s_", g.Prefix))))
	if string(hashCheck[:]) != string(g.SecretHash) {
		t.Fatalf("seed key hash mismatch — auth would reject this")
	}

	// Create a customer.
	var customerID uuid.UUID
	if err := pool.QueryRow(ctx, `
		INSERT INTO customers (business_id, name, email)
		VALUES ($1, 'Acme', 'acme@example.com')
		RETURNING id
	`, businessID).Scan(&customerID); err != nil {
		t.Fatalf("insert customer: %v", err)
	}

	// Create an invoice (state=open by default).
	var invoiceID uuid.UUID
	if err := pool.QueryRow(ctx, `
		INSERT INTO invoices (business_id, customer_id, total_amount_cents, due_date)
		VALUES ($1, $2, $3, '2026-12-31')
		RETURNING id
	`, businessID, customerID, 1000).Scan(&invoiceID); err != nil {
		t.Fatalf("insert invoice: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO invoice_line_items (invoice_id, description, quantity, unit_amount_cents, position)
		VALUES ($1, 'Widget', 1, 1000, 0)
	`, invoiceID); err != nil {
		t.Fatalf("insert line item: %v", err)
	}

	f := &fixture{
		t: t, pool: pool, businessID: businessID, apiKey: g.Plaintext,
		customerID: customerID, invoiceID: invoiceID,
	}
	f.cleanup = func() {
		_, _ = pool.Exec(context.Background(),
			`DELETE FROM businesses WHERE id = $1`, businessID)
		pool.Close()
	}
	return f
}

// pay posts to /v1/invoices/{id}/pay with the given idempotency key and token.
// Returns the HTTP status and the parsed body.
func (f *fixture) pay(idempotencyKey, cardToken string) (int, map[string]any, error) {
	body := fmt.Sprintf(`{"card_token":%q}`, cardToken)
	url := apiBase() + "/v1/invoices/" + f.invoiceID.String() + "/pay"
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+f.apiKey)
	req.Header.Set("Idempotency-Key", idempotencyKey)
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	var parsed map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&parsed)
	return resp.StatusCode, parsed, nil
}

// resetPSPStats zeros the mock PSP's call counter.
func resetPSPStats(t *testing.T) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, pspBase()+"/stats/reset", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("reset psp stats: %v", err)
	}
	resp.Body.Close()
}

// pspCharges returns the current call count.
func pspCharges(t *testing.T) int {
	t.Helper()
	resp, err := http.Get(pspBase() + "/stats")
	if err != nil {
		t.Fatalf("get psp stats: %v", err)
	}
	defer resp.Body.Close()
	var s struct {
		Charges int `json:"charges"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		t.Fatalf("decode psp stats: %v", err)
	}
	return s.Charges
}

func (f *fixture) invoiceState(t *testing.T) string {
	t.Helper()
	var state string
	err := f.pool.QueryRow(context.Background(),
		`SELECT state FROM invoices WHERE id = $1`, f.invoiceID).Scan(&state)
	if err != nil {
		t.Fatalf("query invoice state: %v", err)
	}
	return state
}

func (f *fixture) succeededAttempts(t *testing.T) int {
	t.Helper()
	var n int
	err := f.pool.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM payment_attempts WHERE invoice_id = $1 AND status = 'succeeded'`,
		f.invoiceID).Scan(&n)
	if err != nil {
		t.Fatalf("count attempts: %v", err)
	}
	return n
}
