// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"fmt"
	"math"
	"strings"

	"github.com/GuanceCloud/platypus/pkg/token"
)

// String returns the human-readable mnemonic for op, falling back to
// "OP_<num>" for any future or unknown opcode.
func (op OpCode) String() string {
	switch op {
	case OpNop:
		return "NOP"
	case OpHalt:
		return "HALT"
	case OpExit:
		return "EXIT"
	case OpLoadConst:
		return "LOAD_CONST"
	case OpLoadIntImm:
		return "LOAD_INT_IMM"
	case OpLoadNil:
		return "LOAD_NIL"
	case OpLoadBool:
		return "LOAD_BOOL"
	case OpLoadUnbound:
		return "LOAD_UNBOUND"
	case OpMove:
		return "MOVE"
	case OpLoadVarOrInput:
		return "LOAD_VAR_OR_INPUT"
	case OpRequireBound:
		return "REQUIRE_BOUND"
	case OpAdd:
		return "ADD"
	case OpAddIntImm:
		return "ADD_INT_IMM"
	case OpConcatN:
		return "CONCAT_N"
	case OpSub:
		return "SUB"
	case OpMul:
		return "MUL"
	case OpMulIntImm:
		return "MUL_INT_IMM"
	case OpAddInt:
		return "ADD_INT"
	case OpSubInt:
		return "SUB_INT"
	case OpMulInt:
		return "MUL_INT"
	case OpAddFloat:
		return "ADD_FLOAT"
	case OpSubFloat:
		return "SUB_FLOAT"
	case OpMulFloat:
		return "MUL_FLOAT"
	case OpDiv:
		return "DIV"
	case OpMod:
		return "MOD"
	case OpModIntImm:
		return "MOD_INT_IMM"
	case OpNeg:
		return "NEG"
	case OpPos:
		return "POS"
	case OpNot:
		return "NOT"
	case OpEq:
		return "EQ"
	case OpNeq:
		return "NEQ"
	case OpLt:
		return "LT"
	case OpLte:
		return "LTE"
	case OpGt:
		return "GT"
	case OpGte:
		return "GTE"
	case OpIn:
		return "IN"
	case OpInConstList:
		return "IN_CONST_LIST"
	case OpInConstSet:
		return "IN_CONST_SET"
	case OpCmpLtJumpFalse:
		return "CMP_LT_JF"
	case OpCmpLteJumpFalse:
		return "CMP_LTE_JF"
	case OpCmpGtJumpFalse:
		return "CMP_GT_JF"
	case OpCmpGteJumpFalse:
		return "CMP_GTE_JF"
	case OpCmpEqJumpFalse:
		return "CMP_EQ_JF"
	case OpCmpNeqJumpFalse:
		return "CMP_NEQ_JF"
	case OpCmpLtIntJumpFalse:
		return "CMP_LT_INT_JF"
	case OpCmpLteIntJumpFalse:
		return "CMP_LTE_INT_JF"
	case OpCmpGtIntJumpFalse:
		return "CMP_GT_INT_JF"
	case OpCmpGteIntJumpFalse:
		return "CMP_GTE_INT_JF"
	case OpCmpEqIntJumpFalse:
		return "CMP_EQ_INT_JF"
	case OpCmpNeqIntJumpFalse:
		return "CMP_NEQ_INT_JF"
	case OpCmpIntImmJumpFalse:
		return "CMP_INT_IMM_JF"
	case OpJump:
		return "JUMP"
	case OpJumpIfFalse:
		return "JUMP_IF_FALSE"
	case OpJumpIfTrue:
		return "JUMP_IF_TRUE"
	case OpJumpIfBoolFalse:
		return "JUMP_IF_BOOL_FALSE"
	case OpJumpIfBoolTrue:
		return "JUMP_IF_BOOL_TRUE"
	case OpRequireBool:
		return "REQUIRE_BOOL"
	case OpJumpIfUnbound:
		return "JUMP_IF_UNBOUND"
	case OpJumpIfNotNil:
		return "JUMP_IF_NOT_NIL"
	case OpCheckType:
		return "CHECK_TYPE"
	case OpCheckFuel:
		return "CHECK_FUEL"
	case OpForLoopInt:
		return "FOR_LOOP_INT"
	case OpNewList:
		return "NEW_LIST"
	case OpNewMap:
		return "NEW_MAP"
	case OpNewMapShape:
		return "NEW_MAP_SHAPE"
	case OpLoadConstMap:
		return "LOAD_CONST_MAP"
	case OpIndexGet:
		return "INDEX_GET"
	case OpIndexSet:
		return "INDEX_SET"
	case OpSlice:
		return "SLICE"
	case OpForIterNew:
		return "FOR_ITER_NEW"
	case OpForIterNxt:
		return "FOR_ITER_NXT"
	case OpForIterNxtKV:
		return "FOR_ITER_NXT_KV"
	case OpCallBuiltin:
		return "CALL_BUILTIN"
	case OpCallRawBuiltin:
		return "CALL_RAW_BUILTIN"
	case OpCallFn:
		return "CALL_FN"
	case OpCallRef:
		return "CALL_REF"
	case OpReturn:
		return "RETURN"
	case OpMultiMark:
		return "MULTI_MARK"
	case OpMultiPush:
		return "MULTI_PUSH"
	case OpMultiUnpack:
		return "MULTI_UNPACK"
	case OpDebugHook:
		return "DEBUG_HOOK"
	default:
		return fmt.Sprintf("OP_%d", op)
	}
}

// String returns the human-readable name for EvalProfile.
func (p EvalProfile) String() string {
	switch p {
	case ProfilePipelineV1:
		return "PipelineV1"
	case ProfileArbiterV2:
		return "ArbiterV2"
	default:
		return fmt.Sprintf("EvalProfile(%d)", p)
	}
}

// ParseEvalProfile parses a profile string ("pipeline"/"v1" or "arbiter"/"v2").
func ParseEvalProfile(name string, fallback EvalProfile) (EvalProfile, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "":
		return fallback, nil
	case "pipeline", "pipelinev1", "v1":
		return ProfilePipelineV1, nil
	case "arbiter", "arbiterv2", "v2":
		return ProfileArbiterV2, nil
	default:
		return fallback, fmt.Errorf("unsupported profile %q (expected pipeline or arbiter)", name)
	}
}

// String formats an EffectFlags bitmask as pipe-separated flag names.
func (e EffectFlags) String() string {
	if e == EffectPure {
		return "pure"
	}
	type flagEntry struct {
		bit  EffectFlags
		name string
	}
	table := []flagEntry{
		{EffectReadPoint, "read_point"},
		{EffectWritePoint, "write_point"},
		{EffectDropPoint, "drop_point"},
		{EffectCreatePoint, "create_point"},
		{EffectCache, "cache"},
		{EffectWindow, "window"},
		{EffectAggregate, "aggregate"},
		{EffectNetwork, "network"},
		{EffectTrigger, "trigger"},
		{EffectNonDet, "nondet"},
	}
	parts := make([]string, 0, 4)
	rem := e
	for _, entry := range table {
		if rem&entry.bit != 0 {
			parts = append(parts, entry.name)
			rem &^= entry.bit
		}
	}
	if rem != 0 {
		parts = append(parts, fmt.Sprintf("0x%x", uint32(rem)))
	}
	return strings.Join(parts, "|")
}

func debugHookKindName(kind uint8) string {
	switch kind {
	case DebugHookLine:
		return "LINE"
	case DebugHookCall:
		return "CALL"
	case DebugHookReturn:
		return "RETURN"
	case DebugHookBuiltinPre:
		return "BUILTIN_PRE"
	case DebugHookBuiltinPost:
		return "BUILTIN_POST"
	default:
		return fmt.Sprintf("HOOK_%d", kind)
	}
}

func cmpOpSymbol(cmpKind uint8) string {
	switch cmpKind {
	case forLoopCmpLt:
		return "<"
	case forLoopCmpLte:
		return "<="
	case forLoopCmpGt:
		return ">"
	case forLoopCmpGte:
		return ">="
	case cmpImmEq:
		return "=="
	case cmpImmNeq:
		return "!="
	default:
		return fmt.Sprintf("cmp(%d)", cmpKind)
	}
}

func formatDisasmPos(pos token.LnColPos) string {
	if pos.Ln > 0 {
		if pos.Col > 0 {
			return fmt.Sprintf("L%d:%d", pos.Ln, pos.Col)
		}
		return fmt.Sprintf("L%d", pos.Ln)
	}
	return "-"
}

func formatConstValue(p *Program, v Value) string {
	switch v.Kind {
	case KindNil:
		return "nil"
	case KindUnbound:
		return "<unbound>"
	case KindVoid:
		return "<void>"
	case KindBool:
		if v.Bool() {
			return "true"
		}
		return "false"
	case KindInt:
		return fmt.Sprintf("%d", v.Int())
	case KindFloat:
		f := v.Float()
		if math.IsNaN(f) {
			return "NaN"
		}
		if math.IsInf(f, 1) {
			return "+Inf"
		}
		if math.IsInf(f, -1) {
			return "-Inf"
		}
		return fmt.Sprintf("%g", f)
	case KindString:
		s := v.Str
		if len(s) > 64 {
			s = truncateUTF8(s, 64) + "..."
		}
		return fmt.Sprintf("%q", s)
	case KindList:
		if v.Flags&ValueFlagConstList != 0 && p != nil && v.Ref > 0 && int(v.Ref) <= len(p.ConstLists) {
			return fmt.Sprintf("const_list[%d](len=%d)", v.Ref-1, len(p.ConstLists[v.Ref-1]))
		}
		return fmt.Sprintf("list#%d", v.Ref)
	case KindMap:
		return fmt.Sprintf("map#%d", v.Ref)
	case KindExternal:
		return fmt.Sprintf("external#%d", v.Ref)
	default:
		return v.Kind.String()
	}
}

func formatRegOrOmit(reg uint16) string {
	if reg == NoReg {
		return ""
	}
	return fmt.Sprintf("R%d", reg)
}

func (p *Program) resolveKeyName(idx uint16) string {
	if p != nil && int(idx) < len(p.Keys) {
		return fmt.Sprintf("%q", p.Keys[idx])
	}
	return fmt.Sprintf("key#%d", idx)
}

func (p *Program) resolveBuiltinName(id uint16) string {
	if p != nil && int(id) < len(p.Builtins) && p.Builtins[id] != nil {
		return p.Builtins[id].FullName()
	}
	return fmt.Sprintf("builtin#%d", id)
}

func (p *Program) resolveFnName(id uint16) string {
	if p != nil && int(id) < len(p.Functions) {
		name := p.Functions[id].Name
		if name == "" {
			return fmt.Sprintf("fn#%d", id)
		}
		return name
	}
	return fmt.Sprintf("fn#%d", id)
}

func (p *Program) resolveRefName(id uint16) string {
	if p != nil && int(id) < len(p.RefNames) {
		return fmt.Sprintf("%q", p.RefNames[id])
	}
	return fmt.Sprintf("ref#%d", id)
}

// FormatInst formats a single instruction at pc with line annotations and
// resolved constants, keys, builtins, functions, and references.
func (p *Program) FormatInst(pc uint32) string {
	if p == nil || int(pc) >= len(p.Code) {
		return fmt.Sprintf("%04d  <invalid pc>", pc)
	}
	inst := p.Code[pc]
	pos := token.InvalidLnColPos
	if int(pc) < len(p.Positions) {
		pos = p.Positions[pc]
	}

	op := inst.Op()
	a := inst.A()
	b := inst.B()
	c := inst.C()
	aux := inst.Aux()

	var detail string
	switch op {
	case OpNop, OpHalt, OpExit, OpMultiMark:
		detail = ""
	case OpLoadConst:
		valStr := fmt.Sprintf("K[%d]", b)
		if int(b) < len(p.Consts) {
			valStr = fmt.Sprintf("K[%d] ; %s", b, formatConstValue(p, p.Consts[b]))
		}
		detail = fmt.Sprintf("R%d = %s", a, valStr)
	case OpLoadIntImm:
		detail = fmt.Sprintf("R%d = %d", a, inst.SBx())
	case OpLoadNil:
		detail = fmt.Sprintf("R%d = nil", a)
	case OpLoadBool:
		detail = fmt.Sprintf("R%d = %t", a, b != 0)
	case OpLoadUnbound:
		detail = fmt.Sprintf("R%d = <unbound>", a)
	case OpMove:
		detail = fmt.Sprintf("R%d = R%d", a, b)
	case OpLoadVarOrInput:
		src := "<input>"
		if a != NoReg {
			src = fmt.Sprintf("R%d", a)
		}
		fallback := "nil"
		if aux != 0 {
			fallback = "unbound"
		}
		detail = fmt.Sprintf("R%d = %s | input[%d] (%s, miss=%s)", c, src, b, p.resolveKeyName(b), fallback)
	case OpRequireBound:
		detail = fmt.Sprintf("R%d", a)
	case OpAdd, OpSub, OpMul, OpAddInt, OpSubInt, OpMulInt, OpAddFloat, OpSubFloat, OpMulFloat,
		OpDiv, OpMod, OpEq, OpNeq, OpLt, OpLte, OpGt, OpGte, OpIn:
		detail = fmt.Sprintf("R%d = R%d, R%d", a, b, c)
	case OpAddIntImm, OpMulIntImm, OpModIntImm:
		detail = fmt.Sprintf("R%d = R%d, %d", a, b, int16(c))
	case OpConcatN:
		detail = fmt.Sprintf("R%d = concat(n=%d, src=R%d)", a, b, c)
	case OpNeg, OpPos, OpNot:
		detail = fmt.Sprintf("R%d = R%d", a, b)
	case OpInConstList:
		extra := ""
		if int(c) < len(p.ConstLists) {
			extra = fmt.Sprintf(" ; len=%d", len(p.ConstLists[c]))
		}
		detail = fmt.Sprintf("R%d = R%d in ConstLists[%d]%s", a, b, c, extra)
	case OpInConstSet:
		opWord := "in"
		if aux != 0 {
			opWord = "not in"
		}
		extra := ""
		if int(c) < len(p.ConstSets) {
			cs := &p.ConstSets[c]
			n := len(cs.Strs)
			if cs.Kind == KindInt {
				n = len(cs.Ints)
			}
			extra = fmt.Sprintf(" ; %s len=%d", cs.Kind.String(), n)
		}
		detail = fmt.Sprintf("R%d = R%d %s ConstSets[%d]%s", a, b, opWord, c, extra)
	case OpCmpLtJumpFalse, OpCmpLteJumpFalse, OpCmpGtJumpFalse, OpCmpGteJumpFalse, OpCmpEqJumpFalse, OpCmpNeqJumpFalse,
		OpCmpLtIntJumpFalse, OpCmpLteIntJumpFalse, OpCmpGtIntJumpFalse, OpCmpGteIntJumpFalse, OpCmpEqIntJumpFalse, OpCmpNeqIntJumpFalse:
		detail = fmt.Sprintf("R%d, R%d -> PC=%04d", a, b, c)
	case OpCmpIntImmJumpFalse:
		detail = fmt.Sprintf("!(R%d %s %d) -> PC=%04d", a, cmpOpSymbol(aux), int16(b), c)
	case OpJump:
		detail = fmt.Sprintf("-> PC=%04d", c)
	case OpJumpIfFalse, OpJumpIfTrue, OpJumpIfBoolFalse, OpJumpIfBoolTrue, OpJumpIfUnbound, OpJumpIfNotNil:
		detail = fmt.Sprintf("R%d -> PC=%04d", a, c)
	case OpRequireBool:
		opStr := "&&"
		if aux != 0 {
			opStr = "||"
		}
		detail = fmt.Sprintf("R%d (%s)", a, opStr)
	case OpCheckType:
		detail = fmt.Sprintf("R%d is %s", a, Kind(b).String())
	case OpCheckFuel:
		if aux != 0 {
			detail = "immediate_signal=true"
		}
	case OpForLoopInt:
		step := int64(int8(aux<<2) >> 2)
		cmpKind := aux >> 6
		detail = fmt.Sprintf("idx=R%d lim=R%d step=%d cmp=%s -> PC=%04d", a, b, step, cmpOpSymbol(cmpKind), c)
	case OpNewList:
		detail = fmt.Sprintf("R%d = list(n=%d, src=R%d)", a, b, c)
	case OpNewMap:
		detail = fmt.Sprintf("R%d = map(pairs=%d, src=R%d)", a, b, c)
	case OpNewMapShape:
		extra := ""
		if int(b) < len(p.MapShapes) {
			extra = fmt.Sprintf(" ; keys=%d", len(p.MapShapes[b].Keys))
		}
		detail = fmt.Sprintf("R%d = map_shape[%d](src=R%d)%s", a, b, c, extra)
	case OpLoadConstMap:
		extra := ""
		if int(b) < len(p.ConstMaps) {
			extra = fmt.Sprintf(" ; entries=%d", len(p.ConstMaps[b].Entries))
		}
		detail = fmt.Sprintf("R%d = const_map[%d]%s", a, b, extra)
	case OpIndexGet:
		if aux != 0 {
			detail = fmt.Sprintf("R%d = R%d[R%d] (intermediate)", a, b, c)
		} else {
			detail = fmt.Sprintf("R%d = R%d[R%d]", a, b, c)
		}
	case OpIndexSet:
		detail = fmt.Sprintf("R%d[R%d] = R%d", a, b, c)
	case OpSlice:
		if int(c) < len(p.SliceSpecs) {
			sp := p.SliceSpecs[c]
			detail = fmt.Sprintf("R%d = R%d[%s:%s:%s]", a, b, formatRegOrOmit(sp.StartReg), formatRegOrOmit(sp.EndReg), formatRegOrOmit(sp.StepReg))
		} else {
			detail = fmt.Sprintf("R%d = slice(R%d, spec=%d)", a, b, c)
		}
	case OpForIterNew:
		detail = fmt.Sprintf("iter[%d] = iter(R%d)", a, b)
	case OpForIterNxt:
		detail = fmt.Sprintf("iter[%d] -> R%d, end=PC=%04d", a, b, c)
	case OpForIterNxtKV:
		detail = fmt.Sprintf("iter[%d] -> R%d, R%d, end=PC=%04d", a, b, b+1, c)
	case OpCallBuiltin:
		detail = p.formatCallBuiltinDetail(a, b, c, aux)
	case OpCallRawBuiltin:
		detail = p.formatCallRawBuiltinDetail(b, c)
	case OpCallFn:
		retDesc := "ret=discard"
		if c == NoReg && aux == MultiBufRetCount {
			retDesc = "ret=multiBuf"
		} else if rc := aux & 0x0f; rc > 0 {
			retDesc = fmt.Sprintf("ret=R%d..R%d", c, c+uint16(rc)-1)
		}
		detail = fmt.Sprintf("%s (fn#%d) args=R%d %s", p.resolveFnName(b), b, a, retDesc)
	case OpCallRef:
		detail = fmt.Sprintf("ref[%d] (%s)", a, p.resolveRefName(a))
	case OpReturn:
		if b == 0 {
			detail = "void"
		} else {
			detail = fmt.Sprintf("R%d..R%d (n=%d)", a, a+b-1, b)
		}
	case OpMultiPush:
		detail = fmt.Sprintf("R%d", a)
	case OpMultiUnpack:
		detail = fmt.Sprintf("R%d..R%d (n=%d)", a, a+b-1, b)
	case OpDebugHook:
		detail = p.formatDebugHookDetail(a, b, c, aux)
	default:
		detail = fmt.Sprintf("A=%d B=%d C=%d Aux=%d", a, b, c, aux)
	}

	if detail == "" {
		return fmt.Sprintf("%04d  %-8s  %-18s", pc, formatDisasmPos(pos), op.String())
	}
	return fmt.Sprintf("%04d  %-8s  %-18s  %s", pc, formatDisasmPos(pos), op.String(), detail)
}

func (p *Program) formatCallBuiltinDetail(argBase, builtinID, siteID uint16, argc uint8) string {
	bName := p.resolveBuiltinName(builtinID)
	argsDesc := "()"
	if argc > 0 {
		argsDesc = fmt.Sprintf("(R%d..R%d, argc=%d)", argBase, argBase+uint16(argc)-1, argc)
	}
	retDesc := ""
	if int(siteID) < len(p.CallSites) {
		site := &p.CallSites[siteID]
		if site.RetCount == MultiBufRetCount {
			retDesc = " -> multiBuf"
		} else if site.RetBase != NoReg && site.RetCount > 0 {
			retDesc = fmt.Sprintf(" -> R%d..R%d", site.RetBase, site.RetBase+uint16(site.RetCount)-1)
		}
	}
	return fmt.Sprintf("%s%s site=%d%s", bName, argsDesc, siteID, retDesc)
}

func (p *Program) formatCallRawBuiltinDetail(builtinID, siteID uint16) string {
	bName := p.resolveBuiltinName(builtinID)
	extra := ""
	if int(siteID) < len(p.CallSites) {
		site := &p.CallSites[siteID]
		if site.RetCount == MultiBufRetCount {
			extra = fmt.Sprintf(" argc=%d -> multiBuf", site.ArgCount)
		} else if site.RetBase != NoReg && site.RetCount > 0 {
			extra = fmt.Sprintf(" argc=%d -> R%d..R%d", site.ArgCount, site.RetBase, site.RetBase+uint16(site.RetCount)-1)
		} else {
			extra = fmt.Sprintf(" argc=%d", site.ArgCount)
		}
	}
	return fmt.Sprintf("%s site=%d%s", bName, siteID, extra)
}

func (p *Program) formatDebugHookDetail(a, b, c uint16, kind uint8) string {
	kName := debugHookKindName(kind)
	switch kind {
	case DebugHookLine:
		return kName
	case DebugHookCall:
		return fmt.Sprintf("%s fn=%s (#%d)", kName, p.resolveFnName(a), a)
	case DebugHookReturn:
		if c != 0 {
			return fmt.Sprintf("%s (exit)", kName)
		}
		if b == 0 {
			return fmt.Sprintf("%s void", kName)
		}
		return fmt.Sprintf("%s R%d..R%d (n=%d)", kName, a, a+b-1, b)
	case DebugHookBuiltinPre:
		if a == NoReg {
			return fmt.Sprintf("%s %s (raw, site=%d)", kName, p.resolveBuiltinName(b), c)
		}
		return fmt.Sprintf("%s %s (args=R%d, site=%d)", kName, p.resolveBuiltinName(b), a, c)
	case DebugHookBuiltinPost:
		if a == NoReg {
			return fmt.Sprintf("%s %s (site=%d)", kName, p.resolveBuiltinName(b), c)
		}
		return fmt.Sprintf("%s %s (ret=R%d, site=%d)", kName, p.resolveBuiltinName(b), a, c)
	default:
		return fmt.Sprintf("%s A=%d B=%d C=%d", kName, a, b, c)
	}
}

// Disassemble returns a human-readable disassembly listing of the entire Program,
// including metadata, keys, refs, constants, builtins, functions, lexical scopes,
// local variable ranges, and line-annotated bytecode instructions.
func (p *Program) Disassemble() string {
	if p == nil {
		return "<nil program>\n"
	}
	var sb strings.Builder
	writef := func(format string, args ...any) {
		_, _ = fmt.Fprintf(&sb, format, args...)
	}
	writef("Program: %s\n", p.Name)
	writef("  Profile: %s  MinABI: %d  CompatFloatIntEq: %t  HasHostCalls: %t  DebugHooks: %t\n",
		p.Profile.String(), p.MinLanguageABI, p.CompatFloatIntEq, p.HasHostCalls, p.HasDebugHooks())
	writef("  Effects: %s\n", p.Effects.String())
	if len(p.InputKeys) > 0 {
		writef("  InputKeys: [%s]\n", strings.Join(p.InputKeys, ", "))
	}
	if len(p.OutputKeys) > 0 {
		writef("  OutputKeys: [%s]\n", strings.Join(p.OutputKeys, ", "))
	}
	if len(p.Keys) > 0 {
		writef("  Keys (%d):\n", len(p.Keys))
		for i, k := range p.Keys {
			writef("    [%d] %q\n", i, k)
		}
	}
	if len(p.RefNames) > 0 {
		writef("  Refs (%d):\n", len(p.RefNames))
		for i, refName := range p.RefNames {
			linked := "unlinked"
			if i < len(p.Refs) && p.Refs[i] != nil {
				linked = "linked"
			}
			writef("    [%d] %q (%s)\n", i, refName, linked)
		}
	}
	if len(p.Consts) > 0 {
		writef("  Consts (%d):\n", len(p.Consts))
		for i, cv := range p.Consts {
			writef("    K[%d] (%s) = %s\n", i, cv.Kind.String(), formatConstValue(p, cv))
		}
	}
	if len(p.ConstLists) > 0 {
		writef("  ConstLists (%d):\n", len(p.ConstLists))
		for i, list := range p.ConstLists {
			elems := make([]string, 0, len(list))
			limit := len(list)
			if limit > 8 {
				limit = 8
			}
			for j := 0; j < limit; j++ {
				elems = append(elems, formatConstValue(p, list[j]))
			}
			suffix := ""
			if len(list) > limit {
				suffix = fmt.Sprintf(", ...(+%d)", len(list)-limit)
			}
			writef("    ConstLists[%d] = [%s%s]\n", i, strings.Join(elems, ", "), suffix)
		}
	}
	if len(p.ConstSets) > 0 {
		writef("  ConstSets (%d):\n", len(p.ConstSets))
		for i := range p.ConstSets {
			cs := &p.ConstSets[i]
			n := len(cs.Strs)
			if cs.Kind == KindInt {
				n = len(cs.Ints)
			}
			writef("    ConstSets[%d] (%s, len=%d)\n", i, cs.Kind.String(), n)
		}
	}
	if len(p.ConstMaps) > 0 {
		writef("  ConstMaps (%d):\n", len(p.ConstMaps))
		for i := range p.ConstMaps {
			entries := p.ConstMaps[i].Entries
			limit := len(entries)
			if limit > 8 {
				limit = 8
			}
			quoted := make([]string, 0, limit)
			for j := 0; j < limit; j++ {
				quoted = append(quoted, fmt.Sprintf("%q", entries[j].key))
			}
			suffix := ""
			if len(entries) > limit {
				suffix = fmt.Sprintf(", ...(+%d)", len(entries)-limit)
			}
			writef("    ConstMaps[%d] = {%s%s} (len=%d)\n", i, strings.Join(quoted, ", "), suffix, len(entries))
		}
	}
	if len(p.MapShapes) > 0 {
		writef("  MapShapes (%d):\n", len(p.MapShapes))
		for i := range p.MapShapes {
			keys := p.MapShapes[i].Keys
			limit := len(keys)
			if limit > 8 {
				limit = 8
			}
			quoted := make([]string, 0, limit)
			for j := 0; j < limit; j++ {
				quoted = append(quoted, fmt.Sprintf("%q", keys[j]))
			}
			suffix := ""
			if len(keys) > limit {
				suffix = fmt.Sprintf(", ...(+%d)", len(keys)-limit)
			}
			writef("    MapShapes[%d] = {%s%s}\n", i, strings.Join(quoted, ", "), suffix)
		}
	}
	if len(p.Builtins) > 0 {
		writef("  Builtins (%d):\n", len(p.Builtins))
		for i, sp := range p.Builtins {
			if sp == nil {
				writef("    [%d] <nil>\n", i)
				continue
			}
			mode := "tier1"
			if sp.RawInvoke != nil {
				mode = "raw"
			}
			writef("    [%d] %s (%s, effects=%s)\n", i, sp.FullName(), mode, sp.Effects.String())
		}
	}

	if len(p.Functions) == 0 {
		if len(p.Code) > 0 {
			sb.WriteString("  Code:\n")
			for pc := uint32(0); int(pc) < len(p.Code); pc++ {
				writef("    %s\n", p.FormatInst(pc))
			}
		}
		return sb.String()
	}

	writef("Functions (%d):\n", len(p.Functions))
	for fnIdx := range p.Functions {
		fn := &p.Functions[fnIdx]
		endPC := uint32(len(p.Code))
		if fnIdx+1 < len(p.Functions) && p.Functions[fnIdx+1].StartPC > fn.StartPC {
			endPC = p.Functions[fnIdx+1].StartPC
		}
		if int(endPC) > len(p.Code) {
			endPC = uint32(len(p.Code))
		}
		writef("  fn #%d %q  startPC=%04d  endPC=%04d  params=%d  maxRegs=%d  iters=%d\n",
			fnIdx, fn.Name, fn.StartPC, endPC, fn.NumParams, fn.MaxRegs, fn.NumIters)
		if len(fn.Locals) > 0 {
			sb.WriteString("    Locals:\n")
			for _, lv := range fn.Locals {
				writef("      R%-3d %-16s depth=%d  pc=[%04d, %04d)\n",
					lv.Slot, lv.Name, lv.Depth, lv.StartPC, lv.EndPC)
			}
		}
		if len(fn.Scopes) > 0 {
			sb.WriteString("    Scopes:\n")
			for _, sc := range fn.Scopes {
				writef("      depth=%d  pc=[%04d, %04d)\n", sc.Depth, sc.StartPC, sc.EndPC)
			}
		}
		sb.WriteString("    Code:\n")
		for pc := fn.StartPC; pc < endPC; pc++ {
			writef("      %s\n", p.FormatInst(pc))
		}
	}
	return sb.String()
}
