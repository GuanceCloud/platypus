// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"errors"
	"math"
	"reflect"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

var errEmptyInputNotFound = errors.New("not found")

type emptyRuntimeInput struct{}

func (emptyRuntimeInput) Get(string) (any, ast.DType, error) {
	return nil, ast.Nil, errEmptyInputNotFound
}

type slotInputBridge struct {
	vm *VM
}

func (b *slotInputBridge) Get(key string) (any, ast.DType, error) {
	if b.vm == nil || b.vm.slotInput == nil {
		return nil, ast.Nil, errEmptyInputNotFound
	}
	targetProg := b.vm.prog
	if len(b.vm.refProgs) > 0 {
		targetProg = b.vm.refProgs[0]
	}
	if slot, ok := targetProg.KeyIndex(key); ok {
		if sv, found := b.vm.slotInput.GetSlot(slot); found {
			v, dt := b.vm.Objects.ToAny(sv)
			return v, dt, nil
		}
	}
	return nil, ast.Nil, errEmptyInputNotFound
}

// NewLegacyV1FunctionSpec wraps a legacy Pipeline v1 (pkg/engine/runtime)
// FuncCheck + FuncCall pair as a Tier 2 RawInvoke FunctionSpec.
func NewLegacyV1FunctionSpec(name string, checkFn runtime.FuncCheck, callFn runtime.FuncCall, effects EffectFlags) FunctionSpec {
	spec := FunctionSpec{
		Name:         name,
		MinArgs:      0,
		MaxArgs:      VariadicArgs,
		Effects:      effects,
		legacyKind:   legacyKindV1,
		legacyV1Call: callFn,
	}
	spec.Check = func(ctx *CompileContext, expr *ast.CallExpr) (any, error) {
		task := ctx.legacyV1CheckTask()
		prevRefs := len(task.CallRefs())
		if checkFn != nil {
			if plErr := checkFn(task, expr); plErr != nil {
				return nil, plErr
			}
		}
		if name == "add_pattern" && len(expr.Param) == 2 &&
			expr.Param[0] != nil && expr.Param[0].NodeType == ast.TypeStringLiteral &&
			expr.Param[1] != nil && expr.Param[1].NodeType == ast.TypeStringLiteral {
			ctx.recordScopePatternRaw(expr.Param[0].StringLiteral().Val, expr.Param[1].StringLiteral().Val)
		}
		if name != "use" {
			refs := task.CallRefs()
			for i := prevRefs; i < len(refs); i++ {
				if refs[i] != nil && len(refs[i].Param) == 1 &&
					refs[i].Param[0] != nil && refs[i].Param[0].NodeType == ast.TypeStringLiteral {
					ctx.RegisterRefScript(refs[i].Param[0].StringLiteral().Val)
				}
			}
		}
		return expr.PrivateData, nil
	}
	spec.RawInvoke = func(v *VM, site *CallSite) (int, error) {
		if callFn == nil {
			return 0, nil
		}
		task, isTemp := v.acquireBridgeV1()
		defer v.releaseBridgeV1(task, isTemp)

		funcs := v.legacyV1Funcs
		if funcs == nil && v.prog != nil {
			funcs = v.prog.legacyV1Funcs
		}
		task.ResetForBridge(v.progName(), v.bridgeV1Input(), funcs, v.effectiveSignal(), v.private)
		task.SetHost(v)

		var syncState bridgeSyncState
		syncState.pushVMLocals(v, func(k string, val any, dt ast.DType) {
			_ = task.SetVarb(k, val, dt)
		})

		if plErr := callFn(task, site.RawExpr); plErr != nil {
			return 0, plErr
		}
		if syncState.finishBridgeCall(v, task.RangeCurrentStack, task.ProcExit()) {
			return 0, nil
		}

		count := task.Regs.Count()
		if count == 0 {
			return 0, nil
		}
		var retBuf [6]Value
		rets := retBuf[:count]
		for i := 0; i < count; i++ {
			rawVal, dt, err := task.Regs.Get(runtime.PlRegRange(i))
			if err != nil {
				return 0, err
			}
			rets[i] = syncState.fromAnyTracked(&v.Objects, rawVal, dt)
		}
		v.WriteCallResults(site, rets)
		return count, nil
	}
	return spec
}

// NewLegacyV2FunctionSpec wraps a legacy Arbiter v2 (pkg/engine/runtimev2)
// check + call FnCall pair as a Tier 2 RawInvoke FunctionSpec.
func NewLegacyV2FunctionSpec(name string, checkFn runtimev2.FnCall, callFn runtimev2.FnCall, effects EffectFlags) FunctionSpec {
	spec := FunctionSpec{
		Name:          name,
		MinArgs:       0,
		MaxArgs:       VariadicArgs,
		Effects:       effects,
		legacyKind:    legacyKindV2,
		legacyV2Call:  callFn,
		legacyV2Check: checkFn,
	}
	spec.Check = func(ctx *CompileContext, expr *ast.CallExpr) (any, error) {
		if checkFn != nil {
			task := ctx.legacyV2CheckTask()
			if plErr := checkFn(task, expr); plErr != nil {
				return nil, plErr
			}
		}
		return expr.PrivateData, nil
	}
	spec.RawInvoke = func(v *VM, site *CallSite) (int, error) {
		if callFn == nil {
			return 0, nil
		}
		task, isTemp := v.acquireBridgeV2()
		defer v.releaseBridgeV2(task, isTemp)

		funcs := v.legacyV2Funcs
		if funcs == nil && v.prog != nil {
			funcs = v.prog.legacyV2Funcs
		}
		task.ResetForBridge(v.progName(), funcs, v.effectiveSignalV2(), v.privateV2)
		task.SetHost(v)

		var syncState bridgeSyncState
		syncState.pushVMLocals(v, func(k string, val any, dt ast.DType) {
			task.SetVarb(k, runtimev2.V{V: val, T: dt})
		})

		if plErr := callFn(task, site.RawExpr); plErr != nil {
			return 0, plErr
		}
		if syncState.finishBridgeCall(v, task.RangeCurrentStack, task.ProcExit()) {
			return 0, nil
		}

		vals := task.Regs.Val
		count := len(vals)
		if count == 0 {
			return 0, nil
		}
		var retStack [8]Value
		var rets []Value
		if count <= len(retStack) {
			rets = retStack[:count]
		} else {
			rets = make([]Value, count)
		}
		for i, rv := range vals {
			rets[i] = syncState.fromAnyTracked(&v.Objects, rv.V, rv.T)
		}
		v.WriteCallResults(site, rets)
		return count, nil
	}
	return spec
}

// NewLegacyV2FnSpec wraps a *runtimev2.Fn as a Tier 2 RawInvoke FunctionSpec.
func NewLegacyV2FnSpec(name string, fn *runtimev2.Fn, effects EffectFlags) FunctionSpec {
	if fn == nil {
		return NewLegacyV2FunctionSpec(name, nil, nil, effects)
	}
	if name == "" {
		name = fn.Desc.Name
	}
	return NewLegacyV2FunctionSpec(name, fn.CallCheck, fn.Call, effects)
}

type syncedLocal struct {
	goVal    any
	dtype    ast.DType
	ptr      uintptr
	sliceLen int
	tracked  bool
}

type bridgeSyncState struct {
	orig         map[string]syncedLocal
	seenToAny    map[objKey]any
	trackedMaps  map[uint32]map[string]any
	trackedLists map[uint32][]any
	mapPtrToRef  map[uintptr]uint32
	listPtrToRef map[uintptr]uint32
}

func (s *bridgeSyncState) pushVMLocals(v *VM, setVar func(name string, val any, dt ast.DType)) {
	v.rangeActiveLocals(func(name string, val Value) {
		if s.orig == nil {
			s.orig = make(map[string]syncedLocal)
		}
		goVal, dt := s.toAnyTracked(&v.Objects, val, 0)
		entry := syncedLocal{
			goVal: goVal,
			dtype: dt,
		}
		switch dt {
		case ast.Map:
			if m, ok := goVal.(map[string]any); ok {
				entry.ptr = reflect.ValueOf(m).Pointer()
				entry.tracked = true
			}
		case ast.List:
			if l, ok := goVal.([]any); ok && val.Flags&ValueFlagConstList == 0 {
				entry.sliceLen = len(l)
				if len(l) > 0 {
					entry.ptr = reflect.ValueOf(l).Pointer()
				}
				entry.tracked = true
			}
		}
		s.orig[name] = entry
		setVar(name, goVal, dt)
	})
}

func (v *VM) progName() string {
	if v.prog != nil {
		return v.prog.Name
	}
	return ""
}

func (s *bridgeSyncState) finishBridgeCall(v *VM, rangeStack func(func(string, *runtime.Varb) bool), procExit bool) bool {
	s.pullTaskLocals(v, rangeStack)
	if v.signalTriggered() {
		v.SetExited()
		return true
	}
	if procExit {
		v.FrameExit()
		return true
	}
	return false
}

func (s *bridgeSyncState) toAnyTracked(store *ObjectStore, v Value, depth int) (any, ast.DType) {
	if v.Kind != KindList && v.Kind != KindMap {
		return store.ToAny(v)
	}
	if depth >= maxContainerDepth {
		return nil, ast.Nil
	}
	key := objKey{kind: v.Kind, ref: v.Ref, flags: v.Flags}
	if s.seenToAny != nil {
		if prev, exists := s.seenToAny[key]; exists {
			return prev, v.Kind.DType()
		}
	}
	if v.Kind == KindList {
		list, ok := store.ListSlice(v)
		if !ok {
			return []any{}, ast.List
		}
		out := make([]any, len(list))
		if s.seenToAny == nil {
			s.seenToAny = make(map[objKey]any, 4)
		}
		s.seenToAny[key] = out
		if v.Flags&ValueFlagConstList == 0 {
			if s.trackedLists == nil {
				s.trackedLists = make(map[uint32][]any, 4)
			}
			s.trackedLists[v.Ref] = out
			if len(out) > 0 {
				if s.listPtrToRef == nil {
					s.listPtrToRef = make(map[uintptr]uint32, 4)
				}
				s.listPtrToRef[reflect.ValueOf(out).Pointer()] = v.Ref
			}
		}
		for i := range list {
			out[i], _ = s.toAnyTracked(store, list[i], depth+1)
		}
		return out, ast.List
	}
	m, ok := store.GetMap(v.Ref)
	if !ok {
		return map[string]any{}, ast.Map
	}
	out := make(map[string]any, len(m))
	if s.seenToAny == nil {
		s.seenToAny = make(map[objKey]any, 4)
	}
	s.seenToAny[key] = out
	if s.trackedMaps == nil {
		s.trackedMaps = make(map[uint32]map[string]any, 4)
	}
	s.trackedMaps[v.Ref] = out
	if s.mapPtrToRef == nil {
		s.mapPtrToRef = make(map[uintptr]uint32, 4)
	}
	s.mapPtrToRef[reflect.ValueOf(out).Pointer()] = v.Ref
	for k, elem := range m {
		out[k], _ = s.toAnyTracked(store, elem, depth+1)
	}
	return out, ast.Map
}

func (s *bridgeSyncState) fromAnyTracked(store *ObjectStore, val any, dt ast.DType) Value {
	return s.fromAnyRec(store, val, dt, 0, nil)
}

func (s *bridgeSyncState) fromAnyRec(store *ObjectStore, val any, dt ast.DType, depth int, seenMaps map[uintptr]uint32) Value {
	if val == nil || dt == ast.Nil {
		return NilValue()
	}
	if depth >= maxContainerDepth {
		return NilValue()
	}
	switch dt {
	case ast.Map:
		raw, ok := val.(map[string]any)
		if !ok {
			return NilValue()
		}
		ptr := reflect.ValueOf(raw).Pointer()
		if s.mapPtrToRef != nil {
			if ref, exists := s.mapPtrToRef[ptr]; exists {
				return MapRefValue(ref)
			}
		}
		if seenMaps != nil {
			if ref, exists := seenMaps[ptr]; exists {
				return MapRefValue(ref)
			}
		}
		ref, m := store.AllocMap(len(raw))
		if seenMaps == nil {
			seenMaps = make(map[uintptr]uint32, 4)
		}
		seenMaps[ptr] = ref
		for k, elem := range raw {
			ev, edt := ast.DectDataType(elem)
			m[k] = s.fromAnyRec(store, ev, edt, depth+1, seenMaps)
		}
		return MapRefValue(ref)
	case ast.List:
		raw, ok := val.([]any)
		if !ok {
			return NilValue()
		}
		if len(raw) > 0 && s.listPtrToRef != nil {
			if ref, exists := s.listPtrToRef[reflect.ValueOf(raw).Pointer()]; exists {
				return ListRefValue(ref)
			}
		}
		list := make([]Value, len(raw))
		for i, elem := range raw {
			ev, edt := ast.DectDataType(elem)
			list[i] = s.fromAnyRec(store, ev, edt, depth+1, seenMaps)
		}
		return ListRefValue(store.PutList(list))
	default:
		return store.FromAny(val, dt)
	}
}

func (s *bridgeSyncState) pullTaskLocals(v *VM, rangeStack func(fn func(key string, val *runtime.Varb) bool)) {
	// Step 1: Propagate in-place mutations of synced maps & lists back to ObjectStore
	// so every VM alias to those handles immediately observes updates (e.g. delete(m, k)).
	for ref, goMap := range s.trackedMaps {
		vmMap, ok := v.Objects.GetMap(ref)
		if !ok {
			continue
		}
		for k := range vmMap {
			if _, exists := goMap[k]; !exists {
				delete(vmMap, k)
			}
		}
		for k, rawV := range goMap {
			dv, dt := ast.DectDataType(rawV)
			vmMap[k] = s.fromAnyTracked(&v.Objects, dv, dt)
		}
	}
	for ref, goSlice := range s.trackedLists {
		vmList, ok := v.Objects.GetList(ref)
		if !ok {
			continue
		}
		if len(vmList) == len(goSlice) {
			for i, rawV := range goSlice {
				dv, dt := ast.DectDataType(rawV)
				vmList[i] = s.fromAnyTracked(&v.Objects, dv, dt)
			}
		} else {
			next := make([]Value, len(goSlice))
			for i, rawV := range goSlice {
				dv, dt := ast.DectDataType(rawV)
				next[i] = s.fromAnyTracked(&v.Objects, dv, dt)
			}
			v.Objects.SetList(ref, next)
		}
	}

	// Step 2: Sync back newly created or reassigned locals in the bridge task stack.
	rangeStack(func(k string, varb *runtime.Varb) bool {
		if varb == nil {
			return true
		}
		if s.orig != nil {
			if orig, existed := s.orig[k]; existed && isUnchangedVarb(orig, varb) {
				return true
			}
		}
		v.SetLocal(k, s.fromAnyTracked(&v.Objects, varb.Value, varb.DType))
		return true
	})
}

func isUnchangedVarb(orig syncedLocal, cur *runtime.Varb) bool {
	if orig.dtype != cur.DType {
		return false
	}
	switch cur.DType {
	case ast.Nil, ast.Void:
		return true
	case ast.Int, ast.Bool, ast.String:
		return orig.goVal == cur.Value
	case ast.Float:
		of, ok1 := orig.goVal.(float64)
		cf, ok2 := cur.Value.(float64)
		if !ok1 || !ok2 {
			return false
		}
		return math.Float64bits(of) == math.Float64bits(cf)
	case ast.Map:
		if !orig.tracked {
			return false
		}
		m, ok := cur.Value.(map[string]any)
		return ok && reflect.ValueOf(m).Pointer() == orig.ptr
	case ast.List:
		if !orig.tracked {
			return false
		}
		l, ok := cur.Value.([]any)
		if !ok || len(l) != orig.sliceLen {
			return false
		}
		return len(l) == 0 || reflect.ValueOf(l).Pointer() == orig.ptr
	default:
		return false
	}
}

// initLegacyDispatch builds immutable per-Program legacy dispatch tables once at
// compile time when a Program contains any RawInvoke calls.
func (p *Program) initLegacyDispatch(reg *FunctionRegistry) {
	if reg == nil {
		return
	}
	if p.Profile == ProfilePipelineV1 {
		dispatch := make(map[string]runtime.FuncCall, len(reg.specs))
		for _, sp := range reg.specs {
			spec := sp
			full := spec.FullName()
			if spec.legacyKind == legacyKindV1 && spec.legacyV1Call != nil {
				dispatch[full] = spec.legacyV1Call
			} else if spec.Invoke != nil {
				dispatch[full] = makeTier1ToV1Adapter(spec)
			}
		}
		p.legacyV1Funcs = dispatch
		return
	}

	dispatch := make(map[string]*runtimev2.Fn, len(reg.specs))
	for _, sp := range reg.specs {
		spec := sp
		full := spec.FullName()
		if spec.legacyKind == legacyKindV2 && spec.legacyV2Call != nil {
			dispatch[full] = &runtimev2.Fn{
				CallCheck: spec.legacyV2Check,
				Call:      spec.legacyV2Call,
			}
		} else if spec.Invoke != nil {
			dispatch[full] = &runtimev2.Fn{
				Call: makeTier1ToV2Adapter(spec),
			}
		}
	}
	p.legacyV2Funcs = dispatch
}

func makeTier1ToV1Adapter(spec *FunctionSpec) runtime.FuncCall {
	return func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
		v, ok := ctx.Host().(*VM)
		if !ok || v == nil {
			return runtime.NewRunError(ctx, "missing vm host for bridged call", expr.NamePos)
		}
		args := make([]Value, len(expr.Param))
		for i, param := range expr.Param {
			val, dt, err := runtime.RunStmt(ctx, param)
			if err != nil {
				return err
			}
			args[i] = v.Objects.FromAny(val, dt)
		}
		var dst [6]Value
		site := CallSite{
			Name:      expr.Name,
			Pos:       expr.NamePos,
			ArgCount:  uint8(len(args)),
			RawExpr:   expr,
			ConstData: expr.PrivateData,
		}
		nRet, err := spec.Invoke(v, &site, args, dst[:])
		if err != nil {
			var plErr *errchain.PlError
			if errors.As(err, &plErr) {
				return plErr
			}
			return runtime.NewRunError(ctx, err.Error(), expr.NamePos)
		}
		for i := 0; i < nRet && i < len(dst); i++ {
			gv, gdt := v.Objects.ToAny(dst[i])
			ctx.Regs.ReturnAppend(gv, gdt)
		}
		return nil
	}
}

func makeTier1ToV2Adapter(spec *FunctionSpec) runtimev2.FnCall {
	return func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
		v, ok := ctx.Host().(*VM)
		if !ok || v == nil {
			return runtimev2.NewRunError(ctx, "missing vm host for bridged call", expr.NamePos)
		}
		args := make([]Value, len(expr.Param))
		for i, param := range expr.Param {
			if err := runtimev2.RunExpr(ctx, param); err != nil {
				return err
			}
			rv, errReg := ctx.Regs.GetRet()
			if errReg != nil {
				return runtimev2.NewRunError(ctx, errReg.Error(), param.StartPos())
			}
			args[i] = v.Objects.FromAny(rv.V, rv.T)
		}
		var dst [8]Value
		site := CallSite{
			Name:      expr.Name,
			Pos:       expr.NamePos,
			ArgCount:  uint8(len(args)),
			RawExpr:   expr,
			ConstData: expr.PrivateData,
		}
		nRet, err := spec.Invoke(v, &site, args, dst[:])
		if err != nil {
			var plErr *errchain.PlError
			if errors.As(err, &plErr) {
				return plErr
			}
			return runtimev2.NewRunError(ctx, err.Error(), expr.NamePos)
		}
		if nRet > 0 {
			if nRet > len(dst) {
				nRet = len(dst)
			}
			rets := make([]runtimev2.V, nRet)
			for i := 0; i < nRet; i++ {
				gv, gdt := v.Objects.ToAny(dst[i])
				rets[i] = runtimev2.V{V: gv, T: gdt}
			}
			ctx.Regs.ReturnAppend(rets...)
		} else {
			ctx.Regs.Reset()
		}
		return nil
	}
}
