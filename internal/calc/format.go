package calc

import (
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"

	"go.starlark.net/starlark"
)

const (
	// significantDigits trims binary noise from floats shown to the model:
	// 0.1 + 0.2 prints as 0.3 and 2649.5799999999995 as 2649.58. The
	// trimmed form is used only when it is within maxNoiseULPs of the
	// value, so a genuinely 16-17 digit float still prints in full.
	significantDigits = 15
	maxNoiseULPs      = 4
	// maxFormatDepth bounds nesting when formatting containers. Cycles are
	// caught separately; this guards against very deep but finite nesting.
	maxFormatDepth = 64
)

// output collects print() lines up to a size limit. The rest is dropped
// with a marker instead of failing the run: the values printed first are
// usually the ones the answer needs.
type output struct {
	b         strings.Builder
	max       int
	runes     int
	truncated bool
	mute      bool // while replaying earlier programs
}

func newOutput(maxChars int) *output { return &output{max: maxChars} }

func (o *output) print(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	sep, end := " ", "\n"
	for _, kv := range kwargs {
		k, _ := starlark.AsString(kv[0])
		if k != "sep" && k != "end" {
			return nil, fmt.Errorf("print: unexpected keyword argument %s", k)
		}
		s, ok := starlark.AsString(kv[1])
		if !ok {
			return nil, fmt.Errorf("print: %s must be a string", k)
		}
		if k == "sep" {
			sep = s
		} else {
			end = s
		}
	}
	if o == nil || o.mute {
		return starlark.None, nil
	}
	parts := make([]string, len(args))
	for i, a := range args {
		parts[i] = formatValue(a)
	}
	o.write(strings.Join(parts, sep) + end)
	return starlark.None, nil
}

func (o *output) write(s string) {
	if o.truncated {
		return
	}
	r := []rune(s)
	if o.runes+len(r) > o.max {
		o.b.WriteString(string(r[:max(0, o.max-o.runes)]))
		o.b.WriteString("\n…(output truncated: print less)\n")
		o.truncated = true
		return
	}
	o.b.WriteString(s)
	o.runes += len(r)
}

func (o *output) String() string { return o.b.String() }

// formatValue renders a value for the model. Strings print bare (like
// Python's print), floats lose binary noise, containers recurse.
func formatValue(v starlark.Value) string {
	var f formatter
	return f.value(v, 0, false)
}

// formatter tracks the containers being formatted, so a list that
// contains itself prints as [...] instead of recursing forever.
type formatter struct {
	open []starlark.Value
}

func (f *formatter) value(v starlark.Value, depth int, quoted bool) string {
	switch x := v.(type) {
	case starlark.String:
		if quoted {
			return strconv.Quote(string(x))
		}
		return string(x)
	case starlark.Float:
		return formatFloat(float64(x))
	case *starlark.List:
		return f.seq(x, "[", "]", depth, x.Len(), x.Index)
	case starlark.Tuple:
		if len(x) == 1 {
			return "(" + f.value(x[0], depth+1, true) + ",)"
		}
		return f.seq(nil, "(", ")", depth, len(x), func(i int) starlark.Value { return x[i] })
	case *starlark.Dict:
		if f.isOpen(x) || depth >= maxFormatDepth {
			return "{...}"
		}
		f.open = append(f.open, x)
		defer func() { f.open = f.open[:len(f.open)-1] }()
		items := x.Items()
		parts := make([]string, len(items))
		for i, kv := range items {
			parts[i] = f.value(kv[0], depth+1, true) + ": " + f.value(kv[1], depth+1, true)
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return v.String()
}

func (f *formatter) seq(self starlark.Value, open, close string, depth, n int, at func(int) starlark.Value) string {
	if (self != nil && f.isOpen(self)) || depth >= maxFormatDepth {
		return open + "..." + close
	}
	if self != nil {
		f.open = append(f.open, self)
		defer func() { f.open = f.open[:len(f.open)-1] }()
	}
	parts := make([]string, n)
	for i := range parts {
		parts[i] = f.value(at(i), depth+1, true)
	}
	return open + strings.Join(parts, ", ") + close
}

func (f *formatter) isOpen(v starlark.Value) bool {
	for _, o := range f.open {
		if o == v {
			return true
		}
	}
	return false
}

func formatFloat(x float64) string {
	if math.IsInf(x, 0) || math.IsNaN(x) {
		return starlark.Float(x).String()
	}
	r, err := strconv.ParseFloat(strconv.FormatFloat(x, 'g', significantDigits, 64), 64)
	if err != nil || math.Abs(r-x) > maxNoiseULPs*ulp(x) {
		r = x
	}
	if r == 0 {
		return "0" // also folds -0
	}
	if math.Abs(r) >= 1e21 || math.Abs(r) < 1e-6 {
		return strconv.FormatFloat(r, 'g', -1, 64)
	}
	return strconv.FormatFloat(r, 'f', -1, 64)
}

// ulp is the gap between x and the next float away from zero.
func ulp(x float64) float64 {
	x = math.Abs(x)
	return math.Nextafter(x, math.Inf(1)) - x
}

// decimalRat is the exact value of x's shortest decimal representation:
// 2.675 becomes 2675/1000, not the binary 2.67499999...
func decimalRat(x float64) (*big.Rat, bool) {
	return new(big.Rat).SetString(strconv.FormatFloat(x, 'g', -1, 64))
}

// roundRat rounds r to nd decimals (negative nd: tens, hundreds, ...),
// half away from zero.
func roundRat(r *big.Rat, nd int) *big.Rat {
	exp := nd
	if exp < 0 {
		exp = -exp
	}
	scale := new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(exp)), nil))
	v := new(big.Rat).Set(r)
	if nd >= 0 {
		v.Mul(v, scale)
	} else {
		v.Quo(v, scale)
	}
	neg := v.Sign() < 0
	v.Abs(v)
	v.Add(v, big.NewRat(1, 2))
	q := new(big.Rat).SetInt(new(big.Int).Quo(v.Num(), v.Denom()))
	if nd >= 0 {
		q.Quo(q, scale)
	} else {
		q.Mul(q, scale)
	}
	if neg {
		q.Neg(q)
	}
	return q
}

// fixed formats r with exactly nd decimals, without a negative zero.
func fixed(r *big.Rat, nd int) string {
	s := r.FloatString(nd)
	if strings.HasPrefix(s, "-") && strings.Trim(s[1:], "0.") == "" {
		return s[1:]
	}
	return s
}
