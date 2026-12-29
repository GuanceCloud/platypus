// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"encoding/binary"
	"math"
	"sort"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/token"
)

// EvalProfile selects the language semantic profile executed by the unified VM.
type EvalProfile uint8

const (
	// ProfilePipelineV1 matches legacy runtime (Pipeline) semantics:
	// '_' maps to "message" on variable/input fallback, undefined variables fall
	// back to Input then Nil, '+=' on undefined is a silent no-op, obj.field
	// evaluates to nil.
	ProfilePipelineV1 EvalProfile = iota
	// ProfileArbiterV2 matches legacy runtimev2 (Arbiter) semantics:
	// strict undefined variable errors, multi-return unpacking, no '_' rewrite.
	ProfileArbiterV2
)

// OpCode is an 8-bit VM instruction opcode.
type OpCode uint8

const (
	OpNop OpCode = iota
	OpHalt
	OpExit

	// Loads and moves
	OpLoadConst   // R[A] = Consts[B]
	OpLoadIntImm  // R[A] = int64(int32(B|C))
	OpLoadNil     // R[A] = Nil
	OpLoadBool    // R[A] = Bool(B != 0)
	OpLoadUnbound // R[A] = Unbound
	OpMove        // R[A] = R[B]

	// Input fallback & variable guards
	OpLoadVarOrInput // if R[A] == Unbound -> R[A] = Input.Get(Keys[B]) or Nil; dst=C
	OpRequireBound   // if R[A] == Unbound -> error("key not found")

	// Arithmetic & unary
	OpAdd       // R[A] = R[B] + R[C]
	OpAddIntImm // R[A] = R[B] + int64(int16(C))  (fast int64 path, falls back on non-int)
	OpConcatN   // R[A] = concat/add B operands starting at R[C] (single-alloc fast path for strings)
	OpSub       // R[A] = R[B] - R[C]
	OpMul       // R[A] = R[B] * R[C]
	OpMulIntImm // R[A] = R[B] * int64(int16(C))  (fast int64 path, falls back on non-int)
	// Type-specialized arithmetic (emitted ONLY when SSA proves exact operand types statically)
	OpAddInt    // R[A] = R[B].Int() + R[C].Int() (proven Int + Int -> Int)
	OpSubInt    // R[A] = R[B].Int() - R[C].Int() (proven Int - Int -> Int)
	OpMulInt    // R[A] = R[B].Int() * R[C].Int() (proven Int * Int -> Int)
	OpAddFloat  // R[A] = R[B].Float() + R[C].Float() (proven Float + Float -> Float)
	OpSubFloat  // R[A] = R[B].Float() - R[C].Float() (proven Float - Float -> Float)
	OpMulFloat  // R[A] = R[B].Float() * R[C].Float() (proven Float * Float -> Float)
	OpDiv       // R[A] = R[B] / R[C]
	OpMod       // R[A] = R[B] % R[C]
	OpModIntImm // R[A] = R[B] % int64(int16(C))  (fast int64 path, falls back on non-int)
	OpNeg       // R[A] = -R[B]
	OpPos       // R[A] = +R[B]
	OpNot       // R[A] = !Truthy(R[B])

	// Comparisons
	OpEq          // R[A] = (R[B] == R[C])
	OpNeq         // R[A] = (R[B] != R[C])
	OpLt          // R[A] = (R[B] < R[C])
	OpLte         // R[A] = (R[B] <= R[C])
	OpGt          // R[A] = (R[B] > R[C])
	OpGte         // R[A] = (R[B] >= R[C])
	OpIn          // R[A] = (R[B] in R[C])
	OpInConstList // R[A] = (R[B] in ConstLists[C])
	OpInConstSet  // R[A] = (R[B] in ConstSets[C]); Aux!=0 negates (not in)

	// Fused compare-and-jump-if-false superinstructions:
	// jump to PC=C when comparison fails.
	OpCmpLtJumpFalse  // if !(R[A] < R[B])  -> PC = C
	OpCmpLteJumpFalse // if !(R[A] <= R[B]) -> PC = C
	OpCmpGtJumpFalse  // if !(R[A] > R[B])  -> PC = C
	OpCmpGteJumpFalse // if !(R[A] >= R[B]) -> PC = C
	OpCmpEqJumpFalse  // if !(R[A] == R[B]) -> PC = C
	OpCmpNeqJumpFalse // if !(R[A] != R[B]) -> PC = C
	// Type-specialized tag-free Int compare-and-jump-if-false (proven Int cmp Int)
	OpCmpLtIntJumpFalse  // if !(R[A].Int() < R[B].Int())  -> PC = C
	OpCmpLteIntJumpFalse // if !(R[A].Int() <= R[B].Int()) -> PC = C
	OpCmpGtIntJumpFalse  // if !(R[A].Int() > R[B].Int())  -> PC = C
	OpCmpGteIntJumpFalse // if !(R[A].Int() >= R[B].Int()) -> PC = C
	OpCmpEqIntJumpFalse  // if !(R[A].Int() == R[B].Int()) -> PC = C
	OpCmpNeqIntJumpFalse // if !(R[A].Int() != R[B].Int()) -> PC = C
	// Fused compare-with-int16-immediate-and-jump-if-false:
	// if !(R[A] <op(Aux)> int64(int16(B))) -> PC = C
	OpCmpIntImmJumpFalse

	// Control flow & sandbox
	OpJump            // PC = C
	OpJumpIfFalse     // if !Truthy(R[A]) -> PC = C
	OpJumpIfTrue      // if Truthy(R[A])  -> PC = C
	OpJumpIfBoolFalse // if R[A].Kind != Bool -> err; if !R[A].Bool() -> PC = C
	OpJumpIfBoolTrue  // if R[A].Kind != Bool -> err; if R[A].Bool() -> PC = C
	OpRequireBool     // if R[A].Kind != Bool -> err
	OpJumpIfUnbound   // if R[A].Kind == Unbound -> PC = C
	OpJumpIfNotNil    // if R[A].Kind != Nil && != Unbound -> PC = C (Wave 1 ??)
	OpCheckType       // verify R[A].Kind == Kind(B) (Wave 1 typed fn params/returns)
	OpCheckFuel       // consume fuel and check signal cancellation (Aux=1 forces immediate signal check; A>0 enforces call depth len(frames)+A <= maxCallDepth for inlined calls)
	OpForLoopInt      // fused C-style int counting loop back-edge: idx=R[A], limit=R[B], bodyPC=C, Aux=(cmp:2|step:6)

	// Containers, indexing & slicing
	OpNewList      // R[A] = new list of B elements starting at R[C]
	OpNewMap       // R[A] = new map of B k/v pairs starting at R[C]
	OpNewMapShape  // R[A] = new map from MapShapes[B] with value regs starting at R[C]
	OpLoadConstMap // R[A] = new map from ConstMaps[B] (slot-indirection COW)
	OpIndexGet     // R[A] = R[B][R[C]]
	OpIndexSet     // R[A][R[B]] = R[C]
	OpSlice        // R[A] = slice(R[B], spec=SliceSpecs[C])
	OpForIterNew   // iterSlot=A, iterVal=R[B]
	OpForIterNxt   // iterSlot=A, dstVar=R[B], endPC=C
	OpForIterNxtKV // iterSlot=A, keyReg=R[B], valReg=R[B+1], endPC=C (Wave 1 for k,v)

	// Builtin, user-function & multi-script calls (sliding register window)
	OpCallBuiltin    // argBase=A, builtinID=B, callSiteID=C, argc=Aux
	OpCallRawBuiltin // builtinID=B, callSiteID=C (no eager arg eval)
	OpCallFn         // argBase=A, fnID=B, retBase=C, packed(flags:4|retCount:4)=Aux
	OpCallRef        // refID=A (linked child script in isolated FrameFlagRefRun frame)
	OpReturn         // retBase=A, retCount=B

	// Dynamic multi-return accumulation & unpacking (mixed RHS multi-assignment)
	OpMultiMark   // push len(multiBuf) mark
	OpMultiPush   // push R[A] onto multiBuf
	OpMultiUnpack // pop mark, verify count == B, copy into R[A..A+B-1]

	// Debug / trace instrumentation (emitted only when CompileOptions.Debug is true)
	OpDebugHook // Aux=DebugHookKind, A=payload1, B=payload2, C=payload3
)

// Inst is a fixed 64-bit register bytecode instruction:
// bits [0..7]=Op, [8..15]=Aux, [16..31]=A, [32..47]=B, [48..63]=C.
type Inst uint64

func EncodeABC(op OpCode, a, b, c uint16, aux uint8) Inst {
	return Inst(op) |
		Inst(aux)<<8 |
		Inst(a)<<16 |
		Inst(b)<<32 |
		Inst(c)<<48
}

func EncodeABx(op OpCode, a uint16, bx uint32, aux uint8) Inst {
	return Inst(op) |
		Inst(aux)<<8 |
		Inst(a)<<16 |
		Inst(bx)<<32
}

func (in Inst) Op() OpCode { return OpCode(in & 0xff) }
func (in Inst) Aux() uint8 { return uint8((in >> 8) & 0xff) }
func (in Inst) A() uint16  { return uint16((in >> 16) & 0xffff) }
func (in Inst) B() uint16  { return uint16((in >> 32) & 0xffff) }
func (in Inst) C() uint16  { return uint16((in >> 48) & 0xffff) }
func (in Inst) Bx() uint32 { return uint32(in >> 32) }
func (in Inst) SBx() int32 { return int32(uint32(in >> 32)) }
func (in Inst) SetC(c uint16) Inst {
	return (in &^ (Inst(0xffff) << 48)) | (Inst(c) << 48)
}

func encodeForLoopAux(cmpOp uint8, step int64) uint8 {
	return (cmpOp << 6) | (uint8(step) & 0x3f)
}

// SliceSpec encodes register indices for start/end/step (0xFFFF = omitted).
type SliceSpec struct {
	StartReg uint16
	EndReg   uint16
	StepReg  uint16
}

const (
	NoReg uint16 = 0xffff

	// ISA 16-bit bytecode/table capacity bounds (indices 0..65535 fit in uint16).
	maxCodeLen         = math.MaxUint16 + 1
	maxConcatNOperands = math.MaxUint16 // OpConcatN B field is uint16 (bounded by register file < NoReg)

	// OpForLoopInt / OpCmpIntImmJumpFalse comparison codes.
	forLoopCmpLt   uint8 = 0
	forLoopCmpLte  uint8 = 1
	forLoopCmpGt   uint8 = 2
	forLoopCmpGte  uint8 = 3
	cmpImmEq       uint8 = 4
	cmpImmNeq      uint8 = 5
	forLoopMinStep int64 = -32
	forLoopMaxStep int64 = 31

	// MultiBufRetCount marks a CallSite (or OpCallFn with C=NoReg, Aux=MultiBufRetCount)
	// whose results should be appended to the VM's dynamic multi-return accumulator buffer.
	MultiBufRetCount uint8 = 0xff

	// CallFrame.Flags bitmask values.
	FrameFlagNone     uint8 = 0
	FrameFlagRefRun   uint8 = 1 << 0 // isolated child script frame pushed by use() / CallRef
	FrameFlagMultiBuf uint8 = 1 << 1 // OpReturn appends results to vm.multiBuf

	// DebugHookKind values encoded in OpDebugHook.Aux().
	DebugHookLine        uint8 = 0 // statement/line boundary
	DebugHookCall        uint8 = 1 // script / user fn entry (A=fnID)
	DebugHookReturn      uint8 = 2 // script / user fn return (A=retBase, B=retCount, C=1 on exit)
	DebugHookBuiltinPre  uint8 = 3 // before builtin call (A=argBase or NoReg, B=builtinID, C=callSiteID)
	DebugHookBuiltinPost uint8 = 4 // after builtin call (A=retBase or NoReg, B=builtinID, C=callSiteID)
)

// LocalVarDesc records the exact bytecode PC range [StartPC, EndPC) during
// which register Slot holds the lexical variable Name in a FunctionProto.
type LocalVarDesc struct {
	Name    string
	Slot    uint16
	Depth   uint16
	StartPC uint32
	EndPC   uint32
}

// ScopeRange records the bytecode PC range [StartPC, EndPC) of a lexical block.
type ScopeRange struct {
	StartPC uint32
	EndPC   uint32
	Depth   uint16
}

// RefCallSite records a compile-time script reference (use("child.p")).
type RefCallSite struct {
	Name string
	Pos  token.LnColPos
}

// CallSite stores compile-time metadata for a builtin call instruction.
type CallSite struct {
	Name      string
	Pos       token.LnColPos
	RetBase   uint16
	RetCount  uint8
	ArgCount  uint8
	ArgNames  []string         // non-nil only when named arguments are present
	ArgPos    []token.LnColPos // compact per-argument start positions when RawExpr is dropped
	RawExpr   *ast.CallExpr
	ConstData any
}

// ArgStartPos returns the source position of argument idx, consulting compact
// ArgPos first, then RawExpr.Param[idx] when retained, and finally Pos.
func (s *CallSite) ArgStartPos(idx int) token.LnColPos {
	if s == nil {
		return token.InvalidLnColPos
	}
	if idx >= 0 && idx < len(s.ArgPos) {
		return s.ArgPos[idx]
	}
	if s.RawExpr != nil && idx >= 0 && idx < len(s.RawExpr.Param) && s.RawExpr.Param[idx] != nil {
		return s.RawExpr.Param[idx].StartPos()
	}
	return s.Pos
}

// FunctionProto describes either the top-level script (FnID=0) or a user-defined
// function compiled into the same immutable Program.
//
// Default-argument entry contract (Wave 1 user fn):
//   - MinParams is the number of required (non-default) parameters (0 <= MinParams <= NumParams).
//   - When MinParams == NumParams, DefaultEntryPCs is nil and calls must supply NumParams args at StartPC.
//   - When MinParams < NumParams, len(DefaultEntryPCs) == int(NumParams - MinParams).
//     A call supplying argc args (MinParams <= argc < NumParams) in R[0..argc-1] enters at
//     PC = DefaultEntryPCs[argc - MinParams], which initializes R[argc..NumParams-1] in
//     declaration order (in isolated default scope without clobbering R[0..argc-1]) and
//     jumps directly to StartPC. MaxRegs covers both the body and all trampolines.
//   - ParamNames lists declared parameter names in declaration order (len == NumParams for user fns).
type localRange struct {
	slot    uint16
	depth   uint16
	startPC uint32
	endPC   uint32
}

type localLookupEntry struct {
	single localRange
	multi  []localRange
}

const localIndexMinLen = 8
const scopeIndexMinLen = 8

type FunctionProto struct {
	Name              string
	StartPC           uint32
	NumParams         uint16
	MinParams         uint16
	DefaultEntryPCs   []uint32
	ParamNames        []string
	MaxRegs           uint16
	NumIters          uint16
	LocalNames        []string
	Locals            []LocalVarDesc
	Scopes            []ScopeRange
	trampolineMaxRegs uint16
	localIndex        map[string]localLookupEntry
	scopeParents      []int32
	scopesIndexed     bool
}

func (fp *FunctionProto) buildLocalIndex() {
	fp.buildScopeIndex()
	if len(fp.Locals) <= localIndexMinLen {
		fp.localIndex = nil
		return
	}
	idx := make(map[string]localLookupEntry, len(fp.Locals))
	for i := range fp.Locals {
		desc := &fp.Locals[i]
		r := localRange{
			slot:    desc.Slot,
			depth:   desc.Depth,
			startPC: desc.StartPC,
			endPC:   desc.EndPC,
		}
		entry, exists := idx[desc.Name]
		if !exists {
			idx[desc.Name] = localLookupEntry{single: r}
			continue
		}
		if entry.multi == nil {
			entry.multi = []localRange{entry.single, r}
		} else {
			entry.multi = append(entry.multi, r)
		}
		idx[desc.Name] = entry
	}
	fp.localIndex = idx
}

// buildScopeIndex builds an O(log S + depth) preorder parent index for
// innermostScopeRange when fp.Scopes forms a properly nested preorder tree.
// Non-standard / hand-assembled scope slices safely fall back to linear scan.
func (fp *FunctionProto) buildScopeIndex() {
	n := len(fp.Scopes)
	if n <= scopeIndexMinLen {
		fp.scopeParents = nil
		fp.scopesIndexed = false
		return
	}
	parents := make([]int32, n)
	var stackBuf [32]int32
	stack := stackBuf[:0]
	for i := 0; i < n; i++ {
		sc := &fp.Scopes[i]
		if sc.StartPC >= sc.EndPC {
			fp.scopeParents = nil
			fp.scopesIndexed = false
			return
		}
		if i > 0 && sc.StartPC < fp.Scopes[i-1].StartPC {
			fp.scopeParents = nil
			fp.scopesIndexed = false
			return
		}
		for len(stack) > 0 && fp.Scopes[stack[len(stack)-1]].EndPC <= sc.StartPC {
			stack = stack[:len(stack)-1]
		}
		if len(stack) == 0 {
			parents[i] = -1
		} else {
			p := stack[len(stack)-1]
			ps := &fp.Scopes[p]
			if sc.EndPC > ps.EndPC || sc.Depth <= ps.Depth {
				fp.scopeParents = nil
				fp.scopesIndexed = false
				return
			}
			parents[i] = p
		}
		stack = append(stack, int32(i))
	}
	fp.scopeParents = parents
	fp.scopesIndexed = true
}

// ConstSet is an immutable compile-time hash set for O(1) constant `in` / `not in`
// membership checks on homogeneous all-string or all-int64 lists.
type ConstSet struct {
	Kind Kind // KindString or KindInt
	Strs map[string]struct{}
	Ints map[int64]struct{}
}

// MapShape is an immutable compile-time key descriptor for map literals whose
// keys are all compile-time string literals (deduplicated, sorted ascending).
type MapShape struct {
	Keys []string
}

// ConstMap is an immutable compile-time scalar map literal hoisted into Program.
// Entries are sorted ascending by key; Hash is populated for O(1) lookup when
// len(Entries) > smallMapMaxEntries.
type ConstMap struct {
	Entries []mapEntry
	Hash    map[string]Value
}

// PosSpan records a run of consecutive bytecode instructions starting at
// StartPC that share the same source byte offset, line, and column.
type PosSpan struct {
	StartPC uint32
	Pos     int32
	Ln      int32
	Col     int32
}

const posTableChunkSize = 64

type posCheckpoint struct {
	startPC uint32
	offset  uint32
	pos     int32
	ln      int32
	col     int32
}

// Program is an immutable, concurrency-safe compiled bytecode artifact.
type Program struct {
	Name             string
	Profile          EvalProfile
	MinLanguageABI   int
	CompatFloatIntEq bool
	// HasHostCalls is true when the program (or any linked ref script) contains
	// any builtin, raw-builtin, or script-ref call requiring panic isolation.
	HasHostCalls bool

	Code           []Inst
	Positions      []token.LnColPos // optional dense positions for hand-assembled programs
	PosTable       []PosSpan        // transient RLE source positions before compactPosTable
	posCheckpoints []posCheckpoint  // chunk anchors (1 per 64 spans) into posData
	posData        []byte           // varint-encoded (dPC, dLn, dCol) deltas between anchors
	Consts         []Value
	ConstLists     [][]Value  // immutable hoisted constant list literals
	ConstSets      []ConstSet // immutable compile-time hash sets for O(1) `in` / `not in`
	ConstMaps      []ConstMap // immutable hoisted constant scalar map literals
	MapShapes      []MapShape // immutable static key shapes for literal maps
	Keys           []string   // static key table (for Input fallback & InputProjection)
	SliceSpecs     []SliceSpec
	CallSites      []CallSite
	Builtins       []*FunctionSpec
	Functions      []FunctionProto

	Effects    EffectFlags
	InputKeys  []string // static set of external input keys referenced
	OutputKeys []string // static set of external output keys written

	// Multi-script linking metadata (populated for scripts calling use()).
	Refs     []*Program
	RefNames []string
	RefSites []RefCallSite
	RefIndex map[string]uint16

	// Static O(1) lookup table for Keys built at compile time (nil on hand-assembled Programs).
	keyIndex map[string]uint16

	// Cached dispatch tables built once at compile time when legacy bridge calls exist.
	legacyV1Funcs map[string]runtime.FuncCall
	legacyV2Funcs map[string]*runtimev2.Fn

	// Recorded SSA optimization pass summaries (for DisassembleSSA inspection).
	ssaPasses []string
}

// PosAt returns the source position for bytecode instruction pc, consulting
// dense Positions (for hand-assembled Programs) first, then transient PosTable,
// and finally the compact checkpointed varint posData table.
func (p *Program) PosAt(pc uint32) token.LnColPos {
	if p == nil {
		return token.InvalidLnColPos
	}
	if int(pc) < len(p.Positions) {
		return p.Positions[pc]
	}
	if int(pc) >= len(p.Code) {
		return token.InvalidLnColPos
	}
	if t := p.PosTable; len(t) > 0 {
		lo, hi := 0, len(t)
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if t[mid].StartPC <= pc {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo == 0 {
			return token.InvalidLnColPos
		}
		sp := t[lo-1]
		return token.LnColPos{Pos: token.Pos(sp.Pos), Ln: int(sp.Ln), Col: int(sp.Col)}
	}
	cps := p.posCheckpoints
	if len(cps) == 0 {
		return token.InvalidLnColPos
	}
	lo, hi := 0, len(cps)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if cps[mid].startPC <= pc {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == 0 {
		return token.InvalidLnColPos
	}
	cIdx := lo - 1
	cp := cps[cIdx]
	curPC := cp.startPC
	curPos := cp.pos
	curLn := cp.ln
	curCol := cp.col
	off := int(cp.offset)
	endOff := len(p.posData)
	if cIdx+1 < len(cps) {
		endOff = int(cps[cIdx+1].offset)
	}
	data := p.posData
	for off < endOff {
		dPC, n1 := binary.Uvarint(data[off:endOff])
		if n1 <= 0 {
			break
		}
		off += n1
		dPos, n2 := binary.Varint(data[off:endOff])
		if n2 <= 0 {
			break
		}
		off += n2
		dLn, n3 := binary.Varint(data[off:endOff])
		if n3 <= 0 {
			break
		}
		off += n3
		dCol, n4 := binary.Varint(data[off:endOff])
		if n4 <= 0 {
			break
		}
		off += n4
		nextPC := curPC + uint32(dPC)
		if nextPC > pc {
			break
		}
		curPC = nextPC
		curPos = int32(int64(curPos) + dPos)
		curLn = int32(int64(curLn) + dLn)
		curCol = int32(int64(curCol) + dCol)
	}
	return token.LnColPos{Pos: token.Pos(curPos), Ln: int(curLn), Col: int(curCol)}
}

// compactPosTable encodes p.PosTable into a compact checkpointed varint byte
// stream (preserving exact {Pos, Ln, Col} in ~4 bytes/span vs 24 bytes/inst
// dense Positions) and frees p.PosTable for GC.
func (p *Program) compactPosTable() {
	spans := p.PosTable
	if len(spans) == 0 {
		p.PosTable = nil
		return
	}
	numChunks := (len(spans) + posTableChunkSize - 1) / posTableChunkSize
	cps := make([]posCheckpoint, 0, numChunks)
	buf := make([]byte, 0, len(spans)*4)
	var scratch [binary.MaxVarintLen64]byte

	for base := 0; base < len(spans); base += posTableChunkSize {
		end := base + posTableChunkSize
		if end > len(spans) {
			end = len(spans)
		}
		first := spans[base]
		cps = append(cps, posCheckpoint{
			startPC: first.StartPC,
			offset:  uint32(len(buf)),
			pos:     first.Pos,
			ln:      first.Ln,
			col:     first.Col,
		})
		prevPC := first.StartPC
		prevPos := first.Pos
		prevLn := first.Ln
		prevCol := first.Col
		for i := base + 1; i < end; i++ {
			sp := spans[i]
			n := binary.PutUvarint(scratch[:], uint64(sp.StartPC-prevPC))
			buf = append(buf, scratch[:n]...)
			n = binary.PutVarint(scratch[:], int64(sp.Pos)-int64(prevPos))
			buf = append(buf, scratch[:n]...)
			n = binary.PutVarint(scratch[:], int64(sp.Ln)-int64(prevLn))
			buf = append(buf, scratch[:n]...)
			n = binary.PutVarint(scratch[:], int64(sp.Col)-int64(prevCol))
			buf = append(buf, scratch[:n]...)
			prevPC = sp.StartPC
			prevPos = sp.Pos
			prevLn = sp.Ln
			prevCol = sp.Col
		}
	}

	if cap(buf) > len(buf)+len(buf)/4+8 {
		exact := make([]byte, len(buf))
		copy(exact, buf)
		buf = exact
	}
	p.posCheckpoints = cps
	p.posData = buf
	p.PosTable = nil
}

func appendPosSpan(dst *[]PosSpan, pc uint32, pos token.LnColPos) {
	pOff := int32(pos.Pos)
	ln := int32(pos.Ln)
	col := int32(pos.Col)
	s := *dst
	if n := len(s); n > 0 && s[n-1].Pos == pOff && s[n-1].Ln == ln && s[n-1].Col == col {
		return
	}
	*dst = append(s, PosSpan{StartPC: pc, Pos: pOff, Ln: ln, Col: col})
}

func truncatePosTable(dst *[]PosSpan, newCodeLen uint32) {
	s := *dst
	for len(s) > 0 && s[len(s)-1].StartPC >= newCodeLen {
		s = s[:len(s)-1]
	}
	*dst = s
}

type posCursor struct {
	prog      *Program
	positions []token.LnColPos
	table     []PosSpan
	idx       int
}

func newPosCursor(p *Program) posCursor {
	if p == nil {
		return posCursor{}
	}
	return posCursor{prog: p, positions: p.Positions, table: p.PosTable}
}

func (c *posCursor) at(pc uint32) token.LnColPos {
	if int(pc) < len(c.positions) {
		return c.positions[pc]
	}
	t := c.table
	n := len(t)
	if n == 0 {
		return c.prog.PosAt(pc)
	}
	for c.idx+1 < n && t[c.idx+1].StartPC <= pc {
		c.idx++
	}
	if t[c.idx].StartPC > pc {
		return token.InvalidLnColPos
	}
	return token.LnColPos{Pos: token.Pos(t[c.idx].Pos), Ln: int(t[c.idx].Ln), Col: int(t[c.idx].Col)}
}

// AllKeys returns the sorted deduplicated union of InputKeys and OutputKeys.
func (p *Program) AllKeys() []string {
	if p == nil || (len(p.InputKeys) == 0 && len(p.OutputKeys) == 0) {
		return nil
	}
	seen := make(map[string]struct{}, len(p.InputKeys)+len(p.OutputKeys))
	out := make([]string, 0, len(p.InputKeys)+len(p.OutputKeys))
	for _, k := range p.InputKeys {
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			out = append(out, k)
		}
	}
	for _, k := range p.OutputKeys {
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// KeyIndex returns the static slot index in Program.Keys for name, if present.
func (p *Program) KeyIndex(name string) (uint16, bool) {
	if p == nil || len(p.Keys) == 0 {
		return 0, false
	}
	if p.keyIndex != nil {
		if idx, ok := p.keyIndex[name]; ok && int(idx) < len(p.Keys) && p.Keys[idx] == name {
			return idx, true
		}
		if len(p.keyIndex) == len(p.Keys) {
			return 0, false
		}
		// Keys may have been appended post-compile (e.g. LinkBundle mergeChildKeys);
		// scan only the unindexed tail without mutating p.keyIndex.
		for i := len(p.keyIndex); i < len(p.Keys); i++ {
			if p.Keys[i] == name {
				return uint16(i), true
			}
		}
		return 0, false
	}
	for i, k := range p.Keys {
		if k == name {
			return uint16(i), true
		}
	}
	return 0, false
}

// CallFrame is a 24-byte pointer-free activation record (Go GC noscan).
type CallFrame struct {
	FnID      uint32 // 4B
	PC        uint32 // 4B
	Base      uint32 // 4B — register window offset in vm.regs
	RetBase   uint32 // 4B — destination offset in caller frame
	SavedHigh uint32 // 4B — high-water mark to clear on frame exit
	IterBase  uint16 // 2B — iterator window offset in vm.iters
	RetCount  uint8  // 1B
	Flags     uint8  // 1B
}
