// Package psp is the HTTP client for the mock payment processor.
//
// Three outcome shapes that we surface to the caller, because they map
// directly onto distinct invoice/payment_attempt states:
//
//	Succeeded — PSP says yes. Mark attempt as succeeded; transition invoice
//	            to paid.
//	Declined  — PSP says no. Mark attempt as failed with a code.
//	Uncertain — PSP didn't tell us either way (timeout, network error,
//	            5xx). Mark attempt as pending and DO NOT transition the
//	            invoice. A reconciliation pass is the only safe recovery
//	            (see DESIGN §3).
package psp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

type Outcome int

const (
	OutcomeSucceeded Outcome = iota
	OutcomeDeclined
	OutcomeUncertain
)

type Result struct {
	Outcome      Outcome
	PSPRef       string
	FailureCode  string
	FailureMsg   string
	UncertainErr error
}

type Client struct {
	BaseURL string
	HTTP    *http.Client
}

func New(baseURL string, timeout time.Duration) *Client {
	return &Client{
		BaseURL: baseURL,
		HTTP: &http.Client{
			Timeout: timeout,
		},
	}
}

type chargeReq struct {
	CardToken      string `json:"card_token"`
	AmountCents    int64  `json:"amount_cents"`
	IdempotencyHint string `json:"idempotency_hint,omitempty"`
}

type chargeResp struct {
	Status  string `json:"status"`
	PSPRef  string `json:"psp_ref"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Charge calls POST /charge on the PSP. The provided context governs
// cancellation; if it fires (e.g. parent request was abandoned), the call
// returns Uncertain.
func (c *Client) Charge(ctx context.Context, cardToken string, amountCents int64, hint string) Result {
	body, _ := json.Marshal(chargeReq{
		CardToken:      cardToken,
		AmountCents:    amountCents,
		IdempotencyHint: hint,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/charge", bytes.NewReader(body))
	if err != nil {
		return Result{Outcome: OutcomeUncertain, UncertainErr: err}
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		// Includes context.DeadlineExceeded, connection reset, EOF, etc.
		return Result{Outcome: OutcomeUncertain, UncertainErr: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 500 {
		return Result{Outcome: OutcomeUncertain, UncertainErr: fmt.Errorf("psp: %d", resp.StatusCode)}
	}

	var parsed chargeResp
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return Result{Outcome: OutcomeUncertain, UncertainErr: err}
	}

	switch parsed.Status {
	case "succeeded":
		return Result{Outcome: OutcomeSucceeded, PSPRef: parsed.PSPRef}
	case "failed":
		return Result{Outcome: OutcomeDeclined, FailureCode: parsed.Code, FailureMsg: parsed.Message}
	default:
		return Result{Outcome: OutcomeUncertain, UncertainErr: fmt.Errorf("psp: unknown status %q", parsed.Status)}
	}
}
