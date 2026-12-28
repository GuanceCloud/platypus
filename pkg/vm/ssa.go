// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/GuanceCloud/platypus/pkg/token"
)

const (
	noSSAVal     int32  = -1
	noOrigPC     uint32 = math.MaxUint32
	maxSSAValues int    = 4096 // caps dense interference matrix at <= 2 MiB
	maxSSABlocks int    = 1024
)

type ssaStatus uint8

const (
	ssaOK ssaStatus = iota
	ssaSkipEmpty
	ssaSkipBudget
	ssaSkipUnsupported
	ssaInternalError
)

func (s ssaStatus) String() string {
	switch s {
	case ssaOK:
		return "ok"
	case ssaSkipEmpty:
		return "empty function"
	case ssaSkipBudget:
		return "exceeds SSA budget"
	case ssaSkipUnsupported:
		return "unsupported bytecode pattern"
	case ssaInternalError:
		return "internal error"
	default:
		return "unknown"
	}
}

// Internal test hooks so CI/tests catch unexpected SSA invariant failures
// loudly rather than silently masking them behind unoptimized fallback.
var (
	ssaStrictModeFlag int32
	ssaHookMu         sync.RWMutex
	ssaInternalHook   func(progName string, fnIdx int, fnName, reason string)
)

func setSSAStrictMode(enabled bool) {
	if enabled {
		atomic.StoreInt32(&ssaStrictModeFlag, 1)
	} else {
		atomic.StoreInt32(&ssaStrictModeFlag, 0)
	}
}

func setSSAInternalErrorHook(fn func(progName string, fnIdx int, fnName, reason string)) {
	ssaHookMu.Lock()
	ssaInternalHook = fn
	ssaHookMu.Unlock()
}

func reportSSAInternalError(prog *Program, fnIdx int, reason string) {
	progName := ""
	fnName := ""
	if prog != nil {
		progName = prog.Name
		if fnIdx >= 0 && fnIdx < len(prog.Functions) {
			fnName = prog.Functions[fnIdx].Name
		}
	}
	ssaHookMu.RLock()
	hook := ssaInternalHook
	ssaHookMu.RUnlock()
	if hook != nil {
		hook(progName, fnIdx, fnName, reason)
	}
	if atomic.LoadInt32(&ssaStrictModeFlag) != 0 {
		panic(fmt.Sprintf("ssa internal error in %s fn #%d (%s): %s", progName, fnIdx, fnName, reason))
	}
}

// ssaType is the conservative static type lattice element for an SSA value.
// Lattice ordering: ssaTypeBot < concrete types < ssaTypeAny.
// The meet of any two distinct concrete types is always ssaTypeAny.
type ssaType uint8

const (
	ssaTypeBot ssaType = iota
	ssaTypeUnbound
	ssaTypeNil
	ssaTypeBool
	ssaTypeInt
	ssaTypeFloat
	ssaTypeString
	ssaTypeList
	ssaTypeMap
	ssaTypeAny
)

var ssaTypeNames = [...]string{
	ssaTypeBot:     "bot",
	ssaTypeUnbound: "unbound",
	ssaTypeNil:     "nil",
	ssaTypeBool:    "bool",
	ssaTypeInt:     "int",
	ssaTypeFloat:   "float",
	ssaTypeString:  "str",
	ssaTypeList:    "list",
	ssaTypeMap:     "map",
	ssaTypeAny:     "any",
}

func (t ssaType) String() string {
	if int(t) < len(ssaTypeNames) {
		return ssaTypeNames[t]
	}
	return "any"
}

var kindSSATypeTable = [...]ssaType{
	KindUnbound:  ssaTypeUnbound,
	KindInvalid:  ssaTypeAny,
	KindVoid:     ssaTypeAny,
	KindNil:      ssaTypeNil,
	KindBool:     ssaTypeBool,
	KindInt:      ssaTypeInt,
	KindFloat:    ssaTypeFloat,
	KindString:   ssaTypeString,
	KindList:     ssaTypeList,
	KindMap:      ssaTypeMap,
	KindExternal: ssaTypeAny,
}

func kindToSSAType(k Kind) ssaType {
	if int(k) < len(kindSSATypeTable) {
		return kindSSATypeTable[k]
	}
	return ssaTypeAny
}

func ssaTypeIsNumeric(t ssaType) bool {
	return t == ssaTypeInt || t == ssaTypeFloat || t == ssaTypeBool
}

func ssaTypeIsScalar(t ssaType) bool {
	switch t {
	case ssaTypeUnbound, ssaTypeNil, ssaTypeBool, ssaTypeInt, ssaTypeFloat, ssaTypeString:
		return true
	default:
		return false
	}
}

func ssaTypeIsConcreteNonUnbound(t ssaType) bool {
	return t != ssaTypeBot && t != ssaTypeUnbound && t != ssaTypeAny
}

type ssaValKind uint8

const (
	ssaValInst ssaValKind = iota
	ssaValPhi
	ssaValParam
	ssaValInit
	ssaValClob
)

// SSAValue represents a single static-assignment value in an SSAFunc.
type SSAValue struct {
	ID       int32
	Kind     ssaValKind
	Block    int32
	OrigReg  uint16
	Type     ssaType
	HasConst bool
	ConstVal Value
	ConstIdx uint16
	HasCIdx  bool
	Pinned   bool // true if value corresponds to a protected local/parameter slot
	Dead     bool
}

// SSAPhi represents a Phi node at the entry of an SSABlock.
// Args[i] corresponds 1-to-1 with block.Preds[i].
type SSAPhi struct {
	Def     int32
	OrigReg uint16
	Args    []int32
	Dead    bool
}

type ssaInstKind uint8

const (
	ssaInstNormal  ssaInstKind = iota // standard VM bytecode opcode
	ssaInstIterDef                    // synthetic def at start of OpForIterNxt/KV fallthrough block
)

// SSAInst represents a single instruction inside an SSABlock.
type SSAInst struct {
	Kind         ssaInstKind
	Op           OpCode
	Aux          uint8
	ImmA         uint16
	ImmB         uint16
	ImmC         uint16
	ImmBx        int32
	Args         []int32
	Def          int32
	ExtraDefs    []int32
	ImplicitUses []int32 // active locals read by calls, or LocalNames read by Halt/Exit
	ClobDefs     []int32 // post-barrier clobber definitions (SetLocal / OpCallFn wipe)
	OrigPC       uint32
	Pos          token.LnColPos
	Dead         bool
}

func (inst *SSAInst) allDefs(fn func(int32)) {
	if inst.Def != noSSAVal {
		fn(inst.Def)
	}
	for _, d := range inst.ExtraDefs {
		if d != noSSAVal {
			fn(d)
		}
	}
	for _, c := range inst.ClobDefs {
		if c != noSSAVal {
			fn(c)
		}
	}
}

func (inst *SSAInst) allUses(fn func(int32)) {
	for _, a := range inst.Args {
		if a != noSSAVal {
			fn(a)
		}
	}
	for _, u := range inst.ImplicitUses {
		if u != noSSAVal {
			fn(u)
		}
	}
}

// SSABlock is a basic block in an SSAFunc CFG.
type SSABlock struct {
	ID          int32
	OrigStartPC uint32
	OrigEndPC   uint32
	Synthetic   bool // true for LICM preheaders, iter fallthrough pads, or split critical edges
	PreheaderOf int32
	Preds       []int32
	Succs       []int32
	Phis        []*SSAPhi
	Insts       []*SSAInst
	Dead        bool
}

// SSAFunc holds the complete CFG + SSA IR for a single compiled FunctionProto.
type SSAFunc struct {
	Prog        *Program
	FnIdx       int
	Proto       *FunctionProto
	IsTopLevel  bool
	OrigStartPC uint32
	OrigEndPC   uint32
	OrigMaxRegs uint16

	Blocks      []*SSABlock
	EntryID     int32
	Values      []*SSAValue
	EntryDefs   []int32 // initial entry SSAValue ID per original register
	PinnedSlots []bool  // true for parameters and protected local variable slots

	// Dominator tree & dominance frontiers (recomputed whenever CFG changes).
	RPOOrder    []int32
	RPONum      []int32
	IDom        []int32
	DomChildren [][]int32
	DomFrontier [][]int32

	// Applied optimization passes (for DisassembleSSA / CompileSSA inspection).
	Passes []string

	// Staged constants created during SCCP folding (committed atomically in optimizeProgramSSA).
	extraConsts []Value
	// Set when value/block budget is exceeded so callers skip SSA cleanly.
	budgetExceeded bool
}

func (f *SSAFunc) constAt(idx uint16) (Value, bool) {
	if int(idx) < len(f.Prog.Consts) {
		return f.Prog.Consts[idx], true
	}
	off := int(idx) - len(f.Prog.Consts)
	if off >= 0 && off < len(f.extraConsts) {
		return f.extraConsts[off], true
	}
	return Value{}, false
}

func (f *SSAFunc) newValue(kind ssaValKind, blockID int32, origReg uint16, typ ssaType, pinned bool) int32 {
	id := int32(len(f.Values))
	if int(id) >= maxSSAValues {
		f.budgetExceeded = true
	}
	f.Values = append(f.Values, &SSAValue{
		ID:      id,
		Kind:    kind,
		Block:   blockID,
		OrigReg: origReg,
		Type:    typ,
		Pinned:  pinned,
	})
	return id
}

func (f *SSAFunc) isPinnedSlot(r uint16) bool {
	return int(r) < len(f.PinnedSlots) && f.PinnedSlots[r]
}

// dominates reports whether block a dominates block b in the current dominator tree.
func (f *SSAFunc) dominates(a, b int32) bool {
	if a == b {
		return true
	}
	if a < 0 || b < 0 || int(b) >= len(f.IDom) {
		return false
	}
	cur := b
	for cur >= 0 && cur != f.EntryID {
		parent := f.IDom[cur]
		if parent == a {
			return true
		}
		if parent == cur {
			break
		}
		cur = parent
	}
	return cur == a
}

// buildSSAFunc lifts prog.Functions[fnIdx] bytecode into pruned SSA form.
func buildSSAFunc(prog *Program, fnIdx int) *SSAFunc {
	f, _, _ := buildSSAFuncWithStatus(prog, fnIdx)
	return f
}

func buildSSAFuncWithStatus(prog *Program, fnIdx int) (*SSAFunc, ssaStatus, string) {
	fnStart, fnEnd := funcBodyBounds(prog, fnIdx)
	if fnStart >= fnEnd {
		return nil, ssaSkipEmpty, ssaSkipEmpty.String()
	}
	proto := &prog.Functions[fnIdx]
	isTop := fnIdx == 0
	fnLen := int(fnEnd - fnStart)
	numRegs := int(proto.MaxRegs)
	if numRegs < int(proto.NumParams) {
		numRegs = int(proto.NumParams)
	}

	// Pass 1: compute true numRegs across bytecode/locals and build an O(fnLen)
	// sweep-line of active lexical locals per PC so closed block-locals do not
	// falsely inflate SSA value budget estimates.
	for pc := fnStart; pc < fnEnd; pc++ {
		instReadsWrites(prog, proto, pc, prog.Code[pc], isTop,
			func(r uint16) {
				if int(r)+1 > numRegs {
					numRegs = int(r) + 1
				}
			},
			func(w uint16) {
				if int(w)+1 > numRegs {
					numRegs = int(w) + 1
				}
			},
		)
	}
	for i := range proto.Locals {
		if int(proto.Locals[i].Slot)+1 > numRegs {
			numRegs = int(proto.Locals[i].Slot) + 1
		}
	}
	if isTop && len(proto.LocalNames) > numRegs {
		numRegs = len(proto.LocalNames)
	}

	activeDelta := make([]int, fnLen+1)
	for i := range proto.Locals {
		d := &proto.Locals[i]
		if d.EndPC <= fnStart || d.StartPC >= fnEnd || d.StartPC >= d.EndPC {
			continue
		}
		s := 0
		if d.StartPC > fnStart {
			s = int(d.StartPC - fnStart)
		}
		e := fnLen
		if d.EndPC < fnEnd {
			e = int(d.EndPC - fnStart)
		}
		activeDelta[s]++
		activeDelta[e]--
	}

	// Pass 2: estimate SSA value count using actual active locals at each call site
	// and actual [argBase, numRegs) clobber span for OpCallFn.
	estValues := numRegs + fnLen
	if estValues > maxSSAValues {
		return nil, ssaSkipBudget, ssaSkipBudget.String()
	}
	curActiveLocals := 0
	for rel := 0; rel < fnLen; rel++ {
		curActiveLocals += activeDelta[rel]
		raw := prog.Code[fnStart+uint32(rel)]
		switch raw.Op() {
		case OpCallBuiltin:
			retEst := 1
			if int(raw.C()) < len(prog.CallSites) {
				rc := prog.CallSites[raw.C()].RetCount
				if rc != MultiBufRetCount && int(rc) > retEst {
					retEst = int(rc)
				}
			}
			if builtinSkipsLocalClobber(prog, OpCallBuiltin, raw.B()) {
				estValues += retEst
			} else {
				estValues += curActiveLocals + retEst
			}
		case OpCallRawBuiltin:
			retEst := 1
			if int(raw.C()) < len(prog.CallSites) {
				rc := prog.CallSites[raw.C()].RetCount
				if rc != MultiBufRetCount && int(rc) > retEst {
					retEst = int(rc)
				}
			}
			estValues += curActiveLocals + retEst
		case OpCallFn:
			wipe := numRegs - int(raw.A())
			if wipe < 0 {
				wipe = 0
			}
			retEst := 1
			if !(raw.C() == NoReg && raw.Aux() == MultiBufRetCount) {
				if rc := int(raw.Aux() & 0x0f); rc > retEst {
					retEst = rc
				}
			}
			estValues += wipe + retEst
		}
		if estValues > maxSSAValues {
			return nil, ssaSkipBudget, ssaSkipBudget.String()
		}
	}

	pinned := make([]bool, numRegs)
	for r := 0; r < numRegs; r++ {
		pinned[r] = isAnyLocalSlot(proto, uint16(r), isTop)
	}
	// Always pin OpForIterNxt/KV destination registers (including hand-assembled bytecode)
	// because OpForIterNxt/KV writes directly to its fixed B (and B+1) operand register.
	// Also pin full CallSite return windows whenever any slot in the window is pinned so
	// multi-return host builtins always preserve exact dst[i] vs v.SetLocal ordering.
	for pc := fnStart; pc < fnEnd; pc++ {
		raw := prog.Code[pc]
		op := raw.Op()
		if op == OpForIterNxt || op == OpForIterNxtKV {
			b := int(raw.B())
			if b < numRegs {
				pinned[b] = true
			}
			if op == OpForIterNxtKV && b+1 < numRegs {
				pinned[b+1] = true
			}
		} else if (op == OpCallBuiltin || op == OpCallRawBuiltin) && int(raw.C()) < len(prog.CallSites) {
			site := &prog.CallSites[raw.C()]
			if site.RetBase != NoReg && site.RetCount != MultiBufRetCount && site.RetCount > 1 {
				anyPin := false
				for i := 0; i < int(site.RetCount); i++ {
					r := int(site.RetBase) + i
					if r < numRegs && pinned[r] {
						anyPin = true
						break
					}
				}
				if anyPin {
					for i := 0; i < int(site.RetCount); i++ {
						r := int(site.RetBase) + i
						if r < numRegs {
							pinned[r] = true
						}
					}
				}
			}
		}
	}

	f := &SSAFunc{
		Prog:        prog,
		FnIdx:       fnIdx,
		Proto:       proto,
		IsTopLevel:  isTop,
		OrigStartPC: fnStart,
		OrigEndPC:   fnEnd,
		OrigMaxRegs: uint16(numRegs),
		PinnedSlots: pinned,
	}

	f.buildCFG()
	if len(f.Blocks) > maxSSABlocks {
		return nil, ssaSkipBudget, "exceeds SSA block budget"
	}
	f.insertIterFallthroughDefs()
	if len(f.Blocks) > maxSSABlocks {
		return nil, ssaSkipBudget, "exceeds SSA block budget"
	}
	f.pruneUnreachableBlocks()
	f.computeDominators()
	f.insertPhis()
	if f.budgetExceeded {
		return nil, ssaSkipBudget, ssaSkipBudget.String()
	}
	f.renameSSA()
	if f.budgetExceeded || len(f.Values) > maxSSAValues || len(f.Blocks) > maxSSABlocks {
		return nil, ssaSkipBudget, ssaSkipBudget.String()
	}
	return f, ssaOK, ""
}

func (f *SSAFunc) buildCFG() {
	code := f.Prog.Code
	fnStart := f.OrigStartPC
	fnEnd := f.OrigEndPC
	fnLen := int(fnEnd - fnStart)

	isLeader := make([]bool, fnLen)
	isLeader[0] = true
	for rel := 0; rel < fnLen; rel++ {
		inst := code[fnStart+uint32(rel)]
		op := inst.Op()
		if instHasJumpTarget(op) {
			t := int(inst.C()) - int(fnStart)
			if t >= 0 && t < fnLen {
				isLeader[t] = true
			}
			if rel+1 < fnLen {
				isLeader[rel+1] = true
			}
		} else if instIsUnconditionalTerminator(op) {
			if rel+1 < fnLen {
				isLeader[rel+1] = true
			}
		}
	}

	pcToBlock := make([]int32, fnLen)
	for i := range pcToBlock {
		pcToBlock[i] = -1
	}

	starts := make([]int, 0, fnLen/4+1)
	for rel := 0; rel < fnLen; rel++ {
		if isLeader[rel] {
			starts = append(starts, rel)
		}
	}

	f.Blocks = make([]*SSABlock, len(starts))
	for bi, sRel := range starts {
		eRel := fnLen
		if bi+1 < len(starts) {
			eRel = starts[bi+1]
		}
		blk := &SSABlock{
			ID:          int32(bi),
			OrigStartPC: fnStart + uint32(sRel),
			OrigEndPC:   fnStart + uint32(eRel),
			PreheaderOf: -1,
		}
		f.Blocks[bi] = blk
		for rel := sRel; rel < eRel; rel++ {
			pcToBlock[rel] = int32(bi)
		}
	}
	f.EntryID = 0

	// Populate raw instructions (register operands will be renamed in renameSSA)
	// and connect CFG edges.
	for bi, blk := range f.Blocks {
		blk.Insts = make([]*SSAInst, 0, int(blk.OrigEndPC-blk.OrigStartPC))
		for pc := blk.OrigStartPC; pc < blk.OrigEndPC; pc++ {
			raw := code[pc]
			pos := token.InvalidLnColPos
			if int(pc) < len(f.Prog.Positions) {
				pos = f.Prog.Positions[pc]
			}
			blk.Insts = append(blk.Insts, liftRawInst(raw, pc, pos))
		}
		if len(blk.Insts) == 0 {
			continue
		}
		lastPC := blk.OrigEndPC - 1
		lastRaw := code[lastPC]
		lastOp := lastRaw.Op()

		addEdge := func(dst int32) {
			blk.Succs = append(blk.Succs, dst)
			f.Blocks[dst].Preds = append(f.Blocks[dst].Preds, int32(bi))
		}

		if instIsUnconditionalTerminator(lastOp) {
			if lastOp == OpJump {
				t := int(lastRaw.C()) - int(fnStart)
				if t >= 0 && t < fnLen {
					addEdge(pcToBlock[t])
				}
			}
		} else if instHasJumpTarget(lastOp) {
			// Fallthrough edge ALWAYS Succs[0], jump target ALWAYS Succs[1].
			if int(blk.OrigEndPC-fnStart) < fnLen {
				addEdge(pcToBlock[int(blk.OrigEndPC-fnStart)])
			}
			t := int(lastRaw.C()) - int(fnStart)
			if t >= 0 && t < fnLen {
				addEdge(pcToBlock[t])
			}
		} else if bi+1 < len(f.Blocks) {
			addEdge(int32(bi + 1))
		}
	}

	// Ensure the SSA entry block has zero incoming predecessors. When PC=0 is a
	// loop header or jump target (e.g. `fn f(n) { while n > 0 { ... } }`), prepend
	// a synthetic predecessor-free entry block feeding into b0 so b0 receives proper
	// Phi nodes and entry parameter spill saves never re-run on loop back-edges.
	if len(f.Blocks) > 0 && len(f.Blocks[0].Preds) > 0 {
		entryID := int32(len(f.Blocks))
		entryBlk := &SSABlock{
			ID:          entryID,
			OrigStartPC: fnStart,
			OrigEndPC:   fnStart,
			Synthetic:   true,
			PreheaderOf: -1,
			Succs:       []int32{0},
		}
		f.Blocks = append(f.Blocks, entryBlk)
		f.Blocks[0].Preds = append([]int32{entryID}, f.Blocks[0].Preds...)
		f.EntryID = entryID
	}
}

func liftRawInst(raw Inst, pc uint32, pos token.LnColPos) *SSAInst {
	return &SSAInst{
		Kind:   ssaInstNormal,
		Op:     raw.Op(),
		Aux:    raw.Aux(),
		ImmA:   raw.A(),
		ImmB:   raw.B(),
		ImmC:   raw.C(),
		ImmBx:  raw.SBx(),
		Def:    noSSAVal,
		OrigPC: pc,
		Pos:    pos,
	}
}

// insertIterFallthroughDefs models the exact semantics of OpForIterNxt and
// OpForIterNxtKV: they write R[B] (and R[B+1]) ONLY along the fallthrough edge
// (Succs[0]), NOT along the loop-exit jump edge (Succs[1]). Placing a synthetic
// ssaInstIterDef at the start of a dedicated fallthrough block keeps SSA dominance,
// Phis, liveness, and register allocation 100% standard without special cases.
func (f *SSAFunc) insertIterFallthroughDefs() {
	origLen := len(f.Blocks)
	for bi := 0; bi < origLen; bi++ {
		blk := f.Blocks[bi]
		if len(blk.Insts) == 0 || len(blk.Succs) < 2 {
			continue
		}
		last := blk.Insts[len(blk.Insts)-1]
		if last.Op != OpForIterNxt && last.Op != OpForIterNxtKV {
			continue
		}
		fallID := blk.Succs[0]
		exitID := blk.Succs[1]
		fallBlk := f.Blocks[fallID]

		var targetBlk *SSABlock
		if len(fallBlk.Preds) == 1 && fallID != exitID {
			targetBlk = fallBlk
		} else {
			padID := int32(len(f.Blocks))
			pad := &SSABlock{
				ID:          padID,
				OrigStartPC: blk.OrigEndPC,
				OrigEndPC:   blk.OrigEndPC,
				Synthetic:   true,
				PreheaderOf: -1,
				Preds:       []int32{blk.ID},
				Succs:       []int32{fallID},
			}
			f.Blocks = append(f.Blocks, pad)
			blk.Succs[0] = padID
			for pi, p := range fallBlk.Preds {
				if p == blk.ID {
					fallBlk.Preds[pi] = padID
					break
				}
			}
			targetBlk = pad
		}

		iterDef := &SSAInst{
			Kind:   ssaInstIterDef,
			Op:     last.Op,
			ImmA:   last.ImmA,
			ImmB:   last.ImmB,
			Def:    noSSAVal,
			OrigPC: noOrigPC,
			Pos:    token.InvalidLnColPos,
		}
		targetBlk.Insts = append([]*SSAInst{iterDef}, targetBlk.Insts...)
	}
}

func (f *SSAFunc) pruneUnreachableBlocks() bool {
	n := len(f.Blocks)
	if n == 0 {
		return false
	}
	visited := make([]bool, n)
	postOrder := make([]int32, 0, n)
	var dfs func(id int32)
	dfs = func(id int32) {
		visited[id] = true
		blk := f.Blocks[id]
		for _, succ := range blk.Succs {
			if succ >= 0 && int(succ) < n && !f.Blocks[succ].Dead && !visited[succ] {
				dfs(succ)
			}
		}
		postOrder = append(postOrder, id)
	}
	dfs(f.EntryID)

	removedAny := false
	for i := 0; i < n; i++ {
		if !visited[i] && !f.Blocks[i].Dead {
			f.Blocks[i].Dead = true
			removedAny = true
		}
	}

	// Remove dead predecessors from reachable blocks and trim corresponding Phi args.
	for i := 0; i < n; i++ {
		blk := f.Blocks[i]
		if blk.Dead {
			continue
		}
		hasDeadPred := false
		for _, p := range blk.Preds {
			if p < 0 || int(p) >= n || f.Blocks[p].Dead {
				hasDeadPred = true
				break
			}
		}
		if !hasDeadPred {
			continue
		}
		newPreds := make([]int32, 0, len(blk.Preds))
		keepIdx := make([]int, 0, len(blk.Preds))
		for pi, p := range blk.Preds {
			if p >= 0 && int(p) < n && !f.Blocks[p].Dead {
				newPreds = append(newPreds, p)
				keepIdx = append(keepIdx, pi)
			}
		}
		blk.Preds = newPreds
		for _, phi := range blk.Phis {
			if phi.Dead {
				continue
			}
			newArgs := make([]int32, len(keepIdx))
			for j, oldIdx := range keepIdx {
				if oldIdx < len(phi.Args) {
					newArgs[j] = phi.Args[oldIdx]
				} else {
					newArgs[j] = noSSAVal
				}
			}
			phi.Args = newArgs
		}
	}

	// Build RPO order.
	f.RPOOrder = make([]int32, len(postOrder))
	f.RPONum = make([]int32, n)
	for i := range f.RPONum {
		f.RPONum[i] = -1
	}
	for i := range postOrder {
		id := postOrder[len(postOrder)-1-i]
		f.RPOOrder[i] = id
		f.RPONum[id] = int32(i)
	}
	return removedAny
}

// computeDominators computes immediate dominators, dominator tree children,
// and dominance frontiers using the Cooper-Harvey-Kennedy iterative algorithm.
func (f *SSAFunc) computeDominators() {
	f.pruneUnreachableBlocks()
	n := len(f.Blocks)
	f.IDom = make([]int32, n)
	for i := range f.IDom {
		f.IDom[i] = -1
	}
	if n == 0 || f.Blocks[f.EntryID].Dead {
		return
	}
	f.IDom[f.EntryID] = f.EntryID

	intersect := func(b1, b2 int32) int32 {
		f1, f2 := b1, b2
		for f1 != f2 {
			for f.RPONum[f1] > f.RPONum[f2] {
				f1 = f.IDom[f1]
			}
			for f.RPONum[f2] > f.RPONum[f1] {
				f2 = f.IDom[f2]
			}
		}
		return f1
	}

	changed := true
	for changed {
		changed = false
		for _, b := range f.RPOOrder {
			if b == f.EntryID {
				continue
			}
			newIDom := int32(-1)
			for _, p := range f.Blocks[b].Preds {
				if f.IDom[p] != -1 {
					if newIDom == -1 {
						newIDom = p
					} else {
						newIDom = intersect(p, newIDom)
					}
				}
			}
			if newIDom != -1 && f.IDom[b] != newIDom {
				f.IDom[b] = newIDom
				changed = true
			}
		}
	}

	f.DomChildren = make([][]int32, n)
	for _, b := range f.RPOOrder {
		if b == f.EntryID {
			continue
		}
		p := f.IDom[b]
		if p >= 0 {
			f.DomChildren[p] = append(f.DomChildren[p], b)
		}
	}

	f.DomFrontier = make([][]int32, n)
	for _, b := range f.RPOOrder {
		preds := f.Blocks[b].Preds
		if len(preds) < 2 {
			continue
		}
		idomB := f.IDom[b]
		for _, p := range preds {
			runner := p
			for runner >= 0 && runner != idomB {
				if !containsInt32(f.DomFrontier[runner], b) {
					f.DomFrontier[runner] = append(f.DomFrontier[runner], b)
				}
				if runner == f.EntryID {
					break
				}
				runner = f.IDom[runner]
			}
		}
	}
}

func containsInt32(s []int32, target int32) bool {
	for _, v := range s {
		if v == target {
			return true
		}
	}
	return false
}

// ssaInstRegReadsWrites reports the raw physical register reads and writes for
// a lifted instruction prior to SSA renaming. Note that OpForIterNxt/KV writes
// are attributed to ssaInstIterDef in the fallthrough block, not to the header.
func (f *SSAFunc) ssaInstRegReadsWrites(inst *SSAInst, readFn func(uint16), writeFn func(uint16)) {
	if inst.Kind == ssaInstIterDef {
		if writeFn != nil {
			writeFn(inst.ImmB)
			if inst.Op == OpForIterNxtKV {
				writeFn(inst.ImmB + 1)
			}
		}
		return
	}
	if inst.Op == OpForIterNxt || inst.Op == OpForIterNxtKV {
		// Def happens in fallthrough ssaInstIterDef, not on exit edge.
		return
	}
	if inst.Op == OpCheckType || inst.Op == OpRequireBool {
		if readFn != nil {
			readFn(inst.ImmA)
		}
		if writeFn != nil {
			writeFn(inst.ImmA)
		}
		return
	}
	if inst.OrigPC == noOrigPC {
		return
	}
	raw := f.Prog.Code[inst.OrigPC]
	instReadsWrites(f.Prog, f.Proto, inst.OrigPC, raw, f.IsTopLevel, readFn, writeFn)
}

// insertPhis places pruned Phi nodes using backward CFG register liveness and
// iterated dominance frontiers.
func (f *SSAFunc) insertPhis() {
	numBlocks := len(f.Blocks)
	numRegs := int(f.OrigMaxRegs)
	if numBlocks == 0 || numRegs == 0 {
		return
	}
	numWords := (numRegs + 63) / 64
	if numWords < 1 {
		numWords = 1
	}

	uses := make([]regBitset, numBlocks)
	defs := make([]regBitset, numBlocks)
	liveIn := make([]regBitset, numBlocks)
	liveOut := make([]regBitset, numBlocks)
	defBlocks := make([][]int32, numRegs)

	for _, b := range f.RPOOrder {
		uses[b] = newRegBitset(numWords)
		defs[b] = newRegBitset(numWords)
		liveIn[b] = newRegBitset(numWords)
		liveOut[b] = newRegBitset(numWords)
		blk := f.Blocks[b]

		for _, inst := range blk.Insts {
			f.ssaInstRegReadsWrites(inst,
				func(r uint16) {
					if int(r) < numRegs && !defs[b].has(r) {
						uses[b].set(r)
					}
				},
				func(w uint16) {
					if int(w) < numRegs {
						defs[b].set(w)
					}
				},
			)
		}
		for r := 0; r < numRegs; r++ {
			if defs[b].has(uint16(r)) {
				defBlocks[r] = append(defBlocks[r], b)
			}
		}
	}

	// Entry defines all parameters and implicit KindUnbound registers.
	for r := 0; r < numRegs; r++ {
		if !containsInt32(defBlocks[r], f.EntryID) {
			defBlocks[r] = append(defBlocks[r], f.EntryID)
		}
	}

	// Backward dataflow liveness over reachable CFG blocks.
	changed := true
	for changed {
		changed = false
		for i := len(f.RPOOrder) - 1; i >= 0; i-- {
			b := f.RPOOrder[i]
			outW := liveOut[b].words
			inW := liveIn[b].words
			useW := uses[b].words
			defW := defs[b].words

			for w := 0; w < numWords; w++ {
				var newOut uint64
				for _, succ := range f.Blocks[b].Succs {
					if !f.Blocks[succ].Dead {
						newOut |= liveIn[succ].words[w]
					}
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

	// Iterated dominance frontier Phi placement per register (pruned by liveIn).
	hasPhi := make([]int, numBlocks)
	inWork := make([]int, numBlocks)
	worklist := make([]int32, 0, numBlocks)
	phiCount := 0

	for r := 0; r < numRegs; r++ {
		reg := uint16(r)
		stamp := r + 1
		worklist = worklist[:0]
		for _, db := range defBlocks[r] {
			inWork[db] = stamp
			worklist = append(worklist, db)
		}
		for len(worklist) > 0 {
			cur := worklist[len(worklist)-1]
			worklist = worklist[:len(worklist)-1]
			for _, y := range f.DomFrontier[cur] {
				if hasPhi[y] == stamp {
					continue
				}
				if !liveIn[y].has(reg) {
					continue
				}
				phiCount++
				if phiCount > maxSSAValues {
					f.budgetExceeded = true
					return
				}
				hasPhi[y] = stamp
				blk := f.Blocks[y]
				phi := &SSAPhi{
					Def:     noSSAVal,
					OrigReg: reg,
					Args:    make([]int32, len(blk.Preds)),
				}
				for pi := range phi.Args {
					phi.Args[pi] = noSSAVal
				}
				blk.Phis = append(blk.Phis, phi)
				if inWork[y] != stamp {
					inWork[y] = stamp
					worklist = append(worklist, y)
				}
			}
		}
	}
}

func (f *SSAFunc) activeLocalSlotsAt(pc uint32) []uint16 {
	slots := make([]uint16, 0, len(f.Proto.Locals))
	seen := make(map[uint16]struct{}, 8)
	for i := range f.Proto.Locals {
		desc := &f.Proto.Locals[i]
		if desc.StartPC <= pc && pc < desc.EndPC {
			if _, ok := seen[desc.Slot]; !ok {
				seen[desc.Slot] = struct{}{}
				slots = append(slots, desc.Slot)
			}
		}
	}
	return slots
}

func (f *SSAFunc) renameSSA() {
	numRegs := int(f.OrigMaxRegs)
	stacks := make([][]int32, numRegs)
	f.EntryDefs = make([]int32, numRegs)

	for r := 0; r < numRegs; r++ {
		reg := uint16(r)
		var id int32
		if r < int(f.Proto.NumParams) {
			id = f.newValue(ssaValParam, f.EntryID, reg, ssaTypeAny, true)
		} else if f.IsTopLevel {
			id = f.newValue(ssaValInit, f.EntryID, reg, ssaTypeUnbound, f.isPinnedSlot(reg))
			v := f.Values[id]
			v.HasConst = true
			v.ConstVal = UnboundValue()
		} else {
			// Non-top-level callees share a sliding register window that does not
			// guarantee non-param slots start as KindUnbound unless cleared explicitly.
			id = f.newValue(ssaValInit, f.EntryID, reg, ssaTypeAny, f.isPinnedSlot(reg))
		}
		f.EntryDefs[r] = id
		stacks[r] = append(stacks[r], id)
	}

	topVal := func(r uint16) int32 {
		if int(r) >= numRegs || len(stacks[r]) == 0 {
			return noSSAVal
		}
		return stacks[r][len(stacks[r])-1]
	}

	var renameBlock func(b int32)
	renameBlock = func(b int32) {
		if f.budgetExceeded {
			return
		}
		blk := f.Blocks[b]
		savedDepth := make([]int, numRegs)
		for r := 0; r < numRegs; r++ {
			savedDepth[r] = len(stacks[r])
		}

		for _, phi := range blk.Phis {
			id := f.newValue(ssaValPhi, b, phi.OrigReg, ssaTypeBot, f.isPinnedSlot(phi.OrigReg))
			if f.budgetExceeded {
				return
			}
			phi.Def = id
			stacks[phi.OrigReg] = append(stacks[phi.OrigReg], id)
		}

		for _, inst := range blk.Insts {
			f.renameInst(b, inst, topVal, stacks)
			if f.budgetExceeded {
				return
			}
		}

		for _, succ := range blk.Succs {
			if f.Blocks[succ].Dead {
				continue
			}
			sBlk := f.Blocks[succ]
			for pi, p := range sBlk.Preds {
				if p != b {
					continue
				}
				for _, phi := range sBlk.Phis {
					phi.Args[pi] = topVal(phi.OrigReg)
				}
			}
		}

		for _, child := range f.DomChildren[b] {
			renameBlock(child)
		}

		for r := 0; r < numRegs; r++ {
			stacks[r] = stacks[r][:savedDepth[r]]
		}
	}

	renameBlock(f.EntryID)
}

func (f *SSAFunc) renameInst(b int32, inst *SSAInst, topVal func(uint16) int32, stacks [][]int32) {
	pushDef := func(kind ssaValKind, r uint16, typ ssaType) int32 {
		pinned := f.isPinnedSlot(r)
		id := f.newValue(kind, b, r, typ, pinned)
		if int(r) < len(stacks) {
			stacks[r] = append(stacks[r], id)
		}
		return id
	}

	if inst.Kind == ssaInstIterDef {
		inst.Def = pushDef(ssaValInst, inst.ImmB, ssaTypeAny)
		if inst.Op == OpForIterNxtKV {
			inst.ExtraDefs = []int32{pushDef(ssaValInst, inst.ImmB+1, ssaTypeAny)}
		}
		return
	}

	switch inst.Op {
	case OpNop, OpJump, OpCheckFuel, OpMultiMark, OpDebugHook, OpForIterNxt, OpForIterNxtKV:
		// No SSA reads or writes directly here.

	case OpHalt, OpExit:
		if f.IsTopLevel {
			for slot, name := range f.Proto.LocalNames {
				if name != "" {
					inst.ImplicitUses = append(inst.ImplicitUses, topVal(uint16(slot)))
				}
			}
		}

	case OpLoadConst, OpLoadIntImm, OpLoadNil, OpLoadBool, OpLoadUnbound:
		inst.Def = pushDef(ssaValInst, inst.ImmA, ssaTypeBot)

	case OpMove, OpAddIntImm, OpMulIntImm, OpModIntImm,
		OpNeg, OpPos, OpNot, OpInConstList, OpInConstSet:
		inst.Args = []int32{topVal(inst.ImmB)}
		inst.Def = pushDef(ssaValInst, inst.ImmA, ssaTypeBot)

	case OpLoadVarOrInput:
		if inst.ImmA != NoReg {
			inst.Args = []int32{topVal(inst.ImmA)}
		}
		inst.Def = pushDef(ssaValInst, inst.ImmC, ssaTypeBot)

	case OpRequireBound, OpJumpIfFalse, OpJumpIfTrue, OpJumpIfBoolFalse,
		OpJumpIfBoolTrue, OpJumpIfUnbound, OpJumpIfNotNil,
		OpCmpIntImmJumpFalse, OpMultiPush:
		inst.Args = []int32{topVal(inst.ImmA)}

	case OpCheckType, OpRequireBool:
		inst.Args = []int32{topVal(inst.ImmA)}
		inst.Def = pushDef(ssaValInst, inst.ImmA, ssaTypeBot)

	case OpAdd, OpSub, OpMul, OpAddInt, OpSubInt, OpMulInt, OpAddFloat, OpSubFloat, OpMulFloat,
		OpDiv, OpMod, OpEq, OpNeq, OpLt, OpLte, OpGt, OpGte, OpIn, OpIndexGet:
		inst.Args = []int32{topVal(inst.ImmB), topVal(inst.ImmC)}
		inst.Def = pushDef(ssaValInst, inst.ImmA, ssaTypeBot)

	case OpCmpLtJumpFalse, OpCmpLteJumpFalse, OpCmpGtJumpFalse,
		OpCmpGteJumpFalse, OpCmpEqJumpFalse, OpCmpNeqJumpFalse,
		OpCmpLtIntJumpFalse, OpCmpLteIntJumpFalse, OpCmpGtIntJumpFalse,
		OpCmpGteIntJumpFalse, OpCmpEqIntJumpFalse, OpCmpNeqIntJumpFalse:
		inst.Args = []int32{topVal(inst.ImmA), topVal(inst.ImmB)}

	case OpForLoopInt:
		inst.Args = []int32{topVal(inst.ImmA), topVal(inst.ImmB)}
		inst.Def = pushDef(ssaValInst, inst.ImmA, ssaTypeBot)

	case OpNewList, OpConcatN:
		n := int(inst.ImmB)
		inst.Args = make([]int32, n)
		for i := 0; i < n; i++ {
			inst.Args[i] = topVal(inst.ImmC + uint16(i))
		}
		inst.Def = pushDef(ssaValInst, inst.ImmA, ssaTypeBot)

	case OpNewMap:
		n := int(inst.ImmB) * 2
		inst.Args = make([]int32, n)
		for i := 0; i < n; i++ {
			inst.Args[i] = topVal(inst.ImmC + uint16(i))
		}
		inst.Def = pushDef(ssaValInst, inst.ImmA, ssaTypeMap)

	case OpNewMapShape:
		shapeID := int(inst.ImmB)
		n := 0
		if shapeID < len(f.Prog.MapShapes) {
			n = len(f.Prog.MapShapes[shapeID].Keys)
		}
		inst.Args = make([]int32, n)
		for i := 0; i < n; i++ {
			inst.Args[i] = topVal(inst.ImmC + uint16(i))
		}
		inst.Def = pushDef(ssaValInst, inst.ImmA, ssaTypeMap)

	case OpLoadConstMap:
		inst.Def = pushDef(ssaValInst, inst.ImmA, ssaTypeMap)

	case OpIndexSet:
		inst.Args = []int32{topVal(inst.ImmA), topVal(inst.ImmB), topVal(inst.ImmC)}

	case OpSlice:
		var mask uint16
		args := []int32{topVal(inst.ImmB)}
		if int(inst.ImmC) < len(f.Prog.SliceSpecs) {
			sp := f.Prog.SliceSpecs[inst.ImmC]
			if sp.StartReg != NoReg {
				mask |= 1 << 0
				args = append(args, topVal(sp.StartReg))
			}
			if sp.EndReg != NoReg {
				mask |= 1 << 1
				args = append(args, topVal(sp.EndReg))
			}
			if sp.StepReg != NoReg {
				mask |= 1 << 2
				args = append(args, topVal(sp.StepReg))
			}
		}
		origDst := inst.ImmA
		inst.ImmA = mask
		inst.Args = args
		inst.Def = pushDef(ssaValInst, origDst, ssaTypeAny)

	case OpForIterNew:
		inst.Args = []int32{topVal(inst.ImmB)}

	case OpCallBuiltin:
		argc := int(inst.Aux)
		inst.Args = make([]int32, argc)
		for i := 0; i < argc; i++ {
			inst.Args[i] = topVal(inst.ImmA + uint16(i))
		}
		f.renameBuiltinBarrier(b, inst, topVal, stacks)

	case OpCallRawBuiltin:
		f.renameBuiltinBarrier(b, inst, topVal, stacks)

	case OpCallRef:
		for _, slot := range f.activeLocalSlotsAt(inst.OrigPC) {
			inst.ImplicitUses = append(inst.ImplicitUses, topVal(slot))
		}

	case OpCallFn:
		fnID := int(inst.ImmB)
		if fnID < len(f.Prog.Functions) {
			nParams := int(f.Prog.Functions[fnID].NumParams)
			inst.Args = make([]int32, nParams)
			for i := 0; i < nParams; i++ {
				inst.Args[i] = topVal(inst.ImmA + uint16(i))
			}
		}
		retSlots := make(map[uint16]struct{})
		if !(inst.ImmC == NoReg && inst.Aux == MultiBufRetCount) {
			rc := int(inst.Aux & 0x0f)
			for i := 0; i < rc; i++ {
				r := inst.ImmC + uint16(i)
				retSlots[r] = struct{}{}
				id := pushDef(ssaValInst, r, ssaTypeAny)
				if i == 0 {
					inst.Def = id
				} else {
					inst.ExtraDefs = append(inst.ExtraDefs, id)
				}
			}
		}
		// Model popSingleFrame sliding-window wipe of [argBase, maxRegs).
		for r := uint32(inst.ImmA); r < uint32(f.OrigMaxRegs); r++ {
			reg := uint16(r)
			if _, isRet := retSlots[reg]; isRet {
				continue
			}
			cid := f.newValue(ssaValClob, b, reg, ssaTypeAny, f.isPinnedSlot(reg))
			if int(reg) < len(stacks) {
				stacks[reg] = append(stacks[reg], cid)
			}
			inst.ClobDefs = append(inst.ClobDefs, cid)
		}

	case OpReturn:
		nRet := int(inst.ImmB)
		inst.Args = make([]int32, nRet)
		for i := 0; i < nRet; i++ {
			inst.Args[i] = topVal(inst.ImmA + uint16(i))
		}

	case OpMultiUnpack:
		cnt := int(inst.ImmB)
		for i := 0; i < cnt; i++ {
			id := pushDef(ssaValInst, inst.ImmA+uint16(i), ssaTypeAny)
			if i == 0 {
				inst.Def = id
			} else {
				inst.ExtraDefs = append(inst.ExtraDefs, id)
			}
		}
	}
}

func (f *SSAFunc) renameBuiltinBarrier(b int32, inst *SSAInst, topVal func(uint16) int32, stacks [][]int32) {
	activeLocals := f.activeLocalSlotsAt(inst.OrigPC)
	for _, slot := range activeLocals {
		inst.ImplicitUses = append(inst.ImplicitUses, topVal(slot))
	}

	skipClob := builtinSkipsLocalClobber(f.Prog, inst.Op, inst.ImmB)
	var retSlots map[uint16]struct{}
	if int(inst.ImmC) < len(f.Prog.CallSites) {
		site := &f.Prog.CallSites[inst.ImmC]
		if site.RetBase != NoReg && site.RetCount != MultiBufRetCount {
			if !skipClob && site.RetCount > 0 {
				retSlots = make(map[uint16]struct{}, site.RetCount)
			}
			for i := 0; i < int(site.RetCount); i++ {
				r := site.RetBase + uint16(i)
				if retSlots != nil {
					retSlots[r] = struct{}{}
				}
				id := f.newValue(ssaValInst, b, r, ssaTypeAny, f.isPinnedSlot(r))
				if int(r) < len(stacks) {
					stacks[r] = append(stacks[r], id)
				}
				if i == 0 {
					inst.Def = id
				} else {
					inst.ExtraDefs = append(inst.ExtraDefs, id)
				}
			}
		}
	}

	if skipClob {
		return
	}

	// Host builtins may mutate any active named local via v.SetLocal(...).
	for _, slot := range activeLocals {
		if _, isRet := retSlots[slot]; isRet {
			continue
		}
		cid := f.newValue(ssaValClob, b, slot, ssaTypeAny, true)
		if int(slot) < len(stacks) {
			stacks[slot] = append(stacks[slot], cid)
		}
		inst.ClobDefs = append(inst.ClobDefs, cid)
	}
}

// ---- Readable SSA IR Formatter & Inspection APIs ----

func (f *SSAFunc) fmtVal(id int32) string {
	if id < 0 || int(id) >= len(f.Values) {
		return "v?"
	}
	v := f.Values[id]
	return fmt.Sprintf("v%d:%s", v.ID, v.Type.String())
}

// FormatSSA formats a single SSAFunc as human-readable CFG + SSA IR showing
// blocks, predecessors/successors, dominators, Phi nodes, inferred types,
// source positions, and applied optimization passes.
func (f *SSAFunc) FormatSSA() string {
	if f == nil {
		return "<nil ssa func>\n"
	}
	var sb strings.Builder
	writef := func(format string, args ...any) {
		_, _ = fmt.Fprintf(&sb, format, args...)
	}

	writef("ssa fn #%d %q  params=%d  maxRegs=%d\n", f.FnIdx, f.Proto.Name, f.Proto.NumParams, f.Proto.MaxRegs)
	if len(f.Passes) > 0 {
		writef("  passes: [%s]\n", strings.Join(f.Passes, ", "))
	}
	if f.Proto.NumParams > 0 {
		params := make([]string, 0, f.Proto.NumParams)
		for p := uint16(0); p < f.Proto.NumParams; p++ {
			if int(p) < len(f.EntryDefs) {
				params = append(params, fmt.Sprintf("R%d=%s", p, f.fmtVal(f.EntryDefs[p])))
			}
		}
		writef("  params: %s\n", strings.Join(params, ", "))
	}

	for _, bid := range f.RPOOrder {
		blk := f.Blocks[bid]
		if blk.Dead {
			continue
		}
		preds := make([]string, len(blk.Preds))
		for i, p := range blk.Preds {
			preds[i] = fmt.Sprintf("b%d", p)
		}
		succs := make([]string, len(blk.Succs))
		for i, s := range blk.Succs {
			succs[i] = fmt.Sprintf("b%d", s)
		}
		idomStr := "-"
		if int(bid) < len(f.IDom) && f.IDom[bid] >= 0 {
			idomStr = fmt.Sprintf("b%d", f.IDom[bid])
		}
		tag := ""
		if blk.Synthetic {
			if blk.ID == f.EntryID {
				tag = " ; entry"
			} else if blk.PreheaderOf >= 0 {
				tag = fmt.Sprintf(" ; preheader(b%d)", blk.PreheaderOf)
			} else {
				tag = " ; synthetic"
			}
		}
		writef("  b%d:  ; preds=[%s] succs=[%s] idom=%s%s\n",
			blk.ID, strings.Join(preds, ", "), strings.Join(succs, ", "), idomStr, tag)

		for _, phi := range blk.Phis {
			if phi.Dead {
				continue
			}
			pairs := make([]string, len(phi.Args))
			for i, a := range phi.Args {
				pStr := "b?"
				if i < len(blk.Preds) {
					pStr = fmt.Sprintf("b%d", blk.Preds[i])
				}
				pairs[i] = fmt.Sprintf("%s: %s", pStr, f.fmtVal(a))
			}
			writef("    %s = PHI(%s)  ; R%d\n", f.fmtVal(phi.Def), strings.Join(pairs, ", "), phi.OrigReg)
		}

		for _, inst := range blk.Insts {
			if inst.Dead {
				continue
			}
			writef("    %s\n", f.formatSSAInst(blk, inst))
		}
	}
	return sb.String()
}

func (f *SSAFunc) formatSSAInst(blk *SSABlock, inst *SSAInst) string {
	var lhs string
	if inst.Def != noSSAVal {
		if len(inst.ExtraDefs) == 0 {
			lhs = f.fmtVal(inst.Def) + " = "
		} else {
			defs := make([]string, 0, 1+len(inst.ExtraDefs))
			defs = append(defs, f.fmtVal(inst.Def))
			for _, d := range inst.ExtraDefs {
				defs = append(defs, f.fmtVal(d))
			}
			lhs = "(" + strings.Join(defs, ", ") + ") = "
		}
	}

	var body string
	if inst.Kind == ssaInstIterDef {
		body = fmt.Sprintf("ITER_DEF %s (R%d)", inst.Op.String(), inst.ImmB)
	} else {
		args := make([]string, len(inst.Args))
		for i, a := range inst.Args {
			args[i] = f.fmtVal(a)
		}
		switch inst.Op {
		case OpLoadIntImm:
			body = fmt.Sprintf("LOAD_INT_IMM %d", inst.ImmBx)
		case OpLoadConst:
			cStr := fmt.Sprintf("K[%d]", inst.ImmB)
			if cv, ok := f.constAt(inst.ImmB); ok {
				cStr = fmt.Sprintf("K[%d](%s)", inst.ImmB, formatConstValue(f.Prog, cv))
			}
			body = fmt.Sprintf("LOAD_CONST %s", cStr)
		case OpLoadBool:
			body = fmt.Sprintf("LOAD_BOOL %t", inst.ImmB != 0)
		case OpLoadNil, OpLoadUnbound, OpHalt, OpExit, OpNop, OpCheckFuel, OpMultiMark:
			body = inst.Op.String()
		case OpAddIntImm, OpMulIntImm, OpModIntImm:
			body = fmt.Sprintf("%s %s, %d", inst.Op.String(), strings.Join(args, ", "), int16(inst.ImmC))
		case OpCheckType:
			body = fmt.Sprintf("CHECK_TYPE %s, %s", strings.Join(args, ", "), Kind(inst.ImmB).String())
		case OpCmpIntImmJumpFalse:
			target := "?"
			if len(blk.Succs) >= 2 {
				target = fmt.Sprintf("b%d", blk.Succs[1])
			}
			body = fmt.Sprintf("CMP_INT_IMM_JF !(%s %s %d) -> %s", strings.Join(args, ", "), cmpOpSymbol(inst.Aux), int16(inst.ImmB), target)
		case OpJump:
			target := "?"
			if len(blk.Succs) >= 1 {
				target = fmt.Sprintf("b%d", blk.Succs[0])
			}
			body = fmt.Sprintf("JUMP -> %s", target)
		case OpCallBuiltin, OpCallRawBuiltin:
			bName := f.Prog.resolveBuiltinName(inst.ImmB)
			body = fmt.Sprintf("%s %s(%s) site=%d", inst.Op.String(), bName, strings.Join(args, ", "), inst.ImmC)
		case OpCallFn:
			fnName := f.Prog.resolveFnName(inst.ImmB)
			body = fmt.Sprintf("CALL_FN %s(%s)", fnName, strings.Join(args, ", "))
		case OpCallRef:
			body = fmt.Sprintf("CALL_REF %s", f.Prog.resolveRefName(inst.ImmA))
		case OpLoadVarOrInput:
			kName := f.Prog.resolveKeyName(inst.ImmB)
			if len(args) > 0 {
				body = fmt.Sprintf("LOAD_VAR_OR_INPUT %s | %s", args[0], kName)
			} else {
				body = fmt.Sprintf("LOAD_VAR_OR_INPUT %s", kName)
			}
		case OpForLoopInt:
			step := int64(int8(inst.Aux<<2) >> 2)
			cmpKind := inst.Aux >> 6
			target := "?"
			if len(blk.Succs) >= 2 {
				target = fmt.Sprintf("b%d", blk.Succs[1])
			}
			body = fmt.Sprintf("FOR_LOOP_INT %s step=%d cmp=%s -> %s", strings.Join(args, ", "), step, cmpOpSymbol(cmpKind), target)
		default:
			if instHasJumpTarget(inst.Op) && len(blk.Succs) >= 2 {
				if len(args) > 0 {
					body = fmt.Sprintf("%s %s -> b%d", inst.Op.String(), strings.Join(args, ", "), blk.Succs[1])
				} else {
					body = fmt.Sprintf("%s -> b%d", inst.Op.String(), blk.Succs[1])
				}
			} else if len(args) > 0 {
				body = fmt.Sprintf("%s %s", inst.Op.String(), strings.Join(args, ", "))
			} else {
				body = inst.Op.String()
			}
		}
	}

	suffix := ""
	if len(inst.ClobDefs) > 0 {
		clobs := make([]string, len(inst.ClobDefs))
		for i, c := range inst.ClobDefs {
			clobs[i] = fmt.Sprintf("R%d->%s", f.Values[c].OrigReg, f.fmtVal(c))
		}
		suffix += fmt.Sprintf("  ; clob=[%s]", strings.Join(clobs, ", "))
	}
	if inst.Pos.Ln > 0 {
		suffix += fmt.Sprintf("  [%s]", formatDisasmPos(inst.Pos))
	}
	return lhs + body + suffix
}

// DisassembleSSA lifts each function in p into CFG + SSA IR with conservative
// flow-sensitive type inference (read-only; does not mutate p) and returns a
// human-readable representation including blocks, Phi nodes, inferred types,
// and recorded SSA optimization passes.
func (p *Program) DisassembleSSA() string {
	if p == nil {
		return "<nil program>\n"
	}
	var sb strings.Builder
	_, _ = fmt.Fprintf(&sb, "SSA Program: %s\n", p.Name)
	_, _ = fmt.Fprintf(&sb, "  Profile: %s  Functions: %d\n", p.Profile.String(), len(p.Functions))
	if len(p.ssaPasses) > 0 {
		_, _ = fmt.Fprintf(&sb, "  Passes: [%s]\n", strings.Join(p.ssaPasses, ", "))
	}
	for fnIdx := range p.Functions {
		f, status, reason := buildSSAFuncWithStatus(p, fnIdx)
		if f == nil {
			if reason == "" {
				reason = status.String()
			}
			_, _ = fmt.Fprintf(&sb, "ssa fn #%d %q  (skipped: %s)\n", fnIdx, p.Functions[fnIdx].Name, reason)
			continue
		}
		f.inferTypesReadOnly()
		if fnIdx < len(p.ssaPasses) && p.ssaPasses[fnIdx] != "" {
			f.Passes = []string{p.ssaPasses[fnIdx]}
		}
		sb.WriteString(f.FormatSSA())
	}
	return sb.String()
}

// CompileSSA parses and compiles src identically to CompileSource while also
// returning a human-readable CFG + SSA IR dump showing blocks, Phi nodes,
// inferred types, and the SSA optimization passes applied.
func CompileSSA(name, src string, opts CompileOptions) (*Program, string, error) {
	var ssaDump string
	prog, err := compileSourceInternal(name, src, opts, &ssaDump)
	if err != nil {
		return nil, "", err
	}
	if ssaDump == "" && prog != nil {
		ssaDump = prog.DisassembleSSA()
	}
	return prog, ssaDump, nil
}
