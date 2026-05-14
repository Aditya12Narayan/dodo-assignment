package invoices

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/adityansusarla/dodo-assignment/internal/auth"
	"github.com/adityansusarla/dodo-assignment/internal/events"
	"github.com/adityansusarla/dodo-assignment/internal/middleware"
	"github.com/adityansusarla/dodo-assignment/internal/money"
	"github.com/adityansusarla/dodo-assignment/internal/problem"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type LineItem struct {
	ID              uuid.UUID `json:"id,omitempty"`
	Description     string    `json:"description"`
	Quantity        int32     `json:"quantity"`
	UnitAmountCents int64     `json:"unit_amount_cents"`
	Position        int       `json:"position,omitempty"`
}

type Invoice struct {
	ID               uuid.UUID  `json:"id"`
	BusinessID       uuid.UUID  `json:"business_id"`
	CustomerID       uuid.UUID  `json:"customer_id"`
	State            State      `json:"state"`
	TotalAmountCents int64      `json:"total_amount_cents"`
	Currency         string     `json:"currency"`
	DueDate          string     `json:"due_date"`
	LineItems        []LineItem `json:"line_items"`
	CreatedAt        time.Time  `json:"created_at"`
}

type Handler struct {
	Pool *pgxpool.Pool
}

func (h *Handler) Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/invoices", h.create)
	mux.HandleFunc("GET /v1/invoices/{id}", h.get)
	mux.HandleFunc("GET /v1/invoices", h.list)
}

type createReq struct {
	CustomerID uuid.UUID  `json:"customer_id"`
	DueDate    string     `json:"due_date"` // YYYY-MM-DD
	LineItems  []LineItem `json:"line_items"`
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	rid := middleware.GetRequestID(r.Context())
	businessID, _ := auth.BusinessID(r.Context())

	var req createReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		problem.Write(w, problem.Validation("invalid json body"), rid)
		return
	}
	if req.CustomerID == uuid.Nil {
		problem.Write(w, problem.Validation("customer_id is required"), rid)
		return
	}
	dueDate, err := time.Parse("2006-01-02", req.DueDate)
	if err != nil {
		problem.Write(w, problem.Validation("due_date must be YYYY-MM-DD"), rid)
		return
	}
	if len(req.LineItems) == 0 {
		problem.Write(w, problem.Validation("at least one line item is required"), rid)
		return
	}

	// Server computes the total. Client-supplied totals are ignored.
	var totals []money.Cents
	for i, li := range req.LineItems {
		if li.Description == "" {
			problem.Write(w, problem.Validation("line_item.description is required"), rid)
			return
		}
		t, err := money.LineTotal(li.Quantity, money.Cents(li.UnitAmountCents))
		if err != nil {
			problem.Write(w, problem.Validation("line_item["+strconv.Itoa(i)+"]: "+err.Error()), rid)
			return
		}
		totals = append(totals, t)
	}
	total, err := money.Sum(totals...)
	if err != nil {
		problem.Write(w, problem.Validation("total: "+err.Error()), rid)
		return
	}

	tx, err := h.Pool.Begin(r.Context())
	if err != nil {
		problem.Write(w, problem.Internal("begin tx"), rid)
		return
	}
	defer tx.Rollback(r.Context())

	// Verify the customer belongs to this business (foreign key alone would
	// permit cross-tenant attachment otherwise).
	var ok bool
	err = tx.QueryRow(r.Context(), `
		SELECT EXISTS(SELECT 1 FROM customers WHERE id = $1 AND business_id = $2)
	`, req.CustomerID, businessID).Scan(&ok)
	if err != nil {
		problem.Write(w, problem.Internal("lookup customer"), rid)
		return
	}
	if !ok {
		problem.Write(w, problem.NotFound("customer_not_found", "customer does not belong to this business"), rid)
		return
	}

	var inv Invoice
	inv.State = StateOpen
	inv.Currency = "USD"
	err = tx.QueryRow(r.Context(), `
		INSERT INTO invoices (business_id, customer_id, state, total_amount_cents, currency, due_date)
		VALUES ($1, $2, 'open', $3, 'USD', $4)
		RETURNING id, business_id, customer_id, state, total_amount_cents, currency, to_char(due_date,'YYYY-MM-DD'), created_at
	`, businessID, req.CustomerID, int64(total), dueDate).Scan(
		&inv.ID, &inv.BusinessID, &inv.CustomerID, &inv.State, &inv.TotalAmountCents,
		&inv.Currency, &inv.DueDate, &inv.CreatedAt,
	)
	if err != nil {
		problem.Write(w, problem.Internal("insert invoice"), rid)
		return
	}

	for i, li := range req.LineItems {
		var out LineItem
		err = tx.QueryRow(r.Context(), `
			INSERT INTO invoice_line_items
				(invoice_id, description, quantity, unit_amount_cents, position)
			VALUES ($1, $2, $3, $4, $5)
			RETURNING id, description, quantity, unit_amount_cents, position
		`, inv.ID, li.Description, li.Quantity, li.UnitAmountCents, i).Scan(
			&out.ID, &out.Description, &out.Quantity, &out.UnitAmountCents, &out.Position,
		)
		if err != nil {
			problem.Write(w, problem.Internal("insert line item"), rid)
			return
		}
		inv.LineItems = append(inv.LineItems, out)
	}

	// Emit invoice.created on the outbox. Same transaction as the inserts —
	// either both land or neither does.
	payload := map[string]any{
		"id":                 inv.ID,
		"customer_id":        inv.CustomerID,
		"state":              inv.State,
		"total_amount_cents": inv.TotalAmountCents,
		"currency":           inv.Currency,
		"due_date":           inv.DueDate,
	}
	if err := events.EnqueueInTx(r.Context(), tx, businessID, "invoice.created", payload); err != nil {
		problem.Write(w, problem.Internal("enqueue event"), rid)
		return
	}

	if err := tx.Commit(r.Context()); err != nil {
		problem.Write(w, problem.Internal("commit"), rid)
		return
	}
	writeJSON(w, http.StatusCreated, inv)
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	rid := middleware.GetRequestID(r.Context())
	businessID, _ := auth.BusinessID(r.Context())
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		problem.Write(w, problem.Validation("invalid invoice id"), rid)
		return
	}
	var inv Invoice
	err = h.Pool.QueryRow(r.Context(), `
		SELECT id, business_id, customer_id, state, total_amount_cents, currency,
		       to_char(due_date,'YYYY-MM-DD'), created_at
		FROM invoices WHERE id = $1 AND business_id = $2
	`, id, businessID).Scan(
		&inv.ID, &inv.BusinessID, &inv.CustomerID, &inv.State, &inv.TotalAmountCents,
		&inv.Currency, &inv.DueDate, &inv.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		problem.Write(w, problem.NotFound("invoice_not_found", "no invoice with that id"), rid)
		return
	}
	if err != nil {
		problem.Write(w, problem.Internal("load invoice"), rid)
		return
	}

	rows, err := h.Pool.Query(r.Context(), `
		SELECT id, description, quantity, unit_amount_cents, position
		FROM invoice_line_items WHERE invoice_id = $1 ORDER BY position
	`, inv.ID)
	if err != nil {
		problem.Write(w, problem.Internal("load line items"), rid)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var li LineItem
		if err := rows.Scan(&li.ID, &li.Description, &li.Quantity, &li.UnitAmountCents, &li.Position); err != nil {
			problem.Write(w, problem.Internal("scan line item"), rid)
			return
		}
		inv.LineItems = append(inv.LineItems, li)
	}
	writeJSON(w, http.StatusOK, inv)
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	rid := middleware.GetRequestID(r.Context())
	businessID, _ := auth.BusinessID(r.Context())
	state := r.URL.Query().Get("state")
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	args := []any{businessID, limit}
	q := `
		SELECT id, business_id, customer_id, state, total_amount_cents, currency,
		       to_char(due_date,'YYYY-MM-DD'), created_at
		FROM invoices
		WHERE business_id = $1`
	if state != "" {
		q += ` AND state = $3`
		args = append(args, state)
	}
	q += ` ORDER BY created_at DESC LIMIT $2`

	rows, err := h.Pool.Query(r.Context(), q, args...)
	if err != nil {
		problem.Write(w, problem.Internal("list invoices"), rid)
		return
	}
	defer rows.Close()
	out := make([]Invoice, 0, limit)
	for rows.Next() {
		var inv Invoice
		if err := rows.Scan(
			&inv.ID, &inv.BusinessID, &inv.CustomerID, &inv.State, &inv.TotalAmountCents,
			&inv.Currency, &inv.DueDate, &inv.CreatedAt,
		); err != nil {
			problem.Write(w, problem.Internal("scan invoice"), rid)
			return
		}
		out = append(out, inv)
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
