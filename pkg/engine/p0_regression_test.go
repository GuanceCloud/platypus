package engine

import (
	"errors"
	"math"
	"sync"
	"testing"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/inimpl/guancecloud/funcs"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mapInput struct {
	data map[string]any
}

func (m *mapInput) Get(key string) (any, ast.DType, error) {
	v, ok := m.data[key]
	if !ok {
		return nil, ast.Nil, errors.New("not found")
	}
	switch v.(type) {
	case int64:
		return v, ast.Int, nil
	case float64:
		return v, ast.Float, nil
	case string:
		return v, ast.String, nil
	case bool:
		return v, ast.Bool, nil
	default:
		return v, ast.Nil, nil
	}
}

func TestP0PlatypusCorrectnessV1AndV2(t *testing.T) {
	t.Run("ast NodeStartPos nil IndexExpr Obj", func(t *testing.T) {
		stmts, err := parser.ParsePipeline("idx.p", `f(.[0])`)
		require.NoError(t, err)
		require.Len(t, stmts, 1)
		call := stmts[0].CallExpr()
		require.Len(t, call.Param, 1)
		assert.NotPanics(t, func() {
			pos := call.Param[0].StartPos()
			assert.Greater(t, pos.Ln, 0)
		})
	})

	const src = `
a = [1, 2, 3]
s = "abcdef"
cap("eq_big", 9007199254740992 == 9007199254740993)
cap("neq_big", 9007199254740992 != 9007199254740993)
cap("lt_big", 9007199254740992 < 9007199254740993)
cap("empty_list_pos", a[2:1])
cap("empty_list_neg", a[1:2:-1])
cap("empty_str_pos", s[2:1])
cap("empty_str_neg", s[1:2:-1])
cap("str_step1", s[1:4])
cap("str_step2", s[::2])
cap("str_rev", s[::-1])
`
	checkResults := func(t *testing.T, captured map[string]any) {
		t.Helper()
		assert.Equal(t, false, captured["eq_big"])
		assert.Equal(t, true, captured["neq_big"])
		assert.Equal(t, true, captured["lt_big"])
		assert.Equal(t, []any{}, captured["empty_list_pos"])
		assert.Equal(t, []any{}, captured["empty_list_neg"])
		assert.Equal(t, "", captured["empty_str_pos"])
		assert.Equal(t, "", captured["empty_str_neg"])
		assert.Equal(t, "bcd", captured["str_step1"])
		assert.Equal(t, "ace", captured["str_step2"])
		assert.Equal(t, "fedcba", captured["str_rev"])
	}

	t.Run("v1 int64 precision, slice bounds, unary -false", func(t *testing.T) {
		var mu sync.Mutex
		captured := map[string]any{}
		captureFn := func(ctx *runtime.Task, fn *ast.CallExpr) *errchain.PlError {
			k, _, err := runtime.RunStmt(ctx, fn.Param[0])
			if err != nil {
				return err
			}
			v, _, err := runtime.RunStmt(ctx, fn.Param[1])
			if err != nil {
				return err
			}
			mu.Lock()
			captured[k.(string)] = v
			mu.Unlock()
			return nil
		}
		checkFn := func(ctx *runtime.Task, fn *ast.CallExpr) *errchain.PlError { return nil }

		const unary = `
cap("neg_false", -false)
cap("pos_false", +false)
`
		scripts, errs := ParseScript(
			map[string]string{"p0.p": src + unary},
			map[string]runtime.FuncCall{"cap": captureFn},
			map[string]runtime.FuncCheck{"cap": checkFn},
		)
		require.Empty(t, errs)
		require.Nil(t, scripts["p0.p"].Run(&mapInput{}, nil))

		checkResults(t, captured)
		assert.Equal(t, int64(0), captured["neg_false"])
		assert.Equal(t, int64(0), captured["pos_false"])
	})

	t.Run("v2 int64 precision, slice bounds, and step-only check", func(t *testing.T) {
		var mu sync.Mutex
		captured := map[string]any{}
		fns := map[string]*runtimev2.Fn{
			"cap": {
				CallCheck: func(ctx *runtimev2.Task, fn *ast.CallExpr) *errchain.PlError { return nil },
				Call: func(ctx *runtimev2.Task, fn *ast.CallExpr) *errchain.PlError {
					if err := runtimev2.RunExpr(ctx, fn.Param[0]); err != nil {
						return err
					}
					k, _ := ctx.Regs.GetRet()
					if err := runtimev2.RunExpr(ctx, fn.Param[1]); err != nil {
						return err
					}
					v, _ := ctx.Regs.GetRet()
					mu.Lock()
					captured[k.V.(string)] = v.V
					mu.Unlock()
					ctx.Regs.Reset()
					return nil
				},
			},
		}

		sc, err := ParseV2("p0v2.p", src, fns)
		require.NoError(t, err)
		require.Nil(t, sc.Run(nil))

		checkResults(t, captured)
	})
}

func TestP0TaskPoolIsolationAfterErrors(t *testing.T) {
	// Verify pooled Task/Stack frames never leak variables across runs or after nested errors.
	errScript := `
x = 999
d = 0
if true {
    y = 888
    z = 1 / d
}
`
	cleanScript := `
res = 0
if x == nil && y == nil {
    for i = 0; i < 10; i += 1 {
        if i % 2 == 0 {
            res += i
        }
    }
}
`
	scripts, errs := ParseScript(
		map[string]string{"err.p": errScript, "clean.p": cleanScript},
		map[string]runtime.FuncCall{},
		map[string]runtime.FuncCheck{},
	)
	require.Empty(t, errs)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			in := &mapInput{}
			for i := 0; i < 50; i++ {
				assert.NotNil(t, scripts["err.p"].Run(in, nil))
				assert.Nil(t, scripts["clean.p"].Run(in, nil))
			}
		}()
	}
	wg.Wait()
}

func BenchmarkP0RuntimeV1Loop(b *testing.B) {
	src := `
total = 0
for i = 0; i < 100; i += 1 {
    if i % 2 == 0 {
        total += i
    }
}
`
	scripts, errs := ParseScript(
		map[string]string{"bench.p": src},
		map[string]runtime.FuncCall{},
		map[string]runtime.FuncCheck{},
	)
	if len(errs) > 0 {
		b.Fatal(errs)
	}
	sc := scripts["bench.p"]
	in := &mapInput{}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := sc.Run(in, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkP0RuntimeV2Loop(b *testing.B) {
	src := `
total = 0
for i = 0; i < 100; i += 1 {
    if i % 2 == 0 {
        total += i
    }
}
`
	sc, err := ParseV2("benchv2.p", src, map[string]*runtimev2.Fn{})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := sc.Run(nil); err != nil {
			b.Fatal(err)
		}
	}
}

func TestExtremeSliceSteps(t *testing.T) {
	v1 := runtime.GetContext()
	defer runtime.PutContext(v1)
	v2 := runtimev2.NewTask("slice.p", nil)
	for _, tc := range []struct {
		step       int64
		wantString string
		wantList   []any
	}{
		{math.MaxInt, "b", []any{int64(2)}},
		{math.MinInt, "b", []any{int64(2)}},
		{-math.MaxInt, "b", []any{int64(2)}},
		{-1, "ba", []any{int64(2), int64(1)}},
		{2, "bd", []any{int64(2), int64(4)}},
	} {
		for _, obj := range []struct {
			source any
			typ    ast.DType
			want   any
		}{
			{"abcd", ast.String, tc.wantString},
			{[]any{int64(1), int64(2), int64(3), int64(4)}, ast.List, tc.wantList},
		} {
			require.NoError(t, v1.SetVarb("a", obj.source, obj.typ))
			v2.SetVarb("a", runtimev2.V{V: obj.source, T: obj.typ})
			expr := &ast.SliceExpr{
				Obj:   ast.WrapIdentifier(&ast.Identifier{Name: "a"}),
				Start: ast.WrapIntegerLiteral(&ast.IntegerLiteral{Val: 1}),
				Step:  ast.WrapIntegerLiteral(&ast.IntegerLiteral{Val: tc.step}),
			}
			got, typ, err := runtime.RunSliceExpr(v1, expr)
			require.Nil(t, err)
			assert.Equal(t, obj.typ, typ)
			assert.Equal(t, obj.want, got)
			require.Nil(t, runtimev2.RunSliceExpr(v2, expr))
			ret, regErr := v2.Regs.GetRet()
			require.NoError(t, regErr)
			assert.Equal(t, runtimev2.V{V: obj.want, T: obj.typ}, ret)
		}
	}
}

func TestSliceStepOnlyCheck(t *testing.T) {
	const src = "x = a[::unknown()]"
	_, errs := ParseScript(map[string]string{"step.p": src}, nil, nil)
	require.ErrorContains(t, errs["step.p"], "unsupported func: `unknown`")
	_, err := ParseV2("step.p", src, nil)
	require.ErrorContains(t, err, "unsupported func: `unknown`")
}

func TestExpressionPositionsAndMissingIndexObject(t *testing.T) {
	stmts, err := parser.ParsePipeline("pos.p", "f(.[0], 1 in [1])")
	require.NoError(t, err)
	args := stmts[0].CallExpr().Param
	idx := args[0]
	require.Equal(t, 4, idx.StartPos().Col)
	require.Equal(t, 9, args[1].StartPos().Col)

	v1 := runtime.GetContext()
	defer runtime.PutContext(v1)
	v2 := runtimev2.NewTask("pos.p", nil)
	check := func(node *ast.Node) {
		t.Helper()
		_, _, err1 := runtime.RunStmt(v1, node)
		err2 := runtimev2.RunExpr(v2, node)
		for _, runErr := range []*errchain.PlError{err1, err2} {
			require.NotNil(t, runErr)
			assert.Equal(t, "missing index object", runErr.Err)
			assert.Equal(t, 4, runErr.PosChain[0].Col)
		}
	}
	check(idx)
	for _, op := range []ast.Op{ast.EQ, ast.ADDEQ} {
		check(ast.WrapAssignmentStmt(&ast.AssignmentExpr{
			LHS: []*ast.Node{idx}, RHS: []*ast.Node{ast.WrapIntegerLiteral(&ast.IntegerLiteral{Val: 1})}, Op: op,
		}))
	}
}

func TestUseInheritsPrivateData(t *testing.T) {
	var got any
	scripts, errs := ParseScript(map[string]string{
		"main.p": `use("child.p")`, "child.p": "capture()",
	}, map[string]runtime.FuncCall{
		"use": funcs.Use,
		"capture": func(ctx *runtime.Task, _ *ast.CallExpr) *errchain.PlError {
			got, _ = ctx.PValue("key")
			return nil
		},
	}, map[string]runtime.FuncCheck{
		"use":     funcs.UseChecking,
		"capture": func(*runtime.Task, *ast.CallExpr) *errchain.PlError { return nil },
	})
	require.Empty(t, errs)
	require.Nil(t, scripts["main.p"].Run(&mapInput{}, nil, runtime.WithPrivate(map[string]any{"key": "parent"})))
	assert.Equal(t, "parent", got)
	require.Nil(t, scripts["main.p"].Run(&mapInput{}, nil))
	assert.Nil(t, got)
}

func TestSliceOperandErrors(t *testing.T) {
	for _, tc := range []struct {
		source, message string
		col             int
	}{
		{"f(a[true:])", "start type must be integer", 5},
		{"f(a[:true])", "end type must be integer", 6},
		{"f(a[::true])", "step type must be integer", 7},
		{"f(a[::0])", "step must be non-zero", 7},
		{"f(a[true::0])", "step must be non-zero", 11},
	} {
		stmts, parseErr := parser.ParsePipeline("operand.p", tc.source)
		require.NoError(t, parseErr)
		node := stmts[0].CallExpr().Param[0]
		v1 := runtime.GetContext()
		require.NoError(t, v1.SetVarb("a", "abc", ast.String))
		_, _, err1 := runtime.RunStmt(v1, node)
		runtime.PutContext(v1)
		v2 := runtimev2.NewTask("operand.p", nil)
		v2.SetVarb("a", runtimev2.V{V: "abc", T: ast.String})
		for _, err := range []*errchain.PlError{err1, runtimev2.RunExpr(v2, node)} {
			require.NotNil(t, err, tc.source)
			assert.Equal(t, tc.message, err.Err, tc.source)
			assert.Equal(t, tc.col, err.PosChain[0].Col, tc.source)
		}
	}
}

func TestIndexedAssignment(t *testing.T) {
	stmts, err := parser.ParsePipeline("assign.p", "a = [0]; a[0] = 5; a[0] += 3")
	require.NoError(t, err)
	v1 := runtime.GetContext()
	defer runtime.PutContext(v1)
	v2 := runtimev2.NewTask("assign.p", nil)
	require.Nil(t, runtime.RunStmts(v1, stmts))
	require.Nil(t, runtimev2.RunStmts(v2, stmts))
	for _, get := range []func(string) (*runtime.Varb, error){v1.GetKey, v2.GetKey} {
		v, lookupErr := get("a")
		require.NoError(t, lookupErr)
		assert.Equal(t, []any{int64(8)}, v.Value)
	}
}
