// Package money keeps the money path on int64 minor units (cents).
// No floats. Ever. The Go type system + linter are the enforcement.
package money

import "errors"

// Cents is an integer count of USD cents. Always non-negative for amounts.
type Cents int64

var ErrNegative = errors.New("money: amount cannot be negative")
var ErrOverflow = errors.New("money: amount overflowed int64")

// LineTotal returns quantity * unit. It returns ErrOverflow rather than wrapping.
func LineTotal(quantity int32, unit Cents) (Cents, error) {
	if quantity <= 0 {
		return 0, errors.New("money: quantity must be positive")
	}
	if unit < 0 {
		return 0, ErrNegative
	}
	q := int64(quantity)
	if unit != 0 && q > int64(^uint64(0)>>1)/int64(unit) {
		return 0, ErrOverflow
	}
	return Cents(q) * unit, nil
}

// Sum returns the sum of values, returning ErrOverflow if it would overflow.
func Sum(values ...Cents) (Cents, error) {
	var total Cents
	for _, v := range values {
		if v < 0 {
			return 0, ErrNegative
		}
		if total > 0 && v > 0 && total > Cents(^uint64(0)>>1)-v {
			return 0, ErrOverflow
		}
		total += v
	}
	return total, nil
}
