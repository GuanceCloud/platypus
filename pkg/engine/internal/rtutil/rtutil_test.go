package rtutil

import (
	"math"
	"testing"

	"github.com/GuanceCloud/platypus/pkg/ast"
)

func TestCompare(t *testing.T) {
	const big = int64(1 << 53)
	for _, tc := range []struct {
		l, r   any
		lt, rt ast.DType
		op     ast.Op
		want   bool
	}{
		{big, big + 1, ast.Int, ast.Int, ast.EQEQ, false},
		{big, big + 1, ast.Int, ast.Int, ast.NEQ, true},
		{big, big + 1, ast.Int, ast.Int, ast.LT, true},
		{big + 1, big, ast.Int, ast.Int, ast.LTE, false},
		{big + 1, big, ast.Int, ast.Int, ast.GT, true},
		{big, big + 1, ast.Int, ast.Int, ast.GTE, false},
		{float64(0.5), int64(1), ast.Float, ast.Int, ast.LTE, true},
		{math.NaN(), math.NaN(), ast.Float, ast.Float, ast.NEQ, true},
		{"word", "word", ast.String, ast.String, ast.EQEQ, true},
		{[]byte("x"), "x", ast.String, ast.String, ast.EQEQ, true},
		{"x", "y", ast.String, ast.String, ast.NEQ, true},
		{"1", 1, ast.String, ast.Int, ast.EQEQ, false},
		{true, int32(1), ast.Bool, ast.Int, ast.EQEQ, true},
		{false, true, ast.Bool, ast.Bool, ast.OR, true},
		{true, false, ast.Bool, ast.Bool, ast.AND, false},
	} {
		got, err := Compare(tc.l, tc.r, tc.lt, tc.rt, tc.op)
		if err != nil || got != tc.want {
			t.Errorf("%v %s %v = %v, %v", tc.l, tc.op, tc.r, got, err)
		}
	}
}

func TestSliceClampingAndCopy(t *testing.T) {
	lo, hi := math.MinInt, math.MaxInt
	original := []any{"a", "b", "c"}
	out := normalize(len(original), &lo, &hi, 1).sliceList(original)
	out[0] = "changed"
	if len(out) != 3 || original[0] != "a" {
		t.Fatal("slice must copy the clamped range")
	}
	if got := normalize(3, &hi, &lo, -1).sliceString("abc"); got != "cba" {
		t.Fatalf("reverse clamp yielded %q", got)
	}
	end := -1
	if got := normalize(3, nil, &end, -1).sliceString("abc"); got != "" {
		t.Fatalf("explicit -1 end yielded %q", got)
	}
	if got := normalize(0, nil, nil, math.MinInt).sliceList(nil); got == nil || len(got) != 0 {
		t.Fatalf("expected empty list, got %#v", got)
	}
}

func TestLogicalLHSAndRHS(t *testing.T) {
	if val, done, err := LogicalLHS(false, ast.Bool, ast.AND); err != nil || !done || val {
		t.Fatalf("false && -> (%v, %v, %v)", val, done, err)
	}
	if val, done, err := LogicalLHS(true, ast.Bool, ast.AND); err != nil || done || val {
		t.Fatalf("true && -> (%v, %v, %v)", val, done, err)
	}
	if val, done, err := LogicalLHS(true, ast.Bool, ast.OR); err != nil || !done || !val {
		t.Fatalf("true || -> (%v, %v, %v)", val, done, err)
	}
	if val, done, err := LogicalLHS(false, ast.Bool, ast.OR); err != nil || done || val {
		t.Fatalf("false || -> (%v, %v, %v)", val, done, err)
	}
	if _, _, err := LogicalLHS(int64(1), ast.Int, ast.AND); err == nil {
		t.Fatal("expected error for non-bool && LHS")
	}
	if _, _, err := LogicalLHS(int64(0), ast.Int, ast.OR); err == nil {
		t.Fatal("expected error for non-bool || LHS")
	}
	if got, err := LogicalRHS(true, ast.Bool, ast.AND); err != nil || !got {
		t.Fatalf("LogicalRHS(true) -> (%v, %v)", got, err)
	}
	if _, err := LogicalRHS("x", ast.String, ast.OR); err == nil {
		t.Fatal("expected error for non-bool || RHS")
	}
}
