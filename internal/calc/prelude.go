package calc

import (
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	stmath "go.starlark.net/lib/math"
	sttime "go.starlark.net/lib/time"
	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

const (
	maxDistributeParts = 10000
	maxIntPowExponent  = 64
	maxIntPowBits      = 4096
	minRoundDigits     = -20
	maxRoundDigits     = 15
	maxHMMinutes       = 1_000_000_000
)

var hmRe = regexp.MustCompile(`^(\d{1,3})[:.](\d{2})$`)

// prelude returns the predeclared names of every run. Starlark lacks several
// Python builtins the model reaches for (sum, round, **, "%.2f"); the
// prelude fills those gaps and adds helpers for the domains seen in real
// use: money, clock times, dates and spreading increases over rows. out may
// be nil when only the names are needed.
func prelude(out *output) starlark.StringDict {
	return starlark.StringDict{
		"math":       stmath.Module,
		"time":       sttime.Module,
		"print":      starlark.NewBuiltin("print", out.print),
		"sum":        starlark.NewBuiltin("sum", builtinSum),
		"round":      starlark.NewBuiltin("round", builtinRound),
		"pow":        starlark.NewBuiltin("pow", builtinPow),
		"fmt":        starlark.NewBuiltin("fmt", builtinFmt),
		"pct":        starlark.NewBuiltin("pct", builtinPct),
		"hm":         starlark.NewBuiltin("hm", builtinHM),
		"hm_str":     starlark.NewBuiltin("hm_str", builtinHMStr),
		"days":       starlark.NewBuiltin("days", builtinDays),
		"distribute": starlark.NewBuiltin("distribute", builtinDistribute),
	}
}

func toFloat(v starlark.Value) (float64, error) {
	switch x := v.(type) {
	case starlark.Int:
		f, _ := starlark.AsFloat(x)
		return f, nil
	case starlark.Float:
		return float64(x), nil
	}
	return 0, fmt.Errorf("want a number, got %s", v.Type())
}

// builtinSum is Python's sum(iterable, start=0).
func builtinSum(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var it starlark.Iterable
	var acc starlark.Value = starlark.MakeInt(0)
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "iterable", &it, "start?", &acc); err != nil {
		return nil, err
	}
	iter := it.Iterate()
	defer iter.Done()
	var x starlark.Value
	for iter.Next(&x) {
		var err error
		if acc, err = starlark.Binary(syntax.PLUS, acc, x); err != nil {
			return nil, fmt.Errorf("%s: %w", b.Name(), err)
		}
	}
	return acc, nil
}

// builtinRound rounds half away from zero, the way people round money, not
// Python's banker's rounding. round(x) returns an int, round(x, n) a float;
// a negative n rounds to tens, hundreds and so on. Ints never pass through
// float64, so large ones stay exact.
func builtinRound(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var x starlark.Value
	nd := 0
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "x", &x, "ndigits?", &nd); err != nil {
		return nil, err
	}
	if nd < minRoundDigits || nd > maxRoundDigits {
		return nil, fmt.Errorf("%s: ndigits must be %d..%d", b.Name(), minRoundDigits, maxRoundDigits)
	}
	r, isInt, err := exactValue(x)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", b.Name(), err)
	}
	if isInt && nd >= 0 {
		return x, nil
	}
	q := roundRat(r, nd)
	if nd <= 0 {
		return starlark.MakeBigInt(q.Num()), nil
	}
	f, _ := q.Float64()
	return starlark.Float(f), nil
}

// exactValue returns x as an exact rational: ints as they are, floats as
// their shortest decimal representation. NaN and infinities are errors.
func exactValue(x starlark.Value) (*big.Rat, bool, error) {
	switch v := x.(type) {
	case starlark.Int:
		return new(big.Rat).SetInt(v.BigInt()), true, nil
	case starlark.Float:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false, fmt.Errorf("%s is not a finite number", v.String())
		}
		r, ok := decimalRat(f)
		if !ok {
			return nil, false, fmt.Errorf("cannot represent %s", v.String())
		}
		return r, false, nil
	}
	return nil, false, fmt.Errorf("want a number, got %s", x.Type())
}

// builtinPow stands in for the missing ** operator. Integer powers stay
// exact (big ints) up to a bounded result size; everything else is float.
func builtinPow(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var x, y starlark.Value
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "x", &x, "y", &y); err != nil {
		return nil, err
	}
	if xi, ok := x.(starlark.Int); ok {
		if yi, ok := y.(starlark.Int); ok {
			if e, ok := yi.Int64(); ok && e >= 0 {
				base := xi.BigInt()
				if e > maxIntPowExponent || int64(base.BitLen())*e > maxIntPowBits {
					return nil, fmt.Errorf("%s: integer result too large; use a float base, e.g. pow(%s.0, %d)", b.Name(), xi.String(), e)
				}
				return starlark.MakeBigInt(new(big.Int).Exp(base, big.NewInt(e), nil)), nil
			}
		}
	}
	fx, err := toFloat(x)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", b.Name(), err)
	}
	fy, err := toFloat(y)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", b.Name(), err)
	}
	if fx == 0 && fy < 0 {
		return nil, fmt.Errorf("%s: division by zero", b.Name())
	}
	r := math.Pow(fx, fy)
	if math.IsNaN(r) || math.IsInf(r, 0) {
		return nil, fmt.Errorf("%s: result is not a finite number", b.Name())
	}
	return starlark.Float(r), nil
}

// builtinFmt formats a number with a fixed number of decimals, rounding
// half up: fmt(2649.5799999999995) == "2649.58".
func builtinFmt(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var x starlark.Value
	nd := 2
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "x", &x, "ndigits?", &nd); err != nil {
		return nil, err
	}
	if nd < 0 || nd > 12 {
		return nil, fmt.Errorf("%s: ndigits must be 0..12", b.Name())
	}
	r, _, err := exactValue(x)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", b.Name(), err)
	}
	return starlark.String(fixed(roundRat(r, nd), nd)), nil
}

// builtinPct returns p percent of x.
func builtinPct(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var x, p starlark.Value
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "x", &x, "p", &p); err != nil {
		return nil, err
	}
	fx, err := toFloat(x)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", b.Name(), err)
	}
	fp, err := toFloat(p)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", b.Name(), err)
	}
	return starlark.Float(fx * fp / 100), nil
}

// builtinHM converts "HH:MM" (or "HH.MM") to minutes since midnight.
func builtinHM(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var s string
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "time", &s); err != nil {
		return nil, err
	}
	m := hmRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return nil, fmt.Errorf("%s: want \"HH:MM\", got %q", b.Name(), s)
	}
	h, _ := strconv.Atoi(m[1])
	mins, _ := strconv.Atoi(m[2])
	if mins > 59 {
		return nil, fmt.Errorf("%s: minutes must be 00..59, got %q", b.Name(), s)
	}
	return starlark.MakeInt(h*60 + mins), nil
}

// builtinHMStr formats minutes as "H:MM" (negative values keep the sign).
func builtinHMStr(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var mins int
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "minutes", &mins); err != nil {
		return nil, err
	}
	if mins > maxHMMinutes || mins < -maxHMMinutes {
		return nil, fmt.Errorf("%s: minutes out of range", b.Name())
	}
	sign := ""
	if mins < 0 {
		sign, mins = "-", -mins
	}
	return starlark.String(fmt.Sprintf("%s%d:%02d", sign, mins/60, mins%60)), nil
}

// builtinDays returns the number of days from one YYYY-MM-DD date to another.
func builtinDays(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var from, to string
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "from", &from, "to", &to); err != nil {
		return nil, err
	}
	a, err := time.Parse("2006-01-02", strings.TrimSpace(from))
	if err != nil {
		return nil, fmt.Errorf("%s: want YYYY-MM-DD, got %q", b.Name(), from)
	}
	c, err := time.Parse("2006-01-02", strings.TrimSpace(to))
	if err != nil {
		return nil, fmt.Errorf("%s: want YYYY-MM-DD, got %q", b.Name(), to)
	}
	// Unix seconds, not time.Duration, which saturates at ~292 years.
	return starlark.MakeInt64((c.Unix() - a.Unix()) / 86400), nil
}

// builtinDistribute splits total into parts near-equal integers, larger
// ones first: distribute(24, 5) == [5, 5, 5, 5, 4]. Used for spreading
// increases or decreases evenly over rows.
func builtinDistribute(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var total, parts int
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "total", &total, "parts", &parts); err != nil {
		return nil, err
	}
	if parts <= 0 || parts > maxDistributeParts {
		return nil, fmt.Errorf("%s: parts must be 1..%d", b.Name(), maxDistributeParts)
	}
	if total < 0 {
		return nil, fmt.Errorf("%s: total must not be negative", b.Name())
	}
	base, extra := total/parts, total%parts
	elems := make([]starlark.Value, parts)
	for i := range elems {
		v := base
		if i < extra {
			v++
		}
		elems[i] = starlark.MakeInt(v)
	}
	return starlark.NewList(elems), nil
}
