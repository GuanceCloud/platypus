package engine

import (
	"errors"
	"sync"
	"testing"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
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

		src := `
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
cap("neg_false", -false)
cap("pos_false", +false)
`
		scripts, errs := ParseScript(
			map[string]string{"p0.p": src},
			map[string]runtime.FuncCall{"cap": captureFn},
			map[string]runtime.FuncCheck{"cap": checkFn},
		)
		require.Empty(t, errs)
		require.Nil(t, scripts["p0.p"].Run(&mapInput{}, nil))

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

		src := `
a = [1, 2, 3]
s = "abcdef"
cap("eq_big", 9007199254740992 == 9007199254740993)
cap("neq_big", 9007199254740992 != 9007199254740993)
cap("empty_list_pos", a[2:1])
cap("empty_list_neg", a[1:2:-1])
cap("empty_str_pos", s[2:1])
cap("empty_str_neg", s[1:2:-1])
cap("str_step1", s[1:4])
cap("str_step2", s[::2])
cap("str_rev", s[::-1])
`
		sc, err := ParseV2("p0v2.p", src, fns)
		require.NoError(t, err)
		require.Nil(t, sc.Run(nil))

		assert.Equal(t, false, captured["eq_big"])
		assert.Equal(t, true, captured["neq_big"])
		assert.Equal(t, []any{}, captured["empty_list_pos"])
		assert.Equal(t, []any{}, captured["empty_list_neg"])
		assert.Equal(t, "", captured["empty_str_pos"])
		assert.Equal(t, "", captured["empty_str_neg"])
		assert.Equal(t, "bcd", captured["str_step1"])
		assert.Equal(t, "ace", captured["str_step2"])
		assert.Equal(t, "fedcba", captured["str_rev"])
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
