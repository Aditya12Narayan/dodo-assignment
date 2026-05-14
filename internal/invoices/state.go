// Package invoices owns the invoice state machine.
//
// States and transitions (mirrored in the invoice_state enum in SQL):
//
//	  ┌────────┐    finalize       ┌──────┐
//	  │ draft  │ ────────────────▶ │ open │
//	  └────────┘                   └──┬───┘
//	                                  │
//	          ┌───────────────────────┼───────────────────────┐
//	          │ payment_succeeded     │ explicit_void         │ exhausted_retries
//	          ▼                       ▼                       ▼
//	      ┌─────────┐             ┌────────┐         ┌────────────────┐
//	      │  paid   │             │  void  │         │ uncollectible  │
//	      └─────────┘             └────────┘         └────────────────┘
//	      (terminal)              (terminal)              (terminal)
//
// In the v1 API, only `open → paid` is reachable. The other transitions are
// part of the long-term shape and are documented in DESIGN.md, but no v1
// endpoint walks them — so the guard table includes them for correctness but
// they're effectively dormant.
package invoices

import "fmt"

type State string

const (
	StateDraft         State = "draft"
	StateOpen          State = "open"
	StatePaid          State = "paid"
	StateVoid          State = "void"
	StateUncollectible State = "uncollectible"
)

func (s State) Terminal() bool {
	switch s {
	case StatePaid, StateVoid, StateUncollectible:
		return true
	default:
		return false
	}
}

// allowed maps from -> set of valid next states.
var allowed = map[State]map[State]bool{
	StateDraft: {StateOpen: true},
	StateOpen:  {StatePaid: true, StateVoid: true, StateUncollectible: true},
}

// Transition returns nil if `from -> to` is valid; otherwise an error
// describing why. Used at the application layer to reject invalid moves
// before they reach SQL. The status-conditional UPDATE in /pay is the
// belt-and-braces second check at the storage layer.
func Transition(from, to State) error {
	if from.Terminal() {
		return fmt.Errorf("invoice in terminal state %q cannot transition", from)
	}
	if !allowed[from][to] {
		return fmt.Errorf("transition %q -> %q is not allowed", from, to)
	}
	return nil
}
