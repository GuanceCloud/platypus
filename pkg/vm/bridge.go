// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"errors"
	"fmt"
	"math"
	"reflect"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/token"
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
			v, dt, err := b.vm.Objects.ToAnyChecked(sv)
			if err != nil {
				return nil, ast.Nil, err
			}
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
			return 0, fmt.Errorf("legacy builtin %q has nil call function", name)
		}
		task, isTemp := v.acquireBridgeV1()
		defer v.releaseBridgeV1(task, isTemp)

		funcs := v.effectiveLegacyV1Funcs()
		task.ResetForBridge(v.progName(), v.bridgeV1Input(), funcs, v.effectiveSignal(), v.private)
		task.SetHost(v)

		syncState := bridgeSyncState{
			getTaskVar: func(k string) (*runtime.Varb, bool) {
				vb, err := task.GetKey(k)
				return vb, err == nil && vb != nil
			},
		}
		if err := syncState.pushVMLocals(v, func(k string, val any, dt ast.DType) {
			_ = task.SetVarb(k, val, dt)
		}); err != nil {
			return 0, err
		}

		prevBridge := v.Objects.activeBridge
		v.Objects.activeBridge = &syncState
		plErr := callFn(task, site.RawExpr)
		v.Objects.activeBridge = prevBridge
		if plErr != nil {
			return 0, plErr
		}
		exited, err := syncState.finishBridgeCall(v, task.RangeCurrentStack, task.ProcExit())
		if err != nil {
			return 0, err
		}
		if exited {
			return 0, nil
		}

		count := task.Regs.Count()
		if count == 0 {
			return 0, nil
		}
		var retBuf [6]Value
		var rets []Value
		if count <= len(retBuf) {
			rets = retBuf[:count]
		} else {
			rets = make([]Value, count)
		}
		for i := 0; i < count; i++ {
			rawVal, dt, err := task.Regs.Get(runtime.PlRegRange(i))
			if err != nil {
				return 0, err
			}
			val, err := syncState.fromAnyTracked(&v.Objects, rawVal, dt)
			if err != nil {
				return 0, err
			}
			rets[i] = val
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
			return 0, fmt.Errorf("legacy builtin %q has nil call function", name)
		}
		task, isTemp := v.acquireBridgeV2()
		defer v.releaseBridgeV2(task, isTemp)

		funcs := v.effectiveLegacyV2Funcs()
		task.ResetForBridge(v.progName(), funcs, v.effectiveSignalV2(), v.privateV2)
		task.SetHost(v)

		syncState := bridgeSyncState{
			getTaskVar: func(k string) (*runtime.Varb, bool) {
				vb, err := task.GetKey(k)
				return vb, err == nil && vb != nil
			},
		}
		if err := syncState.pushVMLocals(v, func(k string, val any, dt ast.DType) {
			task.SetVarb(k, runtimev2.V{V: val, T: dt})
		}); err != nil {
			return 0, err
		}

		prevBridge := v.Objects.activeBridge
		v.Objects.activeBridge = &syncState
		plErr := callFn(task, site.RawExpr)
		v.Objects.activeBridge = prevBridge
		if plErr != nil {
			return 0, plErr
		}
		exited, err := syncState.finishBridgeCall(v, task.RangeCurrentStack, task.ProcExit())
		if err != nil {
			return 0, err
		}
		if exited {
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
			val, err := syncState.fromAnyTracked(&v.Objects, rv.V, rv.T)
			if err != nil {
				return 0, err
			}
			rets[i] = val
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
	ref      uint32
	tracked  bool
}

type sliceIdentity struct {
	ptr    uintptr
	length int
}

type pendingListSync struct {
	host      []any
	converted []any
}

type pendingMapSync struct {
	host      map[string]any
	converted map[string]any
}

type stagedTrackedEntry struct {
	key     objKey
	ref     uint32
	mutable bool
	listVal []any
	mapVal  map[string]any
}

type bridgeSyncState struct {
	orig             map[string]syncedLocal
	setTaskVar       func(name string, val any, dt ast.DType)
	getTaskVar       func(name string) (*runtime.Varb, bool)
	seenToAny        map[objKey]any
	trackedMaps      map[uint32]map[string]any
	trackedLists     map[uint32][]any
	mapPtrToRef      map[uintptr]uint32
	listPtrToRef     map[sliceIdentity]uint32
	stagingHostSync  bool
	pendingListSyncs []pendingListSync
	pendingMapSyncs  []pendingMapSync
	stagedTracked    []stagedTrackedEntry
}

// sliceTrackPtr returns the backing pointer of s when s has a unique heap
// backing array (cap > 0), excluding nil and zero-cap empty slices that share
// Go's runtime.zerobase.
func sliceTrackPtr(s []any) (uintptr, bool) {
	if cap(s) == 0 {
		return 0, false
	}
	ptr := reflect.ValueOf(s).Pointer()
	if ptr == 0 {
		return 0, false
	}
	return ptr, true
}

func sameSliceHeader(a, b []any) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		pa, okA := sliceTrackPtr(a)
		pb, okB := sliceTrackPtr(b)
		return okA && okB && pa == pb
	}
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

func makeTrackableListMirror(length int) []any {
	if length == 0 {
		return make([]any, 0, 1)
	}
	return make([]any, length)
}

func (s *bridgeSyncState) clearStagingState() {
	s.pendingListSyncs = nil
	s.pendingMapSyncs = nil
	s.stagedTracked = nil
	s.stagingHostSync = false
}

func (s *bridgeSyncState) commitPendingHostSyncs() {
	for _, p := range s.pendingListSyncs {
		copy(p.host, p.converted)
	}
	for _, p := range s.pendingMapSyncs {
		for k := range p.host {
			if _, exists := p.converted[k]; !exists {
				delete(p.host, k)
			}
		}
		for k, goElem := range p.converted {
			p.host[k] = goElem
		}
	}
	s.clearStagingState()
}

func (s *bridgeSyncState) discardPendingHostSyncs() {
	for i := len(s.stagedTracked) - 1; i >= 0; i-- {
		e := s.stagedTracked[i]
		if e.key.kind == KindList {
			s.untrackList(e.key, e.ref, e.mutable, e.listVal)
		} else if e.key.kind == KindMap {
			s.untrackMap(e.key, e.ref, e.mapVal)
		}
	}
	s.clearStagingState()
}

func (s *bridgeSyncState) pushVMLocals(v *VM, setVar func(name string, val any, dt ast.DType)) error {
	s.setTaskVar = setVar
	s.stagingHostSync = true
	var pushErr error
	v.rangeActiveLocals(func(name string, val Value) {
		if pushErr != nil {
			return
		}
		if s.orig == nil {
			s.orig = make(map[string]syncedLocal)
		}
		goVal, dt, err := s.toAnyTrackedRec(&v.Objects, val, 0)
		if err != nil {
			pushErr = err
			return
		}
		entry := syncedLocal{
			goVal: goVal,
			dtype: dt,
		}
		switch dt {
		case ast.Map:
			if m, ok := goVal.(map[string]any); ok {
				entry.ptr = reflect.ValueOf(m).Pointer()
				entry.ref = val.Ref
				entry.tracked = true
			}
		case ast.List:
			if l, ok := goVal.([]any); ok && val.Flags&ValueFlagConstList == 0 {
				entry.sliceLen = len(l)
				if ptr, ok := sliceTrackPtr(l); ok {
					entry.ptr = ptr
				}
				entry.ref = val.Ref
				entry.tracked = true
			}
		}
		s.orig[name] = entry
		setVar(name, goVal, dt)
	})
	if pushErr != nil {
		s.discardPendingHostSyncs()
		return pushErr
	}
	s.commitPendingHostSyncs()
	return nil
}

func (v *VM) progName() string {
	if v.prog != nil {
		return v.prog.Name
	}
	return ""
}

func (s *bridgeSyncState) finishBridgeCall(v *VM, rangeStack func(func(string, *runtime.Varb) bool), procExit bool) (bool, error) {
	if err := s.pullTaskLocals(v, rangeStack); err != nil {
		return false, err
	}
	if v.exitedBySignal || v.signalTriggered() {
		v.interruptBySignal()
		return true, nil
	}
	if procExit {
		v.FrameExit()
		return true, nil
	}
	return false, nil
}

func (s *bridgeSyncState) trackList(key objKey, ref uint32, track bool, out []any) {
	if s.seenToAny == nil {
		s.seenToAny = make(map[objKey]any, 4)
	}
	s.seenToAny[key] = out
	if s.stagingHostSync {
		s.stagedTracked = append(s.stagedTracked, stagedTrackedEntry{
			key:     key,
			ref:     ref,
			mutable: track,
			listVal: out,
		})
	}
	if !track {
		return
	}
	if s.trackedLists == nil {
		s.trackedLists = make(map[uint32][]any, 4)
	}
	s.trackedLists[ref] = out
	if ptr, ok := sliceTrackPtr(out); ok {
		if s.listPtrToRef == nil {
			s.listPtrToRef = make(map[sliceIdentity]uint32, 4)
		}
		s.listPtrToRef[sliceIdentity{ptr: ptr, length: len(out)}] = ref
	}
}

func (s *bridgeSyncState) trackMap(key objKey, ref uint32, out map[string]any) {
	if s.seenToAny == nil {
		s.seenToAny = make(map[objKey]any, 4)
	}
	s.seenToAny[key] = out
	if s.stagingHostSync {
		s.stagedTracked = append(s.stagedTracked, stagedTrackedEntry{
			key:     key,
			ref:     ref,
			mutable: true,
			mapVal:  out,
		})
	}
	if s.trackedMaps == nil {
		s.trackedMaps = make(map[uint32]map[string]any, 4)
	}
	s.trackedMaps[ref] = out
	if ptr := reflect.ValueOf(out).Pointer(); ptr != 0 {
		if s.mapPtrToRef == nil {
			s.mapPtrToRef = make(map[uintptr]uint32, 4)
		}
		s.mapPtrToRef[ptr] = ref
	}
}

func (s *bridgeSyncState) untrackList(key objKey, ref uint32, mutable bool, out []any) {
	delete(s.seenToAny, key)
	if !mutable {
		return
	}
	delete(s.trackedLists, ref)
	if ptr, ok := sliceTrackPtr(out); ok && s.listPtrToRef != nil {
		id := sliceIdentity{ptr: ptr, length: len(out)}
		if cur, exists := s.listPtrToRef[id]; exists && cur == ref {
			delete(s.listPtrToRef, id)
		}
	}
}

func (s *bridgeSyncState) untrackMap(key objKey, ref uint32, out map[string]any) {
	delete(s.seenToAny, key)
	delete(s.trackedMaps, ref)
	if ptr := reflect.ValueOf(out).Pointer(); ptr != 0 && s.mapPtrToRef != nil {
		if cur, ok := s.mapPtrToRef[ptr]; ok && cur == ref {
			delete(s.mapPtrToRef, ptr)
		}
	}
}

func (s *bridgeSyncState) toAnyTracked(store *ObjectStore, v Value, depth int) (any, ast.DType, error) {
	if depth == 0 && !s.stagingHostSync {
		s.stagingHostSync = true
		val, dt, err := s.toAnyTrackedRec(store, v, 0)
		if err != nil {
			s.discardPendingHostSyncs()
			return nil, ast.Invalid, err
		}
		s.commitPendingHostSyncs()
		return val, dt, nil
	}
	return s.toAnyTrackedRec(store, v, depth)
}

func (s *bridgeSyncState) toAnyTrackedRec(store *ObjectStore, v Value, depth int) (any, ast.DType, error) {
	if v.Kind != KindList && v.Kind != KindMap {
		return store.ToAnyChecked(v)
	}
	key := objKey{kind: v.Kind, ref: v.Ref, flags: v.Flags}
	if s.seenToAny != nil {
		if prev, exists := s.seenToAny[key]; exists {
			return prev, v.Kind.DType(), nil
		}
	}
	if depth >= maxContainerDepth {
		return nil, ast.Invalid, ErrContainerDepthExceeded
	}
	if v.Kind == KindList {
		mutable := v.Flags&ValueFlagConstList == 0
		if mutable {
			if hostList, isHost := store.isListLazyHost(v.Ref); isHost {
				if len(hostList) == 0 && cap(hostList) == 0 {
					out := makeTrackableListMirror(0)
					s.trackList(key, v.Ref, true, out)
					return out, ast.List, nil
				}
				s.trackList(key, v.Ref, true, hostList)
				return hostList, ast.List, nil
			}
			// Preserve shared Go backing arrays for materialized host-synced slices
			// (e.g. overlapping host subslices after GetList) while staging writes
			// so a sibling failure never leaves hostList partially mutated.
			if hostList, vmList, isHostSync := store.listHostSyncSlice(v.Ref); isHostSync && len(vmList) == len(hostList) {
				if len(hostList) == 0 && cap(hostList) == 0 {
					out := makeTrackableListMirror(0)
					s.trackList(key, v.Ref, true, out)
					return out, ast.List, nil
				}
				s.trackList(key, v.Ref, true, hostList)
				if len(vmList) > 0 {
					converted := make([]any, len(vmList))
					for i := range vmList {
						goElem, _, err := s.toAnyTrackedRec(store, vmList[i], depth+1)
						if err != nil {
							s.untrackList(key, v.Ref, true, hostList)
							return nil, ast.Invalid, err
						}
						converted[i] = goElem
					}
					s.pendingListSyncs = append(s.pendingListSyncs, pendingListSync{
						host:      hostList,
						converted: converted,
					})
				}
				return hostList, ast.List, nil
			}
		}
		list, _, ok := store.listIterTarget(v)
		if !ok {
			return nil, ast.Invalid, ErrInvalidContainerRef
		}
		var out []any
		if mutable {
			out = makeTrackableListMirror(len(list))
		} else {
			out = make([]any, len(list))
		}
		s.trackList(key, v.Ref, mutable, out)
		for i := range list {
			goElem, _, err := s.toAnyTrackedRec(store, list[i], depth+1)
			if err != nil {
				s.untrackList(key, v.Ref, mutable, out)
				return nil, ast.Invalid, err
			}
			out[i] = goElem
		}
		return out, ast.List, nil
	}
	if hostMap, isHost := store.isMapLazyHost(v.Ref); isHost {
		s.trackMap(key, v.Ref, hostMap)
		return hostMap, ast.Map, nil
	}
	if hostMap, isHostSync := store.mapHostSyncMap(v.Ref); isHostSync {
		s.trackMap(key, v.Ref, hostMap)
		n, _ := store.MapLen(v.Ref)
		converted := make(map[string]any, n)
		var rangeErr error
		store.MapRange(v.Ref, func(k string, elem Value) bool {
			goElem, _, err := s.toAnyTrackedRec(store, elem, depth+1)
			if err != nil {
				rangeErr = err
				return false
			}
			converted[k] = goElem
			return true
		})
		if rangeErr != nil {
			s.untrackMap(key, v.Ref, hostMap)
			return nil, ast.Invalid, rangeErr
		}
		s.pendingMapSyncs = append(s.pendingMapSyncs, pendingMapSync{
			host:      hostMap,
			converted: converted,
		})
		return hostMap, ast.Map, nil
	}
	n, ok := store.MapLen(v.Ref)
	if !ok {
		return nil, ast.Invalid, ErrInvalidContainerRef
	}
	out := make(map[string]any, n)
	s.trackMap(key, v.Ref, out)
	var rangeErr error
	store.MapRange(v.Ref, func(k string, elem Value) bool {
		goElem, _, err := s.toAnyTrackedRec(store, elem, depth+1)
		if err != nil {
			rangeErr = err
			return false
		}
		out[k] = goElem
		return true
	})
	if rangeErr != nil {
		s.untrackMap(key, v.Ref, out)
		return nil, ast.Invalid, rangeErr
	}
	return out, ast.Map, nil
}

func (s *bridgeSyncState) fromAnyTracked(store *ObjectStore, val any, dt ast.DType) (Value, error) {
	if val == nil || dt == ast.Nil {
		return NilValue(), nil
	}
	switch dt {
	case ast.Map:
		raw, ok := val.(map[string]any)
		if !ok {
			return NilValue(), nil
		}
		if ptr := reflect.ValueOf(raw).Pointer(); ptr != 0 && s.mapPtrToRef != nil {
			if ref, exists := s.mapPtrToRef[ptr]; exists {
				return MapRefValue(ref), nil
			}
		}
		return store.BoxHostMap(raw), nil
	case ast.List:
		raw, ok := val.([]any)
		if !ok {
			return NilValue(), nil
		}
		if ptr, ok := sliceTrackPtr(raw); ok && s.listPtrToRef != nil {
			id := sliceIdentity{ptr: ptr, length: len(raw)}
			if ref, exists := s.listPtrToRef[id]; exists {
				return ListRefValue(ref), nil
			}
		}
		return store.BoxHostList(raw), nil
	default:
		return store.FromAnyChecked(val, dt)
	}
}

func (s *bridgeSyncState) syncGoToVM(store *ObjectStore) error {
	conv := func(val any, dt ast.DType) (Value, error) {
		return s.fromAnyTracked(store, val, dt)
	}
	// Phase 1: Pull all Go container mutations into VM storage first without
	// writing back to any slot.host, preventing stale unsynced children from
	// clobbering nested materialized host containers in any nesting order.
	for ref, goMap := range s.trackedMaps {
		if err := store.syncMapFromBridgeVM(ref, goMap, conv); err != nil {
			return err
		}
	}
	for ref, goSlice := range s.trackedLists {
		if err := store.syncListFromBridgeVM(ref, goSlice, conv); err != nil {
			return err
		}
	}
	hasHostSync := len(store.hostSyncListRefs) > 0 || len(store.hostSyncMapRefs) > 0
	if hasHostSync {
		store.refreshHostSyncAfterBridge(s.trackedLists, s.trackedMaps)
	}
	// Phase 2: Reconcile any linked slot.host whose backing differs from the
	// bridge mirror or that received an unlinked VM container child.
	for ref, goMap := range s.trackedMaps {
		if err := store.syncMapHostAfterBridge(ref, goMap); err != nil {
			return err
		}
	}
	for ref, goSlice := range s.trackedLists {
		if err := store.syncListHostAfterBridge(ref, goSlice); err != nil {
			return err
		}
	}
	if hasHostSync {
		if err := store.linkUntrackedHostSyncChildren(s.trackedLists, s.trackedMaps); err != nil {
			return err
		}
	}
	return nil
}

// syncVMToGo pushes in-place VM mutations (including SetList resizes) made by
// a nested user fn or Tier-1 builtin back into tracked Go container mirrors so
// the enclosing legacy call (and its final pullTaskLocals) observes them.
func (s *bridgeSyncState) syncVMToGo(store *ObjectStore) error {
	s.stagingHostSync = true
	// Sync lists first so resized lists replace their seenToAny / trackedLists /
	// task-local bindings before parent lists and maps refresh element pointers.
	if len(s.trackedLists) > 0 {
		var listRefBuf [8]uint32
		listRefs := listRefBuf[:0]
		for ref := range s.trackedLists {
			listRefs = append(listRefs, ref)
		}
		resizedAny := false
		for _, ref := range listRefs {
			if _, isHost := store.isListLazyHost(ref); isHost {
				continue
			}
			goSlice := s.trackedLists[ref]
			vmList, _, ok := store.listIterTarget(ListRefValue(ref))
			if !ok {
				s.discardPendingHostSyncs()
				return ErrInvalidContainerRef
			}
			if len(vmList) != len(goSlice) {
				resizedAny = true
				key := objKey{kind: KindList, ref: ref}
				newGoSlice := makeTrackableListMirror(len(vmList))
				s.untrackList(key, ref, true, goSlice)
				s.trackList(key, ref, true, newGoSlice)
				for i := range vmList {
					goElem, _, err := s.toAnyTrackedRec(store, vmList[i], 0)
					if err != nil {
						s.discardPendingHostSyncs()
						return err
					}
					newGoSlice[i] = goElem
				}
				newPtr, _ := sliceTrackPtr(newGoSlice)
				for name, orig := range s.orig {
					if orig.tracked && orig.dtype == ast.List && orig.ref == ref {
						if s.getTaskVar != nil {
							cur, exists := s.getTaskVar(name)
							if !exists || !isUnchangedVarb(orig, cur) {
								continue
							}
						}
						orig.goVal = newGoSlice
						orig.sliceLen = len(newGoSlice)
						orig.ptr = newPtr
						s.orig[name] = orig
						if s.setTaskVar != nil {
							s.setTaskVar(name, newGoSlice, ast.List)
						}
					}
				}
				continue
			}
			for i := range vmList {
				goElem, _, err := s.toAnyTrackedRec(store, vmList[i], 0)
				if err != nil {
					s.discardPendingHostSyncs()
					return err
				}
				goSlice[i] = goElem
			}
		}
		if resizedAny {
			// Refresh non-resized parent lists in case they contained a resized child.
			for _, ref := range listRefs {
				if _, isHost := store.isListLazyHost(ref); isHost {
					continue
				}
				goSlice := s.trackedLists[ref]
				vmList, _, ok := store.listIterTarget(ListRefValue(ref))
				if !ok {
					s.discardPendingHostSyncs()
					return ErrInvalidContainerRef
				}
				for i := 0; i < len(vmList) && i < len(goSlice); i++ {
					goElem, _, err := s.toAnyTrackedRec(store, vmList[i], 0)
					if err != nil {
						s.discardPendingHostSyncs()
						return err
					}
					goSlice[i] = goElem
				}
			}
		}
	}
	if len(s.trackedMaps) > 0 {
		var mapRefBuf [8]uint32
		mapRefs := mapRefBuf[:0]
		for ref := range s.trackedMaps {
			mapRefs = append(mapRefs, ref)
		}
		for _, ref := range mapRefs {
			if _, isHost := store.isMapLazyHost(ref); isHost {
				continue
			}
			goMap := s.trackedMaps[ref]
			for k := range goMap {
				if !store.MapHas(ref, k) {
					delete(goMap, k)
				}
			}
			var rangeErr error
			if !store.MapRange(ref, func(k string, elem Value) bool {
				goElem, _, err := s.toAnyTrackedRec(store, elem, 0)
				if err != nil {
					rangeErr = err
					return false
				}
				goMap[k] = goElem
				return true
			}) {
				s.discardPendingHostSyncs()
				return ErrInvalidContainerRef
			}
			if rangeErr != nil {
				s.discardPendingHostSyncs()
				return rangeErr
			}
		}
	}
	s.commitPendingHostSyncs()
	return nil
}

func (s *bridgeSyncState) pullTaskLocals(v *VM, rangeStack func(fn func(key string, val *runtime.Varb) bool)) error {
	// Step 1: Propagate in-place mutations of synced maps & lists back to ObjectStore
	// so every VM alias to those handles immediately observes updates (e.g. delete(m, k)).
	if err := s.syncGoToVM(&v.Objects); err != nil {
		return err
	}

	// Step 2: Sync back newly created or reassigned locals in the bridge task stack.
	var pullErr error
	rangeStack(func(k string, varb *runtime.Varb) bool {
		if varb == nil {
			return true
		}
		if s.orig != nil {
			if orig, existed := s.orig[k]; existed && isUnchangedVarb(orig, varb) {
				return true
			}
		}
		val, err := s.fromAnyTracked(&v.Objects, varb.Value, varb.DType)
		if err != nil {
			pullErr = err
			return false
		}
		v.SetLocal(k, val)
		return true
	})
	return pullErr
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
		if orig.ptr != 0 {
			ptr, ok := sliceTrackPtr(l)
			return ok && ptr == orig.ptr
		}
		return len(l) == 0 && cap(l) == 0
	default:
		return false
	}
}

// initLegacyDispatch builds immutable per-Program legacy dispatch tables once at
// compile time when a Program contains any RawInvoke calls.
func (p *Program) initLegacyDispatch(reg *FunctionRegistry) {
	if p.Profile == ProfilePipelineV1 {
		capHint := len(p.Functions)
		if reg != nil {
			capHint += len(reg.specs)
		}
		dispatch := make(map[string]runtime.FuncCall, capHint)
		if reg != nil {
			for _, sp := range reg.specs {
				spec := sp
				full := spec.FullName()
				if spec.legacyKind == legacyKindV1 && spec.legacyV1Call != nil {
					dispatch[full] = spec.legacyV1Call
				} else if spec.Invoke != nil {
					dispatch[full] = makeTier1ToV1Adapter(spec)
				}
			}
		}
		for i := 1; i < len(p.Functions); i++ {
			fnName := p.Functions[i].Name
			if fnName != "" {
				dispatch[fnName] = makeUserFnToV1Adapter(uint32(i))
			}
		}
		p.legacyV1Funcs = dispatch
		return
	}

	capHint := len(p.Functions)
	if reg != nil {
		capHint += len(reg.specs)
	}
	dispatch := make(map[string]*runtimev2.Fn, capHint)
	if reg != nil {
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
	}
	for i := 1; i < len(p.Functions); i++ {
		fnName := p.Functions[i].Name
		if fnName != "" {
			dispatch[fnName] = &runtimev2.Fn{
				Call: makeUserFnToV2Adapter(uint32(i)),
			}
		}
	}
	p.legacyV2Funcs = dispatch
}

func (v *VM) effectiveLegacyV1Funcs() map[string]runtime.FuncCall {
	base := v.legacyV1Funcs
	if base == nil {
		if v.prog != nil {
			return v.prog.legacyV1Funcs
		}
		return nil
	}
	if v.prog == nil || len(v.prog.Functions) <= 1 {
		return base
	}
	if v.mergedV1Funcs != nil && v.mergedV1Prog == v.prog {
		return v.mergedV1Funcs
	}
	if v.mergedV1ByProg != nil {
		if cached, ok := v.mergedV1ByProg[v.prog]; ok {
			v.mergedV1Prog = v.prog
			v.mergedV1Funcs = cached
			return cached
		}
	}
	merged := make(map[string]runtime.FuncCall, len(base)+len(v.prog.Functions)-1)
	for k, fn := range base {
		merged[k] = fn
	}
	for i := 1; i < len(v.prog.Functions); i++ {
		if fnName := v.prog.Functions[i].Name; fnName != "" {
			merged[fnName] = makeUserFnToV1Adapter(uint32(i))
		}
	}
	if v.mergedV1Funcs != nil && v.mergedV1Prog != nil {
		if v.mergedV1ByProg == nil {
			v.mergedV1ByProg = make(map[*Program]map[string]runtime.FuncCall, 2)
		}
		v.mergedV1ByProg[v.mergedV1Prog] = v.mergedV1Funcs
		v.mergedV1ByProg[v.prog] = merged
	}
	v.mergedV1Prog = v.prog
	v.mergedV1Funcs = merged
	v.hasColdState = true
	return merged
}

func (v *VM) effectiveLegacyV2Funcs() map[string]*runtimev2.Fn {
	base := v.legacyV2Funcs
	if base == nil {
		if v.prog != nil {
			return v.prog.legacyV2Funcs
		}
		return nil
	}
	if v.prog == nil || len(v.prog.Functions) <= 1 {
		return base
	}
	if v.mergedV2Funcs != nil && v.mergedV2Prog == v.prog {
		return v.mergedV2Funcs
	}
	if v.mergedV2ByProg != nil {
		if cached, ok := v.mergedV2ByProg[v.prog]; ok {
			v.mergedV2Prog = v.prog
			v.mergedV2Funcs = cached
			return cached
		}
	}
	merged := make(map[string]*runtimev2.Fn, len(base)+len(v.prog.Functions)-1)
	for k, fn := range base {
		merged[k] = fn
	}
	for i := 1; i < len(v.prog.Functions); i++ {
		if fnName := v.prog.Functions[i].Name; fnName != "" {
			merged[fnName] = &runtimev2.Fn{
				Call: makeUserFnToV2Adapter(uint32(i)),
			}
		}
	}
	if v.mergedV2Funcs != nil && v.mergedV2Prog != nil {
		if v.mergedV2ByProg == nil {
			v.mergedV2ByProg = make(map[*Program]map[string]*runtimev2.Fn, 2)
		}
		v.mergedV2ByProg[v.mergedV2Prog] = v.mergedV2Funcs
		v.mergedV2ByProg[v.prog] = merged
	}
	v.mergedV2Prog = v.prog
	v.mergedV2Funcs = merged
	v.hasColdState = true
	return merged
}

func wrapBridgeErrV1(ctx *runtime.Task, pos token.LnColPos, err error) *errchain.PlError {
	var plErr *errchain.PlError
	if errors.As(err, &plErr) {
		return plErr
	}
	plErr = runtime.NewRunError(ctx, err.Error(), pos)
	plErr.Cause = err
	return plErr
}

func wrapBridgeErrV2(ctx *runtimev2.Task, pos token.LnColPos, err error) *errchain.PlError {
	var plErr *errchain.PlError
	if errors.As(err, &plErr) {
		return plErr
	}
	plErr = runtimev2.NewRunError(ctx, err.Error(), pos)
	plErr.Cause = err
	return plErr
}

func bridgeArgToVM(v *VM, val any, dt ast.DType) (Value, error) {
	if s := v.Objects.activeBridge; s != nil {
		return s.fromAnyTracked(&v.Objects, val, dt)
	}
	return v.Objects.FromAnyChecked(val, dt)
}

func bridgeValueToGo(v *VM, val Value) (any, ast.DType, error) {
	if s := v.Objects.activeBridge; s != nil {
		return s.toAnyTracked(&v.Objects, val, 0)
	}
	return v.Objects.ToAnyChecked(val)
}

func invokeUserFnFromBridge(v *VM, fnID uint32, args []Value) ([]Value, error) {
	s := v.Objects.activeBridge
	if s != nil {
		if err := s.syncGoToVM(&v.Objects); err != nil {
			return nil, err
		}
	}
	rets, err := v.callUserFn(fnID, args)
	if err != nil {
		return nil, err
	}
	if s != nil {
		if err := s.syncVMToGo(&v.Objects); err != nil {
			return nil, err
		}
	}
	return rets, nil
}

func invokeTier1FromBridge(v *VM, spec *FunctionSpec, expr *ast.CallExpr, args []Value) ([]Value, error) {
	s := v.Objects.activeBridge
	if s != nil {
		if err := s.syncGoToVM(&v.Objects); err != nil {
			return nil, err
		}
	}
	var dst []Value
	usingPoolBuf := false
	if !v.bridgeDstBusy {
		if len(v.bridgeDstBuf) < bridgeTier1DstCap {
			v.bridgeDstBuf = make([]Value, bridgeTier1DstCap)
			v.hasColdState = true
		}
		dst = v.bridgeDstBuf
		v.bridgeDstBusy = true
		usingPoolBuf = true
	} else {
		dst = make([]Value, bridgeTier1DstCap)
	}
	site := CallSite{
		Name:      expr.Name,
		Pos:       expr.NamePos,
		ArgCount:  uint8(len(args)),
		RetCount:  MultiBufRetCount,
		RawExpr:   expr,
		ConstData: expr.PrivateData,
	}
	prevSite := v.activeBuiltinSite
	prevDst := v.activeBuiltinDst
	prevWroteMask := v.activeBuiltinWroteMask
	prevWroteHi := v.activeBuiltinWroteHi
	v.activeBuiltinSite = &site
	v.activeBuiltinDst = dst
	v.activeBuiltinWroteMask = 0
	v.activeBuiltinWroteHi = nil
	defer func() {
		v.activeBuiltinSite = prevSite
		v.activeBuiltinDst = prevDst
		v.activeBuiltinWroteMask = prevWroteMask
		v.activeBuiltinWroteHi = prevWroteHi
		if usingPoolBuf {
			clearValueSlice(dst)
			v.bridgeDstBusy = false
		}
	}()

	nRet, err := spec.Invoke(v, &site, args, dst)
	finalDst := v.activeBuiltinDst
	wroteMask := v.activeBuiltinWroteMask
	wroteHi := v.activeBuiltinWroteHi
	if err != nil {
		return nil, err
	}
	if nRet < 0 {
		return nil, fmt.Errorf("builtin %q returned negative count %d", spec.FullName(), nRet)
	}
	var rets []Value
	if nRet > 0 {
		if nRet > len(finalDst) {
			return nil, fmt.Errorf("builtin %q returned %d values, exceeding bridge buffer capacity %d", spec.FullName(), nRet, len(finalDst))
		}
		mergeUnwrittenBuiltinDst(finalDst, dst, nRet, wroteMask, wroteHi)
		rets = make([]Value, nRet)
		copy(rets, finalDst[:nRet])
	}
	if s != nil {
		if err := s.syncVMToGo(&v.Objects); err != nil {
			return nil, err
		}
	}
	return rets, nil
}

// resolveBridgedUserFnArgs parses positional and named (k=v) arguments for a
// bridged Wave 1 user fn call without evaluating named-argument LHS identifiers
// as assignments in the caller's legacy task scope.
func resolveBridgedUserFnArgs(v *VM, fnID uint32, expr *ast.CallExpr) ([]*ast.Node, []int, token.LnColPos, error) {
	if v.prog == nil || int(fnID) >= len(v.prog.Functions) || fnID == 0 {
		return nil, nil, expr.NamePos, fmt.Errorf("user function %d not found", fnID)
	}
	fnProto := &v.prog.Functions[fnID]
	totalParams := int(fnProto.NumParams)
	minParams := totalParams
	if len(fnProto.DefaultEntryPCs) > 0 {
		minParams = int(fnProto.MinParams)
	}
	return bindUserFnCallArgs(
		fnProto.Name,
		fnProto.ParamNames,
		totalParams,
		minParams,
		func(slot int) bool { return slot >= minParams },
		v.normalizeKeyName,
		expr,
	)
}

func makeV1BridgeAdapter(label string, userFnID uint32, invoke func(v *VM, expr *ast.CallExpr, args []Value) ([]Value, error)) runtime.FuncCall {
	return func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
		v, ok := ctx.Host().(*VM)
		if !ok || v == nil {
			return runtime.NewRunError(ctx, "missing vm host for bridged call", expr.NamePos)
		}
		var args []Value
		if userFnID != 0 {
			boundExpr, evalOrder, errPos, err := resolveBridgedUserFnArgs(v, userFnID, expr)
			if err != nil {
				return wrapBridgeErrV1(ctx, errPos, err)
			}
			args = make([]Value, len(boundExpr))
			for _, slot := range evalOrder {
				param := boundExpr[slot]
				val, dt, err := runtime.RunStmt(ctx, param)
				if err != nil {
					return err
				}
				argVal, convErr := bridgeArgToVM(v, val, dt)
				if convErr != nil {
					return wrapBridgeErrV1(ctx, param.StartPos(), convErr)
				}
				args[slot] = argVal
			}
		} else {
			args = make([]Value, len(expr.Param))
			for i, param := range expr.Param {
				val, dt, err := runtime.RunStmt(ctx, param)
				if err != nil {
					return err
				}
				argVal, convErr := bridgeArgToVM(v, val, dt)
				if convErr != nil {
					return wrapBridgeErrV1(ctx, param.StartPos(), convErr)
				}
				args[i] = argVal
			}
		}
		rets, err := invoke(v, expr, args)
		if err != nil {
			return wrapBridgeErrV1(ctx, expr.NamePos, err)
		}
		for _, r := range rets {
			gv, gdt, convErr := bridgeValueToGo(v, r)
			if convErr != nil {
				return wrapBridgeErrV1(ctx, expr.NamePos, convErr)
			}
			if !ctx.Regs.ReturnAppend(gv, gdt) {
				return runtime.NewRunError(ctx, fmt.Sprintf("%s returned %d values, exceeding legacy v1 register limit 6", label, len(rets)), expr.NamePos)
			}
		}
		return nil
	}
}

func makeV2BridgeAdapter(userFnID uint32, invoke func(v *VM, expr *ast.CallExpr, args []Value) ([]Value, error)) runtimev2.FnCall {
	return func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
		v, ok := ctx.Host().(*VM)
		if !ok || v == nil {
			return runtimev2.NewRunError(ctx, "missing vm host for bridged call", expr.NamePos)
		}
		evalParam := func(param *ast.Node) (Value, *errchain.PlError) {
			if err := runtimev2.RunExpr(ctx, param); err != nil {
				return Value{}, err
			}
			rv, errReg := ctx.Regs.GetRet()
			if errReg != nil {
				return Value{}, runtimev2.NewRunError(ctx, errReg.Error(), param.StartPos())
			}
			argVal, convErr := bridgeArgToVM(v, rv.V, rv.T)
			if convErr != nil {
				return Value{}, wrapBridgeErrV2(ctx, param.StartPos(), convErr)
			}
			return argVal, nil
		}
		var args []Value
		if userFnID != 0 {
			boundExpr, evalOrder, errPos, err := resolveBridgedUserFnArgs(v, userFnID, expr)
			if err != nil {
				return wrapBridgeErrV2(ctx, errPos, err)
			}
			args = make([]Value, len(boundExpr))
			for _, slot := range evalOrder {
				argVal, err := evalParam(boundExpr[slot])
				if err != nil {
					return err
				}
				args[slot] = argVal
			}
		} else {
			args = make([]Value, len(expr.Param))
			for i, param := range expr.Param {
				argVal, err := evalParam(param)
				if err != nil {
					return err
				}
				args[i] = argVal
			}
		}
		rets, err := invoke(v, expr, args)
		if err != nil {
			return wrapBridgeErrV2(ctx, expr.NamePos, err)
		}
		if len(rets) > 0 {
			out := make([]runtimev2.V, len(rets))
			for i, r := range rets {
				gv, gdt, convErr := bridgeValueToGo(v, r)
				if convErr != nil {
					return wrapBridgeErrV2(ctx, expr.NamePos, convErr)
				}
				out[i] = runtimev2.V{V: gv, T: gdt}
			}
			ctx.Regs.ReturnAppend(out...)
		} else {
			ctx.Regs.Reset()
		}
		return nil
	}
}

func makeUserFnToV1Adapter(fnID uint32) runtime.FuncCall {
	return makeV1BridgeAdapter("user fn", fnID, func(v *VM, _ *ast.CallExpr, args []Value) ([]Value, error) {
		return invokeUserFnFromBridge(v, fnID, args)
	})
}

func makeUserFnToV2Adapter(fnID uint32) runtimev2.FnCall {
	return makeV2BridgeAdapter(fnID, func(v *VM, _ *ast.CallExpr, args []Value) ([]Value, error) {
		return invokeUserFnFromBridge(v, fnID, args)
	})
}

func makeTier1ToV1Adapter(spec *FunctionSpec) runtime.FuncCall {
	return makeV1BridgeAdapter(fmt.Sprintf("builtin %q", spec.FullName()), 0, func(v *VM, expr *ast.CallExpr, args []Value) ([]Value, error) {
		return invokeTier1FromBridge(v, spec, expr, args)
	})
}

func makeTier1ToV2Adapter(spec *FunctionSpec) runtimev2.FnCall {
	return makeV2BridgeAdapter(0, func(v *VM, expr *ast.CallExpr, args []Value) ([]Value, error) {
		return invokeTier1FromBridge(v, spec, expr, args)
	})
}
