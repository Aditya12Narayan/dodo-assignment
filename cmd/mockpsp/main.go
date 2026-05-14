// Mock PSP — a deliberately stupid HTTP server that mimics the payment
// processor's behavior. Token-driven outcomes per the assignment spec.
//
//   tok_success            -> 200 succeeded after ~100ms
//   tok_insufficient_funds -> 200 failed/insufficient_funds after ~100ms
//   tok_card_declined      -> 200 failed/card_declined after ~100ms
//   tok_timeout            -> sleeps 30s then succeeds (caller MUST not hang)
//   tok_network_error      -> hijacks the conn and drops it
//
// A /stats endpoint exposes the total /charge call count for the idempotency
// test to assert "PSP called only once."
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/adityansusarla/dodo-assignment/internal/config"
	"github.com/google/uuid"
)

type chargeRequest struct {
	CardToken    string `json:"card_token"`
	AmountCents  int64  `json:"amount_cents"`
	IdempotencyHint string `json:"idempotency_hint,omitempty"`
}

type chargeResponse struct {
	Status         string `json:"status"`
	PSPRef         string `json:"psp_ref,omitempty"`
	Code           string `json:"code,omitempty"`
	Message        string `json:"message,omitempty"`
}

var chargeCount atomic.Int64

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	cfg, err := config.LoadMockPSP()
	if err != nil {
		logger.Error("config", "err", err)
		os.Exit(1)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /charge", handleCharge)
	mux.HandleFunc("GET /stats", handleStats)
	mux.HandleFunc("POST /stats/reset", handleStatsReset)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Port),
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		// NOTE: WriteTimeout is intentionally generous (35s) so tok_timeout's
		// 30s sleep can complete on the server side. The CLIENT enforces its
		// own short timeout — that's the test.
		WriteTimeout: 35 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		logger.Info("mock psp listening", "port", cfg.Port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("listen", "err", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}

func handleCharge(w http.ResponseWriter, r *http.Request) {
	chargeCount.Add(1)

	var req chargeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, chargeResponse{
			Status: "failed", Code: "invalid_request", Message: err.Error(),
		})
		return
	}

	switch req.CardToken {
	case "tok_success":
		sleep(r.Context(), 100*time.Millisecond)
		writeJSON(w, http.StatusOK, chargeResponse{
			Status: "succeeded", PSPRef: uuid.NewString(),
		})

	case "tok_insufficient_funds":
		sleep(r.Context(), 100*time.Millisecond)
		writeJSON(w, http.StatusOK, chargeResponse{
			Status: "failed", Code: "insufficient_funds", Message: "card has insufficient funds",
		})

	case "tok_card_declined":
		sleep(r.Context(), 100*time.Millisecond)
		writeJSON(w, http.StatusOK, chargeResponse{
			Status: "failed", Code: "card_declined", Message: "card declined by issuer",
		})

	case "tok_timeout":
		// Sleep 30s. The client's strict timeout MUST fire before this returns.
		// If the client cancels (ctx.Done), we exit early and don't write.
		select {
		case <-time.After(30 * time.Second):
			writeJSON(w, http.StatusOK, chargeResponse{
				Status: "succeeded", PSPRef: uuid.NewString(),
			})
		case <-r.Context().Done():
			return
		}

	case "tok_network_error":
		// Hijack the connection and drop it — caller sees an EOF / connection
		// reset rather than a clean HTTP error.
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetLinger(0) // RST instead of FIN
		}
		_ = conn.Close()
		return

	default:
		writeJSON(w, http.StatusBadRequest, chargeResponse{
			Status: "failed", Code: "unknown_token", Message: "unrecognized card token",
		})
	}
}

func handleStats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"charges": chargeCount.Load()})
}

func handleStatsReset(w http.ResponseWriter, r *http.Request) {
	chargeCount.Store(0)
	w.WriteHeader(http.StatusNoContent)
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
