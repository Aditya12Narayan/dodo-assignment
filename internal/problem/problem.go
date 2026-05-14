// Package problem is the single error envelope used by every handler.
// Shape on the wire:
//
//	{
//	  "error": {
//	    "code":       "invoice_not_found",
//	    "message":    "no invoice with id ...",
//	    "request_id": "..."
//	  }
//	}
package problem

import (
	"encoding/json"
	"net/http"
)

type Problem struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type envelope struct {
	Error body `json:"error"`
}

type body struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id,omitempty"`
}

func New(status int, code, message string) *Problem {
	return &Problem{Status: status, Code: code, Message: message}
}

func (p *Problem) Error() string { return p.Code + ": " + p.Message }

// Write serializes the problem onto w. requestID is pulled from the request
// context by the caller (handlers use middleware.RequestID).
func Write(w http.ResponseWriter, p *Problem, requestID string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(p.Status)
	_ = json.NewEncoder(w).Encode(envelope{Error: body{
		Code:      p.Code,
		Message:   p.Message,
		RequestID: requestID,
	}})
}

// Common problems used across packages. Adding new codes here keeps the
// vocabulary auditable in one place.
var (
	Unauthorized       = func(msg string) *Problem { return New(http.StatusUnauthorized, "unauthorized", msg) }
	Forbidden          = func(msg string) *Problem { return New(http.StatusForbidden, "forbidden", msg) }
	NotFound           = func(code, msg string) *Problem { return New(http.StatusNotFound, code, msg) }
	Validation         = func(msg string) *Problem { return New(http.StatusBadRequest, "invalid_request", msg) }
	Conflict           = func(code, msg string) *Problem { return New(http.StatusConflict, code, msg) }
	IdempotencyMismatch = func(msg string) *Problem {
		return New(http.StatusUnprocessableEntity, "idempotency_key_mismatch", msg)
	}
	Internal = func(msg string) *Problem { return New(http.StatusInternalServerError, "internal_error", msg) }
)
