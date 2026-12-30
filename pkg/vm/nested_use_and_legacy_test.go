package vm

import (
	"testing"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

func TestFunctionSpecIsLegacy(t *testing.T) {
	native := &FunctionSpec{Name: "native"}
	if native.IsLegacy() {
		t.Fatal("native spec must not report IsLegacy")
	}
	var nilSpec *FunctionSpec
	if nilSpec.IsLegacy() {
		t.Fatal("nil spec must not report IsLegacy")
	}
	legV1 := NewLegacyV1FunctionSpec("leg1", nil, nil, EffectPure)
	if !legV1.IsLegacy() {
		t.Fatal("NewLegacyV1FunctionSpec must report IsLegacy")
	}
	legV2 := NewLegacyV2FunctionSpec("leg2", nil, nil, EffectPure)
	if !legV2.IsLegacy() {
		t.Fatal("NewLegacyV2FunctionSpec must report IsLegacy")
	}
}

func TestNestedUseInBridgedCallRegistersRefScript(t *testing.T) {
	useCheck := func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
		if len(expr.Param) == 1 && expr.Param[0].NodeType == ast.TypeStringLiteral {
			ctx.SetCallRef(expr)
		}
		return nil
	}
	b := NewRegistryBuilder()
	useSpec := NewLegacyV1FunctionSpec("use", useCheck, func(*runtime.Task, *ast.CallExpr) *errchain.PlError { return nil }, EffectWritePoint)
	wrapSpec := NewLegacyV1FunctionSpec("wrap", nil, func(*runtime.Task, *ast.CallExpr) *errchain.PlError { return nil }, EffectWritePoint)
	b.Register(&useSpec)
	b.Register(&wrapSpec)
	reg := b.Build()

	prog, err := CompileSource("main.p", `wrap(use("inner.p"))`, CompileOptions{
		Profile:  ProfilePipelineV1,
		Registry: reg,
	})
	if err != nil {
		t.Fatalf("compile failed: %v", err)
	}
	if _, ok := prog.RefIndex["inner.p"]; !ok {
		t.Fatalf("expected nested use(\"inner.p\") to register RefIndex entry, got %+v", prog.RefIndex)
	}
}

func TestMarkExitedBySignalHaltsRawBuiltinParent(t *testing.T) {
	var ranAfter bool
	b := NewRegistryBuilder()
	b.Register(&FunctionSpec{
		Name:    "trigger_sig",
		MinArgs: 0,
		MaxArgs: 0,
		RawInvoke: func(v *VM, _ *CallSite) (int, error) {
			v.MarkExitedBySignal()
			return 0, nil
		},
	})
	b.Register(&FunctionSpec{
		Name:    "after_call",
		MinArgs: 0,
		MaxArgs: 0,
		Invoke: func(_ *VM, _ *CallSite, _ []Value, _ []Value) (int, error) {
			ranAfter = true
			return 0, nil
		},
	})
	reg := b.Build()

	prog, err := CompileSource("sig.p", "trigger_sig()\nafter_call()", CompileOptions{
		Profile:  ProfilePipelineV1,
		Registry: reg,
	})
	if err != nil {
		t.Fatalf("compile failed: %v", err)
	}

	v := Acquire()
	defer Release(v)
	if err := v.Execute(prog, ExecOptions{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !v.ExitedBySignal() {
		t.Fatal("expected ExitedBySignal() == true")
	}
	if ranAfter {
		t.Fatal("subsequent statement must not run after MarkExitedBySignal()")
	}
}
