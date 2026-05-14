// Package customers implements the Customers API.
package customers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/adityansusarla/dodo-assignment/internal/auth"
	"github.com/adityansusarla/dodo-assignment/internal/middleware"
	"github.com/adityansusarla/dodo-assignment/internal/problem"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Customer struct {
	ID         uuid.UUID `json:"id"`
	BusinessID uuid.UUID `json:"business_id"`
	Name       string    `json:"name"`
	Email      string    `json:"email"`
	CreatedAt  time.Time `json:"created_at"`
}

type Handler struct {
	Pool *pgxpool.Pool
}

func (h *Handler) Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/customers", h.create)
	mux.HandleFunc("GET /v1/customers/{id}", h.get)
	mux.HandleFunc("GET /v1/customers", h.list)
}

type createReq struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	rid := middleware.GetRequestID(r.Context())
	businessID, ok := auth.BusinessID(r.Context())
	if !ok {
		problem.Write(w, problem.Unauthorized("auth context missing"), rid)
		return
	}
	var req createReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		problem.Write(w, problem.Validation("invalid json body"), rid)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Email = strings.TrimSpace(req.Email)
	if req.Name == "" {
		problem.Write(w, problem.Validation("name is required"), rid)
		return
	}
	if req.Email == "" || !strings.Contains(req.Email, "@") {
		problem.Write(w, problem.Validation("valid email is required"), rid)
		return
	}

	var c Customer
	err := h.Pool.QueryRow(r.Context(), `
		INSERT INTO customers (business_id, name, email)
		VALUES ($1, $2, $3)
		RETURNING id, business_id, name, email, created_at
	`, businessID, req.Name, req.Email).Scan(&c.ID, &c.BusinessID, &c.Name, &c.Email, &c.CreatedAt)
	if err != nil {
		problem.Write(w, problem.Internal("could not create customer"), rid)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	rid := middleware.GetRequestID(r.Context())
	businessID, _ := auth.BusinessID(r.Context())
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		problem.Write(w, problem.Validation("invalid customer id"), rid)
		return
	}
	var c Customer
	err = h.Pool.QueryRow(r.Context(), `
		SELECT id, business_id, name, email, created_at
		FROM customers
		WHERE id = $1 AND business_id = $2
	`, id, businessID).Scan(&c.ID, &c.BusinessID, &c.Name, &c.Email, &c.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		problem.Write(w, problem.NotFound("customer_not_found", "no customer with that id"), rid)
		return
	}
	if err != nil {
		problem.Write(w, problem.Internal("could not load customer"), rid)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	rid := middleware.GetRequestID(r.Context())
	businessID, _ := auth.BusinessID(r.Context())
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	rows, err := h.Pool.Query(r.Context(), `
		SELECT id, business_id, name, email, created_at
		FROM customers
		WHERE business_id = $1
		ORDER BY created_at DESC
		LIMIT $2
	`, businessID, limit)
	if err != nil {
		problem.Write(w, problem.Internal("could not list customers"), rid)
		return
	}
	defer rows.Close()
	out := make([]Customer, 0, limit)
	for rows.Next() {
		var c Customer
		if err := rows.Scan(&c.ID, &c.BusinessID, &c.Name, &c.Email, &c.CreatedAt); err != nil {
			problem.Write(w, problem.Internal("scan error"), rid)
			return
		}
		out = append(out, c)
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
