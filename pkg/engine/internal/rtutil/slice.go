package rtutil

import (
	"math"
	"strings"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

type bounds struct {
	start, step, count int
}

// normalize distinguishes an omitted reverse end from an explicit -1.
// The caller rejects zero steps. Count controls iteration so the last index
// never needs to be advanced by a potentially overflowing step.
func normalize(length int, start, end *int, step int) bounds {
	lo, hi := 0, length
	if step < 0 {
		lo, hi = -1, length-1
	}
	first, stop := lo, hi
	if step < 0 {
		first, stop = hi, lo
	}
	if start != nil {
		first = clampIndex(*start, length, lo, hi)
	}
	if end != nil {
		stop = clampIndex(*end, length, lo, hi)
	}

	b := bounds{start: first, step: step}
	switch {
	case step > 0 && first < stop:
		b.count = 1 + (stop-first-1)/step
	case step < 0 && first > stop:
		b.count = 1
		if step != math.MinInt {
			b.count += (first - stop - 1) / (-step)
		}
	}
	return b
}

func clampIndex(i, length, lo, hi int) int {
	if i < 0 {
		i += length
	}
	if i < lo {
		return lo
	}
	if i > hi {
		return hi
	}
	return i
}

func (b bounds) sliceString(s string) string {
	if b.step == 1 {
		return s[b.start : b.start+b.count]
	}
	var out strings.Builder
	out.Grow(b.count)
	for i := 0; i < b.count; i++ {
		out.WriteByte(s[b.start+i*b.step])
	}
	return out.String()
}

func (b bounds) sliceList(list []any) []any {
	out := make([]any, b.count)
	if b.step == 1 {
		copy(out, list[b.start:b.start+b.count])
	} else {
		for i := range out {
			out[i] = list[b.start+i*b.step]
		}
	}
	return out
}

// Slice evaluates operands in source order and reports errors at the offending operand.
func Slice(file string, expr *ast.SliceExpr, eval func(*ast.Node) (any, ast.DType, *errchain.PlError)) (any, ast.DType, *errchain.PlError) {
	obj, typ, err := eval(expr.Obj)
	if err != nil {
		return nil, ast.Invalid, err
	}
	// Evaluate bounds in source order before checking the object, step and limits.
	type operand struct {
		node  *ast.Node
		name  string
		typ   ast.DType
		value int
	}
	start := operand{node: expr.Start, name: "start"}
	end := operand{node: expr.End, name: "end"}
	step := operand{node: expr.Step, name: "step", value: 1}
	for _, arg := range [...]*operand{&start, &end, &step} {
		if arg.node == nil {
			continue
		}
		v, t, err := eval(arg.node)
		if err != nil {
			return nil, ast.Invalid, err
		}
		arg.typ = t
		if t == ast.Int {
			arg.value = int(integer(v))
		}
	}

	str, isString := obj.(string)
	list, isList := obj.([]any)
	length := len(str)
	switch {
	case typ == ast.String && isString:
	case (typ == ast.List || typ == ast.DType(ast.TypeSliceExpr)) && isList:
		length = len(list)
	default:
		return nil, ast.Invalid, errchain.NewErr(file, expr.Obj.StartPos(), "invalid obj type")
	}

	for _, arg := range [...]*operand{&step, &start, &end} {
		if arg.typ != ast.Invalid && arg.typ != ast.Int {
			return nil, ast.Invalid, errchain.NewErr(file, arg.node.StartPos(), arg.name+" type must be integer")
		}
		if arg == &step && step.value == 0 {
			return nil, ast.Invalid, errchain.NewErr(file, expr.Step.StartPos(), "step must be non-zero")
		}
	}
	var first, stop *int
	if start.typ == ast.Int {
		first = &start.value
	}
	if end.typ == ast.Int {
		stop = &end.value
	}
	b := normalize(length, first, stop, step.value)
	if isString {
		return b.sliceString(str), ast.String, nil
	}
	return b.sliceList(list), ast.List, nil
}
