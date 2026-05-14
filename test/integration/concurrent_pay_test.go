package integration

import (
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// TestConcurrentPay fires N concurrent POST /pay requests for the same invoice
// using DISTINCT idempotency keys (so idempotency-layer dedup is NOT what
// protects us — the row lock + status-conditional update is).
//
// Asserts:
//   - At most ONE payment_attempt is recorded as 'succeeded'
//   - Final invoice state is 'paid'
//   - The successful call returned 201
func TestConcurrentPay(t *testing.T) {
	f := newFixture(t)
	defer f.cleanup()

	const N = 20
	var wg sync.WaitGroup
	wg.Add(N)
	results := make([]int, N)
	for i := 0; i < N; i++ {
		i := i
		go func() {
			defer wg.Done()
			key := uuid.NewString()
			status, _, err := f.pay(key, "tok_success")
			if err != nil {
				t.Errorf("call %d: %v", i, err)
				return
			}
			results[i] = status
		}()
	}
	wg.Wait()

	succeeded := f.succeededAttempts(t)
	if succeeded != 1 {
		t.Fatalf("expected exactly 1 succeeded attempt; got %d", succeeded)
	}

	if state := f.invoiceState(t); state != "paid" {
		t.Fatalf("expected invoice state 'paid'; got %q", state)
	}

	// Count 2xx and 4xx responses. We expect: 1×201 (winner), N-1× either
	// 409 (invoice_terminal) or 409 (invoice_not_payable).
	var ok, conflicts int
	for _, s := range results {
		switch {
		case s == 201:
			ok++
		case s == 409:
			conflicts++
		}
	}
	if ok != 1 {
		t.Fatalf("expected exactly 1 success response; got %d successes, %d conflicts (results=%v)", ok, conflicts, results)
	}
	if conflicts != N-1 {
		t.Fatalf("expected %d conflict responses; got %d (results=%v)", N-1, conflicts, results)
	}

	_ = context.Background()
}
