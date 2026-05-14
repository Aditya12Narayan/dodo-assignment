package integration

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestPSPTimeout_DoesNotHang_LeavesRecoverableState: tok_timeout makes the
// PSP sleep 30s. Our client has a 5s timeout. The endpoint MUST return
// quickly with an "outcome unknown" attempt — and the invoice MUST NOT be
// stuck in a bad state (still 'open' so a retry is possible).
func TestPSPTimeout_DoesNotHang_LeavesRecoverableState(t *testing.T) {
	f := newFixture(t)
	defer f.cleanup()

	start := time.Now()
	status, body, err := f.pay(uuid.NewString(), "tok_timeout")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("pay: %v", err)
	}
	// The hard requirement: it does NOT hang for 30s.
	if elapsed > 15*time.Second {
		t.Fatalf("endpoint took %v — should have returned within client timeout (5s) + slack", elapsed)
	}
	if status != 202 {
		t.Fatalf("expected 202 (uncertain outcome); got %d (body=%v)", status, body)
	}
	if got := body["status"]; got != "pending" {
		t.Fatalf("expected attempt status 'pending'; got %v", got)
	}

	// Invoice still 'open' — a reconciliation pass / retry is the recovery.
	if state := f.invoiceState(t); state != "open" {
		t.Fatalf("expected invoice to remain 'open' after PSP timeout; got %q", state)
	}

	// One pending attempt is recorded.
	var pending int
	err = f.pool.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM payment_attempts WHERE invoice_id = $1 AND status = 'pending'`,
		f.invoiceID).Scan(&pending)
	if err != nil {
		t.Fatalf("count pending: %v", err)
	}
	if pending != 1 {
		t.Fatalf("expected 1 pending attempt; got %d", pending)
	}
}

// TestPSPNetworkError_DoesNotCorruptState: tok_network_error makes the PSP
// drop the connection. The endpoint should treat this as uncertain — same
// shape as the timeout case.
func TestPSPNetworkError_DoesNotCorruptState(t *testing.T) {
	f := newFixture(t)
	defer f.cleanup()

	status, body, err := f.pay(uuid.NewString(), "tok_network_error")
	if err != nil {
		t.Fatalf("pay: %v", err)
	}
	if status != 202 {
		t.Fatalf("expected 202; got %d (body=%v)", status, body)
	}
	if got := body["status"]; got != "pending" {
		t.Fatalf("expected attempt 'pending'; got %v", got)
	}
	if state := f.invoiceState(t); state != "open" {
		t.Fatalf("expected invoice to remain 'open'; got %q", state)
	}
}
