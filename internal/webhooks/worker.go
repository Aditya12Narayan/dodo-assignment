package webhooks

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Retry schedule.
//
//   attempts column counts attempts COMPLETED, not attempted-next.
//
//   After attempt 1 fails: schedule next at NOW() + 1m   (attempt 2)
//   After attempt 2 fails: schedule next at NOW() + 10m  (attempt 3)
//   After attempt 3 fails: mark status='failed' — surfaced via
//                           GET /v1/webhook_deliveries?status=failed.
//
// Total budget ~11 minutes. Documented in DESIGN §4.
const (
	MaxAttempts = 3
	HTTPTimeout = 10 * time.Second
	ReplayWindow = 5 * time.Minute
)

var backoffs = []time.Duration{
	0,                // pre-attempt-1 (immediate enqueue)
	1 * time.Minute,  // before attempt 2
	10 * time.Minute, // before attempt 3
}

type Worker struct {
	Pool   *pgxpool.Pool
	Logger *slog.Logger
	HTTP   *http.Client
	Ticker time.Duration
}

func NewWorker(pool *pgxpool.Pool, logger *slog.Logger, tickEvery time.Duration) *Worker {
	return &Worker{
		Pool:   pool,
		Logger: logger,
		HTTP:   &http.Client{Timeout: HTTPTimeout},
		Ticker: tickEvery,
	}
}

func (w *Worker) Run(ctx context.Context) {
	t := time.NewTicker(w.Ticker)
	defer t.Stop()
	w.Logger.Info("webhook worker started", "interval", w.Ticker.String())
	for {
		select {
		case <-ctx.Done():
			w.Logger.Info("webhook worker stopped")
			return
		case <-t.C:
			if err := w.tick(ctx); err != nil {
				w.Logger.Error("worker tick", "err", err)
			}
		}
	}
}

// tick processes one batch of due deliveries.
func (w *Worker) tick(ctx context.Context) error {
	// Claim up to 25 due rows atomically. SKIP LOCKED lets us run multiple
	// workers without contention.
	tx, err := w.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	type task struct {
		ID         uuid.UUID
		EndpointID uuid.UUID
		URL        string
		Secret     string
		Payload    string
		Attempts   int
	}
	rows, err := tx.Query(ctx, `
		SELECT d.id, d.endpoint_id, e.url, e.signing_secret, d.payload::text, d.attempts
		FROM webhook_deliveries d
		JOIN webhook_endpoints e ON e.id = d.endpoint_id
		WHERE d.status = 'pending'
		  AND d.next_attempt_at <= NOW()
		  AND e.active = TRUE
		ORDER BY d.next_attempt_at
		LIMIT 25
		FOR UPDATE OF d SKIP LOCKED
	`)
	if err != nil {
		return err
	}
	var tasks []task
	for rows.Next() {
		var t task
		if err := rows.Scan(&t.ID, &t.EndpointID, &t.URL, &t.Secret, &t.Payload, &t.Attempts); err != nil {
			rows.Close()
			return err
		}
		tasks = append(tasks, t)
	}
	rows.Close()

	if len(tasks) == 0 {
		return tx.Commit(ctx)
	}

	// Run the deliveries while still inside the tx — keeps the row locks
	// until we've updated status. Trade-off: long deliveries block other
	// workers from picking up the same row. We bound this with HTTPTimeout.
	for _, t := range tasks {
		nextAttempt := t.Attempts + 1
		code, dispatchErr := w.deliver(ctx, t.URL, t.Secret, t.Payload)

		if dispatchErr == nil && code >= 200 && code < 300 {
			if _, err := tx.Exec(ctx, `
				UPDATE webhook_deliveries
				SET status = 'succeeded',
				    attempts = $2,
				    last_response_code = $3,
				    last_error = NULL,
				    delivered_at = NOW()
				WHERE id = $1
			`, t.ID, nextAttempt, int32(code)); err != nil {
				return err
			}
			w.Logger.Info("webhook delivered",
				"delivery_id", t.ID, "endpoint_id", t.EndpointID, "status_code", code, "attempt", nextAttempt)
			continue
		}

		// Failure path.
		errMsg := ""
		if dispatchErr != nil {
			errMsg = dispatchErr.Error()
		} else {
			errMsg = fmt.Sprintf("non-2xx status %d", code)
		}

		if nextAttempt >= MaxAttempts {
			if _, err := tx.Exec(ctx, `
				UPDATE webhook_deliveries
				SET status = 'failed',
				    attempts = $2,
				    last_response_code = $3,
				    last_error = $4
				WHERE id = $1
			`, t.ID, nextAttempt, nullableCode(code), errMsg); err != nil {
				return err
			}
			w.Logger.Warn("webhook exhausted retries",
				"delivery_id", t.ID, "endpoint_id", t.EndpointID, "attempts", nextAttempt, "last_error", errMsg)
			continue
		}

		// Schedule the next attempt.
		backoff := backoffs[nextAttempt]
		if _, err := tx.Exec(ctx, `
			UPDATE webhook_deliveries
			SET attempts = $2,
			    last_response_code = $3,
			    last_error = $4,
			    next_attempt_at = NOW() + $5::interval
			WHERE id = $1
		`, t.ID, nextAttempt, nullableCode(code), errMsg, backoff.String()); err != nil {
			return err
		}
		w.Logger.Info("webhook retry scheduled",
			"delivery_id", t.ID, "endpoint_id", t.EndpointID, "attempt", nextAttempt,
			"next_in", backoff.String(), "last_error", errMsg)
	}
	return tx.Commit(ctx)
}

func (w *Worker) deliver(ctx context.Context, url, secret, body string) (int, error) {
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "." + body))
	sig := hex.EncodeToString(mac.Sum(nil))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader([]byte(body)))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Dodo-Signature", "t="+ts+",v1="+sig)
	req.Header.Set("User-Agent", "Dodo-Webhooks/1.0")

	resp, err := w.HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}

func nullableCode(c int) *int32 {
	if c == 0 {
		return nil
	}
	i := int32(c)
	return &i
}

// unused-but-public symbols below — kept here intentionally to avoid future
// imports breaking when sub-packages reach for the same types.
var _ = pgx.ErrNoRows
