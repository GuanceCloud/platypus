// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"fmt"
	"math"
	"sort"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/token"
)

const (
	maxSSAOptRounds     = 3
	maxLICMHoistPerLoop = 32
)

type ssaLattice struct {
	typ      ssaType
	hasConst bool
	val      Value
	constIdx uint16
	hasCIdx  bool
}

func constValuesIdentical(a, b Value) bool {
	if a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case KindNil, KindUnbound, KindVoid:
		return true
	case KindBool, KindInt, KindFloat:
		// Compare exact bit patterns so -0.0 != +0.0 and NaN is handled safely.
		return a.Bits == b.Bits
	case KindString:
		return a.Str == b.Str
	default:
		return false
	}
}

func meetLattice(a, b ssaLattice) ssaLattice {
	if a.typ == ssaTypeBot {
		return b
	}
	if b.typ == ssaTypeBot {
		return a
	}
	if a.typ != b.typ {
		return ssaLattice{typ: ssaTypeAny}
	}
	if a.hasConst && b.hasConst && constValuesIdentical(a.val, b.val) {
		if a.hasCIdx {
			return a
		}
		return b
	}
	return ssaLattice{typ: a.typ}
}

func latticeEqual(a, b ssaLattice) bool {
	if a.typ != b.typ || a.hasConst != b.hasConst {
		return false
	}
	if !a.hasConst {
		return true
	}
	return constValuesIdentical(a.val, b.val)
}

type ssaCFGEdge struct {
	from int32
	to   int32
}

type ssaDefLoc struct {
	blockID int32
	instIdx int // -1 for Phi or entry def
	phiIdx  int // -1 for instruction or entry def
}

// isPureNonTrappingInst reports whether inst is mathematically guaranteed to
// have zero side effects, zero memory/container dependencies, and zero chance
// of runtime error given the currently proven SSA operand types.
func (f *SSAFunc) isPureNonTrappingInst(inst *SSAInst) bool {
	if inst == nil || inst.Dead || inst.Kind != ssaInstNormal {
		return false
	}
	argTyp := func(idx int) ssaType {
		if idx >= len(inst.Args) {
			return ssaTypeAny
		}
		id := inst.Args[idx]
		if id < 0 || int(id) >= len(f.Values) {
			return ssaTypeAny
		}
		return f.Values[id].Type
	}

	switch inst.Op {
	case OpLoadIntImm, OpLoadNil, OpLoadBool, OpLoadUnbound, OpMove,
		OpAddInt, OpSubInt, OpMulInt, OpAddFloat, OpSubFloat, OpMulFloat:
		return true
	case OpLoadConst:
		// Aux != 0 carries runtime MaxStringBytes enforcement for folded concats.
		return inst.Aux == 0
	case OpAdd, OpSub, OpMul, OpLt, OpLte, OpGt, OpGte:
		// OpAdd on strings checks MaxStringBytes (may trap); non-numeric traps.
		return ssaTypeIsNumeric(argTyp(0)) && ssaTypeIsNumeric(argTyp(1))
	case OpAddIntImm, OpMulIntImm, OpNeg, OpPos:
		return ssaTypeIsNumeric(argTyp(0))
	case OpNot, OpInConstList, OpInConstSet:
		// List/Map truthiness or equality depends on mutable container contents.
		return ssaTypeIsScalar(argTyp(0))
	case OpEq, OpNeq:
		// List/Map deep equality depends on mutable container contents.
		return ssaTypeIsScalar(argTyp(0)) && ssaTypeIsScalar(argTyp(1))
	default:
		return false
	}
}

func isTrivialConstLoadOp(op OpCode) bool {
	switch op {
	case OpLoadIntImm, OpLoadConst, OpLoadNil, OpLoadBool, OpLoadUnbound:
		return true
	default:
		return false
	}
}

func isTerminatorInst(inst *SSAInst) bool {
	if inst == nil || inst.Kind != ssaInstNormal {
		return false
	}
	return instHasJumpTarget(inst.Op) || instIsUnconditionalTerminator(inst.Op)
}

func (f *SSAFunc) replaceAllUses(oldID, newID int32, includeImplicit bool) bool {
	if oldID == newID || oldID == noSSAVal || newID == noSSAVal {
		return false
	}
	changed := false
	for _, bid := range f.RPOOrder {
		blk := f.Blocks[bid]
		if blk.Dead {
			continue
		}
		for _, phi := range blk.Phis {
			if phi.Dead {
				continue
			}
			for i, a := range phi.Args {
				if a == oldID {
					phi.Args[i] = newID
					changed = true
				}
			}
		}
		for _, inst := range blk.Insts {
			if inst.Dead {
				continue
			}
			for i, a := range inst.Args {
				if a == oldID {
					inst.Args[i] = newID
					changed = true
				}
			}
			if includeImplicit {
				for i, u := range inst.ImplicitUses {
					if u == oldID {
						inst.ImplicitUses[i] = newID
						changed = true
					}
				}
			}
		}
	}
	return changed
}

// ---- Pass 1: Unified SCCP + Conservative Flow-Sensitive Type Propagation ----

type sccpResult struct {
	lat       []ssaLattice
	blockExec []bool
	edgeExec  map[ssaCFGEdge]bool
}

func (f *SSAFunc) analyzeSCCP() sccpResult {
	numVals := len(f.Values)
	numBlocks := len(f.Blocks)
	lat := make([]ssaLattice, numVals)
	blockExec := make([]bool, numBlocks)
	edgeExec := make(map[ssaCFGEdge]bool, numBlocks*2)

	// Build SSA use-def adjacency list for sparse worklist updates.
	type useSite struct {
		blockID int32
		instIdx int // >= 0 for instruction, -1 for phi
		phiIdx  int // >= 0 for phi, -1 for instruction
	}
	uses := make([][]useSite, numVals)
	for _, bid := range f.RPOOrder {
		blk := f.Blocks[bid]
		if blk.Dead {
			continue
		}
		for pi, phi := range blk.Phis {
			if phi.Dead {
				continue
			}
			for _, a := range phi.Args {
				if a >= 0 && int(a) < numVals {
					uses[a] = append(uses[a], useSite{blockID: bid, instIdx: -1, phiIdx: pi})
				}
			}
		}
		for ii, inst := range blk.Insts {
			if inst.Dead {
				continue
			}
			for _, a := range inst.Args {
				if a >= 0 && int(a) < numVals {
					uses[a] = append(uses[a], useSite{blockID: bid, instIdx: ii, phiIdx: -1})
				}
			}
		}
	}

	// Initialize entry values (params = Any, top-level uninitialized regs = Unbound,
	// non-top-level uninitialized regs = Any since OpCallFn sliding window does not zero them).
	for _, id := range f.EntryDefs {
		if id < 0 || int(id) >= numVals {
			continue
		}
		v := f.Values[id]
		if v.Kind == ssaValParam || !f.IsTopLevel {
			lat[id] = ssaLattice{typ: ssaTypeAny}
		} else {
			lat[id] = ssaLattice{
				typ:      ssaTypeUnbound,
				hasConst: true,
				val:      UnboundValue(),
			}
		}
	}

	cfgWork := make([]ssaCFGEdge, 0, numBlocks*2)
	ssaWork := make([]int32, 0, numVals)
	inSSAWork := make([]bool, numVals)

	updateVal := func(id int32, next ssaLattice) {
		if id < 0 || int(id) >= numVals {
			return
		}
		merged := meetLattice(lat[id], next)
		if !latticeEqual(lat[id], merged) {
			lat[id] = merged
			if !inSSAWork[id] {
				inSSAWork[id] = true
				ssaWork = append(ssaWork, id)
			}
		}
	}

	markEdge := func(from, to int32) {
		if to < 0 || int(to) >= numBlocks || f.Blocks[to].Dead {
			return
		}
		e := ssaCFGEdge{from: from, to: to}
		if !edgeExec[e] {
			edgeExec[e] = true
			cfgWork = append(cfgWork, e)
		}
	}

	evalPhi := func(bid int32, phi *SSAPhi) {
		if phi.Dead || phi.Def == noSSAVal {
			return
		}
		blk := f.Blocks[bid]
		res := ssaLattice{typ: ssaTypeBot}
		for i, pred := range blk.Preds {
			if !edgeExec[ssaCFGEdge{from: pred, to: bid}] {
				continue
			}
			if i < len(phi.Args) && phi.Args[i] >= 0 {
				res = meetLattice(res, lat[phi.Args[i]])
			}
		}
		updateVal(phi.Def, res)
	}

	evalInst := func(bid int32, inst *SSAInst) {
		if inst.Dead {
			return
		}
		if inst.Kind == ssaInstIterDef {
			updateVal(inst.Def, ssaLattice{typ: ssaTypeAny})
			for _, d := range inst.ExtraDefs {
				updateVal(d, ssaLattice{typ: ssaTypeAny})
			}
			return
		}
		blk := f.Blocks[bid]
		f.evalSSAInstLattice(blk, inst, lat, updateVal, markEdge)
	}

	// Seed entry block.
	if numBlocks > 0 && !f.Blocks[f.EntryID].Dead {
		blockExec[f.EntryID] = true
		entryBlk := f.Blocks[f.EntryID]
		for _, inst := range entryBlk.Insts {
			evalInst(f.EntryID, inst)
		}
		// Non-terminator fallthrough from entry block.
		if len(entryBlk.Succs) == 1 && (len(entryBlk.Insts) == 0 || !isTerminatorInst(entryBlk.Insts[len(entryBlk.Insts)-1])) {
			markEdge(f.EntryID, entryBlk.Succs[0])
		}
	}

	for len(cfgWork) > 0 || len(ssaWork) > 0 {
		for len(cfgWork) > 0 {
			edge := cfgWork[0]
			cfgWork = cfgWork[1:]
			bid := edge.to
			blk := f.Blocks[bid]
			if blk.Dead {
				continue
			}
			for _, phi := range blk.Phis {
				evalPhi(bid, phi)
			}
			if !blockExec[bid] {
				blockExec[bid] = true
				for _, inst := range blk.Insts {
					evalInst(bid, inst)
				}
				if len(blk.Succs) == 1 && (len(blk.Insts) == 0 || !isTerminatorInst(blk.Insts[len(blk.Insts)-1])) {
					markEdge(bid, blk.Succs[0])
				}
			}
		}

		for len(ssaWork) > 0 {
			vid := ssaWork[0]
			ssaWork = ssaWork[1:]
			inSSAWork[vid] = false
			for _, u := range uses[vid] {
				if !blockExec[u.blockID] {
					continue
				}
				blk := f.Blocks[u.blockID]
				if u.phiIdx >= 0 {
					evalPhi(u.blockID, blk.Phis[u.phiIdx])
				} else if u.instIdx >= 0 {
					evalInst(u.blockID, blk.Insts[u.instIdx])
				}
			}
		}
	}

	return sccpResult{
		lat:       lat,
		blockExec: blockExec,
		edgeExec:  edgeExec,
	}
}

func (f *SSAFunc) evalSSAInstLattice(
	blk *SSABlock,
	inst *SSAInst,
	lat []ssaLattice,
	updateVal func(int32, ssaLattice),
	markEdge func(int32, int32),
) {
	argLat := func(i int) ssaLattice {
		if i >= len(inst.Args) || inst.Args[i] < 0 {
			return ssaLattice{typ: ssaTypeAny}
		}
		return lat[inst.Args[i]]
	}

	switch inst.Op {
	case OpNop, OpCheckFuel, OpMultiMark, OpDebugHook, OpHalt, OpExit, OpReturn,
		OpRequireBound, OpIndexSet, OpForIterNew, OpMultiPush, OpCallRef:
		// No SSA value definitions or branches.

	case OpJump:
		if len(blk.Succs) >= 1 {
			markEdge(blk.ID, blk.Succs[0])
		}

	case OpLoadIntImm:
		updateVal(inst.Def, ssaLattice{
			typ:      ssaTypeInt,
			hasConst: true,
			val:      IntValue(int64(inst.ImmBx)),
		})

	case OpLoadBool:
		updateVal(inst.Def, ssaLattice{
			typ:      ssaTypeBool,
			hasConst: true,
			val:      BoolValue(inst.ImmB != 0),
		})

	case OpLoadNil:
		updateVal(inst.Def, ssaLattice{
			typ:      ssaTypeNil,
			hasConst: true,
			val:      NilValue(),
		})

	case OpLoadUnbound:
		updateVal(inst.Def, ssaLattice{
			typ:      ssaTypeUnbound,
			hasConst: true,
			val:      UnboundValue(),
		})

	case OpLoadConst:
		if cv, ok := f.constAt(inst.ImmB); ok {
			t := kindToSSAType(cv.Kind)
			if inst.Aux == 0 && isScalarKind(cv.Kind) {
				updateVal(inst.Def, ssaLattice{
					typ:      t,
					hasConst: true,
					val:      cv,
					constIdx: inst.ImmB,
					hasCIdx:  true,
				})
			} else {
				// Aux != 0 carries MaxStringBytes check, or non-scalar const list.
				updateVal(inst.Def, ssaLattice{typ: t})
			}
		} else {
			updateVal(inst.Def, ssaLattice{typ: ssaTypeAny})
		}

	case OpMove:
		updateVal(inst.Def, argLat(0))

	case OpCheckType:
		in := argLat(0)
		if in.typ == ssaTypeBot {
			return
		}
		expTyp := kindToSSAType(Kind(inst.ImmB))
		if in.typ == expTyp {
			updateVal(inst.Def, in)
		} else {
			updateVal(inst.Def, ssaLattice{typ: expTyp})
		}

	case OpRequireBool:
		in := argLat(0)
		if in.typ == ssaTypeBot {
			return
		}
		if in.typ == ssaTypeBool {
			updateVal(inst.Def, in)
		} else {
			updateVal(inst.Def, ssaLattice{typ: ssaTypeBool})
		}

	case OpLoadVarOrInput:
		if len(inst.Args) == 1 {
			in := argLat(0)
			if in.typ == ssaTypeBot {
				return
			}
			if ssaTypeIsConcreteNonUnbound(in.typ) {
				// Guaranteed fast path: R[A] != KindUnbound, so result == R[A].
				updateVal(inst.Def, in)
				return
			}
		}
		updateVal(inst.Def, ssaLattice{typ: ssaTypeAny})

	case OpNewList:
		updateVal(inst.Def, ssaLattice{typ: ssaTypeList})

	case OpNewMap, OpNewMapShape, OpLoadConstMap:
		updateVal(inst.Def, ssaLattice{typ: ssaTypeMap})

	case OpConcatN:
		allStr := len(inst.Args) > 0
		for i := range inst.Args {
			t := argLat(i).typ
			if t == ssaTypeBot {
				return
			}
			if t != ssaTypeString {
				allStr = false
			}
		}
		if allStr {
			updateVal(inst.Def, ssaLattice{typ: ssaTypeString})
		} else {
			updateVal(inst.Def, ssaLattice{typ: ssaTypeAny})
		}

	case OpAddInt, OpSubInt, OpMulInt, OpAddFloat, OpSubFloat, OpMulFloat:
		updateVal(inst.Def, evalTypedArithLattice(inst.Op, argLat(0), argLat(1)))

	case OpAdd, OpSub, OpMul, OpDiv, OpMod:
		updateVal(inst.Def, evalBinaryArithLattice(inst.Op, argLat(0), argLat(1)))

	case OpAddIntImm, OpMulIntImm, OpModIntImm:
		in := argLat(0)
		if in.typ == ssaTypeBot {
			return
		}
		imm := IntValue(int64(int16(inst.ImmC)))
		var binOp OpCode
		switch inst.Op {
		case OpAddIntImm:
			binOp = OpAdd
		case OpMulIntImm:
			binOp = OpMul
		default:
			binOp = OpMod
		}
		updateVal(inst.Def, evalBinaryArithLattice(binOp, in, ssaLattice{
			typ:      ssaTypeInt,
			hasConst: true,
			val:      imm,
		}))

	case OpNeg, OpPos:
		in := argLat(0)
		if in.typ == ssaTypeBot {
			return
		}
		if in.hasConst && isNumericKind(in.val.Kind) {
			astOp := ast.SUB
			if inst.Op == OpPos {
				astOp = ast.ADD
			}
			if v, _, ok := evalConstUnary(astOp, in.val, false); ok {
				updateVal(inst.Def, ssaLattice{typ: kindToSSAType(v.Kind), hasConst: true, val: v})
				return
			}
		}
		switch in.typ {
		case ssaTypeInt, ssaTypeBool:
			updateVal(inst.Def, ssaLattice{typ: ssaTypeInt})
		case ssaTypeFloat:
			updateVal(inst.Def, ssaLattice{typ: ssaTypeFloat})
		default:
			updateVal(inst.Def, ssaLattice{typ: ssaTypeAny})
		}

	case OpNot:
		in := argLat(0)
		if in.typ == ssaTypeBot {
			return
		}
		if in.hasConst {
			if tr, ok := scalarTruthy(in.val); ok {
				updateVal(inst.Def, ssaLattice{typ: ssaTypeBool, hasConst: true, val: BoolValue(!tr)})
				return
			}
		}
		updateVal(inst.Def, ssaLattice{typ: ssaTypeBool})

	case OpEq, OpNeq, OpLt, OpLte, OpGt, OpGte:
		l, r := argLat(0), argLat(1)
		if l.typ == ssaTypeBot || r.typ == ssaTypeBot {
			return
		}
		if l.hasConst && r.hasConst {
			if astOp, okOp := opcodeToAstCmp(inst.Op); okOp {
				if v, ok := evalConstConditional(astOp, l.val, r.val, f.Prog.CompatFloatIntEq); ok {
					updateVal(inst.Def, ssaLattice{typ: ssaTypeBool, hasConst: true, val: v})
					return
				}
			}
		}
		updateVal(inst.Def, ssaLattice{typ: ssaTypeBool})

	case OpIn, OpInConstList, OpInConstSet:
		updateVal(inst.Def, ssaLattice{typ: ssaTypeBool})

	case OpJumpIfFalse, OpJumpIfTrue, OpJumpIfBoolFalse, OpJumpIfBoolTrue,
		OpJumpIfUnbound, OpJumpIfNotNil:
		in := argLat(0)
		if in.typ == ssaTypeBot {
			return
		}
		if take, known := evalBranchKnown(inst.Op, in); known {
			if take && len(blk.Succs) >= 2 {
				markEdge(blk.ID, blk.Succs[1])
			} else if !take && len(blk.Succs) >= 1 {
				markEdge(blk.ID, blk.Succs[0])
			}
			return
		}
		for _, succ := range blk.Succs {
			markEdge(blk.ID, succ)
		}

	case OpCmpLtJumpFalse, OpCmpLteJumpFalse, OpCmpGtJumpFalse,
		OpCmpGteJumpFalse, OpCmpEqJumpFalse, OpCmpNeqJumpFalse,
		OpCmpLtIntJumpFalse, OpCmpLteIntJumpFalse, OpCmpGtIntJumpFalse,
		OpCmpGteIntJumpFalse, OpCmpEqIntJumpFalse, OpCmpNeqIntJumpFalse:
		l, r := argLat(0), argLat(1)
		if l.typ == ssaTypeBot || r.typ == ssaTypeBot {
			return
		}
		if l.hasConst && r.hasConst {
			if res, ok := evalConstCmpJump(inst.Op, l.val, r.val, f.Prog.CompatFloatIntEq); ok {
				markCmpBranch(blk, res, markEdge)
				return
			}
		}
		for _, succ := range blk.Succs {
			markEdge(blk.ID, succ)
		}

	case OpCmpIntImmJumpFalse:
		in := argLat(0)
		if in.typ == ssaTypeBot {
			return
		}
		if in.hasConst {
			immVal := IntValue(int64(int16(inst.ImmB)))
			if res, ok := evalConstCmpImmCode(inst.Aux, in.val, immVal, f.Prog.CompatFloatIntEq); ok {
				markCmpBranch(blk, res, markEdge)
				return
			}
		}
		for _, succ := range blk.Succs {
			markEdge(blk.ID, succ)
		}

	case OpForLoopInt:
		idxLat := argLat(0)
		if idxLat.typ != ssaTypeBot {
			switch idxLat.typ {
			case ssaTypeInt, ssaTypeBool:
				updateVal(inst.Def, ssaLattice{typ: ssaTypeInt})
			case ssaTypeFloat:
				updateVal(inst.Def, ssaLattice{typ: ssaTypeFloat})
			default:
				updateVal(inst.Def, ssaLattice{typ: ssaTypeAny})
			}
		}
		// OpForLoopInt always has fuel/signal side effects; keep both edges executable.
		for _, succ := range blk.Succs {
			markEdge(blk.ID, succ)
		}

	case OpForIterNxt, OpForIterNxtKV:
		for _, succ := range blk.Succs {
			markEdge(blk.ID, succ)
		}

	default:
		// IndexGet, Slice, CallBuiltin, CallRawBuiltin, CallFn, MultiUnpack:
		// conservatively mark all defined and clobbered values as ssaTypeAny.
		inst.allDefs(func(d int32) {
			updateVal(d, ssaLattice{typ: ssaTypeAny})
		})
	}
}

func evalTypedArithLattice(op OpCode, l, r ssaLattice) ssaLattice {
	if l.typ == ssaTypeBot || r.typ == ssaTypeBot {
		return ssaLattice{typ: ssaTypeBot}
	}
	resType := ssaTypeInt
	expKind := KindInt
	astOp := ast.ADD
	switch op {
	case OpAddInt:
		astOp = ast.ADD
	case OpSubInt:
		astOp = ast.SUB
	case OpMulInt:
		astOp = ast.MUL
	case OpAddFloat:
		resType, expKind, astOp = ssaTypeFloat, KindFloat, ast.ADD
	case OpSubFloat:
		resType, expKind, astOp = ssaTypeFloat, KindFloat, ast.SUB
	case OpMulFloat:
		resType, expKind, astOp = ssaTypeFloat, KindFloat, ast.MUL
	}
	if l.hasConst && r.hasConst && l.val.Kind == expKind && r.val.Kind == expKind {
		if v, _, ok := evalConstArith(astOp, l.val, r.val); ok {
			return ssaLattice{typ: resType, hasConst: true, val: v}
		}
	}
	return ssaLattice{typ: resType}
}

func evalBinaryArithLattice(op OpCode, l, r ssaLattice) ssaLattice {
	if l.typ == ssaTypeBot || r.typ == ssaTypeBot {
		return ssaLattice{typ: ssaTypeBot}
	}
	if l.hasConst && r.hasConst {
		// Do not fold string + string in SSA SCCP to keep runtime MaxStringBytes checks exact.
		if !(op == OpAdd && (l.val.Kind == KindString || r.val.Kind == KindString)) {
			if astOp, okOp := opcodeToAstArith(op); okOp {
				if v, _, ok := evalConstArith(astOp, l.val, r.val); ok {
					return ssaLattice{typ: kindToSSAType(v.Kind), hasConst: true, val: v}
				}
			}
		}
	}
	if op == OpAdd && l.typ == ssaTypeString && r.typ == ssaTypeString {
		return ssaLattice{typ: ssaTypeString}
	}
	if op == OpMod {
		if (l.typ == ssaTypeInt || l.typ == ssaTypeBool) && (r.typ == ssaTypeInt || r.typ == ssaTypeBool) {
			return ssaLattice{typ: ssaTypeInt}
		}
		return ssaLattice{typ: ssaTypeAny}
	}
	if ssaTypeIsNumeric(l.typ) && ssaTypeIsNumeric(r.typ) {
		if l.typ == ssaTypeFloat || r.typ == ssaTypeFloat {
			return ssaLattice{typ: ssaTypeFloat}
		}
		return ssaLattice{typ: ssaTypeInt}
	}
	return ssaLattice{typ: ssaTypeAny}
}

func evalBranchKnown(op OpCode, in ssaLattice) (takeJump bool, known bool) {
	if in.hasConst {
		return evalConstBranch(op, in.val)
	}
	switch op {
	case OpJumpIfUnbound:
		if ssaTypeIsConcreteNonUnbound(in.typ) {
			return false, true
		}
	case OpJumpIfNotNil:
		if ssaTypeIsConcreteNonUnbound(in.typ) && in.typ != ssaTypeNil {
			return true, true
		}
	}
	return false, false
}

var arithOpToAstTable = map[OpCode]ast.Op{
	OpAdd: ast.ADD, OpSub: ast.SUB, OpMul: ast.MUL, OpDiv: ast.DIV, OpMod: ast.MOD,
}

var cmpOpToAstTable = map[OpCode]ast.Op{
	OpEq: ast.EQEQ, OpNeq: ast.NEQ, OpLt: ast.LT, OpLte: ast.LTE, OpGt: ast.GT, OpGte: ast.GTE,
}

func opcodeToAstArith(op OpCode) (ast.Op, bool) {
	a, ok := arithOpToAstTable[op]
	return a, ok
}

func opcodeToAstCmp(op OpCode) (ast.Op, bool) {
	a, ok := cmpOpToAstTable[op]
	return a, ok
}

// inferTypesReadOnly populates inferred static types on f.Values for
// DisassembleSSA inspection without mutating CFG or instructions.
func (f *SSAFunc) inferTypesReadOnly() {
	res := f.analyzeSCCP()
	for id, v := range f.Values {
		l := res.lat[id]
		if l.typ == ssaTypeBot {
			v.Type = ssaTypeAny
		} else {
			v.Type = l.typ
		}
		v.HasConst = l.hasConst
		v.ConstVal = l.val
		v.ConstIdx = l.constIdx
		v.HasCIdx = l.hasCIdx
	}
}

func (f *SSAFunc) internProgramConst(v Value) (uint16, bool) {
	for i, existing := range f.Prog.Consts {
		if constValuesIdentical(existing, v) {
			return uint16(i), true
		}
	}
	base := len(f.Prog.Consts)
	for i, existing := range f.extraConsts {
		if constValuesIdentical(existing, v) {
			return uint16(base + i), true
		}
	}
	total := base + len(f.extraConsts)
	if total > math.MaxUint16 {
		return 0, false
	}
	f.extraConsts = append(f.extraConsts, v)
	return uint16(total), true
}

func markCmpBranch(blk *SSABlock, res bool, markEdge func(int32, int32)) {
	if res && len(blk.Succs) >= 1 {
		markEdge(blk.ID, blk.Succs[0])
	} else if !res && len(blk.Succs) >= 2 {
		markEdge(blk.ID, blk.Succs[1])
	}
}

func (f *SSAFunc) rewriteInstToConstPool(inst *SSAInst, l ssaLattice) bool {
	idx := l.constIdx
	if !l.hasCIdx {
		var ok bool
		idx, ok = f.internProgramConst(l.val)
		if !ok {
			return false
		}
	}
	inst.Op = OpLoadConst
	inst.ImmB = idx
	inst.Aux = 0
	inst.Args = nil
	return true
}

func (f *SSAFunc) rewriteInstToConst(inst *SSAInst, l ssaLattice) bool {
	if !l.hasConst || inst.Def == noSSAVal {
		return false
	}
	switch l.val.Kind {
	case KindInt:
		iv := l.val.Int()
		if iv >= math.MinInt32 && iv <= math.MaxInt32 {
			inst.Op = OpLoadIntImm
			inst.ImmBx = int32(iv)
			inst.Aux = 0
			inst.Args = nil
			return true
		}
		return f.rewriteInstToConstPool(inst, l)
	case KindBool:
		inst.Op = OpLoadBool
		if l.val.Bool() {
			inst.ImmB = 1
		} else {
			inst.ImmB = 0
		}
		inst.Aux = 0
		inst.Args = nil
		return true
	case KindNil:
		inst.Op = OpLoadNil
		inst.Aux = 0
		inst.Args = nil
		return true
	case KindUnbound:
		inst.Op = OpLoadUnbound
		inst.Aux = 0
		inst.Args = nil
		return true
	case KindFloat, KindString:
		return f.rewriteInstToConstPool(inst, l)
	default:
		return false
	}
}

func (f *SSAFunc) runSCCPAndTypeProp() (changed bool, eliminatedChecks int, foldedConsts int, foldedBranches int) {
	res := f.analyzeSCCP()
	for id, v := range f.Values {
		l := res.lat[id]
		v.Type = l.typ
		v.HasConst = l.hasConst
		v.ConstVal = l.val
		v.ConstIdx = l.constIdx
		v.HasCIdx = l.hasCIdx
	}

	cfgChanged := false
	for _, bid := range f.RPOOrder {
		blk := f.Blocks[bid]
		if blk.Dead {
			continue
		}
		if !res.blockExec[bid] {
			blk.Dead = true
			cfgChanged = true
			changed = true
			continue
		}

		for _, inst := range blk.Insts {
			if inst.Dead || inst.Kind != ssaInstNormal {
				continue
			}

			// 1. Eliminate provably redundant OpCheckType and OpRequireBool.
			if inst.Op == OpCheckType && len(inst.Args) == 1 && inst.Def != noSSAVal {
				inTyp := res.lat[inst.Args[0]].typ
				expTyp := kindToSSAType(Kind(inst.ImmB))
				if inTyp != ssaTypeBot && inTyp != ssaTypeAny && inTyp == expTyp {
					f.replaceAllUses(inst.Def, inst.Args[0], true)
					inst.Dead = true
					f.Values[inst.Def].Dead = true
					eliminatedChecks++
					changed = true
					continue
				}
			}
			if inst.Op == OpRequireBool && len(inst.Args) == 1 && inst.Def != noSSAVal {
				if res.lat[inst.Args[0]].typ == ssaTypeBool {
					f.replaceAllUses(inst.Def, inst.Args[0], true)
					inst.Dead = true
					f.Values[inst.Def].Dead = true
					eliminatedChecks++
					changed = true
					continue
				}
			}

			// 2. Copy-propagate non-pinned OpMove.
			if inst.Op == OpMove && len(inst.Args) == 1 && inst.Def != noSSAVal && !f.Values[inst.Def].Pinned {
				f.replaceAllUses(inst.Def, inst.Args[0], true)
				inst.Dead = true
				f.Values[inst.Def].Dead = true
				changed = true
				continue
			}

			// 3. Fold constant-evaluated computations into constant loads.
			if inst.Def != noSSAVal && !isTrivialConstLoadOp(inst.Op) &&
				inst.Op != OpForLoopInt && inst.Op != OpCheckType && inst.Op != OpRequireBool &&
				len(inst.ExtraDefs) == 0 && len(inst.ClobDefs) == 0 && len(inst.ImplicitUses) == 0 {
				l := res.lat[inst.Def]
				if l.hasConst && canFoldInstToConst(inst.Op) {
					if f.rewriteInstToConst(inst, l) {
						foldedConsts++
						changed = true
						continue
					}
				}
			}
		}

		// 4. Fold conditional branches with only one executable outgoing edge.
		if len(blk.Insts) > 0 && len(blk.Succs) == 2 {
			last := blk.Insts[len(blk.Insts)-1]
			if !last.Dead && last.Kind == ssaInstNormal &&
				last.Op != OpForLoopInt && last.Op != OpForIterNxt && last.Op != OpForIterNxtKV &&
				instHasJumpTarget(last.Op) {
				fallExec := res.edgeExec[ssaCFGEdge{from: bid, to: blk.Succs[0]}]
				jumpExec := res.edgeExec[ssaCFGEdge{from: bid, to: blk.Succs[1]}]
				if fallExec != jumpExec {
					var liveSucc, deadSucc int32
					if fallExec {
						liveSucc = blk.Succs[0]
						deadSucc = blk.Succs[1]
					} else {
						liveSucc = blk.Succs[1]
						deadSucc = blk.Succs[0]
					}
					last.Op = OpJump
					last.Args = nil
					last.Aux = 0
					blk.Succs = []int32{liveSucc}
					if deadSucc != liveSucc {
						f.removePredEdge(bid, deadSucc)
					}
					foldedBranches++
					cfgChanged = true
					changed = true
				} else if len(last.Args) == 2 {
					switch last.Op {
					case OpCmpLtJumpFalse, OpCmpLteJumpFalse, OpCmpGtJumpFalse,
						OpCmpGteJumpFalse, OpCmpEqJumpFalse, OpCmpNeqJumpFalse:
						if rArg := last.Args[1]; rArg >= 0 && int(rArg) < len(res.lat) {
							rLat := res.lat[rArg]
							if rLat.hasConst && rLat.val.Kind == KindInt {
								iv := rLat.val.Int()
								if iv >= math.MinInt16 && iv <= math.MaxInt16 {
									last.Aux = cmpJumpOpToImmCode(last.Op)
									last.Op = OpCmpIntImmJumpFalse
									last.ImmB = uint16(int16(iv))
									last.Args = last.Args[:1]
									changed = true
								}
							}
						}
					}
				}
			}
		}
	}

	if cfgChanged {
		f.computeDominators()
	}
	return changed, eliminatedChecks, foldedConsts, foldedBranches
}

func canFoldInstToConst(op OpCode) bool {
	switch op {
	case OpMove, OpAdd, OpSub, OpMul, OpDiv, OpMod,
		OpAddInt, OpSubInt, OpMulInt, OpAddFloat, OpSubFloat, OpMulFloat,
		OpAddIntImm, OpMulIntImm, OpModIntImm,
		OpNeg, OpPos, OpNot,
		OpEq, OpNeq, OpLt, OpLte, OpGt, OpGte,
		OpLoadVarOrInput:
		return true
	default:
		return false
	}
}

func (f *SSAFunc) removePredEdge(from, to int32) {
	if to < 0 || int(to) >= len(f.Blocks) {
		return
	}
	dst := f.Blocks[to]
	idx := -1
	for i, p := range dst.Preds {
		if p == from {
			idx = i
			break
		}
	}
	if idx < 0 {
		return
	}
	dst.Preds = append(dst.Preds[:idx], dst.Preds[idx+1:]...)
	for _, phi := range dst.Phis {
		if phi.Dead || idx >= len(phi.Args) {
			continue
		}
		phi.Args = append(phi.Args[:idx], phi.Args[idx+1:]...)
	}
}

// ---- Pass 2: Dominator-Scoped Pure CSE ----

type cseKey struct {
	op   OpCode
	arg0 int32
	arg1 int32
	imm  uint64
}

func (f *SSAFunc) makeCSEKey(inst *SSAInst) (cseKey, bool) {
	if !f.isPureNonTrappingInst(inst) || inst.Def == noSSAVal {
		return cseKey{}, false
	}
	// Skip trivial constant loads & moves: keeping them local avoids extending register lifetimes.
	if isTrivialConstLoadOp(inst.Op) || inst.Op == OpMove {
		return cseKey{}, false
	}

	key := cseKey{
		op:   inst.Op,
		arg0: noSSAVal,
		arg1: noSSAVal,
	}
	if len(inst.Args) >= 1 {
		key.arg0 = inst.Args[0]
	}
	if len(inst.Args) >= 2 {
		key.arg1 = inst.Args[1]
	}

	switch inst.Op {
	case OpAddInt, OpMulInt, OpEq, OpNeq:
		// Canonicalize commutative integer/equality expressions.
		if key.arg0 > key.arg1 {
			key.arg0, key.arg1 = key.arg1, key.arg0
		}
	case OpAdd, OpMul:
		// Only swap generic Add/Mul operands when neither operand is float
		// (preserving exact float NaN payload order across architectures).
		if key.arg0 >= 0 && key.arg1 >= 0 &&
			f.Values[key.arg0].Type != ssaTypeFloat && f.Values[key.arg1].Type != ssaTypeFloat &&
			key.arg0 > key.arg1 {
			key.arg0, key.arg1 = key.arg1, key.arg0
		}
	case OpAddIntImm, OpMulIntImm:
		key.imm = uint64(uint16(inst.ImmC))
	case OpInConstList, OpInConstSet:
		key.imm = (uint64(inst.Aux) << 16) | uint64(inst.ImmC)
	}
	return key, true
}

func (f *SSAFunc) runCSE() int {
	if len(f.Blocks) == 0 || f.Blocks[f.EntryID].Dead {
		return 0
	}
	table := make(map[cseKey]int32, 32)
	eliminated := 0

	var dfs func(bid int32)
	dfs = func(bid int32) {
		blk := f.Blocks[bid]
		if blk.Dead {
			return
		}
		inserted := make([]cseKey, 0, len(blk.Insts))

		for _, inst := range blk.Insts {
			if inst.Dead {
				continue
			}
			key, ok := f.makeCSEKey(inst)
			if !ok {
				continue
			}
			if prevID, exists := table[key]; exists && !f.Values[prevID].Dead {
				if !f.Values[inst.Def].Pinned {
					f.replaceAllUses(inst.Def, prevID, false)
					inst.Dead = true
					f.Values[inst.Def].Dead = true
				} else {
					// Keep pinned local slot updated via OpMove while letting
					// downstream SSA consumers reuse prevID directly.
					inst.Op = OpMove
					inst.Args = []int32{prevID}
					inst.Aux = 0
					f.replaceAllUses(inst.Def, prevID, false)
				}
				eliminated++
				continue
			}
			table[key] = inst.Def
			inserted = append(inserted, key)
		}

		for _, child := range f.DomChildren[bid] {
			dfs(child)
		}
		for i := len(inserted) - 1; i >= 0; i-- {
			delete(table, inserted[i])
		}
	}

	dfs(f.EntryID)
	return eliminated
}

// ---- Pass 3: Safe Natural-Loop LICM ----

type naturalLoop struct {
	header int32
	blocks map[int32]bool
}

func (f *SSAFunc) findNaturalLoops() []naturalLoop {
	byHeader := make(map[int32]map[int32]bool)
	for _, b := range f.RPOOrder {
		blk := f.Blocks[b]
		if blk.Dead {
			continue
		}
		for _, h := range blk.Succs {
			if h < 0 || int(h) >= len(f.Blocks) || f.Blocks[h].Dead {
				continue
			}
			if !f.dominates(h, b) {
				continue
			}
			body, ok := byHeader[h]
			if !ok {
				body = map[int32]bool{h: true}
				byHeader[h] = body
			}
			if !body[b] {
				body[b] = true
				stack := []int32{b}
				for len(stack) > 0 {
					cur := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					for _, p := range f.Blocks[cur].Preds {
						if !f.Blocks[p].Dead && !body[p] {
							body[p] = true
							stack = append(stack, p)
						}
					}
				}
			}
		}
	}

	loops := make([]naturalLoop, 0, len(byHeader))
	for h, body := range byHeader {
		loops = append(loops, naturalLoop{header: h, blocks: body})
	}
	// Process innermost loops first so hoisted values cascade outward through nested loops.
	sort.Slice(loops, func(i, j int) bool {
		if len(loops[i].blocks) != len(loops[j].blocks) {
			return len(loops[i].blocks) < len(loops[j].blocks)
		}
		return f.RPONum[loops[i].header] > f.RPONum[loops[j].header]
	})
	return loops
}

func (f *SSAFunc) ensureLoopPreheader(header int32, outsidePreds []int32) int32 {
	// Reuse existing dedicated preheader if there is a single outside predecessor
	// whose only successor is header (and it doesn't end with an iterator def pad).
	if len(outsidePreds) == 1 {
		p := outsidePreds[0]
		pBlk := f.Blocks[p]
		if len(pBlk.Succs) == 1 && pBlk.Succs[0] == header {
			return p
		}
	}

	hdrBlk := f.Blocks[header]
	phID := int32(len(f.Blocks))
	ph := &SSABlock{
		ID:          phID,
		OrigStartPC: hdrBlk.OrigStartPC,
		OrigEndPC:   hdrBlk.OrigStartPC,
		Synthetic:   true,
		PreheaderOf: header,
		Preds:       make([]int32, len(outsidePreds)),
		Succs:       []int32{header},
		Insts: []*SSAInst{
			{
				Kind:   ssaInstNormal,
				Op:     OpJump,
				Def:    noSSAVal,
				OrigPC: noOrigPC,
				Pos:    token.InvalidLnColPos,
			},
		},
	}
	copy(ph.Preds, outsidePreds)
	f.Blocks = append(f.Blocks, ph)

	outsideSet := make(map[int32]bool, len(outsidePreds))
	for _, p := range outsidePreds {
		outsideSet[p] = true
		pBlk := f.Blocks[p]
		for si, s := range pBlk.Succs {
			if s == header {
				pBlk.Succs[si] = phID
			}
		}
	}

	// Rebuild header.Preds and update header.Phis (splitting outside preds into PH).
	nPreds := len(hdrBlk.Preds)
	newHdrPreds := make([]int32, 0, nPreds+1)
	insideIdx := make([]int, 0, nPreds)
	outsideIdx := make([]int, 0, len(outsidePreds))
	for pi, p := range hdrBlk.Preds {
		if outsideSet[p] {
			outsideIdx = append(outsideIdx, pi)
		} else {
			insideIdx = append(insideIdx, pi)
			newHdrPreds = append(newHdrPreds, p)
		}
	}
	newHdrPreds = append(newHdrPreds, phID)
	hdrBlk.Preds = newHdrPreds

	for _, phi := range hdrBlk.Phis {
		if phi.Dead {
			continue
		}
		var outsideVal int32
		if len(outsideIdx) == 1 {
			outsideVal = phi.Args[outsideIdx[0]]
		} else {
			phDef := f.newValue(ssaValPhi, phID, phi.OrigReg, f.Values[phi.Def].Type, f.Values[phi.Def].Pinned)
			phPhi := &SSAPhi{
				Def:     phDef,
				OrigReg: phi.OrigReg,
				Args:    make([]int32, len(outsideIdx)),
			}
			for j, oi := range outsideIdx {
				phPhi.Args[j] = phi.Args[oi]
			}
			ph.Phis = append(ph.Phis, phPhi)
			outsideVal = phDef
		}
		newArgs := make([]int32, 0, len(insideIdx)+1)
		for _, ii := range insideIdx {
			newArgs = append(newArgs, phi.Args[ii])
		}
		newArgs = append(newArgs, outsideVal)
		phi.Args = newArgs
	}

	f.computeDominators()
	return phID
}

func insertBeforeTerminator(blk *SSABlock, inst *SSAInst) {
	n := len(blk.Insts)
	if n > 0 && isTerminatorInst(blk.Insts[n-1]) {
		blk.Insts = append(blk.Insts, nil)
		blk.Insts[n] = blk.Insts[n-1]
		blk.Insts[n-1] = inst
		return
	}
	blk.Insts = append(blk.Insts, inst)
}

func (f *SSAFunc) runLICM() int {
	loops := f.findNaturalLoops()
	if len(loops) == 0 {
		return 0
	}
	totalHoisted := 0

	for li, loop := range loops {
		if loop.header == f.EntryID || f.Blocks[loop.header].Dead {
			continue
		}
		outsidePreds := make([]int32, 0, len(f.Blocks[loop.header].Preds))
		for _, p := range f.Blocks[loop.header].Preds {
			if !f.Blocks[p].Dead && !loop.blocks[p] {
				outsidePreds = append(outsidePreds, p)
			}
		}
		if len(outsidePreds) == 0 {
			continue
		}

		// Collect loop blocks in RPO order so invariant chains hoist cleanly.
		loopRPO := make([]int32, 0, len(loop.blocks))
		for _, bid := range f.RPOOrder {
			if loop.blocks[bid] && !f.Blocks[bid].Dead {
				loopRPO = append(loopRPO, bid)
			}
		}

		phID := int32(-1)
		hoistedInLoop := 0

		for progress := true; progress && hoistedInLoop < maxLICMHoistPerLoop; {
			progress = false
			for _, bid := range loopRPO {
				blk := f.Blocks[bid]
				for idx := 0; idx < len(blk.Insts) && hoistedInLoop < maxLICMHoistPerLoop; idx++ {
					inst := blk.Insts[idx]
					if inst == nil || inst.Dead || isTerminatorInst(inst) || inst.Def == noSSAVal {
						continue
					}
					if inst.Op == OpMove || !f.isPureNonTrappingInst(inst) {
						continue
					}
					defVal := f.Values[inst.Def]
					// For pinned locals, don't bother hoisting bare constant loads
					// since leaving OpMove in the loop body doesn't save an instruction.
					if defVal.Pinned && isTrivialConstLoadOp(inst.Op) {
						continue
					}

					// Every SSA operand must be defined outside the loop (and therefore dominates header).
					invariant := true
					for _, a := range inst.Args {
						if a < 0 || int(a) >= len(f.Values) || loop.blocks[f.Values[a].Block] {
							invariant = false
							break
						}
					}
					if !invariant {
						continue
					}
					if f.budgetExceeded ||
						len(f.Values)+len(f.Blocks[loop.header].Phis) >= maxSSAValues-1 ||
						len(f.Blocks) >= maxSSABlocks-1 {
						return totalHoisted
					}

					if phID < 0 {
						prevBlockCount := len(f.Blocks)
						phID = f.ensureLoopPreheader(loop.header, outsidePreds)
						if len(f.Blocks) > prevBlockCount {
							// Record the newly created preheader inside any strictly enclosing outer loops.
							for oj := li + 1; oj < len(loops); oj++ {
								if loops[oj].blocks[loop.header] {
									loops[oj].blocks[phID] = true
								}
							}
						}
					}
					phBlk := f.Blocks[phID]

					if !defVal.Pinned {
						// Move pure non-pinned temp directly into loop preheader.
						defVal.Block = phID
						inst.OrigPC = noOrigPC
						inst.Pos = token.InvalidLnColPos
						insertBeforeTerminator(phBlk, inst)
						blk.Insts[idx] = &SSAInst{Kind: ssaInstNormal, Op: OpNop, Def: noSSAVal, Dead: true}
					} else {
						// 0-iteration safety: compute invariant expression into a non-pinned
						// temp in the preheader, leaving an OpMove inside the loop to update
						// the named local slot ONLY if the loop actually executes.
						vHoist := f.newValue(ssaValInst, phID, NoReg, defVal.Type, false)
						hv := f.Values[vHoist]
						hv.HasConst = defVal.HasConst
						hv.ConstVal = defVal.ConstVal
						hv.ConstIdx = defVal.ConstIdx
						hv.HasCIdx = defVal.HasCIdx

						hoisted := &SSAInst{
							Kind:   ssaInstNormal,
							Op:     inst.Op,
							Aux:    inst.Aux,
							ImmA:   inst.ImmA,
							ImmB:   inst.ImmB,
							ImmC:   inst.ImmC,
							ImmBx:  inst.ImmBx,
							Args:   append([]int32(nil), inst.Args...),
							Def:    vHoist,
							OrigPC: noOrigPC,
							Pos:    token.InvalidLnColPos,
						}
						insertBeforeTerminator(phBlk, hoisted)

						inst.Op = OpMove
						inst.Args = []int32{vHoist}
						inst.Aux = 0
						f.replaceAllUses(defVal.ID, vHoist, false)
					}

					hoistedInLoop++
					totalHoisted++
					progress = true
				}
			}
		}
	}

	return totalHoisted
}

// ---- Pass 4: SSA DCE & Trivial-Phi Simplification ----

func (f *SSAFunc) runDCE() int {
	removed := 0

	// Step A: Simplify trivial Phis whose arguments all equal a single value u (ignoring self).
	for progress := true; progress; {
		progress = false
		for _, bid := range f.RPOOrder {
			blk := f.Blocks[bid]
			if blk.Dead {
				continue
			}
			for _, phi := range blk.Phis {
				if phi.Dead || phi.Def == noSSAVal {
					continue
				}
				unique := noSSAVal
				trivial := true
				for _, a := range phi.Args {
					if a == phi.Def || a == noSSAVal {
						continue
					}
					if unique == noSSAVal {
						unique = a
					} else if unique != a {
						trivial = false
						break
					}
				}
				if !trivial || unique == noSSAVal {
					continue
				}
				// Preserve pinned Phis unless the unique incoming value is the exact same pinned slot.
				if f.Values[phi.Def].Pinned {
					uv := f.Values[unique]
					if !uv.Pinned || uv.OrigReg != phi.OrigReg {
						continue
					}
				}
				f.replaceAllUses(phi.Def, unique, true)
				phi.Dead = true
				f.Values[phi.Def].Dead = true
				removed++
				progress = true
			}
		}
	}

	// Step B: Worklist DCE over pure non-pinned instructions and unused Phis.
	numVals := len(f.Values)
	defLoc := make([]ssaDefLoc, numVals)
	for i := range defLoc {
		defLoc[i] = ssaDefLoc{blockID: -1, instIdx: -1, phiIdx: -1}
	}
	for _, bid := range f.RPOOrder {
		blk := f.Blocks[bid]
		if blk.Dead {
			continue
		}
		for pi, phi := range blk.Phis {
			if !phi.Dead && phi.Def >= 0 {
				defLoc[phi.Def] = ssaDefLoc{blockID: bid, instIdx: -1, phiIdx: pi}
			}
		}
		for ii, inst := range blk.Insts {
			if inst.Dead {
				continue
			}
			inst.allDefs(func(d int32) {
				defLoc[d] = ssaDefLoc{blockID: bid, instIdx: ii, phiIdx: -1}
			})
		}
	}

	liveInst := make(map[*SSAInst]bool)
	livePhi := make(map[*SSAPhi]bool)
	var workInst []*SSAInst
	var workPhi []*SSAPhi

	markValLive := func(id int32) {
		if id < 0 || int(id) >= numVals {
			return
		}
		loc := defLoc[id]
		if loc.blockID < 0 {
			return
		}
		blk := f.Blocks[loc.blockID]
		if loc.phiIdx >= 0 {
			phi := blk.Phis[loc.phiIdx]
			if !phi.Dead && !livePhi[phi] {
				livePhi[phi] = true
				workPhi = append(workPhi, phi)
			}
		} else if loc.instIdx >= 0 {
			inst := blk.Insts[loc.instIdx]
			if !inst.Dead && !liveInst[inst] {
				liveInst[inst] = true
				workInst = append(workInst, inst)
			}
		}
	}

	// Seed worklist with all essential instructions.
	for _, bid := range f.RPOOrder {
		blk := f.Blocks[bid]
		if blk.Dead {
			continue
		}
		for _, inst := range blk.Insts {
			if inst.Dead {
				continue
			}
			essential := inst.Kind != ssaInstNormal ||
				isTerminatorInst(inst) ||
				!f.isPureNonTrappingInst(inst)
			if !essential {
				inst.allDefs(func(d int32) {
					if f.Values[d].Pinned {
						essential = true
					}
				})
			}
			if essential && !liveInst[inst] {
				liveInst[inst] = true
				workInst = append(workInst, inst)
			}
		}
	}

	for len(workInst) > 0 || len(workPhi) > 0 {
		for len(workInst) > 0 {
			inst := workInst[len(workInst)-1]
			workInst = workInst[:len(workInst)-1]
			inst.allUses(markValLive)
		}
		for len(workPhi) > 0 {
			phi := workPhi[len(workPhi)-1]
			workPhi = workPhi[:len(workPhi)-1]
			for _, a := range phi.Args {
				markValLive(a)
			}
		}
	}

	for _, bid := range f.RPOOrder {
		blk := f.Blocks[bid]
		if blk.Dead {
			continue
		}
		for _, phi := range blk.Phis {
			if !phi.Dead && !livePhi[phi] {
				phi.Dead = true
				if phi.Def >= 0 {
					f.Values[phi.Def].Dead = true
				}
				removed++
			}
		}
		for _, inst := range blk.Insts {
			if !inst.Dead && !liveInst[inst] {
				inst.Dead = true
				inst.allDefs(func(d int32) {
					f.Values[d].Dead = true
				})
				removed++
			}
		}
	}
	return removed
}

// ---- Pass 5: Conservative Type Specialization ----

func specializeArithOp(op OpCode, t0, t1 ssaType) (OpCode, bool) {
	if t0 == ssaTypeInt && t1 == ssaTypeInt {
		switch op {
		case OpAdd:
			return OpAddInt, true
		case OpSub:
			return OpSubInt, true
		case OpMul:
			return OpMulInt, true
		}
	} else if t0 == ssaTypeFloat && t1 == ssaTypeFloat {
		switch op {
		case OpAdd:
			return OpAddFloat, true
		case OpSub:
			return OpSubFloat, true
		case OpMul:
			return OpMulFloat, true
		}
	}
	return op, false
}

func specializeCmpIntOp(op OpCode, t0, t1 ssaType, compatEq bool) (OpCode, bool) {
	if t0 != ssaTypeInt || t1 != ssaTypeInt {
		return op, false
	}
	switch op {
	case OpCmpLtJumpFalse:
		return OpCmpLtIntJumpFalse, true
	case OpCmpLteJumpFalse:
		return OpCmpLteIntJumpFalse, true
	case OpCmpGtJumpFalse:
		return OpCmpGtIntJumpFalse, true
	case OpCmpGteJumpFalse:
		return OpCmpGteIntJumpFalse, true
	case OpCmpEqJumpFalse:
		// CompatFloatIntEq compares large int64s as float64; keep generic OpCmpEqJumpFalse when true.
		if !compatEq {
			return OpCmpEqIntJumpFalse, true
		}
	case OpCmpNeqJumpFalse:
		if !compatEq {
			return OpCmpNeqIntJumpFalse, true
		}
	}
	return op, false
}

func (f *SSAFunc) runTypeSpecialize() int {
	specialized := 0
	compatEq := f.Prog.CompatFloatIntEq

	argTyp := func(inst *SSAInst, i int) ssaType {
		if i >= len(inst.Args) || inst.Args[i] < 0 {
			return ssaTypeAny
		}
		return f.Values[inst.Args[i]].Type
	}

	for _, bid := range f.RPOOrder {
		blk := f.Blocks[bid]
		if blk.Dead {
			continue
		}
		for _, inst := range blk.Insts {
			if inst.Dead || inst.Kind != ssaInstNormal || len(inst.Args) < 2 {
				continue
			}
			t0, t1 := argTyp(inst, 0), argTyp(inst, 1)
			if next, ok := specializeArithOp(inst.Op, t0, t1); ok {
				inst.Op = next
				specialized++
			} else if next, ok := specializeCmpIntOp(inst.Op, t0, t1, compatEq); ok {
				inst.Op = next
				specialized++
			}
		}
	}
	return specialized
}

// optimizeSSAFunc runs the conservative SSA optimization pipeline to fixpoint.
func (f *SSAFunc) optimize() (bool, ssaStatus) {
	anyChanged := false
	totalChecks := 0
	totalConsts := 0
	totalBranches := 0
	totalCSE := 0
	totalLICM := 0
	totalDCE := 0

	for round := 0; round < maxSSAOptRounds; round++ {
		roundChanged := false
		c, checks, consts, branches := f.runSCCPAndTypeProp()
		totalChecks += checks
		totalConsts += consts
		totalBranches += branches
		if c {
			roundChanged = true
		}

		if n := f.runCSE(); n > 0 {
			totalCSE += n
			roundChanged = true
		}

		if n := f.runLICM(); n > 0 {
			totalLICM += n
			roundChanged = true
		}

		if n := f.runDCE(); n > 0 {
			totalDCE += n
			roundChanged = true
		}

		if roundChanged {
			anyChanged = true
		} else {
			break
		}
		if f.budgetExceeded || len(f.Values) > maxSSAValues || len(f.Blocks) > maxSSABlocks {
			return false, ssaSkipBudget
		}
	}

	// Final type pass after DCE/LICM/CSE so specialization sees final types.
	f.inferTypesReadOnly()
	spec := f.runTypeSpecialize()
	if spec > 0 {
		anyChanged = true
	}

	f.Passes = f.Passes[:0]
	f.Passes = append(f.Passes, fmt.Sprintf("SCCP+TypeProp(checks=-%d,consts=%d,branches=%d)", totalChecks, totalConsts, totalBranches))
	if totalCSE > 0 {
		f.Passes = append(f.Passes, fmt.Sprintf("CSE(-%d)", totalCSE))
	}
	if totalLICM > 0 {
		f.Passes = append(f.Passes, fmt.Sprintf("LICM(+%d)", totalLICM))
	}
	if totalDCE > 0 {
		f.Passes = append(f.Passes, fmt.Sprintf("DCE(-%d)", totalDCE))
	}
	if spec > 0 {
		f.Passes = append(f.Passes, fmt.Sprintf("TypeSpec(%d)", spec))
	}
	return anyChanged, ssaOK
}
