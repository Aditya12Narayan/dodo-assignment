// Package payments owns POST /v1/invoices/{id}/pay.
//
// Concurrency control: a single transaction acquires a row-level lock on
// the invoice (SELECT FOR UPDATE) and holds it across the PSP call. The
// lock duration is bounded by the PSP client timeout. This makes the entire
// operation atomic from the invoice's point of view and removes the need
// for a separate "processing" state.
//
// Idempotency: every /pay request requires an Idempotency-Key header. The
// (business_id, key) tuple is unique. On retry:
//   - same body  -> we return the cached response without calling the PSP.
//   - different body -> 422 idempotency_key_mismatch.
//
// PSP outcomes map to states as follows:
//   succeeded -> attempt.succeeded, invoice -> paid, emit invoice.paid
//   declined  -> attempt.failed,   invoice stays open, emit invoice.payment_failed
//   uncertain -> attempt.pending,  invoice stays open, NO event (we don't know)
//
// See DESIGN.md §3 for the full failure-mode walkthrough.
package payments

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/adityansusarla/dodo-assignment/internal/auth"
	"github.com/adityansusarla/dodo-assignment/internal/events"
	"github.com/adityansusarla/dodo-assignment/internal/invoices"
	"github.com/adityansusarla/dodo-assignment/internal/middleware"
	"github.com/adityansusarla/dodo-assignment/internal/problem"
	"github.com/adityansusarla/dodo-assignment/internal/psp"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Handler struct {
	Pool *pgxpool.Pool
	PSP  *psp.Client
}

func (h *Handler) Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/invoices/{id}/pay", h.pay)
}

type payReq struct {
	CardToken string `json:"card_token"`
}

type Attempt struct {
	ID             uuid.UUID  `json:"id"`
	InvoiceID      uuid.UUID  `json:"invoice_id"`
	Status         string     `json:"status"`
	AmountCents    int64      `json:"amount_cents"`
	PSPRef         string     `json:"psp_ref,omitempty"`
	FailureCode    string     `json:"failure_code,omitempty"`
	FailureMessage string     `json:"failure_message,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	CompletedAt    *time.Time `json:"completed_at,omitempty"`
}

func (h *Handler) pay(w http.ResponseWriter, r *http.Request) {
	rid := middleware.GetRequestID(r.Context())
	businessID, _ := auth.BusinessID(r.Context())

	invoiceID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		problem.Write(w, problem.Validation("invalid invoice id"), rid)
		return
	}

	idemKey := r.Header.Get("Idempotency-Key")
	if idemKey == "" {
		problem.Write(w, problem.Validation("Idempotency-Key header is required"), rid)
		return
	}

	rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32*1024))
	if err != nil {
		problem.Write(w, problem.Validation("could not read body"), rid)
		return
	}
	var req payReq
	if err := json.Unmarshal(rawBody, &req); err != nil {
		problem.Write(w, problem.Validation("invalid json body"), rid)
		return
	}
	if req.CardToken == "" {
		problem.Write(w, problem.Validation("card_token is required"), rid)
		return
	}
	reqHash := sha256.Sum256(rawBody)

	// === Pre-check: idempotency cache (cheap, doesn't lock the invoice) ===
	if cached, hit, mismatch, err := h.checkIdempotency(r.Context(), businessID, idemKey, reqHash[:]); err != nil {
		problem.Write(w, problem.Internal("idempotency lookup"), rid)
		return
	} else if mismatch {
		problem.Write(w, problem.IdempotencyMismatch("idempotency key reused with a different request body"), rid)
		return
	} else if hit {
		w.Header().Set("Idempotent-Replayed", "true")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(cached.Status)
		_, _ = w.Write(cached.Body)
		return
	}

	// === The hot path: one transaction, one row lock, bounded by PSP timeout ===
	tx, err := h.Pool.Begin(r.Context())
	if err != nil {
		problem.Write(w, problem.Internal("begin tx"), rid)
		return
	}
	defer tx.Rollback(r.Context())

	var (
		state           invoices.State
		amountCents     int64
		ownerBusinessID uuid.UUID
	)
	err = tx.QueryRow(r.Context(), `
		SELECT state, total_amount_cents, business_id
		FROM invoices
		WHERE id = $1
		FOR UPDATE
	`, invoiceID).Scan(&state, &amountCents, &ownerBusinessID)
	if errors.Is(err, pgx.ErrNoRows) {
		problem.Write(w, problem.NotFound("invoice_not_found", "no invoice with that id"), rid)
		return
	}
	if err != nil {
		problem.Write(w, problem.Internal("lock invoice"), rid)
		return
	}
	if ownerBusinessID != businessID {
		// Don't leak existence of cross-tenant invoices.
		problem.Write(w, problem.NotFound("invoice_not_found", "no invoice with that id"), rid)
		return
	}
	if state.Terminal() {
		problem.Write(w, problem.Conflict("invoice_terminal", "invoice is "+string(state)+" and cannot accept payments"), rid)
		return
	}
	if state != invoices.StateOpen {
		problem.Write(w, problem.Conflict("invoice_not_payable", "invoice is in state "+string(state)+", not open"), rid)
		return
	}

	// Reserve the attempt row BEFORE calling PSP. If we crash here, the row
	// is rolled back along with the rest of the tx; either way we don't
	// reach the PSP. If we crash AFTER the PSP call, see DESIGN §3(c).
	attemptID := uuid.New()
	if _, err := tx.Exec(r.Context(), `
		INSERT INTO payment_attempts
			(id, invoice_id, business_id, status, card_token, amount_cents)
		VALUES ($1, $2, $3, 'pending', $4, $5)
	`, attemptID, invoiceID, businessID, req.CardToken, amountCents); err != nil {
		problem.Write(w, problem.Internal("insert attempt"), rid)
		return
	}

	// === Call PSP. The DB row is locked during this call. ===
	// We pass `attemptID` as the PSP-side idempotency hint, so a re-call
	// with the same attempt would be deduped on the PSP side (a real PSP).
	pspCtx, cancel := context.WithTimeout(r.Context(), h.PSP.HTTP.Timeout)
	defer cancel()
	result := h.PSP.Charge(pspCtx, req.CardToken, amountCents, attemptID.String())

	attempt := Attempt{
		ID:          attemptID,
		InvoiceID:   invoiceID,
		AmountCents: amountCents,
		CreatedAt:   time.Now().UTC(),
	}

	httpStatus := http.StatusCreated
	switch result.Outcome {
	case psp.OutcomeSucceeded:
		now := time.Now().UTC()
		if _, err := tx.Exec(r.Context(), `
			UPDATE payment_attempts
			SET status = 'succeeded', psp_ref = $2, completed_at = NOW()
			WHERE id = $1
		`, attemptID, result.PSPRef); err != nil {
			problem.Write(w, problem.Internal("update attempt"), rid)
			return
		}
		// Status-conditional update. With the row lock above this is belt-
		// and-braces, but it documents intent and would still be safe even
		// without the lock.
		ct, err := tx.Exec(r.Context(), `
			UPDATE invoices SET state = 'paid', updated_at = NOW()
			WHERE id = $1 AND state = 'open'
		`, invoiceID)
		if err != nil || ct.RowsAffected() != 1 {
			problem.Write(w, problem.Internal("transition invoice"), rid)
			return
		}
		if err := events.EnqueueInTx(r.Context(), tx, businessID, "invoice.paid", map[string]any{
			"invoice_id":         invoiceID,
			"payment_attempt_id": attemptID,
			"amount_cents":       amountCents,
			"psp_ref":            result.PSPRef,
		}); err != nil {
			problem.Write(w, problem.Internal("enqueue event"), rid)
			return
		}
		attempt.Status = "succeeded"
		attempt.PSPRef = result.PSPRef
		attempt.CompletedAt = &now

	case psp.OutcomeDeclined:
		now := time.Now().UTC()
		if _, err := tx.Exec(r.Context(), `
			UPDATE payment_attempts
			SET status = 'failed', failure_code = $2, failure_message = $3, completed_at = NOW()
			WHERE id = $1
		`, attemptID, result.FailureCode, result.FailureMsg); err != nil {
			problem.Write(w, problem.Internal("update attempt"), rid)
			return
		}
		if err := events.EnqueueInTx(r.Context(), tx, businessID, "invoice.payment_failed", map[string]any{
			"invoice_id":         invoiceID,
			"payment_attempt_id": attemptID,
			"amount_cents":       amountCents,
			"failure_code":       result.FailureCode,
			"failure_message":    result.FailureMsg,
		}); err != nil {
			problem.Write(w, problem.Internal("enqueue event"), rid)
			return
		}
		attempt.Status = "failed"
		attempt.FailureCode = result.FailureCode
		attempt.FailureMessage = result.FailureMsg
		attempt.CompletedAt = &now

	case psp.OutcomeUncertain:
		// We don't know what happened. Attempt stays 'pending'. Invoice
		// stays 'open'. No event — we'd emit a misleading one. Caller gets
		// 202 and the attempt id; outcome is reconciled later.
		msg := "psp call did not complete; outcome unknown"
		if result.UncertainErr != nil {
			msg = "psp: " + result.UncertainErr.Error()
		}
		if _, err := tx.Exec(r.Context(), `
			UPDATE payment_attempts SET failure_message = $2 WHERE id = $1
		`, attemptID, msg); err != nil {
			problem.Write(w, problem.Internal("update attempt"), rid)
			return
		}
		attempt.Status = "pending"
		attempt.FailureMessage = msg
		httpStatus = http.StatusAccepted
	}

	// Cache the response for idempotent replay. Stored as TEXT (not JSONB) so
	// the replay returns byte-identical bytes to the original caller; JSONB
	// would normalize whitespace and key order.
	respBody, _ := json.Marshal(attempt)
	if _, err := tx.Exec(r.Context(), `
		INSERT INTO idempotency_keys
			(business_id, key, request_hash, response_status, response_body)
		VALUES ($1, $2, $3, $4, $5)
	`, businessID, idemKey, reqHash[:], httpStatus, string(respBody)); err != nil {
		problem.Write(w, problem.Internal("store idempotency"), rid)
		return
	}

	if err := tx.Commit(r.Context()); err != nil {
		problem.Write(w, problem.Internal("commit"), rid)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(httpStatus)
	_, _ = w.Write(respBody)
}

type cachedResp struct {
	Status int
	Body   []byte
}

func (h *Handler) checkIdempotency(ctx context.Context, businessID uuid.UUID, key string, hash []byte) (cachedResp, bool, bool, error) {
	var (
		storedHash []byte
		status     int
		body       []byte
	)
	err := h.Pool.QueryRow(ctx, `
		SELECT request_hash, response_status, response_body
		FROM idempotency_keys
		WHERE business_id = $1 AND key = $2
	`, businessID, key).Scan(&storedHash, &status, &body)
	if errors.Is(err, pgx.ErrNoRows) {
		return cachedResp{}, false, false, nil
	}
	if err != nil {
		return cachedResp{}, false, false, err
	}
	if !bytesEqual(storedHash, hash) {
		return cachedResp{}, false, true, nil
	}
	return cachedResp{Status: status, Body: body}, true, false, nil
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
