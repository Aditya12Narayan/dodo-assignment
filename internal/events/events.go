// Package events writes to the webhook outbox.
//
// The outbox lives in the webhook_deliveries table. EnqueueInTx writes one
// row per (active endpoint × event), in the SAME transaction as the state
// change that produced the event. That guarantee — "the event either lands
// with the state change or doesn't land at all" — is what decouples webhook
// delivery from the API path without risking dropped events.
//
// The worker (see internal/webhooks) polls the outbox and POSTs to endpoints.
package events

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// EnqueueInTx writes one delivery row per active endpoint for the given
// business. The event_id is shared across all endpoints so a receiver can
// dedupe across redeliveries.
func EnqueueInTx(ctx context.Context, tx pgx.Tx, businessID uuid.UUID, eventType string, payload map[string]any) error {
	eventID := uuid.New()
	envelope := map[string]any{
		"id":   eventID,
		"type": eventType,
		"data": payload,
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		return fmt.Errorf("events: marshal: %w", err)
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO webhook_deliveries
			(endpoint_id, business_id, event_id, event_type, payload, status, next_attempt_at)
		SELECT id, business_id, $1, $2, $3::jsonb, 'pending', NOW()
		FROM webhook_endpoints
		WHERE business_id = $4 AND active
	`, eventID, eventType, string(body), businessID)
	if err != nil {
		return fmt.Errorf("events: enqueue: %w", err)
	}
	return nil
}
