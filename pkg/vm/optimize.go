// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"math"
	"sync"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/token"
)

const (
	constSetMinLen             = 8
	maxFoldStringBytes         = 4096
	maxInlineInsts             = 16
	maxInlineCallerRegs        = 1024
	maxInlineCodeGrowth        = 2048
	maxOptRounds               = 3
	maxPostSSARounds           = 2
	maxJumpChainHops           = 64
	maxOptDataflowBytes        = 2 << 20 // 2 MiB cap matching SSA's dense interference matrix budget
	maxPooledLivenessSlabWords = 65536   // 512 KiB pooled slab cap per worker
	maxPooledOptBlocks         = 2048
	maxPooledJumpTargets       = 65536
)

type optLivenessScratch struct {
	blocks      []liveBlock
	slab        []uint64
	stepScratch []uint64
	targets     []bool
}

var optLivenessScratchPool = sync.Pool{
	New: func() any {
		return &optLivenessScratch{}
	},
}

func acquireOptLivenessScratch() *optLivenessScratch {
	return optLivenessScratchPool.Get().(*optLivenessScratch)
}

func releaseOptLivenessScratch(sc *optLivenessScratch) {
	if sc == nil {
		return
	}
	if cap(sc.slab) > maxPooledLivenessSlabWords {
		sc.slab = nil
	}
	if cap(sc.blocks) > maxPooledOptBlocks {
		sc.blocks = nil
	}
	if cap(sc.stepScratch) > 4096 {
		sc.stepScratch = nil
	}
	if cap(sc.targets) > maxPooledJumpTargets {
		sc.targets = nil
	}
	optLivenessScratchPool.Put(sc)
}

// tryFoldConstExpr evaluates a pure constant AST expression at compile time,
// preserving all runtime errors (division/modulo by zero, invalid operand types,
// float modulo, non-comparable ordering) and MaxStringBytes safety.
// foldedStr reports whether the value came from constant string concatenation
// so callers can attach runtime MaxStringBytes enforcement (OpLoadConst Aux=1).
func tryFoldConstExpr(node *ast.Node, compatFloatIntEq bool, depth int) (Value, bool, bool) {
	if node == nil || depth > maxCompileDepth {
		return Value{}, false, false
	}
	node = unwrapParens(node)
	if node == nil {
		return Value{}, false, false
	}

	switch node.NodeType {
	case ast.TypeIntegerLiteral:
		return IntValue(node.IntegerLiteral().Val), false, true
	case ast.TypeFloatLiteral:
		return FloatValue(node.FloatLiteral().Val), false, true
	case ast.TypeStringLiteral:
		return StringValue(node.StringLiteral().Val), false, true
	case ast.TypeBoolLiteral:
		return BoolValue(node.BoolLiteral().Val), false, true
	case ast.TypeNilLiteral:
		return NilValue(), false, true

	case ast.TypeUnaryExpr:
		ue := node.UnaryExpr()
		rhs, foldedStr, ok := tryFoldConstExpr(ue.RHS, compatFloatIntEq, depth+1)
		if !ok {
			return Value{}, false, false
		}
		return evalConstUnary(ue.Op, rhs, foldedStr)

	case ast.TypeArithmeticExpr:
		ae := node.ArithmeticExpr()
		lv, _, okL := tryFoldConstExpr(ae.LHS, compatFloatIntEq, depth+1)
		if !okL {
			return Value{}, false, false
		}
		rv, _, okR := tryFoldConstExpr(ae.RHS, compatFloatIntEq, depth+1)
		if !okR {
			return Value{}, false, false
		}
		return evalConstArith(ae.Op, lv, rv)

	case ast.TypeConditionalExpr:
		ce := node.ConditionalExpr()
		lv, lFoldedStr, okL := tryFoldConstExpr(ce.LHS, compatFloatIntEq, depth+1)
		if !okL || lFoldedStr {
			return Value{}, false, false
		}
		rv, rFoldedStr, okR := tryFoldConstExpr(ce.RHS, compatFloatIntEq, depth+1)
		if !okR || rFoldedStr {
			return Value{}, false, false
		}
		v, ok := evalConstConditional(ce.Op, lv, rv, compatFloatIntEq)
		return v, false, ok
	}
	return Value{}, false, false
}

func evalConstUnary(op ast.Op, rhs Value, foldedStr bool) (Value, bool, bool) {
	switch op {
	case ast.SUB:
		switch rhs.Kind {
		case KindInt:
			return IntValue(-rhs.Int()), false, true
		case KindFloat:
			return FloatValue(-rhs.Float()), false, true
		case KindBool:
			if rhs.Bool() {
				return IntValue(-1), false, true
			}
			return IntValue(0), false, true
		}
	case ast.ADD:
		switch rhs.Kind {
		case KindInt, KindFloat:
			return rhs, false, true
		case KindBool:
			if rhs.Bool() {
				return IntValue(1), false, true
			}
			return IntValue(0), false, true
		}
	case ast.NOT:
		if foldedStr {
			return Value{}, false, false
		}
		if t, ok := scalarTruthy(rhs); ok {
			return BoolValue(!t), false, true
		}
	}
	return Value{}, false, false
}

func evalConstArith(op ast.Op, lv, rv Value) (Value, bool, bool) {
	switch op {
	case ast.ADD:
		if lv.Kind == KindInt && rv.Kind == KindInt {
			return IntValue(lv.Int() + rv.Int()), false, true
		}
		if lv.Kind == KindString && rv.Kind == KindString {
			if len(lv.Str) > maxFoldStringBytes-len(rv.Str) {
				return Value{}, false, false
			}
			return StringValue(lv.Str + rv.Str), true, true
		}
		if isNumericKind(lv.Kind) && isNumericKind(rv.Kind) {
			if lv.Kind == KindFloat || rv.Kind == KindFloat {
				return FloatValue(lv.AsFloat() + rv.AsFloat()), false, true
			}
			return IntValue(lv.AsInt() + rv.AsInt()), false, true
		}
	case ast.SUB:
		if lv.Kind == KindInt && rv.Kind == KindInt {
			return IntValue(lv.Int() - rv.Int()), false, true
		}
		if isNumericKind(lv.Kind) && isNumericKind(rv.Kind) {
			if lv.Kind == KindFloat || rv.Kind == KindFloat {
				return FloatValue(lv.AsFloat() - rv.AsFloat()), false, true
			}
			return IntValue(lv.AsInt() - rv.AsInt()), false, true
		}
	case ast.MUL:
		if lv.Kind == KindInt && rv.Kind == KindInt {
			return IntValue(lv.Int() * rv.Int()), false, true
		}
		if isNumericKind(lv.Kind) && isNumericKind(rv.Kind) {
			if lv.Kind == KindFloat || rv.Kind == KindFloat {
				return FloatValue(lv.AsFloat() * rv.AsFloat()), false, true
			}
			return IntValue(lv.AsInt() * rv.AsInt()), false, true
		}
	case ast.DIV:
		if lv.Kind == KindInt && rv.Kind == KindInt {
			d := rv.Int()
			if d == 0 {
				return Value{}, false, false
			}
			return IntValue(lv.Int() / d), false, true
		}
		if isNumericKind(lv.Kind) && isNumericKind(rv.Kind) {
			if lv.Kind == KindFloat || rv.Kind == KindFloat {
				d := rv.AsFloat()
				if d == 0 {
					return Value{}, false, false
				}
				return FloatValue(lv.AsFloat() / d), false, true
			}
			d := rv.AsInt()
			if d == 0 {
				return Value{}, false, false
			}
			return IntValue(lv.AsInt() / d), false, true
		}
	case ast.MOD:
		if lv.Kind == KindInt && rv.Kind == KindInt {
			d := rv.Int()
			if d == 0 {
				return Value{}, false, false
			}
			return IntValue(lv.Int() % d), false, true
		}
		if isNumericKind(lv.Kind) && isNumericKind(rv.Kind) {
			if lv.Kind == KindFloat || rv.Kind == KindFloat {
				return Value{}, false, false
			}
			d := rv.AsInt()
			if d == 0 {
				return Value{}, false, false
			}
			return IntValue(lv.AsInt() % d), false, true
		}
	}
	return Value{}, false, false
}

func evalConstConditional(op ast.Op, lv, rv Value, compatFloatIntEq bool) (Value, bool) {
	switch op {
	case ast.EQEQ:
		if eq, ok := scalarEqual(lv, rv, compatFloatIntEq); ok {
			return BoolValue(eq), true
		}
	case ast.NEQ:
		if eq, ok := scalarEqual(lv, rv, compatFloatIntEq); ok {
			return BoolValue(!eq), true
		}
	case ast.LT:
		if res, err := compareOrdered(lv, rv, OpLt); err == nil {
			return BoolValue(res), true
		}
	case ast.LTE:
		if res, err := compareOrdered(lv, rv, OpLte); err == nil {
			return BoolValue(res), true
		}
	case ast.GT:
		if res, err := compareOrdered(lv, rv, OpGt); err == nil {
			return BoolValue(res), true
		}
	case ast.GTE:
		if res, err := compareOrdered(lv, rv, OpGte); err == nil {
			return BoolValue(res), true
		}
	case ast.AND:
		if lv.Kind == KindBool && rv.Kind == KindBool {
			return BoolValue(lv.Bool() && rv.Bool()), true
		}
	case ast.OR:
		if lv.Kind == KindBool && rv.Kind == KindBool {
			return BoolValue(lv.Bool() || rv.Bool()), true
		}
	}
	return Value{}, false
}

func isScalarKind(k Kind) bool {
	switch k {
	case KindUnbound, KindNil, KindBool, KindInt, KindFloat, KindString:
		return true
	default:
		return false
	}
}

func scalarTruthy(v Value) (bool, bool) {
	switch v.Kind {
	case KindBool:
		return v.Bits != 0, true
	case KindInt:
		return int64(v.Bits) != 0, true
	case KindFloat:
		return math.Float64frombits(v.Bits) != 0, true
	case KindString:
		return len(v.Str) != 0, true
	case KindNil, KindUnbound:
		return false, true
	default:
		return false, false
	}
}

func scalarEqual(a, b Value, compatFloatIntEq bool) (bool, bool) {
	if !isScalarKind(a.Kind) || !isScalarKind(b.Kind) {
		return false, false
	}
	if a.Kind == KindUnbound {
		a.Kind = KindNil
	}
	if b.Kind == KindUnbound {
		b.Kind = KindNil
	}
	switch a.Kind {
	case KindInt, KindBool, KindFloat:
		if !isNumericKind(b.Kind) {
			return false, true
		}
		if a.Kind == KindInt && b.Kind == KindInt && !compatFloatIntEq {
			return a.Int() == b.Int(), true
		}
		if a.Kind == KindFloat || b.Kind == KindFloat || compatFloatIntEq {
			return a.AsFloat() == b.AsFloat(), true
		}
		return a.AsInt() == b.AsInt(), true
	case KindString:
		return b.Kind == KindString && a.Str == b.Str, true
	case KindNil:
		return b.Kind == KindNil, true
	default:
		return false, false
	}
}

func tryBuildConstSet(ll *ast.ListLiteral, evalElem func(*ast.Node) (Value, bool)) (ConstSet, bool) {
	if ll == nil || len(ll.List) < constSetMinLen {
		return ConstSet{}, false
	}
	first, ok := evalElem(ll.List[0])
	if !ok || (first.Kind != KindString && first.Kind != KindInt) {
		return ConstSet{}, false
	}
	if first.Kind == KindString {
		m := make(map[string]struct{}, len(ll.List))
		m[first.Str] = struct{}{}
		for i := 1; i < len(ll.List); i++ {
			v, ok := evalElem(ll.List[i])
			if !ok || v.Kind != KindString {
				return ConstSet{}, false
			}
			m[v.Str] = struct{}{}
		}
		return ConstSet{Kind: KindString, Strs: m}, true
	}

	m := make(map[int64]struct{}, len(ll.List))
	m[first.Int()] = struct{}{}
	for i := 1; i < len(ll.List); i++ {
		v, ok := evalElem(ll.List[i])
		if !ok || v.Kind != KindInt {
			return ConstSet{}, false
		}
		m[v.Int()] = struct{}{}
	}
	return ConstSet{Kind: KindInt, Ints: m}, true
}

// ---- Bytecode Optimization Pipeline ----

func setInstA(in Inst, a uint16) Inst {
	return (in &^ (Inst(0xffff) << 16)) | (Inst(a) << 16)
}

func setInstB(in Inst, b uint16) Inst {
	return (in &^ (Inst(0xffff) << 32)) | (Inst(b) << 32)
}

func instHasJumpTarget(op OpCode) bool {
	switch op {
	case OpCmpLtJumpFalse, OpCmpLteJumpFalse, OpCmpGtJumpFalse, OpCmpGteJumpFalse,
		OpCmpEqJumpFalse, OpCmpNeqJumpFalse,
		OpCmpLtIntJumpFalse, OpCmpLteIntJumpFalse, OpCmpGtIntJumpFalse, OpCmpGteIntJumpFalse,
		OpCmpEqIntJumpFalse, OpCmpNeqIntJumpFalse,
		OpCmpIntImmJumpFalse,
		OpJump, OpJumpIfFalse, OpJumpIfTrue,
		OpJumpIfBoolFalse, OpJumpIfBoolTrue,
		OpJumpIfUnbound, OpJumpIfNotNil,
		OpForLoopInt, OpForIterNxt, OpForIterNxtKV:
		return true
	default:
		return false
	}
}

func instIsUnconditionalTerminator(op OpCode) bool {
	switch op {
	case OpJump, OpReturn, OpExit, OpHalt:
		return true
	default:
		return false
	}
}

func instIsPureTempWrite(inst Inst) (uint16, bool) {
	switch inst.Op() {
	case OpLoadConst:
		if inst.Aux() != 0 {
			// Aux!=0 carries runtime MaxStringBytes check for folded string concat.
			return 0, false
		}
		return inst.A(), true
	case OpLoadIntImm, OpLoadNil, OpLoadBool, OpLoadUnbound,
		OpMove, OpNot, OpEq, OpNeq, OpInConstList, OpInConstSet,
		OpAddInt, OpSubInt, OpMulInt, OpAddFloat, OpSubFloat, OpMulFloat:
		return inst.A(), true
	default:
		return 0, false
	}
}

// instCanFuseMove returns whether inst writes its sole destination register in A
// (or C for OpLoadVarOrInput) without observing that destination register prior
// to completion, making `inst rTmp, ...; OpMove rDst, rTmp` safe to fuse when
// rTmp is dead after the move.
func instCanFuseMove(op OpCode) (dstIsA bool, dstIsC bool) {
	switch op {
	case OpLoadConst, OpLoadIntImm, OpLoadNil, OpLoadBool, OpLoadUnbound, OpMove,
		OpAdd, OpAddIntImm, OpConcatN, OpSub, OpMul, OpMulIntImm,
		OpAddInt, OpSubInt, OpMulInt, OpAddFloat, OpSubFloat, OpMulFloat,
		OpDiv, OpMod, OpModIntImm,
		OpNeg, OpPos, OpNot,
		OpEq, OpNeq, OpLt, OpLte, OpGt, OpGte,
		OpIn, OpInConstList, OpInConstSet,
		OpNewList, OpNewMap, OpNewMapShape, OpLoadConstMap, OpIndexGet, OpSlice:
		return true, false
	case OpLoadVarOrInput:
		return false, true
	default:
		return false, false
	}
}

func funcCodeBounds(prog *Program, fnIdx int) (uint32, uint32) {
	start := prog.Functions[fnIdx].StartPC
	end := uint32(len(prog.Code))
	if fnIdx+1 < len(prog.Functions) {
		end = prog.Functions[fnIdx+1].StartPC
	}
	return start, end
}

// funcBodyBounds returns [start, bodyEnd) excluding any trailing default-arg
// entry trampolines stored in [bodyEnd, fnEnd).
func funcBodyBounds(prog *Program, fnIdx int) (uint32, uint32) {
	start, end := funcCodeBounds(prog, fnIdx)
	fn := &prog.Functions[fnIdx]
	if len(fn.DefaultEntryPCs) > 0 {
		tStart := fn.DefaultEntryPCs[0]
		if tStart >= start && tStart <= end {
			return start, tStart
		}
	}
	return start, end
}

func computeJumpTargets(prog *Program) []bool {
	return computeJumpTargetsInto(prog, nil)
}

func computeJumpTargetsInto(prog *Program, buf []bool) []bool {
	n := len(prog.Code)
	var targets []bool
	if cap(buf) >= n {
		targets = buf[:n]
		for i := 0; i < n; i++ {
			targets[i] = false
		}
	} else {
		targets = make([]bool, n)
	}
	for i := range prog.Functions {
		st := int(prog.Functions[i].StartPC)
		if st >= 0 && st < len(targets) {
			targets[st] = true
		}
		for _, ep := range prog.Functions[i].DefaultEntryPCs {
			if int(ep) >= 0 && int(ep) < len(targets) {
				targets[ep] = true
			}
		}
	}
	for _, inst := range prog.Code {
		if instHasJumpTarget(inst.Op()) {
			t := int(inst.C())
			if t >= 0 && t < len(targets) {
				targets[t] = true
			}
		}
	}
	return targets
}

// isProtectedLocalReg reports whether register r at instruction pc corresponds
// to a lexical local variable (active at pc or initialized at pc for StartPC == pc+1)
// and therefore must not be eliminated or fused away as a dead compiler temporary.
func isProtectedLocalReg(proto *FunctionProto, pc uint32, r uint16, isTopLevel bool) bool {
	if len(proto.Locals) == 0 {
		// Hand-assembled Programs may populate only LocalNames without PC-scoped Locals.
		return isTopLevel && int(r) < len(proto.LocalNames) && proto.LocalNames[r] != ""
	}
	for i := range proto.Locals {
		desc := &proto.Locals[i]
		if desc.Slot == r && desc.StartPC <= pc+1 && pc < desc.EndPC {
			return true
		}
	}
	return false
}

func instAlwaysWritesBoolA(op OpCode) bool {
	switch op {
	case OpLoadBool, OpNot, OpEq, OpNeq, OpLt, OpLte, OpGt, OpGte,
		OpIn, OpInConstList, OpInConstSet:
		return true
	default:
		return false
	}
}

// isAnyLocalSlot reports whether register r ever serves as a named local or
// parameter in proto.
func isAnyLocalSlot(proto *FunctionProto, r uint16, isTopLevel bool) bool {
	if r < proto.NumParams {
		return true
	}
	if isTopLevel && int(r) < len(proto.LocalNames) && proto.LocalNames[r] != "" {
		return true
	}
	for i := range proto.Locals {
		if proto.Locals[i].Slot == r {
			return true
		}
	}
	return false
}

func optimizeProgramWithSSA(prog *Program, ssaOut *string) {
	if prog == nil || len(prog.Code) == 0 || len(prog.Functions) == 0 {
		return
	}
	runPreOptFixpoint(prog)
	if len(prog.Functions) > 1 && inlineSmallLeafFns(prog) {
		runPostSSACleanup(prog)
	}
	committed, anyBudgetSkipped := optimizeProgramSSAInternal(prog, ssaOut)
	if committed {
		runPostSSACleanup(prog)
	} else if anyBudgetSkipped {
		// Fallback for functions that exceeded SSA budget: bounded BB-local + 2 MiB-capped domCache.
		if foldConstBranchesAndTypes(prog, true) {
			runPostSSACleanup(prog)
		}
	}
}

func runPreOptFixpoint(prog *Program) {
	for round := 0; round < maxOptRounds; round++ {
		changed := false
		if foldConstBranchesAndTypes(prog, false) {
			changed = true
		}
		if simplifyJumps(prog) {
			changed = true
		}
		if peepholeAndCopyProp(prog) {
			changed = true
		}
		if compactReachable(prog) {
			changed = true
		}
		if !changed {
			break
		}
	}
}

// runPostSSACleanup performs lightweight jump threading, adjacent temp-OpMove
// fusion, and dead-block compaction after SSA lowering (avoiding redundant full
// legacy dataflow fixpoints).
func runPostSSACleanup(prog *Program) {
	for round := 0; round < maxPostSSARounds; round++ {
		changed := false
		if simplifyJumps(prog) {
			changed = true
		}
		if fuseAdjacentMoves(prog) {
			changed = true
		}
		if round == 0 || changed {
			if compactReachable(prog) {
				changed = true
			}
		}
		if !changed {
			break
		}
	}
}

type knownConst struct {
	val      Value
	constIdx uint16
	hasIdx   bool
}

func extractPureConstLoad(prog *Program, inst Inst) (uint16, knownConst, bool) {
	switch inst.Op() {
	case OpLoadIntImm:
		return inst.A(), knownConst{val: IntValue(int64(inst.SBx()))}, true
	case OpLoadBool:
		return inst.A(), knownConst{val: BoolValue(inst.B() != 0)}, true
	case OpLoadNil:
		return inst.A(), knownConst{val: NilValue()}, true
	case OpLoadUnbound:
		return inst.A(), knownConst{val: UnboundValue()}, true
	case OpLoadConst:
		if inst.Aux() != 0 {
			return 0, knownConst{}, false
		}
		idx := inst.B()
		if int(idx) < len(prog.Consts) {
			cv := prog.Consts[idx]
			if isScalarKind(cv.Kind) {
				return inst.A(), knownConst{val: cv, constIdx: idx, hasIdx: true}, true
			}
		}
	}
	return 0, knownConst{}, false
}

func encodeKnownConstLoad(dst uint16, kc knownConst) (Inst, bool) {
	switch kc.val.Kind {
	case KindInt:
		v := kc.val.Int()
		if v >= math.MinInt32 && v <= math.MaxInt32 {
			return EncodeABx(OpLoadIntImm, dst, uint32(int32(v)), 0), true
		}
		if kc.hasIdx {
			return EncodeABC(OpLoadConst, dst, kc.constIdx, 0, 0), true
		}
	case KindBool:
		var b uint16
		if kc.val.Bool() {
			b = 1
		}
		return EncodeABC(OpLoadBool, dst, b, 0, 0), true
	case KindNil:
		return EncodeABC(OpLoadNil, dst, 0, 0, 0), true
	case KindUnbound:
		return EncodeABC(OpLoadUnbound, dst, 0, 0, 0), true
	case KindFloat, KindString:
		if kc.hasIdx {
			return EncodeABC(OpLoadConst, dst, kc.constIdx, 0, 0), true
		}
	}
	return 0, false
}

// computeDominatedWithoutDef returns a boolean slice over [0, fnLen) where
// entry i is true if relPC i is reachable from fnStart without passing through
// skipRelPC. Any pc with reachableWithout[pc] == false is strictly dominated by
// skipRelPC (assuming pc is reachable at all).
func reachableWithoutDef(code []Inst, fnStart, fnEnd uint32, skipRel int) []bool {
	fnLen := int(fnEnd - fnStart)
	visited := make([]bool, fnLen)
	if skipRel == 0 || fnLen == 0 {
		return visited
	}
	queue := make([]int, 0, fnLen)
	visited[0] = true
	queue = append(queue, 0)
	for len(queue) > 0 {
		rel := queue[0]
		queue = queue[1:]
		inst := code[fnStart+uint32(rel)]
		op := inst.Op()
		if instHasJumpTarget(op) {
			t := int(inst.C()) - int(fnStart)
			if t >= 0 && t < fnLen && t != skipRel && !visited[t] {
				visited[t] = true
				queue = append(queue, t)
			}
		}
		if !instIsUnconditionalTerminator(op) {
			nxt := rel + 1
			if nxt < fnLen && nxt != skipRel && !visited[nxt] {
				visited[nxt] = true
				queue = append(queue, nxt)
			}
		}
	}
	return visited
}

func foldConstBranchesAndTypes(prog *Program, allowGlobalDom bool) bool {
	changed := false
	code := prog.Code
	sc := acquireOptLivenessScratch()
	defer releaseOptLivenessScratch(sc)
	sc.targets = computeJumpTargetsInto(prog, sc.targets)
	targets := sc.targets

	for fnIdx := range prog.Functions {
		fnStart, fnEnd := funcBodyBounds(prog, fnIdx)
		if fnStart >= fnEnd {
			continue
		}
		proto := &prog.Functions[fnIdx]
		isTop := fnIdx == 0
		fnLen := int(fnEnd - fnStart)

		var getSingleDefConst func(relPC int, r uint16) (knownConst, bool)
		if allowGlobalDom && fnLen > 0 && int64(fnLen) <= maxOptDataflowBytes {
			numRegs := int(proto.MaxRegs) + 1
			writeCount := make([]int, numRegs)
			defPC := make([]int, numRegs)
			defConst := make([]knownConst, numRegs)
			defIsConst := make([]bool, numRegs)

			for pc := fnStart; pc < fnEnd; pc++ {
				inst := code[pc]
				instReadsWrites(prog, proto, pc, inst, isTop, nil, func(w uint16) {
					if int(w) < numRegs {
						writeCount[w]++
						defPC[w] = int(pc - fnStart)
					}
				})
				if dst, kc, ok := extractPureConstLoad(prog, inst); ok && int(dst) < numRegs {
					defConst[dst] = kc
					defIsConst[dst] = true
				}
			}

			// Lazily compute strict-dominance reachability maps with an explicit
			// 2 MiB memory budget cap so massive functions never OOM.
			domCache := make(map[int][]bool)
			var domCacheBytes int64
			getSingleDefConst = func(relPC int, r uint16) (knownConst, bool) {
				if int(r) >= numRegs || writeCount[r] != 1 || !defIsConst[r] || isAnyLocalSlot(proto, r, isTop) {
					return knownConst{}, false
				}
				dRel := defPC[r]
				if dRel == relPC {
					return knownConst{}, false
				}
				without, cached := domCache[dRel]
				if !cached {
					if domCacheBytes+int64(fnLen) > maxOptDataflowBytes {
						return knownConst{}, false
					}
					without = reachableWithoutDef(code, fnStart, fnEnd, dRel)
					domCache[dRel] = without
					domCacheBytes += int64(fnLen)
				}
				if without[relPC] {
					return knownConst{}, false
				}
				return defConst[r], true
			}
		}

		bbConst := make(map[uint16]knownConst)
		clearBB := func() {
			for k := range bbConst {
				delete(bbConst, k)
			}
		}
		lookupConst := func(relPC int, r uint16) (knownConst, bool) {
			if kc, ok := bbConst[r]; ok {
				return kc, true
			}
			if getSingleDefConst != nil {
				return getSingleDefConst(relPC, r)
			}
			return knownConst{}, false
		}

		for pc := fnStart; pc < fnEnd; pc++ {
			if targets[pc] {
				clearBB()
			}
			relPC := int(pc - fnStart)
			inst := code[pc]
			op := inst.Op()

			switch op {
			case OpCheckType:
				if kc, ok := lookupConst(relPC, inst.A()); ok && kc.val.Kind == Kind(inst.B()) {
					code[pc] = EncodeABC(OpNop, 0, 0, 0, 0)
					changed = true
					continue
				}

			case OpRequireBool:
				if kc, ok := lookupConst(relPC, inst.A()); ok && kc.val.Kind == KindBool {
					code[pc] = EncodeABC(OpNop, 0, 0, 0, 0)
					changed = true
					continue
				}

			case OpJumpIfFalse, OpJumpIfTrue, OpJumpIfBoolFalse, OpJumpIfBoolTrue,
				OpJumpIfUnbound, OpJumpIfNotNil:
				if kc, ok := lookupConst(relPC, inst.A()); ok {
					if takeJump, okFold := evalConstBranch(op, kc.val); okFold {
						if takeJump {
							code[pc] = EncodeABC(OpJump, 0, 0, inst.C(), 0)
						} else {
							code[pc] = EncodeABC(OpNop, 0, 0, 0, 0)
						}
						changed = true
						clearBB()
						continue
					}
				}

			case OpCmpLtJumpFalse, OpCmpLteJumpFalse, OpCmpGtJumpFalse,
				OpCmpGteJumpFalse, OpCmpEqJumpFalse, OpCmpNeqJumpFalse:
				kcA, okA := lookupConst(relPC, inst.A())
				kcB, okB := lookupConst(relPC, inst.B())
				if okA && okB {
					if res, okEval := evalConstCmpJump(op, kcA.val, kcB.val, prog.CompatFloatIntEq); okEval {
						if res {
							code[pc] = EncodeABC(OpNop, 0, 0, 0, 0)
						} else {
							code[pc] = EncodeABC(OpJump, 0, 0, inst.C(), 0)
						}
						changed = true
						clearBB()
						continue
					}
				} else if okB && kcB.val.Kind == KindInt {
					imm := kcB.val.Int()
					if imm >= math.MinInt16 && imm <= math.MaxInt16 {
						cmpCode := cmpJumpOpToImmCode(op)
						code[pc] = EncodeABC(OpCmpIntImmJumpFalse, inst.A(), uint16(int16(imm)), inst.C(), cmpCode)
						changed = true
					}
				}

			case OpCmpLtIntJumpFalse, OpCmpLteIntJumpFalse, OpCmpGtIntJumpFalse,
				OpCmpGteIntJumpFalse, OpCmpEqIntJumpFalse, OpCmpNeqIntJumpFalse:
				kcA, okA := lookupConst(relPC, inst.A())
				kcB, okB := lookupConst(relPC, inst.B())
				if okA && okB {
					if res, okEval := evalConstCmpJump(op, kcA.val, kcB.val, prog.CompatFloatIntEq); okEval {
						if res {
							code[pc] = EncodeABC(OpNop, 0, 0, 0, 0)
						} else {
							code[pc] = EncodeABC(OpJump, 0, 0, inst.C(), 0)
						}
						changed = true
						clearBB()
						continue
					}
				}

			case OpCmpIntImmJumpFalse:
				if kcA, okA := lookupConst(relPC, inst.A()); okA {
					immVal := IntValue(int64(int16(inst.B())))
					if res, okEval := evalConstCmpImmCode(inst.Aux(), kcA.val, immVal, prog.CompatFloatIntEq); okEval {
						if res {
							code[pc] = EncodeABC(OpNop, 0, 0, 0, 0)
						} else {
							code[pc] = EncodeABC(OpJump, 0, 0, inst.C(), 0)
						}
						changed = true
						clearBB()
						continue
					}
				}

			case OpMove:
				dst, src := inst.A(), inst.B()
				if dst == src {
					code[pc] = EncodeABC(OpNop, 0, 0, 0, 0)
					changed = true
					continue
				}
				if kc, ok := lookupConst(relPC, src); ok {
					if loadInst, okEnc := encodeKnownConstLoad(dst, kc); okEnc {
						code[pc] = loadInst
						bbConst[dst] = kc
						changed = true
						continue
					}
					bbConst[dst] = kc
					continue
				}
			}

			// Update basic-block constant map after executing inst.
			if op == OpCallBuiltin || op == OpCallRawBuiltin || op == OpCallFn || op == OpCallRef ||
				instHasJumpTarget(op) || instIsUnconditionalTerminator(op) {
				clearBB()
				continue
			}
			if dst, kc, ok := extractPureConstLoad(prog, inst); ok {
				bbConst[dst] = kc
				continue
			}
			instReadsWrites(prog, proto, pc, inst, isTop, nil, func(w uint16) {
				delete(bbConst, w)
			})
		}
	}

	return changed
}

func cmpJumpOpToImmCode(op OpCode) uint8 {
	switch op {
	case OpCmpLtJumpFalse, OpCmpLtIntJumpFalse:
		return forLoopCmpLt
	case OpCmpLteJumpFalse, OpCmpLteIntJumpFalse:
		return forLoopCmpLte
	case OpCmpGtJumpFalse, OpCmpGtIntJumpFalse:
		return forLoopCmpGt
	case OpCmpGteJumpFalse, OpCmpGteIntJumpFalse:
		return forLoopCmpGte
	case OpCmpEqJumpFalse, OpCmpEqIntJumpFalse:
		return cmpImmEq
	default:
		return cmpImmNeq
	}
}

func evalConstBranch(op OpCode, val Value) (takeJump bool, ok bool) {
	switch op {
	case OpJumpIfFalse:
		tr, okT := scalarTruthy(val)
		return !tr, okT
	case OpJumpIfTrue:
		return scalarTruthy(val)
	case OpJumpIfBoolFalse:
		if val.Kind != KindBool {
			return false, false
		}
		return !val.Bool(), true
	case OpJumpIfBoolTrue:
		if val.Kind != KindBool {
			return false, false
		}
		return val.Bool(), true
	case OpJumpIfUnbound:
		return val.Kind == KindUnbound, true
	case OpJumpIfNotNil:
		return val.Kind != KindNil && val.Kind != KindUnbound, true
	default:
		return false, false
	}
}

func evalConstCmpJump(op OpCode, lv, rv Value, compatFloatIntEq bool) (bool, bool) {
	return evalConstCmpImmCode(cmpJumpOpToImmCode(op), lv, rv, compatFloatIntEq)
}

func evalConstCmpImmCode(cmpCode uint8, lv, rv Value, compatFloatIntEq bool) (bool, bool) {
	switch cmpCode {
	case forLoopCmpLt:
		res, err := compareOrdered(lv, rv, OpLt)
		return res, err == nil
	case forLoopCmpLte:
		res, err := compareOrdered(lv, rv, OpLte)
		return res, err == nil
	case forLoopCmpGt:
		res, err := compareOrdered(lv, rv, OpGt)
		return res, err == nil
	case forLoopCmpGte:
		res, err := compareOrdered(lv, rv, OpGte)
		return res, err == nil
	case cmpImmEq:
		return scalarEqual(lv, rv, compatFloatIntEq)
	default:
		eq, ok := scalarEqual(lv, rv, compatFloatIntEq)
		return !eq, ok
	}
}

func simplifyJumps(prog *Program) bool {
	changed := false
	code := prog.Code
	n := len(code)
	fnStarts := make([]bool, n)
	for i := range prog.Functions {
		st := int(prog.Functions[i].StartPC)
		if st >= 0 && st < n {
			fnStarts[st] = true
		}
	}

	for pc := 0; pc < n; pc++ {
		inst := code[pc]
		op := inst.Op()
		if !instHasJumpTarget(op) {
			continue
		}

		// Thread jump-to-jump chains (and skip over OpNop landing pads), stopping
		// at function entry PCs so default-arg trampolines always target StartPC.
		origTarget := int(inst.C())
		target := origTarget
		for hops := 0; hops < maxJumpChainHops && target >= 0 && target < n; hops++ {
			if fnStarts[target] {
				break
			}
			tOp := code[target].Op()
			if tOp == OpNop && target+1 < n {
				target++
				continue
			}
			if tOp == OpJump {
				nextTarget := int(code[target].C())
				if nextTarget == target {
					break
				}
				target = nextTarget
				continue
			}
			break
		}
		if target != origTarget && target >= 0 && target <= math.MaxUint16 {
			code[pc] = inst.SetC(uint16(target))
			inst = code[pc]
			changed = true
		}

		// Find the next non-OpNop instruction after pc.
		fallthroughPC := pc + 1
		for fallthroughPC < n && code[fallthroughPC].Op() == OpNop {
			fallthroughPC++
		}
		if int(inst.C()) == fallthroughPC {
			switch op {
			case OpJump, OpJumpIfFalse, OpJumpIfTrue, OpJumpIfUnbound, OpJumpIfNotNil:
				code[pc] = EncodeABC(OpNop, 0, 0, 0, 0)
				changed = true
			}
		}
	}

	return changed
}

// ---- Backward CFG Register Liveness ----

type regBitset struct {
	words []uint64
}

func newRegBitset(numWords int) regBitset {
	return regBitset{words: make([]uint64, numWords)}
}

func (b *regBitset) set(r uint16) {
	idx := int(r) >> 6
	if idx < len(b.words) {
		b.words[idx] |= uint64(1) << (r & 63)
	}
}

func (b *regBitset) has(r uint16) bool {
	idx := int(r) >> 6
	if idx >= len(b.words) {
		return false
	}
	return (b.words[idx] & (uint64(1) << (r & 63))) != 0
}

func instReadsWrites(
	prog *Program,
	proto *FunctionProto,
	pc uint32,
	inst Inst,
	isTopLevel bool,
	readFn func(uint16),
	writeFn func(uint16),
) {
	emitRead := func(r uint16) {
		if readFn != nil && r != NoReg {
			readFn(r)
		}
	}
	emitWrite := func(r uint16) {
		if writeFn != nil && r != NoReg {
			writeFn(r)
		}
	}
	markActiveLocals := func(asRead, asWrite bool) {
		for i := range proto.Locals {
			desc := &proto.Locals[i]
			if desc.StartPC <= pc && pc < desc.EndPC {
				if asRead {
					emitRead(desc.Slot)
				}
				if asWrite {
					emitWrite(desc.Slot)
				}
			}
		}
	}

	switch inst.Op() {
	case OpNop, OpJump, OpCheckFuel, OpMultiMark:
		// No register reads or writes.

	case OpHalt, OpExit:
		if isTopLevel && readFn != nil {
			for slot, name := range proto.LocalNames {
				if name != "" {
					emitRead(uint16(slot))
				}
			}
		}

	case OpLoadConst, OpLoadIntImm, OpLoadNil, OpLoadBool, OpLoadUnbound, OpLoadConstMap:
		emitWrite(inst.A())

	case OpMove, OpAddIntImm, OpMulIntImm, OpModIntImm,
		OpNeg, OpPos, OpNot, OpInConstList, OpInConstSet:
		emitRead(inst.B())
		emitWrite(inst.A())

	case OpLoadVarOrInput:
		if inst.A() != NoReg {
			emitRead(inst.A())
		}
		emitWrite(inst.C())

	case OpRequireBound, OpJumpIfFalse, OpJumpIfTrue, OpJumpIfBoolFalse,
		OpJumpIfBoolTrue, OpRequireBool, OpJumpIfUnbound, OpJumpIfNotNil,
		OpCheckType, OpCmpIntImmJumpFalse, OpMultiPush:
		emitRead(inst.A())

	case OpAdd, OpSub, OpMul, OpAddInt, OpSubInt, OpMulInt, OpAddFloat, OpSubFloat, OpMulFloat,
		OpDiv, OpMod,
		OpEq, OpNeq, OpLt, OpLte, OpGt, OpGte, OpIn, OpIndexGet:
		emitRead(inst.B())
		emitRead(inst.C())
		emitWrite(inst.A())

	case OpCmpLtJumpFalse, OpCmpLteJumpFalse, OpCmpGtJumpFalse,
		OpCmpGteJumpFalse, OpCmpEqJumpFalse, OpCmpNeqJumpFalse,
		OpCmpLtIntJumpFalse, OpCmpLteIntJumpFalse, OpCmpGtIntJumpFalse,
		OpCmpGteIntJumpFalse, OpCmpEqIntJumpFalse, OpCmpNeqIntJumpFalse:
		emitRead(inst.A())
		emitRead(inst.B())

	case OpForLoopInt:
		emitRead(inst.A())
		emitRead(inst.B())
		emitWrite(inst.A())

	case OpNewList, OpConcatN:
		n := int(inst.B())
		base := inst.C()
		for i := 0; i < n; i++ {
			emitRead(base + uint16(i))
		}
		emitWrite(inst.A())

	case OpNewMap:
		n := int(inst.B()) * 2
		base := inst.C()
		for i := 0; i < n; i++ {
			emitRead(base + uint16(i))
		}
		emitWrite(inst.A())

	case OpNewMapShape:
		shapeID := int(inst.B())
		if shapeID < len(prog.MapShapes) {
			n := len(prog.MapShapes[shapeID].Keys)
			base := inst.C()
			for i := 0; i < n; i++ {
				emitRead(base + uint16(i))
			}
		}
		emitWrite(inst.A())

	case OpIndexSet:
		emitRead(inst.A())
		emitRead(inst.B())
		emitRead(inst.C())

	case OpSlice:
		emitRead(inst.B())
		if int(inst.C()) < len(prog.SliceSpecs) {
			sp := prog.SliceSpecs[inst.C()]
			emitRead(sp.StartReg)
			emitRead(sp.EndReg)
			emitRead(sp.StepReg)
		}
		emitWrite(inst.A())

	case OpForIterNew:
		emitRead(inst.B())

	case OpForIterNxt:
		emitWrite(inst.B())

	case OpForIterNxtKV:
		emitWrite(inst.B())
		emitWrite(inst.B() + 1)

	case OpCallBuiltin:
		argBase := inst.A()
		argc := int(inst.Aux())
		for i := 0; i < argc; i++ {
			emitRead(argBase + uint16(i))
		}
		markActiveLocals(true, !builtinSkipsLocalClobber(prog, OpCallBuiltin, inst.B()))
		if int(inst.C()) < len(prog.CallSites) {
			site := &prog.CallSites[inst.C()]
			if site.RetBase != NoReg && site.RetCount != MultiBufRetCount {
				for i := 0; i < int(site.RetCount); i++ {
					emitWrite(site.RetBase + uint16(i))
				}
			}
		}

	case OpCallRawBuiltin:
		markActiveLocals(true, true)
		if int(inst.C()) < len(prog.CallSites) {
			site := &prog.CallSites[inst.C()]
			if site.RetBase != NoReg && site.RetCount != MultiBufRetCount {
				for i := 0; i < int(site.RetCount); i++ {
					emitWrite(site.RetBase + uint16(i))
				}
			}
		}

	case OpCallRef:
		markActiveLocals(true, false)

	case OpCallFn:
		argBase := inst.A()
		fnID := int(inst.B())
		if fnID < len(prog.Functions) {
			nParams := int(prog.Functions[fnID].NumParams)
			for i := 0; i < nParams; i++ {
				emitRead(argBase + uint16(i))
			}
		}
		rawC := inst.C()
		aux := inst.Aux()
		if !(rawC == NoReg && aux == MultiBufRetCount) {
			rc := int(aux & 0x0f)
			for i := 0; i < rc; i++ {
				emitWrite(rawC + uint16(i))
			}
		}
		// OpCallFn slides the callee frame to argBase and popSingleFrame clears
		// [argBase, max(regHigh, argBase+callee.MaxRegs)) to KindUnbound.
		for r := uint32(argBase); r < uint32(proto.MaxRegs); r++ {
			emitWrite(uint16(r))
		}

	case OpReturn:
		retBase := inst.A()
		nRet := int(inst.B())
		for i := 0; i < nRet; i++ {
			emitRead(retBase + uint16(i))
		}

	case OpMultiUnpack:
		dstBase := inst.A()
		cnt := int(inst.B())
		for i := 0; i < cnt; i++ {
			emitWrite(dstBase + uint16(i))
		}

	case OpDebugHook:
		// Debug instrumentation does not read or write VM registers.
	}
}

func instLivenessReadsWrites(
	prog *Program,
	proto *FunctionProto,
	pc uint32,
	inst Inst,
	isTop bool,
	emitRead func(uint16),
	emitWrite func(uint16),
) {
	op := inst.Op()
	// OpForIterNxt / OpForIterNxtKV only write B (and B+1) along the fallthrough
	// edge, never along the exit jump edge; kill them edge-sensitively on the fallthrough edge.
	if op == OpForIterNxt || op == OpForIterNxtKV {
		return
	}
	if op == OpCallFn {
		// For backward liveness (must-kill set), OpCallFn only guarantees wiping
		// [argBase, argBase+callee.MaxRegs); registers past that depend on dynamic regHigh.
		argBase := inst.A()
		var calleeMax uint32
		if fnID := int(inst.B()); fnID < len(prog.Functions) {
			calleeProto := &prog.Functions[fnID]
			calleeMax = uint32(calleeProto.MaxRegs)
			for i := 0; i < int(calleeProto.NumParams); i++ {
				emitRead(argBase + uint16(i))
			}
		}
		rawC := inst.C()
		aux := inst.Aux()
		if !(rawC == NoReg && aux == MultiBufRetCount) {
			rc := int(aux & 0x0f)
			for i := 0; i < rc; i++ {
				emitWrite(rawC + uint16(i))
			}
		}
		wipeEnd := uint32(argBase) + calleeMax
		if wipeEnd > uint32(proto.MaxRegs) {
			wipeEnd = uint32(proto.MaxRegs)
		}
		for r := uint32(argBase); r < wipeEnd; r++ {
			emitWrite(uint16(r))
		}
		return
	}
	instReadsWrites(prog, proto, pc, inst, isTop, emitRead, emitWrite)
}

type liveBlock struct {
	startRel int32
	endRel   int32
	jumpSucc int32
	fallSucc int32
}

func findLiveBlock(blocks []liveBlock, rel int32) int32 {
	lo, hi := 0, len(blocks)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if blocks[mid].startRel <= rel {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	b := lo - 1
	if b >= 0 && rel >= blocks[b].startRel && rel < blocks[b].endRel {
		return int32(b)
	}
	return -1
}

// computeFuncBlockLiveness computes backward register liveness at basic-block
// granularity, returning the ordered basic blocks and their liveOut bitsets.
// Memory scales with O(numBlocks * numWords) rather than O(fnLen * numWords).
func computeFuncBlockLiveness(prog *Program, fnIdx int, targets []bool) ([]liveBlock, []regBitset, int, bool) {
	var sc optLivenessScratch
	blocks, slab, numWords, ok := computeFuncBlockLivenessFlat(prog, fnIdx, targets, &sc)
	if !ok {
		return nil, nil, 0, false
	}
	numBlocks := len(blocks)
	blkLiveOut := make([]regBitset, numBlocks)
	stride := 4 * numWords
	for b := 0; b < numBlocks; b++ {
		outOff := b*stride + 3*numWords
		blkLiveOut[b] = regBitset{words: slab[outOff : outOff+numWords]}
	}
	return blocks, blkLiveOut, numWords, true
}

// computeFuncBlockLivenessFlat computes backward register liveness into a flat
// pooled slab with layout per block b:
//
//	[b*4*numWords .. +numWords)         = blkUse[b]
//	[b*4*numWords+numWords .. +2*W)     = blkDef[b]
//	[b*4*numWords+2*numWords .. +3*W)   = blkLiveIn[b]
//	[b*4*numWords+3*numWords .. +4*W)   = blkLiveOut[b]
func computeFuncBlockLivenessFlat(prog *Program, fnIdx int, targets []bool, sc *optLivenessScratch) ([]liveBlock, []uint64, int, bool) {
	fnStart, fnEnd := funcBodyBounds(prog, fnIdx)
	fnLen := int(fnEnd - fnStart)
	if fnLen <= 0 {
		return nil, nil, 0, false
	}
	proto := &prog.Functions[fnIdx]
	isTop := fnIdx == 0
	numWords := (int(proto.MaxRegs) + 64) / 64
	if numWords < 1 {
		numWords = 1
	}

	code := prog.Code
	// Partition [fnStart, fnEnd) into basic blocks, reusing sc.blocks.
	blocks := sc.blocks[:0]
	if cap(blocks) < 32 {
		initBlocks := fnLen
		if initBlocks > 32 {
			initBlocks = 32
		}
		blocks = make([]liveBlock, 0, initBlocks)
	}
	blkStart := int32(0)
	for rel := 0; rel < fnLen; rel++ {
		if rel > int(blkStart) && targets[fnStart+uint32(rel)] {
			blocks = append(blocks, liveBlock{startRel: blkStart, endRel: int32(rel), jumpSucc: -1, fallSucc: -1})
			blkStart = int32(rel)
		}
		op := code[fnStart+uint32(rel)].Op()
		if instHasJumpTarget(op) || instIsUnconditionalTerminator(op) {
			blocks = append(blocks, liveBlock{startRel: blkStart, endRel: int32(rel + 1), jumpSucc: -1, fallSucc: -1})
			blkStart = int32(rel + 1)
		}
	}
	if int(blkStart) < fnLen {
		blocks = append(blocks, liveBlock{startRel: blkStart, endRel: int32(fnLen), jumpSucc: -1, fallSucc: -1})
	}
	sc.blocks = blocks
	numBlocks := len(blocks)
	if numBlocks == 0 {
		return nil, nil, 0, false
	}

	// Enforce explicit 2 MiB memory budget (matching SSA's dense interference cap)
	// so pathological multi-block functions skip backward liveness instead of OOMing.
	estBytes := int64(numBlocks) * (4*int64(numWords)*8 + 4*24)
	if estBytes > maxOptDataflowBytes {
		return nil, nil, 0, false
	}

	for b := 0; b < numBlocks; b++ {
		lastInst := code[fnStart+uint32(blocks[b].endRel-1)]
		lastOp := lastInst.Op()
		if !instIsUnconditionalTerminator(lastOp) && b+1 < numBlocks {
			blocks[b].fallSucc = int32(b + 1)
		}
		if instHasJumpTarget(lastOp) {
			t := int32(lastInst.C()) - int32(fnStart)
			if t >= 0 && int(t) < fnLen {
				blocks[b].jumpSucc = findLiveBlock(blocks, t)
			}
		}
	}

	needWords := (4*numBlocks + 2) * numWords
	var slab []uint64
	if cap(sc.slab) >= needWords {
		slab = sc.slab[:needWords]
		for i := range slab {
			slab[i] = 0
		}
	} else {
		slab = make([]uint64, needWords)
		sc.slab = slab
	}
	stride := 4 * numWords
	stepUse := regBitset{words: slab[4*numBlocks*numWords : (4*numBlocks+1)*numWords]}
	stepDef := regBitset{words: slab[(4*numBlocks+1)*numWords : (4*numBlocks+2)*numWords]}

	for b := 0; b < numBlocks; b++ {
		base := b * stride
		useW := slab[base : base+numWords]
		defW := slab[base+numWords : base+2*numWords]
		for rel := int(blocks[b].startRel); rel < int(blocks[b].endRel); rel++ {
			for w := 0; w < numWords; w++ {
				stepUse.words[w] = 0
				stepDef.words[w] = 0
			}
			pc := fnStart + uint32(rel)
			instLivenessReadsWrites(prog, proto, pc, code[pc], isTop,
				func(r uint16) { stepUse.set(r) },
				func(w uint16) { stepDef.set(w) },
			)
			for w := 0; w < numWords; w++ {
				useW[w] |= stepUse.words[w] &^ defW[w]
				defW[w] |= stepDef.words[w]
			}
		}
	}

	changed := true
	for changed {
		changed = false
		for b := numBlocks - 1; b >= 0; b-- {
			blk := &blocks[b]
			lastInst := code[fnStart+uint32(blk.endRel-1)]
			lastOp := lastInst.Op()
			base := b * stride
			useW := slab[base : base+numWords]
			defW := slab[base+numWords : base+2*numWords]
			inW := slab[base+2*numWords : base+3*numWords]
			outW := slab[base+3*numWords : base+4*numWords]

			var fallInW, jumpInW []uint64
			if blk.fallSucc >= 0 {
				fb := int(blk.fallSucc)*stride + 2*numWords
				fallInW = slab[fb : fb+numWords]
			}
			if blk.jumpSucc >= 0 {
				jb := int(blk.jumpSucc)*stride + 2*numWords
				jumpInW = slab[jb : jb+numWords]
			}

			for w := 0; w < numWords; w++ {
				var newOut uint64
				if fallInW != nil {
					fallW := fallInW[w]
					if lastOp == OpForIterNxt || lastOp == OpForIterNxtKV {
						regB := lastInst.B()
						if int(regB)>>6 == w {
							fallW &^= uint64(1) << (regB & 63)
						}
						if lastOp == OpForIterNxtKV && int(regB+1)>>6 == w {
							fallW &^= uint64(1) << ((regB + 1) & 63)
						}
					}
					newOut |= fallW
				}
				if jumpInW != nil {
					newOut |= jumpInW[w]
				}
				if newOut != outW[w] {
					outW[w] = newOut
					changed = true
				}
				newIn := useW[w] | (outW[w] &^ defW[w])
				if newIn != inW[w] {
					inW[w] = newIn
					changed = true
				}
			}
		}
	}

	return blocks, slab, numWords, true
}

func rewriteInstReads(inst Inst, copyOf map[uint16]uint16) (Inst, bool) {
	if len(copyOf) == 0 {
		return inst, false
	}
	sub := func(r uint16) (uint16, bool) {
		rep, ok := copyOf[r]
		return rep, ok && rep != r
	}
	changed := false
	switch inst.Op() {
	case OpMove, OpAddIntImm, OpMulIntImm, OpModIntImm,
		OpNeg, OpPos, OpNot, OpInConstList, OpInConstSet, OpForIterNew:
		if rep, ok := sub(inst.B()); ok {
			inst = setInstB(inst, rep)
			changed = true
		}
	case OpAdd, OpSub, OpMul, OpAddInt, OpSubInt, OpMulInt, OpAddFloat, OpSubFloat, OpMulFloat,
		OpDiv, OpMod,
		OpEq, OpNeq, OpLt, OpLte, OpGt, OpGte, OpIn, OpIndexGet:
		if rep, ok := sub(inst.B()); ok {
			inst = setInstB(inst, rep)
			changed = true
		}
		if rep, ok := sub(inst.C()); ok {
			inst = inst.SetC(rep)
			changed = true
		}
	case OpCmpLtJumpFalse, OpCmpLteJumpFalse, OpCmpGtJumpFalse,
		OpCmpGteJumpFalse, OpCmpEqJumpFalse, OpCmpNeqJumpFalse,
		OpCmpLtIntJumpFalse, OpCmpLteIntJumpFalse, OpCmpGtIntJumpFalse,
		OpCmpGteIntJumpFalse, OpCmpEqIntJumpFalse, OpCmpNeqIntJumpFalse:
		if rep, ok := sub(inst.A()); ok {
			inst = setInstA(inst, rep)
			changed = true
		}
		if rep, ok := sub(inst.B()); ok {
			inst = setInstB(inst, rep)
			changed = true
		}
	case OpCmpIntImmJumpFalse, OpJumpIfFalse, OpJumpIfTrue,
		OpJumpIfBoolFalse, OpJumpIfBoolTrue, OpRequireBool,
		OpJumpIfUnbound, OpJumpIfNotNil, OpCheckType, OpMultiPush:
		if rep, ok := sub(inst.A()); ok {
			inst = setInstA(inst, rep)
			changed = true
		}
	case OpIndexSet:
		if rep, ok := sub(inst.A()); ok {
			inst = setInstA(inst, rep)
			changed = true
		}
		if rep, ok := sub(inst.B()); ok {
			inst = setInstB(inst, rep)
			changed = true
		}
		if rep, ok := sub(inst.C()); ok {
			inst = inst.SetC(rep)
			changed = true
		}
	case OpReturn:
		// Single-value return can safely propagate a copy source.
		if inst.B() == 1 {
			if rep, ok := sub(inst.A()); ok {
				inst = setInstA(inst, rep)
				changed = true
			}
		}
	}
	return inst, changed
}

func peepholeAndCopyProp(prog *Program) bool {
	changed := false
	code := prog.Code
	sc := acquireOptLivenessScratch()
	defer releaseOptLivenessScratch(sc)
	sc.targets = computeJumpTargetsInto(prog, sc.targets)
	targets := sc.targets

	for fnIdx := range prog.Functions {
		fnStart, fnEnd := funcBodyBounds(prog, fnIdx)
		if fnStart >= fnEnd {
			continue
		}
		proto := &prog.Functions[fnIdx]
		isTop := fnIdx == 0

		// Step 1: Basic-block forward copy propagation (`OpMove rTmp, rSrc`).
		copyOf := make(map[uint16]uint16)
		clearCopies := func() {
			for k := range copyOf {
				delete(copyOf, k)
			}
		}
		invalidateReg := func(w uint16) {
			delete(copyOf, w)
			for k, v := range copyOf {
				if v == w {
					delete(copyOf, k)
				}
			}
		}

		for pc := fnStart; pc < fnEnd; pc++ {
			if targets[pc] {
				clearCopies()
			}
			inst := code[pc]
			op := inst.Op()
			if op == OpNop {
				continue
			}

			if rewritten, ok := rewriteInstReads(inst, copyOf); ok {
				code[pc] = rewritten
				inst = rewritten
				changed = true
			}

			if op == OpMove {
				dst, src := inst.A(), inst.B()
				if dst == src {
					code[pc] = EncodeABC(OpNop, 0, 0, 0, 0)
					changed = true
					continue
				}
				invalidateReg(dst)
				if root, ok := copyOf[src]; ok {
					src = root
				}
				if dst != src {
					copyOf[dst] = src
				}
				continue
			}

			if op == OpCallBuiltin || op == OpCallRawBuiltin || op == OpCallFn || op == OpCallRef ||
				instHasJumpTarget(op) || instIsUnconditionalTerminator(op) {
				clearCopies()
				continue
			}
			instReadsWrites(prog, proto, pc, inst, isTop, nil, invalidateReg)
		}
	}

	if fuseAdjacentMovesWithScratch(prog, targets, sc) {
		changed = true
	}
	return changed
}

func fuseAdjacentMoves(prog *Program) bool {
	sc := acquireOptLivenessScratch()
	defer releaseOptLivenessScratch(sc)
	sc.targets = computeJumpTargetsInto(prog, sc.targets)
	return fuseAdjacentMovesWithScratch(prog, sc.targets, sc)
}

func fuseAdjacentMovesWithTargets(prog *Program, targets []bool) bool {
	sc := acquireOptLivenessScratch()
	defer releaseOptLivenessScratch(sc)
	return fuseAdjacentMovesWithScratch(prog, targets, sc)
}

func fuseAdjacentMovesWithScratch(prog *Program, targets []bool, sc *optLivenessScratch) bool {
	changed := false
	code := prog.Code

	for fnIdx := range prog.Functions {
		fnStart, fnEnd := funcBodyBounds(prog, fnIdx)
		if fnStart >= fnEnd {
			continue
		}
		proto := &prog.Functions[fnIdx]
		isTop := fnIdx == 0
		blocks, slab, numWords, ok := computeFuncBlockLivenessFlat(prog, fnIdx, targets, sc)
		if !ok {
			continue
		}

		// Reusable 4*numWords scratch for backward per-block liveness sweep:
		// live holds liveOut[rel], nextLive holds liveOut[rel+1] within the block.
		needStep := 4 * numWords
		var scratch []uint64
		if cap(sc.stepScratch) >= needStep {
			scratch = sc.stepScratch[:needStep]
		} else {
			scratch = make([]uint64, needStep)
			sc.stepScratch = scratch
		}
		live := regBitset{words: scratch[:numWords]}
		nextLive := regBitset{words: scratch[numWords : 2*numWords]}
		stepUse := regBitset{words: scratch[2*numWords : 3*numWords]}
		stepDef := regBitset{words: scratch[3*numWords : 4*numWords]}

		stepBackward := func(pc uint32, inst Inst) {
			for w := 0; w < numWords; w++ {
				stepUse.words[w] = 0
				stepDef.words[w] = 0
			}
			instLivenessReadsWrites(prog, proto, pc, inst, isTop,
				func(r uint16) { stepUse.set(r) },
				func(w uint16) { stepDef.set(w) },
			)
			for w := 0; w < numWords; w++ {
				live.words[w] = stepUse.words[w] | (live.words[w] &^ stepDef.words[w])
			}
		}

		stride := 4 * numWords
		for b := range blocks {
			startRel := int(blocks[b].startRel)
			endRel := int(blocks[b].endRel)
			outOff := b*stride + 3*numWords
			copy(live.words, slab[outOff:outOff+numWords])

			for rel := endRel - 1; rel >= startRel; rel-- {
				pc := fnStart + uint32(rel)
				inst := code[pc]
				op := inst.Op()
				if op == OpNop {
					copy(nextLive.words, live.words)
					continue
				}
				if op == OpMove && inst.A() == inst.B() {
					code[pc] = EncodeABC(OpNop, 0, 0, 0, 0)
					changed = true
					copy(nextLive.words, live.words)
					continue
				}

				// Eliminate redundant OpRequireBool right after an instruction guaranteed to write KindBool.
				if rel+1 < endRel && code[pc+1].Op() == OpRequireBool &&
					instAlwaysWritesBoolA(op) && code[pc+1].A() == inst.A() {
					code[pc+1] = EncodeABC(OpNop, 0, 0, 0, 0)
					changed = true
					// pc+1 became OpNop, so liveOut[pc] is now liveOut[pc+1] (nextLive).
					copy(live.words, nextLive.words)
				}

				// Adjacent fusion: `inst rTmp, ...; OpMove rDst, rTmp` -> `inst rDst, ...`
				if rel+1 < endRel && code[pc+1].Op() == OpMove {
					dstIsA, dstIsC := instCanFuseMove(op)
					if dstIsA || dstIsC {
						rTmp := inst.A()
						if dstIsC {
							rTmp = inst.C()
						}
						moveInst := code[pc+1]
						rDst := moveInst.A()
						if moveInst.B() == rTmp &&
							!nextLive.has(rTmp) &&
							!isProtectedLocalReg(proto, pc+1, rTmp, isTop) {
							if op == OpMove && rDst == inst.B() {
								code[pc] = EncodeABC(OpNop, 0, 0, 0, 0)
								code[pc+1] = EncodeABC(OpNop, 0, 0, 0, 0)
								changed = true
								copy(live.words, nextLive.words)
								continue
							}
							if dstIsA {
								inst = setInstA(inst, rDst)
							} else {
								inst = inst.SetC(rDst)
							}
							code[pc] = inst
							code[pc+1] = EncodeABC(OpNop, 0, 0, 0, 0)
							changed = true
							// pc+1 became OpNop, so liveOut of the fused inst is nextLive.
							copy(live.words, nextLive.words)
							stepBackward(pc, inst)
							continue
						}
					}
				}

				// Dead pure temporary write elimination.
				if dst, ok := instIsPureTempWrite(inst); ok {
					if !live.has(dst) && !isProtectedLocalReg(proto, pc, dst, isTop) {
						code[pc] = EncodeABC(OpNop, 0, 0, 0, 0)
						changed = true
						copy(nextLive.words, live.words)
						continue
					}
				}

				copy(nextLive.words, live.words)
				stepBackward(pc, inst)
			}
		}
	}

	return changed
}

// compactReachable runs CFG reachability DCE from every FunctionProto.StartPC,
// removes dead instructions and OpNop placeholders, and remaps all jump targets,
// Positions, FunctionProto.StartPC, Locals, and Scopes accurately.
func compactReachable(prog *Program) bool {
	code := prog.Code
	n := len(code)
	if n == 0 {
		return false
	}

	const (
		flagReachable byte = 1 << iota
		flagKeep
	)

	flags := make([]byte, n)
	var stackBuf [64]uint32
	stack := stackBuf[:0]
	push := func(pc uint32) {
		if int(pc) < n && flags[pc]&flagReachable == 0 {
			flags[pc] |= flagReachable
			stack = append(stack, pc)
		}
	}

	for i := range prog.Functions {
		push(prog.Functions[i].StartPC)
		for _, ep := range prog.Functions[i].DefaultEntryPCs {
			push(ep)
		}
	}

	for len(stack) > 0 {
		pc := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for {
			inst := code[pc]
			op := inst.Op()
			if instHasJumpTarget(op) {
				push(uint32(inst.C()))
			}
			if instIsUnconditionalTerminator(op) {
				break
			}
			pc++
			if int(pc) >= n || flags[pc]&flagReachable != 0 {
				break
			}
			flags[pc] |= flagReachable
		}
	}

	keptCount := 0
	for i := 0; i < n; i++ {
		if flags[i]&flagReachable != 0 && code[i].Op() != OpNop {
			flags[i] |= flagKeep
			keptCount++
		}
	}

	// Ensure no function body collapses to zero instructions.
	for fnIdx := range prog.Functions {
		fnStart, fnEnd := funcBodyBounds(prog, fnIdx)
		hasAny := false
		for pc := fnStart; pc < fnEnd; pc++ {
			if flags[pc]&flagKeep != 0 {
				hasAny = true
				break
			}
		}
		if !hasAny && int(fnStart) < n {
			flags[fnStart] |= flagKeep
			keptCount++
		}
	}

	if keptCount == n {
		return false
	}

	pcMap := make([]uint32, n+1)
	var nextPC uint32
	for i := 0; i < n; i++ {
		pcMap[i] = nextPC
		if flags[i]&flagKeep != 0 {
			nextPC++
		}
	}
	pcMap[n] = nextPC

	// Compact Code and Positions in-place: w <= i always holds since we only drop instructions.
	positions := prog.Positions
	posLen := len(positions)
	w := 0
	for i := 0; i < n; i++ {
		if flags[i]&flagKeep == 0 {
			continue
		}
		inst := code[i]
		if instHasJumpTarget(inst.Op()) {
			inst = inst.SetC(uint16(pcMap[inst.C()]))
		}
		code[w] = inst
		if w < posLen {
			if i < posLen {
				positions[w] = positions[i]
			} else {
				positions[w] = token.InvalidLnColPos
			}
		}
		w++
	}
	prog.Code = code[:w]
	if posLen >= w {
		prog.Positions = positions[:w]
	} else {
		newPos := make([]token.LnColPos, w)
		copy(newPos, positions[:posLen])
		for i := posLen; i < w; i++ {
			newPos[i] = token.InvalidLnColPos
		}
		prog.Positions = newPos
	}

	remapFunctionsMetadata(prog, pcMap)
	return true
}

func remapFunctionsMetadata(prog *Program, pcMap []uint32) {
	maxIdx := uint32(len(pcMap) - 1)
	clampMap := func(pc uint32) uint32 {
		if pc > maxIdx {
			pc = maxIdx
		}
		return pcMap[pc]
	}

	for i := range prog.Functions {
		fn := &prog.Functions[i]
		fn.StartPC = clampMap(fn.StartPC)
		for j := range fn.DefaultEntryPCs {
			fn.DefaultEntryPCs[j] = clampMap(fn.DefaultEntryPCs[j])
		}

		if len(fn.Locals) > 0 {
			w := 0
			for j := range fn.Locals {
				d := fn.Locals[j]
				d.StartPC = clampMap(d.StartPC)
				d.EndPC = clampMap(d.EndPC)
				if d.StartPC < d.EndPC {
					fn.Locals[w] = d
					w++
				}
			}
			for j := w; j < len(fn.Locals); j++ {
				fn.Locals[j] = LocalVarDesc{}
			}
			fn.Locals = fn.Locals[:w]
		}

		if len(fn.Scopes) > 0 {
			w := 0
			for j := range fn.Scopes {
				sc := fn.Scopes[j]
				sc.StartPC = clampMap(sc.StartPC)
				sc.EndPC = clampMap(sc.EndPC)
				if sc.StartPC < sc.EndPC {
					fn.Scopes[w] = sc
					w++
				}
			}
			fn.Scopes = fn.Scopes[:w]
		}
	}
}

// ---- Small Non-Recursive Leaf Wave-1 `fn` Auto-Inlining ----

type inlineCandidate struct {
	eligible        bool
	startPC         uint32
	endPC           uint32
	clearSlots      []uint16 // non-param slots checked for unbound, must reset on entry
	retCounts       []int    // all OpReturn nRet values in callee body
	sliceOpCount    int
	paramDirectBind []bool // true when param p is never written or read via contiguous range
}

func instCanInline(op OpCode) bool {
	switch op {
	case OpNop, OpJump, OpCheckFuel, OpReturn,
		OpLoadConst, OpLoadIntImm, OpLoadNil, OpLoadBool, OpLoadUnbound,
		OpRequireBound, OpJumpIfFalse, OpJumpIfTrue, OpJumpIfBoolFalse,
		OpJumpIfBoolTrue, OpRequireBool, OpJumpIfUnbound, OpJumpIfNotNil,
		OpCheckType, OpCmpIntImmJumpFalse,
		OpMove, OpAddIntImm, OpMulIntImm, OpModIntImm,
		OpNeg, OpPos, OpNot, OpInConstList, OpInConstSet,
		OpCmpLtJumpFalse, OpCmpLteJumpFalse, OpCmpGtJumpFalse,
		OpCmpGteJumpFalse, OpCmpEqJumpFalse, OpCmpNeqJumpFalse,
		OpCmpLtIntJumpFalse, OpCmpLteIntJumpFalse, OpCmpGtIntJumpFalse,
		OpCmpGteIntJumpFalse, OpCmpEqIntJumpFalse, OpCmpNeqIntJumpFalse,
		OpForLoopInt,
		OpAdd, OpSub, OpMul, OpAddInt, OpSubInt, OpMulInt, OpAddFloat, OpSubFloat, OpMulFloat,
		OpDiv, OpMod,
		OpEq, OpNeq, OpLt, OpLte, OpGt, OpGte, OpIn,
		OpIndexGet, OpIndexSet,
		OpNewList, OpNewMap, OpNewMapShape, OpLoadConstMap, OpConcatN, OpSlice:
		return true
	default:
		return false
	}
}

func analyzeInlineCandidates(prog *Program) ([]inlineCandidate, bool) {
	cands := make([]inlineCandidate, len(prog.Functions))
	anyEligible := false

	for fnID := 1; fnID < len(prog.Functions); fnID++ {
		fnStart, fnEnd := funcBodyBounds(prog, fnID)
		proto := &prog.Functions[fnID]
		bodyLen := int(fnEnd - fnStart)
		if bodyLen <= 0 || bodyLen > maxInlineInsts || proto.NumIters > 0 {
			continue
		}

		ok := true
		var clearSeen map[uint16]bool
		var clearSlots []uint16
		var retCounts []int
		sliceOps := 0
		paramDirect := make([]bool, proto.NumParams)
		for i := range paramDirect {
			paramDirect[i] = true
		}

		markRangeNonDirect := func(base uint16, count int) {
			for j := 0; j < count; j++ {
				r := base + uint16(j)
				if int(r) < len(paramDirect) {
					paramDirect[r] = false
				}
			}
		}
		recordClearSlot := func(r uint16) {
			if r != NoReg && r >= proto.NumParams {
				if clearSeen == nil {
					clearSeen = make(map[uint16]bool)
				}
				if !clearSeen[r] {
					clearSeen[r] = true
					clearSlots = append(clearSlots, r)
				}
			}
		}

		for pc := fnStart; pc < fnEnd; pc++ {
			inst := prog.Code[pc]
			op := inst.Op()
			if !instCanInline(op) {
				ok = false
				break
			}
			switch op {
			case OpSlice:
				sliceOps++
			case OpReturn:
				nRet := int(inst.B())
				retCounts = append(retCounts, nRet)
				if nRet > 1 {
					markRangeNonDirect(inst.A(), nRet)
				}
			case OpNewList, OpConcatN:
				markRangeNonDirect(inst.C(), int(inst.B()))
			case OpNewMap:
				markRangeNonDirect(inst.C(), int(inst.B())*2)
			case OpNewMapShape:
				shapeID := int(inst.B())
				if shapeID < len(prog.MapShapes) {
					markRangeNonDirect(inst.C(), len(prog.MapShapes[shapeID].Keys))
				}
			case OpRequireBound, OpJumpIfUnbound:
				recordClearSlot(inst.A())
			}
			// Any param written inside callee cannot be direct-bound to caller arg reg.
			instReadsWrites(prog, proto, pc, inst, false, nil, func(w uint16) {
				if int(w) < len(paramDirect) {
					paramDirect[w] = false
				}
			})
		}

		if ok {
			cands[fnID] = inlineCandidate{
				eligible:        true,
				startPC:         fnStart,
				endPC:           fnEnd,
				clearSlots:      clearSlots,
				retCounts:       retCounts,
				sliceOpCount:    sliceOps,
				paramDirectBind: paramDirect,
			}
			anyEligible = true
		}
	}
	return cands, anyEligible
}

func canInlineAtCallSite(prog *Program, cand *inlineCandidate, rawC uint16, aux uint8) bool {
	if prog.Profile != ProfileArbiterV2 {
		return true
	}
	isMultiBuf := rawC == NoReg && aux == MultiBufRetCount
	if isMultiBuf {
		for _, nRet := range cand.retCounts {
			if nRet == 0 {
				return false
			}
		}
		return true
	}
	retCount := int(aux & 0x0f)
	if retCount == 0 {
		return true
	}
	for _, nRet := range cand.retCounts {
		if nRet == 0 {
			return false
		}
		if retCount == 1 && nRet > 1 {
			return false
		}
		if retCount > 1 && nRet != retCount {
			return false
		}
	}
	return true
}

func mapInstRegs(inst Inst, mapReg func(uint16) uint16, off uint16, sliceSpecs *[]SliceSpec) (Inst, bool) {
	switch inst.Op() {
	case OpNop, OpJump, OpCheckFuel:
		return inst, true

	case OpLoadConst, OpLoadIntImm, OpLoadNil, OpLoadBool, OpLoadUnbound, OpLoadConstMap,
		OpRequireBound, OpJumpIfFalse, OpJumpIfTrue, OpJumpIfBoolFalse,
		OpJumpIfBoolTrue, OpRequireBool, OpJumpIfUnbound, OpJumpIfNotNil,
		OpCheckType, OpCmpIntImmJumpFalse:
		return setInstA(inst, mapReg(inst.A())), true

	case OpMove, OpAddIntImm, OpMulIntImm, OpModIntImm,
		OpNeg, OpPos, OpNot, OpInConstList, OpInConstSet,
		OpCmpLtJumpFalse, OpCmpLteJumpFalse, OpCmpGtJumpFalse,
		OpCmpGteJumpFalse, OpCmpEqJumpFalse, OpCmpNeqJumpFalse,
		OpCmpLtIntJumpFalse, OpCmpLteIntJumpFalse, OpCmpGtIntJumpFalse,
		OpCmpGteIntJumpFalse, OpCmpEqIntJumpFalse, OpCmpNeqIntJumpFalse,
		OpForLoopInt:
		return setInstB(setInstA(inst, mapReg(inst.A())), mapReg(inst.B())), true

	case OpLoadVarOrInput:
		if inst.A() != NoReg {
			inst = setInstA(inst, mapReg(inst.A()))
		}
		return inst.SetC(mapReg(inst.C())), true

	case OpAdd, OpSub, OpMul, OpAddInt, OpSubInt, OpMulInt, OpAddFloat, OpSubFloat, OpMulFloat,
		OpDiv, OpMod,
		OpEq, OpNeq, OpLt, OpLte, OpGt, OpGte, OpIn,
		OpIndexGet, OpIndexSet:
		return setInstB(setInstA(inst, mapReg(inst.A())), mapReg(inst.B())).SetC(mapReg(inst.C())), true

	case OpNewList, OpNewMap, OpNewMapShape, OpConcatN:
		return setInstA(inst, mapReg(inst.A())).SetC(inst.C() + off), true

	case OpSlice:
		specIdx := int(inst.C())
		if specIdx >= len(*sliceSpecs) || len(*sliceSpecs) > math.MaxUint16 {
			return 0, false
		}
		sp := (*sliceSpecs)[specIdx]
		if sp.StartReg != NoReg {
			sp.StartReg = mapReg(sp.StartReg)
		}
		if sp.EndReg != NoReg {
			sp.EndReg = mapReg(sp.EndReg)
		}
		if sp.StepReg != NoReg {
			sp.StepReg = mapReg(sp.StepReg)
		}
		newID := uint16(len(*sliceSpecs))
		*sliceSpecs = append(*sliceSpecs, sp)
		return setInstB(setInstA(inst, mapReg(inst.A())), mapReg(inst.B())).SetC(newID), true

	default:
		return 0, false
	}
}

type pendingJump struct {
	outPC     int
	oldTarget uint32
}

func inlineSmallLeafFns(prog *Program) bool {
	cands, anyEligible := analyzeInlineCandidates(prog)
	if !anyEligible {
		return false
	}

	oldCode := prog.Code
	oldPos := prog.Positions
	n := len(oldCode)
	pcMap := make([]uint32, n+1)
	newCode := make([]Inst, 0, n+64)
	newPos := make([]token.LnColPos, 0, n+64)
	callerJumps := make([]pendingJump, 0, 32)
	inlinedAny := false
	totalGrowth := 0

	emitNew := func(inst Inst, pos token.LnColPos) int {
		idx := len(newCode)
		newCode = append(newCode, inst)
		newPos = append(newPos, pos)
		return idx
	}

	for fnIdx := range prog.Functions {
		fnStart, fnEnd := funcCodeBounds(prog, fnIdx)
		_, bodyEnd := funcBodyBounds(prog, fnIdx)
		caller := &prog.Functions[fnIdx]

		for pc := fnStart; pc < fnEnd; pc++ {
			pcMap[pc] = uint32(len(newCode))
			inst := oldCode[pc]
			pos := token.InvalidLnColPos
			if int(pc) < len(oldPos) {
				pos = oldPos[pc]
			}

			if pc < bodyEnd && inst.Op() == OpCallFn {
				calleeID := int(inst.B())
				if calleeID > 0 && calleeID < len(cands) && calleeID != fnIdx && cands[calleeID].eligible {
					cand := &cands[calleeID]
					callee := &prog.Functions[calleeID]
					rawC := inst.C()
					aux := inst.Aux()
					isMultiBuf := rawC == NoReg && aux == MultiBufRetCount
					extraRegs := callee.MaxRegs
					if isMultiBuf && extraRegs == 0 {
						extraRegs = 1
					}
					bodyLen := int(cand.endPC - cand.startPC)
					estExpand := 1 + int(callee.NumParams) + len(cand.clearSlots) + bodyLen*2 + 4

					if canInlineAtCallSite(prog, cand, rawC, aux) &&
						int(caller.MaxRegs)+int(extraRegs) <= maxInlineCallerRegs &&
						int(caller.MaxRegs)+int(extraRegs) < int(NoReg) &&
						totalGrowth+estExpand <= maxInlineCodeGrowth &&
						len(newCode)+estExpand+(n-int(pc)) <= maxCodeLen &&
						len(prog.SliceSpecs)+cand.sliceOpCount <= maxCodeLen {

						baseOff := caller.MaxRegs
						caller.MaxRegs += extraRegs
						startOut := len(newCode)
						savedSliceSpecs := len(prog.SliceSpecs)

						// Preserve exact Fuel / Signal / MaxCallDepth behavior of OpCallFn
						// (A=1 encodes +1 logical call depth for MaxCallDepth enforcement).
						emitNew(EncodeABC(OpCheckFuel, 1, 0, 0, 0), pos)

						// Bind read-only parameters directly to caller arg registers (when disjoint
						// from return slots), copying only mutated/contiguous-range parameters.
						argBase := inst.A()
						retCount := int(aux & 0x0f)
						paramMap := make([]uint16, callee.NumParams)
						for p := uint16(0); p < callee.NumParams; p++ {
							argReg := argBase + p
							overlapsRet := !isMultiBuf && retCount > 0 && argReg >= rawC && int(argReg) < int(rawC)+retCount
							if int(p) < len(cand.paramDirectBind) && cand.paramDirectBind[p] && !overlapsRet {
								paramMap[p] = argReg
							} else {
								paramMap[p] = baseOff + p
								emitNew(EncodeABC(OpMove, baseOff+p, argReg, 0, 0), pos)
							}
						}
						mapReg := func(r uint16) uint16 {
							if int(r) < len(paramMap) {
								return paramMap[r]
							}
							return baseOff + r
						}

						// Reset any callee local slots that may be probed for KindUnbound.
						for _, slot := range cand.clearSlots {
							emitNew(EncodeABC(OpLoadUnbound, baseOff+slot, 0, 0, 0), pos)
						}

						calleeMap := make([]uint32, bodyLen+1)
						internalJumps := make([]pendingJump, 0, 4)
						exitJumps := make([]int, 0, 4)

						for k := 0; k < bodyLen; k++ {
							calleeMap[k] = uint32(len(newCode))
							cPC := cand.startPC + uint32(k)
							cInst := oldCode[cPC]
							cPos := pos
							if int(cPC) < len(oldPos) {
								cPos = oldPos[cPC]
							}

							if cInst.Op() == OpReturn {
								nRet := int(cInst.B())
								retSrcReg := func(j int) uint16 {
									if nRet == 1 {
										return mapReg(cInst.A())
									}
									return baseOff + cInst.A() + uint16(j)
								}
								if isMultiBuf {
									if nRet > 0 {
										for j := 0; j < nRet; j++ {
											emitNew(EncodeABC(OpMultiPush, retSrcReg(j), 0, 0, 0), cPos)
										}
									} else {
										emitNew(EncodeABC(OpLoadNil, baseOff, 0, 0, 0), cPos)
										emitNew(EncodeABC(OpMultiPush, baseOff, 0, 0, 0), cPos)
									}
								} else if retCount > 0 {
									copyN := nRet
									if retCount < copyN {
										copyN = retCount
									}
									for j := 0; j < copyN; j++ {
										emitNew(EncodeABC(OpMove, rawC+uint16(j), retSrcReg(j), 0, 0), cPos)
									}
									for j := copyN; j < retCount; j++ {
										emitNew(EncodeABC(OpLoadNil, rawC+uint16(j), 0, 0, 0), cPos)
									}
								}
								if k < bodyLen-1 {
									exitJumps = append(exitJumps, emitNew(EncodeABC(OpJump, 0, 0, 0, 0), cPos))
								}
								continue
							}

							shifted, okShift := mapInstRegs(cInst, mapReg, baseOff, &prog.SliceSpecs)
							if !okShift {
								// Should never happen for analyzed candidates; abort inline of this call.
								newCode = newCode[:startOut]
								newPos = newPos[:startOut]
								prog.SliceSpecs = prog.SliceSpecs[:savedSliceSpecs]
								caller.MaxRegs = baseOff
								goto emitOriginal
							}
							outPC := emitNew(shifted, cPos)
							if instHasJumpTarget(shifted.Op()) {
								internalJumps = append(internalJumps, pendingJump{
									outPC:     outPC,
									oldTarget: uint32(cInst.C()) - cand.startPC,
								})
							}
						}

						endPC := uint32(len(newCode))
						calleeMap[bodyLen] = endPC
						for _, jp := range exitJumps {
							newCode[jp] = newCode[jp].SetC(uint16(endPC))
						}
						for _, ij := range internalJumps {
							newCode[ij.outPC] = newCode[ij.outPC].SetC(uint16(calleeMap[ij.oldTarget]))
						}

						totalGrowth += len(newCode) - startOut - 1
						inlinedAny = true
						continue
					}
				}
			}

		emitOriginal:
			outPC := emitNew(inst, pos)
			if instHasJumpTarget(inst.Op()) {
				callerJumps = append(callerJumps, pendingJump{
					outPC:     outPC,
					oldTarget: uint32(inst.C()),
				})
			}
		}
	}

	if !inlinedAny {
		return false
	}

	pcMap[n] = uint32(len(newCode))
	for _, cj := range callerJumps {
		newCode[cj.outPC] = newCode[cj.outPC].SetC(uint16(pcMap[cj.oldTarget]))
	}
	remapFunctionsMetadata(prog, pcMap)
	prog.Code = newCode
	prog.Positions = newPos
	return true
}
