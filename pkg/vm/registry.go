// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"fmt"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
)

// EffectFlags declares static side-effect classes for a builtin or compiled Program.
type EffectFlags uint32

const (
	EffectPure EffectFlags = 0

	EffectReadPoint EffectFlags = 1 << iota
	EffectWritePoint
	EffectDropPoint
	EffectCreatePoint
	EffectCache
	EffectWindow
	EffectAggregate
	EffectNetwork
	EffectTrigger
	EffectNonDet
)

// ArgEvalMode describes how arguments of a builtin should be evaluated.
type ArgEvalMode uint8

const (
	ArgEvalEager ArgEvalMode = iota
	ArgEvalLazy
	ArgEvalCatchErr
	ArgEvalIdentRef
)

// BuiltinFunc is the zero-boxing VM builtin ABI.
// args is a contiguous subslice of the VM register window; results are written
// directly into dst (len == expected returns).
// args should be treated as read-only; in-place mutations to args are not
// propagated back to caller variables.
type BuiltinFunc func(vm *VM, site *CallSite, args []Value, dst []Value) (int, error)

// RawBuiltinFunc is invoked via OpCallRawBuiltin without eager argument evaluation,
// allowing exact support for ArgEvalIdentRef, ArgEvalLazy, ArgEvalCatchErr,
// AttrExpr/IndexExpr path args, named-arg assignment side-effects, and legacy
// runtime.FuncCall / runtimev2.FnCall bridging.
type RawBuiltinFunc func(vm *VM, site *CallSite) (int, error)

const (
	_ uint8 = iota
	legacyKindV1
	legacyKindV2
)

// FunctionSpec describes a registered builtin in an immutable FunctionRegistry.
type FunctionSpec struct {
	Name      string
	Namespace string
	MinArgs   uint8
	MaxArgs   uint8 // 0xff = variadic
	Effects   EffectFlags
	// NoLocalMutation declares that Invoke never mutates VM lexical locals via
	// VM.SetLocal (directly or transitively). Defaults to false so unknown,
	// custom, raw, and legacy builtins conservatively preserve SSA local-clobber
	// barriers. Honored only for direct OpCallBuiltin calls when Invoke != nil
	// and RawInvoke == nil.
	NoLocalMutation bool
	// DropRawExpr allows the compiler to omit CallSite.RawExpr after Check runs
	// (for both Invoke and RawInvoke specs), retaining only compact
	// CallSite.ArgPos positions so compiled Programs do not pin call argument
	// AST subtrees in resident memory. Defaults to false for full backward
	// compatibility with callers and legacy bridges that inspect CallSite.RawExpr.
	DropRawExpr bool
	ArgModes    []ArgEvalMode
	Check       func(ctx *CompileContext, expr *ast.CallExpr) (constData any, err error)
	Invoke      BuiltinFunc
	RawInvoke   RawBuiltinFunc

	legacyKind    uint8
	legacyV1Call  runtime.FuncCall
	legacyV2Call  runtimev2.FnCall
	legacyV2Check runtimev2.FnCall
}

// skipsLocalClobber reports whether a direct OpCallBuiltin to f is guaranteed
// not to mutate VM lexical locals via VM.SetLocal.
// Note: Unpromoted legacy specs created by NewLegacyV1FunctionSpec /
// NewLegacyV2FunctionSpec / NewLegacyV2FnSpec have Invoke == nil and
// RawInvoke != nil, so they are always rejected. Promoted Tier-1 specs that
// clear RawInvoke and set Invoke (while retaining legacyV2Call solely for
// nested calls inside an enclosing OpCallRawBuiltin) invoke only f.Invoke on
// direct OpCallBuiltin calls, while enclosing OpCallRawBuiltin calls always
// preserve full local-clobber barriers.
func (f *FunctionSpec) skipsLocalClobber() bool {
	return f != nil &&
		f.NoLocalMutation &&
		f.Invoke != nil &&
		f.RawInvoke == nil
}

func builtinSkipsLocalClobber(prog *Program, op OpCode, builtinID uint16) bool {
	if op != OpCallBuiltin || prog == nil || int(builtinID) >= len(prog.Builtins) {
		return false
	}
	return prog.Builtins[builtinID].skipsLocalClobber()
}

const VariadicArgs uint8 = 0xff

// FullName returns "ns.name" when Namespace is set, or "name" otherwise.
func (f *FunctionSpec) FullName() string {
	if f.Namespace == "" {
		return f.Name
	}
	return f.Namespace + "." + f.Name
}

// IsLegacy reports whether this spec wraps a legacy runtime.FuncCall or
// runtimev2.FnCall via NewLegacyV1FunctionSpec / NewLegacyV2FunctionSpec.
func (f *FunctionSpec) IsLegacy() bool {
	return f != nil && f.legacyKind != 0
}

// FunctionRegistry is an immutable, concurrency-safe lookup table of builtins.
type FunctionRegistry struct {
	byName map[string]*FunctionSpec
	specs  []*FunctionSpec
}

// RegistryBuilder constructs an immutable FunctionRegistry.
type RegistryBuilder struct {
	specs map[string]*FunctionSpec
	order []string
}

func NewRegistryBuilder() *RegistryBuilder {
	return &RegistryBuilder{
		specs: make(map[string]*FunctionSpec),
	}
}

func cloneFunctionSpec(spec *FunctionSpec) *FunctionSpec {
	if spec == nil {
		return nil
	}
	cp := *spec
	if spec.ArgModes != nil {
		modes := make([]ArgEvalMode, len(spec.ArgModes))
		copy(modes, spec.ArgModes)
		cp.ArgModes = modes
	}
	return &cp
}

func (b *RegistryBuilder) Register(spec *FunctionSpec) error {
	if spec == nil || spec.Name == "" {
		return fmt.Errorf("invalid builtin spec")
	}
	if spec.Invoke == nil && spec.RawInvoke == nil {
		return fmt.Errorf("builtin %q has nil Invoke and RawInvoke", spec.FullName())
	}
	full := spec.FullName()
	if _, exists := b.specs[full]; !exists {
		b.order = append(b.order, full)
	}
	b.specs[full] = cloneFunctionSpec(spec)
	return nil
}

func (b *RegistryBuilder) MustRegister(spec *FunctionSpec) *RegistryBuilder {
	if err := b.Register(spec); err != nil {
		panic(err)
	}
	return b
}

func (b *RegistryBuilder) Build() *FunctionRegistry {
	reg := &FunctionRegistry{
		byName: make(map[string]*FunctionSpec, len(b.order)),
		specs:  make([]*FunctionSpec, 0, len(b.order)),
	}
	for _, name := range b.order {
		sp := cloneFunctionSpec(b.specs[name])
		reg.byName[name] = sp
		reg.specs = append(reg.specs, sp)
	}
	return reg
}

func (r *FunctionRegistry) Lookup(name string) (*FunctionSpec, bool) {
	if r == nil {
		return nil, false
	}
	sp, ok := r.byName[name]
	if !ok {
		return nil, false
	}
	return cloneFunctionSpec(sp), true
}

func (r *FunctionRegistry) Len() int {
	if r == nil {
		return 0
	}
	return len(r.specs)
}
