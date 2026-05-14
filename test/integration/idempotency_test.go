package integration

import (
	"reflect"
	"testing"

	"github.com/google/uuid"
)

// TestIdempotency_SameKey_SameBody_ReplaysWithoutPSPCall: two POST /pay
// requests with the same Idempotency-Key and the same body produce
// identical responses, and the PSP is called exactly once.
func TestIdempotency_SameKey_SameBody_ReplaysWithoutPSPCall(t *testing.T) {
	f := newFixture(t)
	defer f.cleanup()
	resetPSPStats(t)

	key := uuid.NewString()

	status1, body1, err := f.pay(key, "tok_success")
	if err != nil {
		t.Fatalf("first call: %v", err)
	}
	if status1 != 201 {
		t.Fatalf("first call status: want 201; got %d", status1)
	}

	status2, body2, err := f.pay(key, "tok_success")
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if status2 != status1 {
		t.Fatalf("replay status mismatch: %d vs %d", status1, status2)
	}
	if !reflect.DeepEqual(body1, body2) {
		t.Fatalf("replay body mismatch:\nfirst:  %v\nsecond: %v", body1, body2)
	}

	if charges := pspCharges(t); charges != 1 {
		t.Fatalf("PSP should be called exactly once; got %d", charges)
	}
}

// TestIdempotency_SameKey_DifferentBody_Returns422: reusing an idempotency
// key with a different request body is a client bug, not a retry, and we
// must reject it with 422.
func TestIdempotency_SameKey_DifferentBody_Returns422(t *testing.T) {
	f := newFixture(t)
	defer f.cleanup()

	key := uuid.NewString()

	// First, a successful call so the key is recorded with a specific body.
	status1, _, err := f.pay(key, "tok_success")
	if err != nil || status1 != 201 {
		t.Fatalf("first call: status=%d err=%v", status1, err)
	}

	// Now retry with the SAME key but a different body — different token.
	status2, body2, err := f.pay(key, "tok_card_declined")
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if status2 != 422 {
		t.Fatalf("expected 422 on idempotency body mismatch; got %d (body=%v)", status2, body2)
	}
}
