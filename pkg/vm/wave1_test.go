// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"testing"

	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func buildWave1Registry() *FunctionRegistry {
	return NewRegistryBuilder().
		MustRegister(&FunctionSpec{
			Name:    "emit",
			MinArgs: 2,
			MaxArgs: 2,
			Effects: EffectWritePoint,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				if sink, ok := v.Private("sink"); ok {
					goVal, _ := v.Objects.ToAny(args[1])
					sink.(*sinkRecorder).Set(args[0].Str, goVal)
				}
				return 0, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Name:    "fn",
			MinArgs: 1,
			MaxArgs: VariadicArgs,
			Effects: EffectPure,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				if len(dst) >= 1 {
					dst[0] = args[0]
				}
				return 1, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Namespace: "state",
			Name:      "incr",
			MinArgs:   2,
			MaxArgs:   2,
			Effects:   EffectCache,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				if len(dst) >= 1 {
					dst[0].SetInt(args[1].Int() + 10)
				}
				return 1, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Namespace: "ai",
			Name:      "classify",
			MinArgs:   1,
			MaxArgs:   1,
			Effects:   EffectNetwork,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				if len(dst) >= 1 {
					dst[0].SetString("high_risk:" + args[0].Str)
				}
				return 1, nil
			},
		}).
		Build()
}

func TestWave1BackwardsCompatibilityPreserved(t *testing.T) {
	// Legacy scripts with contextual `fn(...)`, variable named `not`, and `obj.name -> nil`
	// must compile under LanguageABIWave1 with MinLanguageABI == Legacy (1).
	src := `
a = fn("legacy_call", true)
not = 10
b = not + 5
obj = {"name": "value"}
c = obj.name
emit("a", a)
emit("b", b)
emit("c", c)
`
	prog, err := CompileSource("compat.p", src, CompileOptions{
		Profile:     ProfilePipelineV1,
		Registry:    buildWave1Registry(),
		LanguageABI: parser.LanguageABIWave1,
	})
	require.NoError(t, err)
	assert.Equal(t, int(parser.LanguageABILegacy), prog.MinLanguageABI, "pure legacy script must keep MinLanguageABI=1")

	rec := newSinkRecorder()
	require.NoError(t, Run(prog, ExecOptions{Private: map[string]any{"sink": rec}}))
	assert.Equal(t, "legacy_call", rec.vals["a"])
	assert.Equal(t, int64(15), rec.vals["b"])
	assert.Nil(t, rec.vals["c"])
}

func TestWave1AllFeaturesEndToEnd(t *testing.T) {
	src := `
# Forward call to helper defined below + default params + optional types + multi-return
q, r = divmod(17, 5)
clamped_hi = clamp(150)
clamped_lo = clamp(-5, 10, 50)
fib10 = fib(10)

# while loop with continue and break
w_sum = 0
wi = 0
while wi < 10 {
    wi += 1
    if wi % 2 == 1 {
        continue
    }
    if wi > 6 {
        break
    }
    w_sum += wi
}

# Dual-variable for k, v in (list, map, string)
list_idx_sum = 0
list_val_sum = 0
for idx, val in [10, 20, 30] {
    list_idx_sum += idx
    list_val_sum += val
}

map_val_sum = 0
for k, v in {"a": 1, "b": 2, "c": 3} {
    if k not in ["x", "y"] {
        map_val_sum += v
    }
}

# Lazy nil-coalescing ?? (strictly nil/unbound only; 0, false, "" do NOT trigger RHS)
zero_div = 0
nc_nil = nil ?? 42
nc_chain = nil ?? nil ?? "ok"
nc_zero = 0 ?? (1 / zero_div)
nc_false = false ?? (1 / zero_div)
nc_empty = "" ?? (1 / zero_div)
nc_missing = missing_field ?? "fallback"

# Namespace-qualified calls ns.fn()
st_val = state.incr("login:u1", 5)
ai_lbl = ai.classify("sudo rm")

# Contextual not in + read-only postfix subscript
ni_true = 404 not in [200, 204]
ni_false = 200 not in [200, 204]
sub_call = make_pair()[1]
sub_lit = [100, 200, 300][2]

emit("q", q)
emit("r", r)
emit("clamped_hi", clamped_hi)
emit("clamped_lo", clamped_lo)
emit("fib10", fib10)
emit("w_sum", w_sum)
emit("list_idx_sum", list_idx_sum)
emit("list_val_sum", list_val_sum)
emit("map_val_sum", map_val_sum)
emit("nc_nil", nc_nil)
emit("nc_chain", nc_chain)
emit("nc_zero", nc_zero)
emit("nc_false", nc_false)
emit("nc_empty", nc_empty)
emit("nc_missing", nc_missing)
emit("st_val", st_val)
emit("ai_lbl", ai_lbl)
emit("ni_true", ni_true)
emit("ni_false", ni_false)
emit("sub_call", sub_call)
emit("sub_lit", sub_lit)

fn divmod(a int, b int) -> (int, int) {
    return a / b, a % b
}

fn clamp(v int, lo int = 0, hi int = 100) -> int {
    if v < lo {
        return lo
    }
    if v > hi {
        return hi
    }
    return v
}

fn fib(n int) -> int {
    if n <= 1 {
        return n
    }
    return fib(n - 1) + fib(n - 2)
}

fn make_pair() -> list {
    return [10, 20]
}
`

	prog, err := CompileSource("wave1.p", src, CompileOptions{
		Profile:     ProfilePipelineV1,
		Registry:    buildWave1Registry(),
		LanguageABI: parser.LanguageABIWave1,
	})
	require.NoError(t, err)
	assert.Equal(t, int(parser.LanguageABIWave1), prog.MinLanguageABI)
	assert.True(t, prog.Effects&EffectCache != 0, "state.incr should propagate EffectCache")
	assert.True(t, prog.Effects&EffectNetwork != 0, "ai.classify should propagate EffectNetwork")

	rec := newSinkRecorder()
	require.NoError(t, Run(prog, ExecOptions{Private: map[string]any{"sink": rec}}))

	assert.Equal(t, int64(3), rec.vals["q"])
	assert.Equal(t, int64(2), rec.vals["r"])
	assert.Equal(t, int64(100), rec.vals["clamped_hi"])
	assert.Equal(t, int64(10), rec.vals["clamped_lo"])
	assert.Equal(t, int64(55), rec.vals["fib10"])
	assert.Equal(t, int64(12), rec.vals["w_sum"])
	assert.Equal(t, int64(3), rec.vals["list_idx_sum"])
	assert.Equal(t, int64(60), rec.vals["list_val_sum"])
	assert.Equal(t, int64(6), rec.vals["map_val_sum"])
	assert.Equal(t, int64(42), rec.vals["nc_nil"])
	assert.Equal(t, "ok", rec.vals["nc_chain"])
	assert.Equal(t, int64(0), rec.vals["nc_zero"])
	assert.Equal(t, false, rec.vals["nc_false"])
	assert.Equal(t, "", rec.vals["nc_empty"])
	assert.Equal(t, "fallback", rec.vals["nc_missing"])
	assert.Equal(t, int64(15), rec.vals["st_val"])
	assert.Equal(t, "high_risk:sudo rm", rec.vals["ai_lbl"])
	assert.Equal(t, true, rec.vals["ni_true"])
	assert.Equal(t, false, rec.vals["ni_false"])
	assert.Equal(t, int64(20), rec.vals["sub_call"])
	assert.Equal(t, int64(300), rec.vals["sub_lit"])
}

func TestWave1FnTypeCheckAndRecursionSandbox(t *testing.T) {
	t.Run("parameter_type_mismatch_errors", func(t *testing.T) {
		src := `
fn add1(x int) -> int { return x + 1 }
y = add1("not_an_int")
`
		prog, err := CompileSource("typeerr.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		err = Run(prog, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "type mismatch")
	})

	t.Run("infinite_recursion_stopped_by_max_call_depth", func(t *testing.T) {
		src := `
fn boom(n int) -> int { return boom(n + 1) }
x = boom(0)
`
		prog, err := CompileSource("rec.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		err = Run(prog, ExecOptions{MaxCallDepth: 16})
		require.Error(t, err)
		assert.Contains(t, err.Error(), ErrCallDepthExceeded.Error())
	})

	t.Run("compiled_fn_calls_are_zero_alloc", func(t *testing.T) {
		src := `
fn clamp(v int, lo int = 0, hi int = 100) -> int {
    if v < lo {
        return lo
    }
    if v > hi {
        return hi
    }
    return v
}
total = 0
i = 0
while i < 100 {
    total += clamp(i * 2)
    i += 1
}
`
		prog, err := CompileSource("fn_zero.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)

		vmInst := Acquire()
		defer Release(vmInst)
		require.NoError(t, vmInst.Execute(prog, ExecOptions{}))
		val, ok := vmInst.LocalValue("total")
		require.True(t, ok)
		assert.Equal(t, int64(7450), val.Int())

		allocs := testing.AllocsPerRun(100, func() {
			if err := vmInst.Execute(prog, ExecOptions{}); err != nil {
				t.Fatal(err)
			}
		})
		assert.Equal(t, float64(0), allocs, "compiled Wave 1 fn + while loop must allocate 0 heap objects")
	})
}

func BenchmarkWave1FnCallAndWhile100(b *testing.B) {
	src := `
fn clamp(v int, lo int = 0, hi int = 100) -> int {
    if v < lo {
        return lo
    }
    if v > hi {
        return hi
    }
    return v
}
total = 0
i = 0
while i < 100 {
    total += clamp(i * 2)
    i += 1
}
`
	prog, err := CompileSource("bench_fn.p", src, CompileOptions{
		Profile:     ProfileArbiterV2,
		LanguageABI: parser.LanguageABIWave1,
	})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := Run(prog, ExecOptions{}); err != nil {
			b.Fatal(err)
		}
	}
}
