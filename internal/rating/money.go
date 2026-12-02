// Package rating prices usage with RateCard objects. Money is exact: amounts
// are big.Rat internally and decimal strings with nine fractional digits at
// the boundaries (docs/contracts.md section 1). Any component may import it;
// the meter charges with it and the gateway can price tokens with the same
// code so that budgets and invoices agree.
package rating

import (
	"fmt"
	"math/big"
	"strings"
)

// Scale is the number of fractional digits of stored money (numeric(24,9)).
const Scale = 9

var scaleFactor = new(big.Int).Exp(big.NewInt(10), big.NewInt(Scale), nil)

// ParseDecimal parses a decimal string such as "12.50" or "-0.000000001".
// The empty string is zero.
func ParseDecimal(s string) (*big.Rat, error) {
	if s == "" {
		return new(big.Rat), nil
	}
	if strings.ContainsAny(s, "eE/") {
		return nil, fmt.Errorf("invalid decimal %q", s)
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, fmt.Errorf("invalid decimal %q", s)
	}
	return r, nil
}

// MustDecimal is ParseDecimal for constants in code and tests.
func MustDecimal(s string) *big.Rat {
	r, err := ParseDecimal(s)
	if err != nil {
		panic(err)
	}
	return r
}

// Round returns r rounded to Scale fractional digits, half away from zero.
func Round(r *big.Rat) *big.Rat {
	n := new(big.Int).Mul(r.Num(), scaleFactor)
	q, m := new(big.Int).QuoRem(n, r.Denom(), new(big.Int))
	// Compare 2*|m| with the denominator to round half away from zero.
	m2 := new(big.Int).Abs(m)
	m2.Lsh(m2, 1)
	if m2.Cmp(r.Denom()) >= 0 {
		if r.Sign() < 0 {
			q.Sub(q, big.NewInt(1))
		} else {
			q.Add(q, big.NewInt(1))
		}
	}
	return new(big.Rat).SetFrac(q, scaleFactor)
}

// Format renders r rounded to Scale fractional digits ("1.500000000").
func Format(r *big.Rat) string {
	return Round(r).FloatString(Scale)
}

// Nano returns r rounded to Scale digits as an integer count of 10^-9 units.
func Nano(r *big.Rat) *big.Int {
	x := Round(r)
	return new(big.Int).Quo(new(big.Int).Mul(x.Num(), scaleFactor), x.Denom())
}

// Sum adds decimals.
func Sum(xs ...*big.Rat) *big.Rat {
	s := new(big.Rat)
	for _, x := range xs {
		if x != nil {
			s.Add(s, x)
		}
	}
	return s
}
