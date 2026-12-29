// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/GuanceCloud/grok"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/token"
)

// CompileContext exposes compile-time state to FunctionSpec.Check hooks so
// builtins can validate/precompile arguments, project input/output keys,
// record static side-effects, manage lexically-scoped grok patterns, and
// register use() script references.
type CompileContext struct {
	c *compiler
}

// Profile returns the EvalProfile of the program being compiled.
func (ctx *CompileContext) Profile() EvalProfile {
	return ctx.c.prog.Profile
}

// ScriptName returns the logical script name being compiled.
func (ctx *CompileContext) ScriptName() string {
	return ctx.c.prog.Name
}

// CompileOptions returns the CompileOptions passed to compilation.
func (ctx *CompileContext) CompileOptions() CompileOptions {
	return ctx.c.opts
}

// RecordInputKey records key into Program.Keys and Program.InputKeys.
func (ctx *CompileContext) RecordInputKey(key string) {
	if key == "" {
		return
	}
	_, _ = ctx.c.internKey(key, ctx.c.curCallPos)
}

// RecordOutputKey records key into Program.OutputKeys.
func (ctx *CompileContext) RecordOutputKey(key string) {
	if key == "" {
		return
	}
	if ctx.c.prog.Profile == ProfilePipelineV1 && key == "_" {
		key = "message"
	}
	ctx.c.outputSet[key] = struct{}{}
}

// RecordEffect merges static effect flags into Program.Effects.
func (ctx *CompileContext) RecordEffect(ef EffectFlags) {
	ctx.c.prog.Effects |= ef
}

// SetPattern defines a grok pattern in the current lexical block scope.
func (ctx *CompileContext) SetPattern(name, val string) {
	if len(ctx.c.scopes) == 0 {
		return
	}
	top := &ctx.c.scopes[len(ctx.c.scopes)-1]
	if top.patterns == nil {
		top.patterns = make(map[string]string)
	}
	top.patterns[name] = val
	if top.compiledPatterns != nil {
		delete(top.compiledPatterns, name)
	}
	if ctx.c.v1CheckTask != nil {
		if deP, err := grok.DenormalizePattern(val, ctx.c.v1CheckTask); err == nil {
			ctx.c.v1CheckTask.SetPattern(name, deP)
		}
	}
}

// SetCompiledPattern stores an already-denormalized *grok.GrokPattern in the
// current lexical block scope so subsequent redefinitions of referenced names
// cannot retroactively alter this pattern's expansion or typed captures.
func (ctx *CompileContext) SetCompiledPattern(name string, gp *grok.GrokPattern) {
	if len(ctx.c.scopes) == 0 || gp == nil {
		return
	}
	top := &ctx.c.scopes[len(ctx.c.scopes)-1]
	if top.compiledPatterns == nil {
		top.compiledPatterns = make(map[string]*grok.GrokPattern)
	}
	top.compiledPatterns[name] = gp
	if top.patterns == nil {
		top.patterns = make(map[string]string)
	}
	top.patterns[name] = gp.Pattern()
	if ctx.c.v1CheckTask != nil {
		ctx.c.v1CheckTask.SetPattern(name, gp)
	}
}

// GetCompiledPattern resolves a pre-denormalized grok pattern walking lexical
// scopes innermost to outermost.
func (ctx *CompileContext) GetCompiledPattern(name string) (*grok.GrokPattern, bool) {
	for i := len(ctx.c.scopes) - 1; i >= 0; i-- {
		sc := &ctx.c.scopes[i]
		if sc.compiledPatterns != nil {
			if gp, ok := sc.compiledPatterns[name]; ok && gp != nil {
				return gp, true
			}
		}
		if sc.patterns != nil {
			if _, ok := sc.patterns[name]; ok {
				// Inner scope shadowed name with a raw string pattern; stop here.
				return nil, false
			}
		}
	}
	return nil, false
}

// GetPattern resolves a grok pattern walking lexical scopes innermost to outermost.
func (ctx *CompileContext) GetPattern(name string) (string, bool) {
	for i := len(ctx.c.scopes) - 1; i >= 0; i-- {
		if ctx.c.scopes[i].patterns != nil {
			if v, ok := ctx.c.scopes[i].patterns[name]; ok {
				return v, true
			}
		}
	}
	return "", false
}

// RegisterRefScript registers a referenced child script (for use() linking)
// and returns its Program.Refs slot index.
func (ctx *CompileContext) RegisterRefScript(name string) (uint16, bool) {
	return ctx.c.registerRefScript(name, ctx.c.curCallPos)
}

func (ctx *CompileContext) legacyV1CheckTask() *runtime.Task {
	return ctx.c.ensureV1CheckTask()
}

func (ctx *CompileContext) legacyV2CheckTask() *runtimev2.Task {
	return ctx.c.ensureV2CheckTask()
}

func (ctx *CompileContext) recordScopePatternRaw(name, val string) {
	if len(ctx.c.scopes) == 0 {
		return
	}
	top := &ctx.c.scopes[len(ctx.c.scopes)-1]
	if top.patterns == nil {
		top.patterns = make(map[string]string)
	}
	top.patterns[name] = val
}

// CompileOptions configures AST-to-bytecode compilation.
type CompileOptions struct {
	Profile              EvalProfile
	Registry             *FunctionRegistry
	CompatFloatIntEq     bool
	LanguageABI          parser.LanguageABI // 0 or LanguageABILegacy = legacy; LanguageABIWave1 = Wave 1
	DisableOptimizations bool               // disable compiler optimization passes (for debugging/diagnostics)
	Debug                bool               // emit OpDebugHook instrumentation & preserve statement boundaries
}

func (c *compiler) optimizationsEnabled() bool {
	return !c.opts.DisableOptimizations && !c.opts.Debug
}

// CompileSource parses Platypus source and compiles its AST into an immutable Program.
func CompileSource(name, src string, opts CompileOptions) (*Program, error) {
	return compileSourceInternal(name, src, opts, nil)
}

func compileSourceInternal(name, src string, opts CompileOptions, ssaOut *string) (*Program, error) {
	if opts.LanguageABI >= parser.LanguageABIWave1 {
		res := parser.ParsePipelineWithOptions(name, src, parser.ParseOptions{
			LanguageABI: opts.LanguageABI,
		})
		if len(res.Errors) > 0 {
			return nil, res.Errors[0]
		}
		prog, err := compileASTInternal(name, res.Stmts, opts, ssaOut)
		if err != nil {
			return nil, err
		}
		if int(res.MinLanguageABI) > prog.MinLanguageABI {
			prog.MinLanguageABI = int(res.MinLanguageABI)
		}
		return prog, nil
	}
	stmts, err := parser.ParsePipeline(name, src)
	if err != nil {
		return nil, err
	}
	return compileASTInternal(name, stmts, opts, ssaOut)
}

type userFnInfo struct {
	id         uint16
	decl       *ast.FnDecl
	minArgs    int
	paramNames []string
	paramIndex map[string]int
}

type defaultParamKey struct {
	fnID     uint16
	paramIdx int
}

// CompileAST compiles an existing Platypus AST directly into an immutable Program.
func CompileAST(name string, stmts ast.Stmts, opts CompileOptions) (*Program, error) {
	return compileASTInternal(name, stmts, opts, nil)
}

func compileASTInternal(name string, stmts ast.Stmts, opts CompileOptions, ssaOut *string) (*Program, error) {
	initCodeCap := len(stmts) * 8
	if initCodeCap < 32 {
		initCodeCap = 32
	}
	if initCodeCap > 4096 {
		initCodeCap = 4096
	}
	initPosCap := initCodeCap / 4
	if initPosCap < 8 {
		initPosCap = 8
	}
	c := &compiler{
		prog: &Program{
			Name:             name,
			Profile:          opts.Profile,
			MinLanguageABI:   int(parser.LanguageABILegacy),
			CompatFloatIntEq: opts.CompatFloatIntEq,
			Code:             make([]Inst, 0, initCodeCap),
			PosTable:         make([]PosSpan, 0, initPosCap),
		},
		opts:         opts,
		reg:          opts.Registry,
		maybeUnbound: make(map[uint16]bool),
		constIndex:   make(map[constKey]uint16),
		keyIndex:     make(map[string]uint16),
		builtinIDs:   make(map[string]uint16),
		inputSet:     make(map[string]struct{}),
		outputSet:    make(map[string]struct{}),
		userFns:      make(map[string]*userFnInfo),
	}
	c.compileCtx = &CompileContext{c: c}
	defer c.cleanupCheckTasks()

	// Pass 1: collect top-level Wave 1 fn declarations (enabling forward & recursive calls).
	var fnOrder []*userFnInfo
	topStmts := make(ast.Stmts, 0, len(stmts))
	for _, st := range stmts {
		if st != nil && st.NodeType == ast.TypeFnDecl {
			c.markWave1()
			decl := st.FnDecl()
			if _, exists := c.userFns[decl.Name]; exists {
				return nil, c.compileErr(decl.NamePos, "duplicate fn declaration: %s", decl.Name)
			}
			if len(decl.Params) > math.MaxUint16 {
				return nil, c.compileErr(decl.NamePos, "fn `%s` has too many parameters: %d", decl.Name, len(decl.Params))
			}
			if len(decl.ReturnTypes) > 0x0f {
				return nil, c.compileErr(decl.NamePos, "fn `%s` has too many return types: %d (max 15)", decl.Name, len(decl.ReturnTypes))
			}
			for _, rt := range decl.ReturnTypes {
				if rt != "" {
					if _, ok := typeNameToKind(rt); !ok {
						return nil, c.compileErr(decl.NamePos, "unknown return type: %s", rt)
					}
				}
			}
			paramNames := make([]string, len(decl.Params))
			paramIndex := make(map[string]int, len(decl.Params))
			minArgs := 0
			for idx, param := range decl.Params {
				paramNames[idx] = param.Name
				pName := c.normalizeVarName(param.Name)
				if _, dup := paramIndex[pName]; dup {
					return nil, c.compileErr(param.NamePos, "duplicate parameter name: %s", param.Name)
				}
				paramIndex[pName] = idx
				if param.Default == nil {
					minArgs++
				}
			}
			info := &userFnInfo{
				id:         uint16(len(fnOrder) + 1), // FnID 0 is top-level entry
				decl:       decl,
				minArgs:    minArgs,
				paramNames: paramNames,
				paramIndex: paramIndex,
			}
			c.userFns[decl.Name] = info
			fnOrder = append(fnOrder, info)
			continue
		}
		topStmts = append(topStmts, st)
	}

	// Pass 2A: compile top-level entry (FnID 0).
	c.pushScope(false)
	if c.opts.Debug && len(topStmts) > 0 {
		c.emitDebugHook(DebugHookCall, 0, 0, 0, topStmts[0].StartPos())
	}
	if err := c.compileStmts(topStmts); err != nil {
		return nil, err
	}
	if c.opts.Debug && len(topStmts) > 0 {
		c.emitDebugHook(DebugHookReturn, 0, 0, 0, topStmts[len(topStmts)-1].StartPos())
	}
	c.emit(EncodeABC(OpHalt, 0, 0, 0, 0), token.InvalidLnColPos)
	c.closeTopScope()

	c.prog.Functions = make([]FunctionProto, 1, 1+len(fnOrder))
	c.prog.Functions[0] = FunctionProto{
		Name:       name,
		StartPC:    0,
		NumParams:  0,
		MaxRegs:    c.maxRegs,
		NumIters:   c.maxIters,
		LocalNames: c.localNames,
		Locals:     c.fnLocals,
		Scopes:     c.fnScopes,
	}

	// Pass 2B: compile each user-defined fn declaration (FnID 1..N).
	for _, info := range fnOrder {
		proto, err := c.compileFnDecl(info)
		if err != nil {
			return nil, err
		}
		c.prog.Functions = append(c.prog.Functions, proto)
	}

	if c.optimizationsEnabled() {
		optimizeProgramWithSSA(c.prog, ssaOut)
	} else if ssaOut != nil {
		*ssaOut = c.prog.DisassembleSSA()
	}

	if len(c.prog.Code) > maxCodeLen {
		return nil, c.compileErr(token.InvalidLnColPos, "bytecode length limit exceeded: %d", len(c.prog.Code))
	}
	if len(c.keyIndex) > 0 {
		c.prog.keyIndex = c.keyIndex
	}

	if len(c.inputSet) > 0 {
		keys := make([]string, 0, len(c.inputSet))
		for k := range c.inputSet {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		c.prog.InputKeys = keys
	}
	if len(c.outputSet) > 0 {
		keys := make([]string, 0, len(c.outputSet))
		for k := range c.outputSet {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		c.prog.OutputKeys = keys
	}
	if c.hasRawBuiltins && c.reg != nil {
		c.prog.initLegacyDispatch(c.reg)
	}
	if !c.opts.Debug {
		pruneUnusedScopes(c.prog)
	}
	for i := range c.prog.Functions {
		c.prog.Functions[i].buildLocalIndex()
	}
	c.prog.trimMemory()

	return c.prog, nil
}

func instMaySetLocal(prog *Program, inst Inst) bool {
	switch inst.Op() {
	case OpCallBuiltin:
		bid := int(inst.B())
		if bid >= len(prog.Builtins) || prog.Builtins[bid] == nil || !prog.Builtins[bid].NoLocalMutation {
			return true
		}
		sid := int(inst.C())
		if sid < len(prog.CallSites) && len(prog.CallSites[sid].ArgNames) > 0 {
			return true
		}
		return false
	case OpCallRawBuiltin:
		bid := int(inst.B())
		if bid >= len(prog.Builtins) || prog.Builtins[bid] == nil || !prog.Builtins[bid].NoLocalMutation {
			return true
		}
		return false
	default:
		return false
	}
}

// pruneUnusedScopes removes ScopeRange entries that neither declare any local
// variable nor enclose any instruction capable of mutating dynLocals via
// VM.SetLocal, preserving exact innermostScopeRange behavior and preorder nesting.
func pruneUnusedScopes(prog *Program) {
	if prog == nil {
		return
	}
	var anchors []uint32
	for fnIdx := range prog.Functions {
		fn := &prog.Functions[fnIdx]
		if len(fn.Scopes) == 0 {
			continue
		}
		fnStart, fnEnd := funcCodeBounds(prog, fnIdx)
		anchors = anchors[:0]
		for pc := fnStart; pc < fnEnd; pc++ {
			if instMaySetLocal(prog, prog.Code[pc]) {
				anchors = append(anchors, pc)
			}
		}
		for i := range fn.Locals {
			anchors = append(anchors, fn.Locals[i].StartPC)
		}
		if len(anchors) == 0 {
			fn.Scopes = nil
			continue
		}
		sort.Slice(anchors, func(i, j int) bool { return anchors[i] < anchors[j] })
		w := 0
		for i := range fn.Scopes {
			sc := fn.Scopes[i]
			// Binary search for smallest anchor >= sc.StartPC.
			lo, hi := 0, len(anchors)
			for lo < hi {
				mid := int(uint(lo+hi) >> 1)
				if anchors[mid] < sc.StartPC {
					lo = mid + 1
				} else {
					hi = mid
				}
			}
			if lo < len(anchors) && anchors[lo] < sc.EndPC {
				fn.Scopes[w] = sc
				w++
			}
		}
		fn.Scopes = fn.Scopes[:w]
	}
}

// trimMemory compacts oversized backing arrays on an immutable compiled Program
// so resident programs do not retain 2x append-doubled spare capacity.
func (p *Program) trimMemory() {
	if cap(p.Code) > len(p.Code)+len(p.Code)/4+8 {
		cp := make([]Inst, len(p.Code))
		copy(cp, p.Code)
		p.Code = cp
	}
	if cap(p.Positions) > len(p.Positions)+len(p.Positions)/4+8 {
		cp := make([]token.LnColPos, len(p.Positions))
		copy(cp, p.Positions)
		p.Positions = cp
	}
	if len(p.PosTable) > 0 {
		p.compactPosTable()
	}
	if cap(p.Consts) > len(p.Consts)+len(p.Consts)/4+8 {
		cp := make([]Value, len(p.Consts))
		copy(cp, p.Consts)
		p.Consts = cp
	}
	if cap(p.CallSites) > len(p.CallSites)+len(p.CallSites)/4+8 {
		cp := make([]CallSite, len(p.CallSites))
		copy(cp, p.CallSites)
		p.CallSites = cp
	}
	if cap(p.Keys) > len(p.Keys)+len(p.Keys)/4+8 {
		cp := make([]string, len(p.Keys))
		copy(cp, p.Keys)
		p.Keys = cp
	}
	for i := range p.Functions {
		fn := &p.Functions[i]
		if cap(fn.Locals) > len(fn.Locals)+len(fn.Locals)/4+8 {
			cp := make([]LocalVarDesc, len(fn.Locals))
			copy(cp, fn.Locals)
			fn.Locals = cp
		}
		if cap(fn.Scopes) > len(fn.Scopes)+len(fn.Scopes)/4+8 {
			cp := make([]ScopeRange, len(fn.Scopes))
			copy(cp, fn.Scopes)
			fn.Scopes = cp
		}
	}
}

func (c *compiler) markWave1() {
	if c.prog.MinLanguageABI < int(parser.LanguageABIWave1) {
		c.prog.MinLanguageABI = int(parser.LanguageABIWave1)
	}
}

func typeNameToKind(typeName string) (Kind, bool) {
	switch typeName {
	case "int":
		return KindInt, true
	case "float":
		return KindFloat, true
	case "str":
		return KindString, true
	case "bool":
		return KindBool, true
	case "list":
		return KindList, true
	case "map":
		return KindMap, true
	default:
		return KindInvalid, false
	}
}

func (c *compiler) compileFnDecl(info *userFnInfo) (FunctionProto, error) {
	decl := info.decl
	c.scopes = nil
	c.localNames = nil
	c.fnLocals = nil
	c.fnScopes = nil
	c.maybeUnbound = make(map[uint16]bool)
	c.localHigh = 0
	c.nextReg = 0
	c.maxRegs = 0
	c.nextIter = 0
	c.maxIters = 0
	c.loops = nil
	c.curFn = decl
	c.curFnHasValueRet = false

	startPC := uint32(len(c.prog.Code))
	c.v1CheckFnScopeActive = false
	if c.v1CheckTask != nil {
		c.v1CheckTask.StackEnterNew()
		c.v1CheckFnScopeActive = true
	}
	defer func() {
		if c.v1CheckTask != nil && c.v1CheckFnScopeActive {
			c.v1CheckTask.StackExitCur()
		}
		c.v1CheckFnScopeActive = false
	}()
	c.pushScope(false)

	// Bind parameters directly to registers 0..NumParams-1 (sliding register window!).
	for _, param := range decl.Params {
		if param.Default != nil && c.prog.Profile == ProfileArbiterV2 {
			if err := c.validateArbiterDefaultExpr(param.Default); err != nil {
				return FunctionProto{}, err
			}
		}
		slot, err := c.declareOrResolveVar(param.Name, param.NamePos)
		if err != nil {
			return FunctionProto{}, err
		}
		if param.TypeName != "" {
			kind, ok := typeNameToKind(param.TypeName)
			if !ok {
				return FunctionProto{}, c.compileErr(param.NamePos, "unknown parameter type: %s", param.TypeName)
			}
			c.emit(EncodeABC(OpCheckType, slot, uint16(kind), 0, 0), param.NamePos)
		}
	}

	c.emitDebugHook(DebugHookCall, info.id, 0, 0, decl.NamePos)

	if decl.Body != nil {
		if err := c.compileStmts(decl.Body.Stmts); err != nil {
			return FunctionProto{}, err
		}
	}
	if len(decl.ReturnTypes) > 0 && (decl.Body == nil || !stmtsAlwaysReturn(decl.Body.Stmts)) {
		return FunctionProto{}, c.compileErr(decl.FnPos, "fn `%s` missing return statement", decl.Name)
	}
	if len(decl.ReturnTypes) == 0 && c.curFnHasValueRet {
		// Untyped fn with value returns falls off with implicit nil (1 value).
		nilReg, err := c.allocReg(decl.FnPos)
		if err != nil {
			return FunctionProto{}, err
		}
		c.emit(EncodeABC(OpLoadNil, nilReg, 0, 0, 0), decl.FnPos)
		c.emitDebugHook(DebugHookReturn, nilReg, 1, 0, decl.FnPos)
		c.emit(EncodeABC(OpReturn, nilReg, 1, 0, 0), decl.FnPos)
	} else {
		c.emitDebugHook(DebugHookReturn, 0, 0, 0, decl.FnPos)
		c.emit(EncodeABC(OpReturn, 0, 0, 0, 0), decl.FnPos)
	}
	c.closeTopScope()
	c.curFn = nil

	var paramNames []string
	if len(decl.Params) > 0 {
		paramNames = make([]string, len(decl.Params))
		for i, param := range decl.Params {
			paramNames[i] = param.Name
		}
	}

	var defaultEntryPCs []uint32
	var trampolineMaxRegs uint16
	if info.minArgs < len(decl.Params) {
		bodyMaxRegs := c.maxRegs
		nParams := uint16(len(decl.Params))
		c.localHigh = nParams
		c.nextReg = nParams
		c.maxRegs = nParams
		defaultEntryPCs = make([]uint32, len(decl.Params)-info.minArgs)
		for i := info.minArgs; i < len(decl.Params); i++ {
			defaultEntryPCs[i-info.minArgs] = uint32(len(c.prog.Code))
			// Guard each default slot on KindUnbound so bridged calls that pass
			// named arguments while omitting middle defaults (e.g. score(10, bonus=5))
			// evaluate only the omitted defaults without clobbering supplied values
			// (including explicit nil) or running skipped default side effects.
			evalDefaultJmp := c.emit(EncodeABC(OpJumpIfUnbound, uint16(i), 0, 0, 0), decl.Params[i].NamePos)
			skipDefaultJmp := c.emit(EncodeABC(OpJump, 0, 0, 0, 0), decl.Params[i].NamePos)
			if err := c.patchJump(evalDefaultJmp, len(c.prog.Code), decl.Params[i].NamePos); err != nil {
				return FunctionProto{}, err
			}
			if err := c.compileDefaultParam(info, i, uint16(i), decl.Params[i].NamePos); err != nil {
				return FunctionProto{}, err
			}
			c.nextReg = nParams
			if err := c.patchJump(skipDefaultJmp, len(c.prog.Code), decl.Params[i].NamePos); err != nil {
				return FunctionProto{}, err
			}
		}
		if startPC > math.MaxUint16 {
			return FunctionProto{}, c.compileErr(decl.FnPos, errJumpTargetOutOfRangeFmt, startPC)
		}
		c.emit(EncodeABC(OpJump, 0, 0, uint16(startPC), 0), decl.FnPos)
		trampolineMaxRegs = c.maxRegs
		if bodyMaxRegs > c.maxRegs {
			c.maxRegs = bodyMaxRegs
		}
	}

	return FunctionProto{
		Name:              decl.Name,
		StartPC:           startPC,
		NumParams:         uint16(len(decl.Params)),
		MinParams:         uint16(info.minArgs),
		DefaultEntryPCs:   defaultEntryPCs,
		ParamNames:        paramNames,
		MaxRegs:           c.maxRegs,
		NumIters:          c.maxIters,
		LocalNames:        c.localNames,
		Locals:            c.fnLocals,
		Scopes:            c.fnScopes,
		trampolineMaxRegs: trampolineMaxRegs,
	}, nil
}

func stmtsAlwaysReturn(stmts ast.Stmts) bool {
	for _, st := range stmts {
		if stmtAlwaysReturns(st) {
			return true
		}
	}
	return false
}

func stmtAlwaysReturns(node *ast.Node) bool {
	if node == nil {
		return false
	}
	switch node.NodeType {
	case ast.TypeReturnStmt:
		return true
	case ast.TypeBlockStmt:
		return stmtsAlwaysReturn(node.BlockStmt().Stmts)
	case ast.TypeIfelseStmt:
		ie := node.IfelseStmt()
		if ie.Else == nil {
			return false
		}
		for _, br := range ie.IfList {
			if br.Block == nil || !stmtsAlwaysReturn(br.Block.Stmts) {
				return false
			}
		}
		return stmtsAlwaysReturn(ie.Else.Stmts)
	case ast.TypeForStmt:
		fs := node.ForStmt()
		return fs.Cond == nil && (fs.Body == nil || !stmtsContainBreak(fs.Body.Stmts))
	case ast.TypeWhileStmt:
		ws := node.WhileStmt()
		cond := unwrapParens(ws.Cond)
		if cond != nil && cond.NodeType == ast.TypeBoolLiteral && cond.BoolLiteral().Val {
			return ws.Body == nil || !stmtsContainBreak(ws.Body.Stmts)
		}
		return false
	default:
		return false
	}
}

// stmtsContainBreak reports whether stmts contains a break targeting the
// immediately enclosing loop (not inside nested loops).
func stmtsContainBreak(stmts ast.Stmts) bool {
	for _, st := range stmts {
		if st == nil {
			continue
		}
		switch st.NodeType {
		case ast.TypeBreakStmt:
			return true
		case ast.TypeBlockStmt:
			if stmtsContainBreak(st.BlockStmt().Stmts) {
				return true
			}
		case ast.TypeIfelseStmt:
			ie := st.IfelseStmt()
			for _, br := range ie.IfList {
				if br.Block != nil && stmtsContainBreak(br.Block.Stmts) {
					return true
				}
			}
			if ie.Else != nil && stmtsContainBreak(ie.Else.Stmts) {
				return true
			}
		}
	}
	return false
}

// validateArbiterDefaultExpr ensures default parameter expressions in strict
// ArbiterV2 mode cannot reference any local/undeclared variables even if a
// function is never invoked with omitted arguments.
func (c *compiler) validateArbiterDefaultExpr(node *ast.Node) error {
	if node == nil {
		return nil
	}
	if err := c.enterCompileDepth(node.StartPos()); err != nil {
		c.leaveCompileDepth()
		return err
	}
	defer c.leaveCompileDepth()
	switch node.NodeType {
	case ast.TypeIdentifier:
		id := node.Identifier()
		return c.compileErr(id.Start, errUndefinedVarFmt, id.Name)
	case ast.TypeAttrExpr:
		return c.compileErr(node.AttrExpr().Start, "no return value")
	case ast.TypeIndexExpr:
		ie := node.IndexExpr()
		if ie.Obj != nil {
			return c.compileErr(ie.Obj.Start, errUndefinedVarFmt, ie.Obj.Name)
		}
		for _, idx := range ie.Index {
			if err := c.validateArbiterDefaultExpr(idx); err != nil {
				return err
			}
		}
	case ast.TypeParenExpr:
		return c.validateArbiterDefaultExpr(node.ParenExpr().Param)
	case ast.TypeUnaryExpr:
		return c.validateArbiterDefaultExpr(node.UnaryExpr().RHS)
	case ast.TypeArithmeticExpr:
		ae := node.ArithmeticExpr()
		if err := c.validateArbiterDefaultExpr(ae.LHS); err != nil {
			return err
		}
		return c.validateArbiterDefaultExpr(ae.RHS)
	case ast.TypeConditionalExpr:
		ce := node.ConditionalExpr()
		if err := c.validateArbiterDefaultExpr(ce.LHS); err != nil {
			return err
		}
		return c.validateArbiterDefaultExpr(ce.RHS)
	case ast.TypeInExpr:
		ie := node.InExpr()
		if err := c.validateArbiterDefaultExpr(ie.LHS); err != nil {
			return err
		}
		return c.validateArbiterDefaultExpr(ie.RHS)
	case ast.TypeNullCoalesceExpr:
		nc := node.NullCoalesceExpr()
		if err := c.validateArbiterDefaultExpr(nc.LHS); err != nil {
			return err
		}
		return c.validateArbiterDefaultExpr(nc.RHS)
	case ast.TypeSubscriptExpr:
		se := node.SubscriptExpr()
		if err := c.validateArbiterDefaultExpr(se.Obj); err != nil {
			return err
		}
		return c.validateArbiterDefaultExpr(se.Index)
	case ast.TypeSliceExpr:
		se := node.SliceExpr()
		for _, sub := range []*ast.Node{se.Obj, se.Start, se.End, se.Step} {
			if err := c.validateArbiterDefaultExpr(sub); err != nil {
				return err
			}
		}
	case ast.TypeListLiteral:
		for _, elem := range node.ListLiteral().List {
			if err := c.validateArbiterDefaultExpr(elem); err != nil {
				return err
			}
		}
	case ast.TypeMapLiteral:
		for _, kv := range node.MapLiteral().KeyValeList {
			if err := c.validateArbiterDefaultExpr(kv[0]); err != nil {
				return err
			}
			if err := c.validateArbiterDefaultExpr(kv[1]); err != nil {
				return err
			}
		}
	case ast.TypeCallExpr:
		for _, arg := range node.CallExpr().Param {
			if arg != nil && arg.NodeType == ast.TypeAssignmentExpr {
				for _, rhs := range arg.AssignmentExpr().RHS {
					if err := c.validateArbiterDefaultExpr(rhs); err != nil {
						return err
					}
				}
				continue
			}
			if err := c.validateArbiterDefaultExpr(arg); err != nil {
				return err
			}
		}
	case ast.TypeQualifiedCallExpr:
		for _, arg := range node.QualifiedCallExpr().Param {
			if arg != nil && arg.NodeType == ast.TypeAssignmentExpr {
				for _, rhs := range arg.AssignmentExpr().RHS {
					if err := c.validateArbiterDefaultExpr(rhs); err != nil {
						return err
					}
				}
				continue
			}
			if err := c.validateArbiterDefaultExpr(arg); err != nil {
				return err
			}
		}
	case ast.TypeAssignmentExpr:
		ae := node.AssignmentExpr()
		for _, lhs := range ae.LHS {
			if err := c.validateArbiterDefaultExpr(lhs); err != nil {
				return err
			}
		}
		for _, rhs := range ae.RHS {
			if err := c.validateArbiterDefaultExpr(rhs); err != nil {
				return err
			}
		}
	}
	return nil
}

// compileInIsolatedScope compiles node with an empty local variable environment
// so default parameter expressions can never capture caller local variables.
func (c *compiler) compileInIsolatedScope(node *ast.Node, dst uint16) error {
	savedScopes := c.scopes
	savedMaybeUnbound := c.maybeUnbound
	savedLocalHigh := c.localHigh
	savedLocalNames := c.localNames
	savedFnLocals := c.fnLocals
	savedFnScopes := c.fnScopes
	savedCurFn := c.curFn
	savedV1Check := c.v1CheckTask
	savedV1CheckFnScope := c.v1CheckFnScopeActive
	c.scopes = nil
	c.maybeUnbound = make(map[uint16]bool)
	c.localNames = nil
	c.fnLocals = nil
	c.fnScopes = nil
	c.curFn = nil
	c.v1CheckTask = nil
	c.v1CheckFnScopeActive = false
	c.pushScope(false)
	err := c.compileExpr(node, dst)
	if c.v1CheckTask != nil {
		runtime.PutContext(c.v1CheckTask)
	}
	c.scopes = savedScopes
	c.maybeUnbound = savedMaybeUnbound
	c.localHigh = savedLocalHigh
	c.localNames = savedLocalNames
	c.fnLocals = savedFnLocals
	c.fnScopes = savedFnScopes
	c.curFn = savedCurFn
	c.v1CheckTask = savedV1Check
	c.v1CheckFnScopeActive = savedV1CheckFnScope
	return err
}

type constKey struct {
	kind  Kind
	bits  uint64
	str   string
	ref   uint32
	flags uint8
}

type lexicalScope struct {
	vars             map[string]uint16
	varList          []uint16
	localIndices     []int
	scopeIdx         int
	prevLocalHigh    uint16
	isLoop           bool
	patterns         map[string]string
	compiledPatterns map[string]*grok.GrokPattern
}

type loopContext struct {
	scopeDepth int
	breaks     []int
	continues  []int
}

type compiler struct {
	prog       *Program
	opts       CompileOptions
	reg        *FunctionRegistry
	compileCtx *CompileContext

	scopes       []lexicalScope
	localNames   []string
	fnLocals     []LocalVarDesc
	fnScopes     []ScopeRange
	maybeUnbound map[uint16]bool
	localHigh    uint16
	nextReg      uint16
	maxRegs      uint16

	nextIter uint16
	maxIters uint16

	loops []loopContext

	constIndex           map[constKey]uint16
	mapShapesByLen       map[int][]uint16
	keyIndex             map[string]uint16
	builtinIDs           map[string]uint16
	inputSet             map[string]struct{}
	outputSet            map[string]struct{}
	userFns              map[string]*userFnInfo
	compilingDefault     map[defaultParamKey]bool
	curFn                *ast.FnDecl
	curFnHasValueRet     bool
	curCallPos           token.LnColPos
	hasRawBuiltins       bool
	compileSteps         int
	compileDepth         int
	v1CheckFnScopeActive bool

	v1CheckTask *runtime.Task
	v2CheckTask *runtimev2.Task
}

const (
	maxCompileSteps = 200000
	maxCompileDepth = 512

	errJumpTargetOutOfRangeFmt = "jump target out of range: %d"
	errUndefinedVarFmt         = "undefined variable: %s"
)

func (c *compiler) checkCompileBudget(pos token.LnColPos) error {
	c.compileSteps++
	if c.compileSteps > maxCompileSteps {
		return c.compileErr(pos, "compiler expansion budget exceeded (max %d steps)", maxCompileSteps)
	}
	if len(c.prog.Code) > maxCodeLen {
		return c.compileErr(pos, "bytecode length limit exceeded: %d", len(c.prog.Code))
	}
	return nil
}

func (c *compiler) enterCompileDepth(pos token.LnColPos) error {
	c.compileDepth++
	if c.compileDepth > maxCompileDepth {
		return c.compileErr(pos, "compiler AST nesting depth exceeds maximum (%d)", maxCompileDepth)
	}
	return nil
}

func (c *compiler) leaveCompileDepth() {
	c.compileDepth--
}

func (c *compiler) compileErr(pos token.LnColPos, format string, args ...any) error {
	return errchain.NewErr(c.prog.Name, pos, fmt.Sprintf(format, args...))
}

func (c *compiler) ensureV1CheckTask() *runtime.Task {
	if c.v1CheckTask != nil {
		return c.v1CheckTask
	}
	task := runtime.GetContext()
	runtime.InitCtxForCheck(task, &runtime.Script{Name: c.prog.Name}, nil)
	if c.curFn != nil {
		task.StackEnterNew()
		c.v1CheckFnScopeActive = true
	}
	for i := range c.scopes {
		if i > 0 {
			task.StackEnterNew()
		}
		for name, gp := range c.scopes[i].compiledPatterns {
			if gp != nil {
				task.SetPattern(name, gp)
			}
		}
		for name, pat := range c.scopes[i].patterns {
			if _, hasCompiled := c.scopes[i].compiledPatterns[name]; hasCompiled {
				continue
			}
			if deP, err := grok.DenormalizePattern(pat, task); err == nil {
				task.SetPattern(name, deP)
			}
		}
	}
	c.v1CheckTask = task
	return task
}

func (c *compiler) ensureV2CheckTask() *runtimev2.Task {
	if c.v2CheckTask != nil {
		return c.v2CheckTask
	}
	c.v2CheckTask = runtimev2.GetTask(c.prog.Name, nil)
	return c.v2CheckTask
}

func (c *compiler) cleanupCheckTasks() {
	if c.v1CheckTask != nil {
		runtime.PutContext(c.v1CheckTask)
		c.v1CheckTask = nil
	}
	if c.v2CheckTask != nil {
		runtimev2.PutTask(c.v2CheckTask)
		c.v2CheckTask = nil
	}
}

func (c *compiler) pushScope(isLoop bool) {
	depth := uint16(len(c.scopes))
	scopeIdx := len(c.fnScopes)
	c.fnScopes = append(c.fnScopes, ScopeRange{
		StartPC: uint32(len(c.prog.Code)),
		Depth:   depth,
	})
	c.scopes = append(c.scopes, lexicalScope{
		vars:          make(map[string]uint16),
		scopeIdx:      scopeIdx,
		prevLocalHigh: c.localHigh,
		isLoop:        isLoop,
	})
	if c.v1CheckTask != nil && len(c.scopes) > 1 {
		c.v1CheckTask.StackEnterNew()
	}
}

func (c *compiler) popScope(emitClear bool, pos token.LnColPos) {
	idx := len(c.scopes) - 1
	sc := c.scopes[idx]
	endPC := uint32(len(c.prog.Code))
	c.fnScopes[sc.scopeIdx].EndPC = endPC
	for _, li := range sc.localIndices {
		c.fnLocals[li].EndPC = endPC
	}
	for _, slot := range sc.varList {
		if emitClear {
			c.emit(EncodeABC(OpLoadUnbound, slot, 0, 0, 0), pos)
		}
		delete(c.maybeUnbound, slot)
	}
	c.localHigh = sc.prevLocalHigh
	c.scopes = c.scopes[:idx]
	if c.v1CheckTask != nil && len(c.scopes) >= 1 {
		c.v1CheckTask.StackExitCur()
	}
}

func (c *compiler) closeTopScope() {
	if len(c.scopes) > 0 {
		c.popScope(false, token.InvalidLnColPos)
	}
}

func (c *compiler) recordLocalVar(cur *lexicalScope, name string, slot uint16, depth uint16) {
	li := len(c.fnLocals)
	c.fnLocals = append(c.fnLocals, LocalVarDesc{
		Name:    name,
		Slot:    slot,
		Depth:   depth,
		StartPC: uint32(len(c.prog.Code)),
	})
	cur.localIndices = append(cur.localIndices, li)
}

func (c *compiler) registerRefScript(name string, pos token.LnColPos) (uint16, bool) {
	if name == "" {
		return 0, false
	}
	if c.prog.RefIndex == nil {
		c.prog.RefIndex = make(map[string]uint16)
	}
	c.prog.RefSites = append(c.prog.RefSites, RefCallSite{
		Name: name,
		Pos:  pos,
	})
	if id, ok := c.prog.RefIndex[name]; ok {
		return id, true
	}
	if len(c.prog.RefNames) > math.MaxUint16 {
		return 0, false
	}
	id := uint16(len(c.prog.RefNames))
	c.prog.RefNames = append(c.prog.RefNames, name)
	c.prog.Refs = append(c.prog.Refs, nil)
	c.prog.RefIndex[name] = id
	return id, true
}

// emitClearToDepth clears all block-local variables introduced at scopes >= targetDepth
// (used before break/continue so loop iterations start cleanly like StackExitCur).
func (c *compiler) emitClearToDepth(targetDepth int, pos token.LnColPos) {
	for d := len(c.scopes) - 1; d >= targetDepth; d-- {
		for _, slot := range c.scopes[d].varList {
			c.emit(EncodeABC(OpLoadUnbound, slot, 0, 0, 0), pos)
		}
	}
}

func (c *compiler) allocReg(pos token.LnColPos) (uint16, error) {
	if int(c.nextReg) >= int(NoReg) {
		return 0, c.compileErr(pos, "register limit exceeded (max %d)", int(NoReg))
	}
	r := c.nextReg
	c.nextReg++
	if c.nextReg > c.maxRegs {
		c.maxRegs = c.nextReg
	}
	return r, nil
}

func (c *compiler) allocBlockRegs(n int, pos token.LnColPos) (uint16, error) {
	if n < 0 || int(c.nextReg)+n > int(NoReg) {
		return 0, c.compileErr(pos, "register limit exceeded (max %d)", int(NoReg))
	}
	base := c.nextReg
	c.nextReg += uint16(n)
	if c.nextReg > c.maxRegs {
		c.maxRegs = c.nextReg
	}
	return base, nil
}

// restoreTemp rewinds nextReg to saved while never rewinding below any live
// local variable slot in active scopes.
func (c *compiler) restoreTemp(saved uint16) {
	floor := saved
	if c.localHigh > floor {
		floor = c.localHigh
	}
	if c.nextReg > floor {
		c.nextReg = floor
	}
}

func (c *compiler) resolveVar(name string) (uint16, bool) {
	if c.prog.Profile == ProfilePipelineV1 && name == "_" {
		name = "message"
	}
	for i := len(c.scopes) - 1; i >= 0; i-- {
		if slot, ok := c.scopes[i].vars[name]; ok {
			return slot, true
		}
	}
	return 0, false
}

// declareOrResolveVar implements Stack.Set semantics: if name exists in any
// active enclosing scope, reuse its slot; otherwise allocate a new slot in the
// innermost block scope.
func (c *compiler) declareOrResolveVar(name string, pos token.LnColPos) (uint16, error) {
	if c.prog.Profile == ProfilePipelineV1 && name == "_" {
		name = "message"
	}
	for i := len(c.scopes) - 1; i >= 0; i-- {
		if slot, ok := c.scopes[i].vars[name]; ok {
			return slot, nil
		}
	}
	slot, err := c.allocReg(pos)
	if err != nil {
		return 0, err
	}
	cur := &c.scopes[len(c.scopes)-1]
	cur.vars[name] = slot
	cur.varList = append(cur.varList, slot)
	c.recordLocalVar(cur, name, slot, uint16(len(c.scopes)-1))
	if slot+1 > c.localHigh {
		c.localHigh = slot + 1
	}
	// Record only top-level scope names in LocalNames so cleared block-local
	// shadowed slots cannot hide active top-level variables in VM.LocalValue.
	if len(c.scopes) == 1 {
		for len(c.localNames) <= int(slot) {
			c.localNames = append(c.localNames, "")
		}
		c.localNames[slot] = name
	}
	return slot, nil
}

func (c *compiler) internConst(v Value, pos token.LnColPos) (uint16, error) {
	k := constKey{kind: v.Kind, bits: v.Bits, str: v.Str, ref: v.Ref, flags: v.Flags}
	if idx, ok := c.constIndex[k]; ok {
		return idx, nil
	}
	if len(c.prog.Consts) > math.MaxUint16 {
		return 0, c.compileErr(pos, "constant pool limit exceeded")
	}
	idx := uint16(len(c.prog.Consts))
	c.prog.Consts = append(c.prog.Consts, v)
	c.constIndex[k] = idx
	return idx, nil
}

func (c *compiler) internConstList(vals []Value, pos token.LnColPos) (uint16, error) {
	if len(c.prog.ConstLists) > math.MaxUint16 {
		return 0, c.compileErr(pos, "constant list pool limit exceeded")
	}
	idx := uint16(len(c.prog.ConstLists))
	c.prog.ConstLists = append(c.prog.ConstLists, vals)
	return idx, nil
}

func (c *compiler) internConstSet(cs ConstSet, pos token.LnColPos) (uint16, error) {
	if len(c.prog.ConstSets) > math.MaxUint16 {
		return 0, c.compileErr(pos, "constant set pool limit exceeded")
	}
	idx := uint16(len(c.prog.ConstSets))
	c.prog.ConstSets = append(c.prog.ConstSets, cs)
	return idx, nil
}

func (c *compiler) internMapShape(keys []string) (uint16, bool) {
	n := len(keys)
	if c.mapShapesByLen != nil {
		for _, id := range c.mapShapesByLen[n] {
			existing := c.prog.MapShapes[id].Keys
			same := true
			for i := 0; i < n; i++ {
				if existing[i] != keys[i] {
					same = false
					break
				}
			}
			if same {
				return id, true
			}
		}
	}
	if len(c.prog.MapShapes) > math.MaxUint16 {
		return 0, false
	}
	id := uint16(len(c.prog.MapShapes))
	c.prog.MapShapes = append(c.prog.MapShapes, MapShape{Keys: keys})
	if c.mapShapesByLen == nil {
		c.mapShapesByLen = make(map[int][]uint16)
	}
	c.mapShapesByLen[n] = append(c.mapShapesByLen[n], id)
	return id, true
}

// collectAddChain flattens a left-associative `+` chain `(((e0 + e1) + e2) ...)`
// into exact left-to-right operand order without altering parenthesized RHS grouping.
func collectAddChain(node *ast.Node) []*ast.Node {
	var rev []*ast.Node
	cur := node
	for cur != nil {
		if cur.NodeType == ast.TypeParenExpr {
			cur = cur.ParenExpr().Param
			continue
		}
		if cur.NodeType == ast.TypeArithmeticExpr && cur.ArithmeticExpr().Op == ast.ADD {
			ae := cur.ArithmeticExpr()
			rev = append(rev, ae.RHS)
			cur = ae.LHS
			continue
		}
		rev = append(rev, cur)
		break
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

func chainHasStaticString(chain []*ast.Node, compatFloatEq bool) bool {
	for _, n := range chain {
		unwrapped := unwrapParens(n)
		if unwrapped == nil {
			continue
		}
		if unwrapped.NodeType == ast.TypeStringLiteral {
			return true
		}
		if v, _, ok := tryFoldConstExpr(unwrapped, compatFloatEq, 0); ok && v.Kind == KindString {
			return true
		}
	}
	return false
}

// isPureNonTrappingExpr reports whether evaluating node is guaranteed to have
// zero side effects and zero runtime errors. OpConcatN evaluates chain[2:]
// before performing chain[0] + chain[1], so trailing operands must satisfy this
// predicate to preserve exact left-to-right error and side-effect ordering.
func (c *compiler) isPureNonTrappingExpr(node *ast.Node) bool {
	node = unwrapParens(node)
	if node == nil {
		return true
	}
	switch node.NodeType {
	case ast.TypeStringLiteral, ast.TypeIntegerLiteral, ast.TypeFloatLiteral,
		ast.TypeBoolLiteral, ast.TypeNilLiteral:
		return true
	case ast.TypeAttrExpr:
		return c.prog.Profile == ProfilePipelineV1
	case ast.TypeIdentifier:
		slot, ok := c.resolveVar(node.Identifier().Name)
		return ok && !c.maybeUnbound[slot]
	default:
		if _, foldedStr, ok := tryFoldConstExpr(node, c.prog.CompatFloatIntEq, 0); ok && !foldedStr {
			return true
		}
		return false
	}
}

func (c *compiler) canEmitConcatN(chain []*ast.Node) bool {
	if len(chain) < 3 || len(chain) > maxConcatNOperands || int(c.nextReg)+len(chain) > int(NoReg) {
		return false
	}
	if !chainHasStaticString(chain, c.prog.CompatFloatIntEq) {
		return false
	}
	// chain[0] and chain[1] are always evaluated before the first binary `+`;
	// every trailing operand chain[2:] must be pure and non-trapping.
	for i := 2; i < len(chain); i++ {
		if !c.isPureNonTrappingExpr(chain[i]) {
			return false
		}
	}
	return true
}

func (c *compiler) internConstMap(cm ConstMap) (uint16, bool) {
	if len(c.prog.ConstMaps) > math.MaxUint16 {
		return 0, false
	}
	id := uint16(len(c.prog.ConstMaps))
	c.prog.ConstMaps = append(c.prog.ConstMaps, cm)
	return id, true
}

func (c *compiler) tryCompileConstMap(ml *ast.MapLiteral, dst uint16) (bool, error) {
	n := len(ml.KeyValeList)
	if n == 0 {
		return false, nil
	}
	rawKeys := make([]string, n)
	rawVals := make([]Value, n)
	for i, kv := range ml.KeyValeList {
		kNode := unwrapParens(kv[0])
		if kNode == nil || kNode.NodeType != ast.TypeStringLiteral {
			return false, nil
		}
		val, ok := c.evalConstListElem(kv[1])
		if !ok {
			return false, nil
		}
		rawKeys[i] = kNode.StringLiteral().Val
		rawVals[i] = val
	}

	// Deduplicate preserving last-value-wins semantics, then sort ascending.
	keySlot := make(map[string]int, n)
	entries := make([]mapEntry, 0, n)
	for i := 0; i < n; i++ {
		k := rawKeys[i]
		if slot, exists := keySlot[k]; exists {
			entries[slot].val = rawVals[i]
		} else {
			keySlot[k] = len(entries)
			entries = append(entries, mapEntry{key: k, val: rawVals[i]})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].key < entries[j].key
	})

	cm := ConstMap{Entries: entries}
	if len(entries) > smallMapMaxEntries {
		h := make(map[string]Value, len(entries))
		for i := range entries {
			h[entries[i].key] = entries[i].val
		}
		cm.Hash = h
	}
	cmID, ok := c.internConstMap(cm)
	if !ok {
		return false, nil
	}
	c.emit(EncodeABC(OpLoadConstMap, dst, cmID, 0, 0), ml.LBrace)
	return true, nil
}

func (c *compiler) tryCompileMapShape(ml *ast.MapLiteral, dst uint16) (bool, error) {
	n := len(ml.KeyValeList)
	rawKeys := make([]string, n)
	keySeen := make(map[string]struct{}, n)
	uniqueKeys := make([]string, 0, n)
	for i, kv := range ml.KeyValeList {
		kNode := unwrapParens(kv[0])
		if kNode == nil || kNode.NodeType != ast.TypeStringLiteral {
			return false, nil
		}
		k := kNode.StringLiteral().Val
		rawKeys[i] = k
		if _, dup := keySeen[k]; !dup {
			keySeen[k] = struct{}{}
			uniqueKeys = append(uniqueKeys, k)
		}
	}
	sort.Strings(uniqueKeys)
	shapeID, ok := c.internMapShape(uniqueKeys)
	if !ok {
		return false, nil
	}
	keySlot := make(map[string]int, len(uniqueKeys))
	for i, k := range uniqueKeys {
		keySlot[k] = i
	}

	saved := c.nextReg
	base, err := c.allocBlockRegs(len(uniqueKeys), ml.LBrace)
	if err != nil {
		return true, err
	}
	for i, kv := range ml.KeyValeList {
		slot := keySlot[rawKeys[i]]
		if err := c.compileExpr(kv[1], base+uint16(slot)); err != nil {
			return true, err
		}
	}
	c.emit(EncodeABC(OpNewMapShape, dst, shapeID, base, 0), ml.LBrace)
	c.restoreTemp(saved)
	return true, nil
}

func (c *compiler) evalConstListElem(node *ast.Node) (Value, bool) {
	if c.optimizationsEnabled() {
		v, foldedStr, ok := tryFoldConstExpr(node, c.prog.CompatFloatIntEq, 0)
		if ok && !foldedStr {
			return v, true
		}
		return Value{}, false
	}
	return tryEvalConstScalar(node)
}

func (c *compiler) emitConstValue(v Value, foldedStr bool, dst uint16, pos token.LnColPos) error {
	switch v.Kind {
	case KindInt:
		val := v.Int()
		if val >= math.MinInt32 && val <= math.MaxInt32 {
			c.emit(EncodeABx(OpLoadIntImm, dst, uint32(int32(val)), 0), pos)
			return nil
		}
	case KindBool:
		var b uint16
		if v.Bool() {
			b = 1
		}
		c.emit(EncodeABC(OpLoadBool, dst, b, 0, 0), pos)
		return nil
	case KindNil:
		c.emit(EncodeABC(OpLoadNil, dst, 0, 0, 0), pos)
		return nil
	}
	k, err := c.internConst(v, pos)
	if err != nil {
		return err
	}
	var aux uint8
	if foldedStr && v.Kind == KindString {
		aux = 1
	}
	c.emit(EncodeABC(OpLoadConst, dst, k, 0, aux), pos)
	return nil
}

func (c *compiler) internKey(name string, pos token.LnColPos) (uint16, error) {
	if c.prog.Profile == ProfilePipelineV1 && name == "_" {
		name = "message"
	}
	if idx, ok := c.keyIndex[name]; ok {
		return idx, nil
	}
	if len(c.prog.Keys) > math.MaxUint16 {
		return 0, c.compileErr(pos, "key table limit exceeded")
	}
	idx := uint16(len(c.prog.Keys))
	c.prog.Keys = append(c.prog.Keys, name)
	c.keyIndex[name] = idx
	c.inputSet[name] = struct{}{}
	return idx, nil
}

func (c *compiler) internBuiltin(name string, pos token.LnColPos) (uint16, *FunctionSpec, error) {
	if id, ok := c.builtinIDs[name]; ok {
		return id, c.prog.Builtins[id], nil
	}
	spec, ok := c.reg.Lookup(name)
	if !ok {
		return 0, nil, c.compileErr(pos, "unsupported func: `%s`", name)
	}
	if len(c.prog.Builtins) > math.MaxUint16 {
		return 0, nil, c.compileErr(pos, "builtin table limit exceeded")
	}
	id := uint16(len(c.prog.Builtins))
	c.prog.Builtins = append(c.prog.Builtins, spec)
	c.builtinIDs[name] = id
	c.prog.Effects |= spec.Effects
	return id, spec, nil
}

func (c *compiler) emit(inst Inst, pos token.LnColPos) int {
	pc := len(c.prog.Code)
	c.prog.Code = append(c.prog.Code, inst)
	appendPosSpan(&c.prog.PosTable, uint32(pc), pos)
	return pc
}

func (c *compiler) emitDebugHook(kind uint8, a, b, cArg uint16, pos token.LnColPos) {
	if !c.opts.Debug {
		return
	}
	c.emit(EncodeABC(OpDebugHook, a, b, cArg, kind), pos)
}

func (c *compiler) patchJump(pc int, target int, pos token.LnColPos) error {
	if target < 0 || target > math.MaxUint16 {
		return c.compileErr(pos, errJumpTargetOutOfRangeFmt, target)
	}
	c.prog.Code[pc] = c.prog.Code[pc].SetC(uint16(target))
	return nil
}

func unwrapParens(node *ast.Node) *ast.Node {
	for node != nil && node.NodeType == ast.TypeParenExpr {
		node = node.ParenExpr().Param
	}
	return node
}

func tryEvalConstScalar(node *ast.Node) (Value, bool) {
	return tryEvalConstScalarDepth(node, 0)
}

func tryEvalConstScalarDepth(node *ast.Node, depth int) (Value, bool) {
	if depth > maxCompileDepth {
		return Value{}, false
	}
	node = unwrapParens(node)
	if node == nil {
		return Value{}, false
	}
	switch node.NodeType {
	case ast.TypeIntegerLiteral:
		return IntValue(node.IntegerLiteral().Val), true
	case ast.TypeFloatLiteral:
		return FloatValue(node.FloatLiteral().Val), true
	case ast.TypeStringLiteral:
		return StringValue(node.StringLiteral().Val), true
	case ast.TypeBoolLiteral:
		return BoolValue(node.BoolLiteral().Val), true
	case ast.TypeNilLiteral:
		return NilValue(), true
	case ast.TypeUnaryExpr:
		ue := node.UnaryExpr()
		inner, ok := tryEvalConstScalarDepth(ue.RHS, depth+1)
		if !ok {
			return Value{}, false
		}
		switch ue.Op {
		case ast.SUB:
			switch inner.Kind {
			case KindInt:
				return IntValue(-inner.Int()), true
			case KindFloat:
				return FloatValue(-inner.Float()), true
			case KindBool:
				if inner.Bool() {
					return IntValue(-1), true
				}
				return IntValue(0), true
			}
		case ast.ADD:
			switch inner.Kind {
			case KindInt, KindFloat:
				return inner, true
			case KindBool:
				if inner.Bool() {
					return IntValue(1), true
				}
				return IntValue(0), true
			}
		}
	}
	return Value{}, false
}

func (c *compiler) isConstListNode(ll *ast.ListLiteral, allowNested bool) bool {
	return c.isConstListNodeDepth(ll, allowNested, 0)
}

func (c *compiler) isConstListNodeDepth(ll *ast.ListLiteral, allowNested bool, depth int) bool {
	if ll == nil || c.compileDepth+depth > maxCompileDepth {
		return false
	}
	for _, elem := range ll.List {
		if _, ok := c.evalConstListElem(elem); ok {
			continue
		}
		if allowNested {
			unwrapped := unwrapParens(elem)
			if unwrapped != nil && unwrapped.NodeType == ast.TypeListLiteral && c.isConstListNodeDepth(unwrapped.ListLiteral(), true, depth+1) {
				continue
			}
		}
		return false
	}
	return true
}

func (c *compiler) materializeConstList(ll *ast.ListLiteral, allowNested bool, pos token.LnColPos) (uint16, error) {
	if err := c.enterCompileDepth(pos); err != nil {
		c.leaveCompileDepth()
		return 0, err
	}
	defer c.leaveCompileDepth()
	vals := make([]Value, 0, len(ll.List))
	for _, elem := range ll.List {
		if sv, ok := c.evalConstListElem(elem); ok {
			vals = append(vals, sv)
			continue
		}
		if allowNested {
			unwrapped := unwrapParens(elem)
			nestedID, err := c.materializeConstList(unwrapped.ListLiteral(), true, unwrapped.StartPos())
			if err != nil {
				return 0, err
			}
			vals = append(vals, ConstListRefValue(uint32(nestedID)+1))
			continue
		}
		return 0, c.compileErr(pos, "non-constant element in constant list")
	}
	return c.internConstList(vals, pos)
}

func (c *compiler) compileStmts(stmts ast.Stmts) error {
	for _, stmt := range stmts {
		if err := c.compileStmt(stmt); err != nil {
			return err
		}
	}
	return nil
}

func (c *compiler) compileStmt(node *ast.Node) error {
	return c.compileStmtInternal(node, true)
}

func (c *compiler) compileStmtNoHook(node *ast.Node) error {
	return c.compileStmtInternal(node, false)
}

func (c *compiler) compileStmtInternal(node *ast.Node, emitLineHook bool) error {
	node = unwrapParens(node)
	if node == nil {
		return nil
	}
	if err := c.checkCompileBudget(node.StartPos()); err != nil {
		return err
	}
	if err := c.enterCompileDepth(node.StartPos()); err != nil {
		c.leaveCompileDepth()
		return err
	}
	defer c.leaveCompileDepth()
	savedTemp := c.nextReg

	if emitLineHook && c.opts.Debug {
		switch node.NodeType {
		case ast.TypeBlockStmt, ast.TypeIfelseStmt, ast.TypeForStmt, ast.TypeForInStmt, ast.TypeWhileStmt, ast.TypeFnDecl:
			// Control-flow / block nodes emit fine-grained hooks at their own boundaries.
		default:
			c.emitDebugHook(DebugHookLine, 0, 0, 0, node.StartPos())
		}
	}

	var err error
	switch node.NodeType {
	case ast.TypeBlockStmt:
		c.pushScope(false)
		err = c.compileStmts(node.BlockStmt().Stmts)
		c.popScope(true, node.BlockStmt().RBracePos)
	case ast.TypeIfelseStmt:
		err = c.compileIfElse(node.IfelseStmt())
	case ast.TypeForStmt:
		err = c.compileFor(node.ForStmt())
	case ast.TypeForInStmt:
		err = c.compileForIn(node.ForInStmt())
	case ast.TypeWhileStmt:
		err = c.compileWhile(node.WhileStmt())
	case ast.TypeReturnStmt:
		err = c.compileReturn(node.ReturnStmt())
	case ast.TypeBreakStmt:
		err = c.compileBreak(node.BreakStmt())
	case ast.TypeContinueStmt:
		err = c.compileContinue(node.ContinueStmt())
	case ast.TypeAssignmentExpr:
		err = c.compileAssignment(node.AssignmentExpr(), NoReg)
	case ast.TypeCallExpr:
		err = c.compileCall(node.CallExpr(), NoReg, 0)
	case ast.TypeQualifiedCallExpr:
		err = c.compileQualifiedCall(node.QualifiedCallExpr(), NoReg, 0)
	case ast.TypeFnDecl:
		err = c.compileErr(node.FnDecl().FnPos, "fn declarations are only allowed at top level")
	case ast.TypeAttrExpr:
		// Standalone AttrExpr statement (result discarded) is a no-op in both V1 and V2.
		err = nil
	default:
		// Expression statement (evaluate for side effects, discard result).
		dst, allocErr := c.allocReg(node.StartPos())
		if allocErr != nil {
			return allocErr
		}
		err = c.compileExpr(node, dst)
	}

	c.restoreTemp(savedTemp)
	return err
}

func (c *compiler) compileIfElse(stmt *ast.IfelseStmt) error {
	endJumps := make([]int, 0, len(stmt.IfList))
	c.pushScope(false)

	for _, branch := range stmt.IfList {
		c.emitDebugHook(DebugHookLine, 0, 0, 0, branch.Start)
		jumpFalsePC, err := c.compileCondJumpFalse(branch.Condition)
		if err != nil {
			return err
		}
		if branch.Block != nil {
			c.pushScope(false)
			if err := c.compileStmts(branch.Block.Stmts); err != nil {
				return err
			}
			c.popScope(true, branch.Block.RBracePos)
		}
		endJumps = append(endJumps, c.emit(EncodeABC(OpJump, 0, 0, 0, 0), branch.Start))
		if err := c.patchJump(jumpFalsePC, len(c.prog.Code), branch.Start); err != nil {
			return err
		}
	}

	if stmt.Else != nil {
		c.pushScope(false)
		if err := c.compileStmts(stmt.Else.Stmts); err != nil {
			return err
		}
		c.popScope(true, stmt.Else.RBracePos)
	}

	endPC := len(c.prog.Code)
	for _, jpc := range endJumps {
		if err := c.patchJump(jpc, endPC, stmt.ElsePos); err != nil {
			return err
		}
	}
	c.popScope(true, stmt.ElsePos)
	return nil
}

func (c *compiler) normalizeVarName(name string) string {
	if c.prog.Profile == ProfilePipelineV1 && name == "_" {
		return "message"
	}
	return name
}

func (c *compiler) finishLoop(endPC, continuePC int, pos token.LnColPos) error {
	loop := c.loops[len(c.loops)-1]
	c.loops = c.loops[:len(c.loops)-1]
	for _, bpc := range loop.breaks {
		if err := c.patchJump(bpc, endPC, pos); err != nil {
			return err
		}
	}
	for _, cpc := range loop.continues {
		if err := c.patchJump(cpc, continuePC, pos); err != nil {
			return err
		}
	}
	return nil
}

func (c *compiler) matchForLoopStep(loopNode *ast.Node, varName string) (int64, bool) {
	u := unwrapParens(loopNode)
	if u == nil || u.NodeType != ast.TypeAssignmentExpr {
		return 0, false
	}
	ae := u.AssignmentExpr()
	if len(ae.LHS) != 1 || len(ae.RHS) != 1 || ae.LHS[0] == nil || ae.LHS[0].NodeType != ast.TypeIdentifier {
		return 0, false
	}
	if c.normalizeVarName(ae.LHS[0].Identifier().Name) != varName {
		return 0, false
	}
	var step int64
	switch ae.Op {
	case ast.ADDEQ:
		sv, ok := tryEvalConstScalar(ae.RHS[0])
		if !ok || sv.Kind != KindInt {
			return 0, false
		}
		step = sv.Int()
	case ast.SUBEQ:
		sv, ok := tryEvalConstScalar(ae.RHS[0])
		if !ok || sv.Kind != KindInt || sv.Int() == math.MinInt64 {
			return 0, false
		}
		step = -sv.Int()
	case ast.EQ:
		rhs := unwrapParens(ae.RHS[0])
		if rhs == nil || rhs.NodeType != ast.TypeArithmeticExpr {
			return 0, false
		}
		arith := rhs.ArithmeticExpr()
		switch arith.Op {
		case ast.ADD:
			lhsNode := unwrapParens(arith.LHS)
			rhsNode := unwrapParens(arith.RHS)
			if lhsNode != nil && lhsNode.NodeType == ast.TypeIdentifier && c.normalizeVarName(lhsNode.Identifier().Name) == varName {
				sv, ok := tryEvalConstScalar(rhsNode)
				if !ok || sv.Kind != KindInt {
					return 0, false
				}
				step = sv.Int()
			} else if rhsNode != nil && rhsNode.NodeType == ast.TypeIdentifier && c.normalizeVarName(rhsNode.Identifier().Name) == varName {
				sv, ok := tryEvalConstScalar(lhsNode)
				if !ok || sv.Kind != KindInt {
					return 0, false
				}
				step = sv.Int()
			} else {
				return 0, false
			}
		case ast.SUB:
			lhsNode := unwrapParens(arith.LHS)
			if lhsNode == nil || lhsNode.NodeType != ast.TypeIdentifier || c.normalizeVarName(lhsNode.Identifier().Name) != varName {
				return 0, false
			}
			sv, ok := tryEvalConstScalar(arith.RHS)
			if !ok || sv.Kind != KindInt || sv.Int() == math.MinInt64 {
				return 0, false
			}
			step = -sv.Int()
		default:
			return 0, false
		}
	default:
		return 0, false
	}
	if step < forLoopMinStep || step > forLoopMaxStep {
		return 0, false
	}
	return step, true
}

func (c *compiler) tryCompileFusedIntFor(stmt *ast.ForStmt, loopScopeDepth int) (bool, error) {
	if !c.optimizationsEnabled() {
		return false, nil
	}
	if stmt.Cond == nil || stmt.Loop == nil {
		return false, nil
	}
	condNode := unwrapParens(stmt.Cond)
	if condNode == nil || condNode.NodeType != ast.TypeConditionalExpr {
		return false, nil
	}
	ce := condNode.ConditionalExpr()
	var cmpKind uint8
	var entryCmpOp OpCode
	switch ce.Op {
	case ast.LT:
		cmpKind, entryCmpOp = forLoopCmpLt, OpCmpLtJumpFalse
	case ast.LTE:
		cmpKind, entryCmpOp = forLoopCmpLte, OpCmpLteJumpFalse
	case ast.GT:
		cmpKind, entryCmpOp = forLoopCmpGt, OpCmpGtJumpFalse
	case ast.GTE:
		cmpKind, entryCmpOp = forLoopCmpGte, OpCmpGteJumpFalse
	default:
		return false, nil
	}
	lhsNode := unwrapParens(ce.LHS)
	if lhsNode == nil || lhsNode.NodeType != ast.TypeIdentifier {
		return false, nil
	}
	varName := c.normalizeVarName(lhsNode.Identifier().Name)
	idxSlot, ok := c.resolveVar(varName)
	if !ok || c.maybeUnbound[idxSlot] {
		return false, nil
	}
	step, ok := c.matchForLoopStep(stmt.Loop, varName)
	if !ok {
		return false, nil
	}

	var limitReg uint16
	if limConst, isConst := tryEvalConstScalar(ce.RHS); isConst && limConst.Kind == KindInt {
		reg, err := c.allocReg(ce.RHS.StartPos())
		if err != nil {
			return false, err
		}
		cur := &c.scopes[len(c.scopes)-1]
		cur.varList = append(cur.varList, reg)
		if reg+1 > c.localHigh {
			c.localHigh = reg + 1
		}
		val := limConst.Int()
		if val >= math.MinInt32 && val <= math.MaxInt32 {
			c.emit(EncodeABx(OpLoadIntImm, reg, uint32(int32(val)), 0), ce.RHS.StartPos())
		} else {
			k, err := c.internConst(limConst, ce.RHS.StartPos())
			if err != nil {
				return false, err
			}
			c.emit(EncodeABC(OpLoadConst, reg, k, 0, 0), ce.RHS.StartPos())
		}
		limitReg = reg
	} else if rhsNode := unwrapParens(ce.RHS); rhsNode != nil && rhsNode.NodeType == ast.TypeIdentifier {
		limSlot, found := c.resolveVar(rhsNode.Identifier().Name)
		if !found || c.maybeUnbound[limSlot] || limSlot == idxSlot {
			return false, nil
		}
		limitReg = limSlot
	} else {
		return false, nil
	}

	c.loops = append(c.loops, loopContext{scopeDepth: loopScopeDepth})
	// Entry guard: check fuel & signal immediately (Aux=1), then check initial bound.
	c.emit(EncodeABC(OpCheckFuel, 0, 0, 0, 1), stmt.ForPos)
	exitJumpPC := c.emit(EncodeABC(entryCmpOp, idxSlot, limitReg, 0, 0), ce.OpPos)

	bodyPC := len(c.prog.Code)
	if bodyPC > math.MaxUint16 {
		return false, c.compileErr(stmt.ForPos, errJumpTargetOutOfRangeFmt, bodyPC)
	}
	if stmt.Body != nil {
		c.pushScope(false)
		if err := c.compileStmts(stmt.Body.Stmts); err != nil {
			return false, err
		}
		c.popScope(true, stmt.Body.RBracePos)
	}

	postPC := len(c.prog.Code)
	c.emit(EncodeABC(OpForLoopInt, idxSlot, limitReg, uint16(bodyPC), encodeForLoopAux(cmpKind, step)), stmt.Loop.StartPos())
	endPC := len(c.prog.Code)
	if err := c.patchJump(exitJumpPC, endPC, stmt.ForPos); err != nil {
		return false, err
	}
	if err := c.finishLoop(endPC, postPC, stmt.ForPos); err != nil {
		return false, err
	}
	return true, nil
}

func (c *compiler) compileFor(stmt *ast.ForStmt) error {
	c.pushScope(true)
	loopScopeDepth := len(c.scopes) // body scopes start strictly deeper than this

	if stmt.Init != nil {
		var initErr error
		if c.opts.Debug && stmt.Init.StartPos().Ln == stmt.ForPos.Ln {
			initErr = c.compileStmtNoHook(stmt.Init)
		} else {
			initErr = c.compileStmt(stmt.Init)
		}
		if initErr != nil {
			return initErr
		}
	}

	if fused, err := c.tryCompileFusedIntFor(stmt, loopScopeDepth); err != nil {
		return err
	} else if fused {
		c.popScope(true, stmt.ForPos)
		return nil
	}

	// Pre-declare identifiers assigned in stmt.Loop within the loop scope (marked
	// maybeUnbound) so they are visible to stmt.Cond and stmt.Body on subsequent
	// iterations, matching legacy runtime v1/v2 dynamic loop-scope semantics.
	if stmt.Loop != nil && stmt.Loop.NodeType == ast.TypeAssignmentExpr {
		ae := stmt.Loop.AssignmentExpr()
		if ae.Op == ast.EQ || c.prog.Profile == ProfilePipelineV1 {
			for _, lhs := range ae.LHS {
				if lhs != nil && lhs.NodeType == ast.TypeIdentifier {
					if _, existed := c.resolveVar(lhs.Identifier().Name); !existed {
						slot, err := c.declareOrResolveVar(lhs.Identifier().Name, lhs.StartPos())
						if err != nil {
							return err
						}
						c.maybeUnbound[slot] = true
						c.emit(EncodeABC(OpLoadUnbound, slot, 0, 0, 0), stmt.ForPos)
					}
				}
			}
		}
	}

	c.loops = append(c.loops, loopContext{scopeDepth: loopScopeDepth})

	condPC := len(c.prog.Code)
	if condPC > math.MaxUint16 {
		return c.compileErr(stmt.ForPos, errJumpTargetOutOfRangeFmt, condPC)
	}
	c.emit(EncodeABC(OpCheckFuel, 0, 0, 0, 0), stmt.ForPos)
	c.emitDebugHook(DebugHookLine, 0, 0, 0, stmt.ForPos)

	exitJumpPC := -1
	if stmt.Cond != nil {
		var err error
		exitJumpPC, err = c.compileCondJumpFalse(stmt.Cond)
		if err != nil {
			return err
		}
	}

	if stmt.Body != nil {
		c.pushScope(false)
		if err := c.compileStmts(stmt.Body.Stmts); err != nil {
			return err
		}
		c.popScope(true, stmt.Body.RBracePos)
	}

	postPC := len(c.prog.Code)
	if stmt.Loop != nil {
		var loopErr error
		if c.opts.Debug && stmt.Loop.StartPos().Ln == stmt.ForPos.Ln {
			loopErr = c.compileStmtNoHook(stmt.Loop)
		} else {
			loopErr = c.compileStmt(stmt.Loop)
		}
		if loopErr != nil {
			return loopErr
		}
	}

	c.emit(EncodeABC(OpJump, 0, 0, uint16(condPC), 0), stmt.ForPos)
	endPC := len(c.prog.Code)

	if exitJumpPC >= 0 {
		if err := c.patchJump(exitJumpPC, endPC, stmt.ForPos); err != nil {
			return err
		}
	}

	if err := c.finishLoop(endPC, postPC, stmt.ForPos); err != nil {
		return err
	}

	c.popScope(true, stmt.ForPos)
	return nil
}

func (c *compiler) compileForIn(stmt *ast.ForInStmt) error {
	c.pushScope(true)
	loopScopeDepth := len(c.scopes)

	if stmt.Varb == nil || stmt.Varb.NodeType != ast.TypeIdentifier {
		return c.compileErr(stmt.ForPos, "for-in loop variable must be an identifier")
	}

	iterReg, err := c.allocReg(stmt.ForPos)
	if err != nil {
		return err
	}
	iterNode := unwrapParens(stmt.Iter)
	if iterNode != nil && iterNode.NodeType == ast.TypeListLiteral && c.isConstListNode(iterNode.ListLiteral(), false) {
		// Hoist flat scalar constant list so for-in avoids per-execution heap list allocation.
		listID, mErr := c.materializeConstList(iterNode.ListLiteral(), false, iterNode.StartPos())
		if mErr != nil {
			return mErr
		}
		constIdx, iErr := c.internConst(ConstListRefValue(uint32(listID)+1), iterNode.StartPos())
		if iErr != nil {
			return iErr
		}
		c.emit(EncodeABC(OpLoadConst, iterReg, constIdx, 0, 0), iterNode.StartPos())
	} else {
		if err := c.compileExpr(stmt.Iter, iterReg); err != nil {
			return err
		}
	}

	if int(c.nextIter) >= math.MaxUint16 {
		return c.compileErr(stmt.ForPos, "iterator nesting limit exceeded")
	}
	iterSlot := c.nextIter
	c.nextIter++
	if c.nextIter > c.maxIters {
		c.maxIters = c.nextIter
	}

	c.emit(EncodeABC(OpForIterNew, iterSlot, iterReg, 0, 0), stmt.InPos)

	var nextPC int
	var loopPC int
	c.loops = append(c.loops, loopContext{scopeDepth: loopScopeDepth})

	if stmt.ValVarb != nil {
		c.markWave1()
		if stmt.ValVarb.NodeType != ast.TypeIdentifier {
			return c.compileErr(stmt.ForPos, "for-in value variable must be an identifier")
		}
		// Allocate two contiguous slots for (key, val) so OpForIterNxtKV writes R[B], R[B+1].
		keySlot, allocErr := c.allocBlockRegs(2, stmt.ForPos)
		if allocErr != nil {
			return allocErr
		}
		valSlot := keySlot + 1
		cur := &c.scopes[len(c.scopes)-1]
		kName := stmt.Varb.Identifier().Name
		vName := stmt.ValVarb.Identifier().Name
		if c.prog.Profile == ProfilePipelineV1 {
			if kName == "_" {
				kName = "message"
			}
			if vName == "_" {
				vName = "message"
			}
		}
		if kName == vName {
			return c.compileErr(stmt.ForPos, "duplicate for-in loop variable %q", kName)
		}
		cur.vars[kName] = keySlot
		cur.vars[vName] = valSlot
		cur.varList = append(cur.varList, keySlot, valSlot)
		depth := uint16(len(c.scopes) - 1)
		c.recordLocalVar(cur, kName, keySlot, depth)
		c.recordLocalVar(cur, vName, valSlot, depth)
		if valSlot+1 > c.localHigh {
			c.localHigh = valSlot + 1
		}

		loopPC = len(c.prog.Code)
		if loopPC > math.MaxUint16 {
			return c.compileErr(stmt.ForPos, errJumpTargetOutOfRangeFmt, loopPC)
		}
		c.emit(EncodeABC(OpCheckFuel, 0, 0, 0, 0), stmt.ForPos)
		nextPC = c.emit(EncodeABC(OpForIterNxtKV, iterSlot, keySlot, 0, 0), stmt.ForPos)
		c.emitDebugHook(DebugHookLine, 0, 0, 0, stmt.ForPos)
	} else {
		varSlot, varErr := c.declareOrResolveVar(stmt.Varb.Identifier().Name, stmt.Varb.StartPos())
		if varErr != nil {
			return varErr
		}
		loopPC = len(c.prog.Code)
		if loopPC > math.MaxUint16 {
			return c.compileErr(stmt.ForPos, errJumpTargetOutOfRangeFmt, loopPC)
		}
		c.emit(EncodeABC(OpCheckFuel, 0, 0, 0, 0), stmt.ForPos)
		nextPC = c.emit(EncodeABC(OpForIterNxt, iterSlot, varSlot, 0, 0), stmt.ForPos)
		c.emitDebugHook(DebugHookLine, 0, 0, 0, stmt.ForPos)
	}

	if stmt.Body != nil {
		c.pushScope(false)
		if err := c.compileStmts(stmt.Body.Stmts); err != nil {
			return err
		}
		c.popScope(true, stmt.Body.RBracePos)
	}

	c.emit(EncodeABC(OpJump, 0, 0, uint16(loopPC), 0), stmt.ForPos)
	endPC := len(c.prog.Code)
	if err := c.patchJump(nextPC, endPC, stmt.ForPos); err != nil {
		return err
	}

	if err := c.finishLoop(endPC, loopPC, stmt.ForPos); err != nil {
		return err
	}

	c.nextIter--
	c.popScope(true, stmt.ForPos)
	return nil
}

func (c *compiler) compileWhile(stmt *ast.WhileStmt) error {
	c.markWave1()
	c.pushScope(true)
	loopScopeDepth := len(c.scopes)
	c.loops = append(c.loops, loopContext{scopeDepth: loopScopeDepth})

	condPC := len(c.prog.Code)
	if condPC > math.MaxUint16 {
		return c.compileErr(stmt.WhilePos, errJumpTargetOutOfRangeFmt, condPC)
	}
	c.emit(EncodeABC(OpCheckFuel, 0, 0, 0, 0), stmt.WhilePos)
	c.emitDebugHook(DebugHookLine, 0, 0, 0, stmt.WhilePos)

	exitJumpPC, err := c.compileCondJumpFalse(stmt.Cond)
	if err != nil {
		return err
	}

	if stmt.Body != nil {
		c.pushScope(false)
		if err := c.compileStmts(stmt.Body.Stmts); err != nil {
			return err
		}
		c.popScope(true, stmt.Body.RBracePos)
	}

	c.emit(EncodeABC(OpJump, 0, 0, uint16(condPC), 0), stmt.WhilePos)
	endPC := len(c.prog.Code)
	if err := c.patchJump(exitJumpPC, endPC, stmt.WhilePos); err != nil {
		return err
	}

	if err := c.finishLoop(endPC, condPC, stmt.WhilePos); err != nil {
		return err
	}

	c.popScope(true, stmt.WhilePos)
	return nil
}

func (c *compiler) compileReturn(stmt *ast.ReturnStmt) error {
	c.markWave1()
	if c.curFn == nil {
		return c.compileErr(stmt.Start, "return outside fn declaration")
	}
	n := len(stmt.Values)
	if len(c.curFn.ReturnTypes) > 0 && n != len(c.curFn.ReturnTypes) {
		return c.compileErr(stmt.Start, "fn `%s` expects %d return value(s), got %d",
			c.curFn.Name, len(c.curFn.ReturnTypes), n)
	}
	if n == 0 {
		c.emitDebugHook(DebugHookReturn, 0, 0, 0, stmt.Start)
		c.emit(EncodeABC(OpReturn, 0, 0, 0, 0), stmt.Start)
		return nil
	}
	c.curFnHasValueRet = true
	if n > 0x0f {
		return c.compileErr(stmt.Start, "too many return values: %d (max 15)", n)
	}
	retBase, err := c.allocBlockRegs(n, stmt.Start)
	if err != nil {
		return err
	}
	for i, expr := range stmt.Values {
		if err := c.compileExpr(expr, retBase+uint16(i)); err != nil {
			return err
		}
		if i < len(c.curFn.ReturnTypes) && c.curFn.ReturnTypes[i] != "" {
			if kind, ok := typeNameToKind(c.curFn.ReturnTypes[i]); ok {
				c.emit(EncodeABC(OpCheckType, retBase+uint16(i), uint16(kind), 0, 0), expr.StartPos())
			}
		}
	}
	c.emitDebugHook(DebugHookReturn, retBase, uint16(n), 0, stmt.Start)
	c.emit(EncodeABC(OpReturn, retBase, uint16(n), 0, 0), stmt.Start)
	return nil
}

func (c *compiler) compileBreak(stmt *ast.BreakStmt) error {
	if len(c.loops) == 0 {
		return c.compileErr(stmt.Start, "break outside loop")
	}
	loop := &c.loops[len(c.loops)-1]
	c.emitClearToDepth(loop.scopeDepth, stmt.Start)
	pc := c.emit(EncodeABC(OpJump, 0, 0, 0, 0), stmt.Start)
	loop.breaks = append(loop.breaks, pc)
	return nil
}

func (c *compiler) compileContinue(stmt *ast.ContinueStmt) error {
	if len(c.loops) == 0 {
		return c.compileErr(stmt.Start, "continue outside loop")
	}
	loop := &c.loops[len(c.loops)-1]
	c.emitClearToDepth(loop.scopeDepth, stmt.Start)
	pc := c.emit(EncodeABC(OpJump, 0, 0, 0, 0), stmt.Start)
	loop.continues = append(loop.continues, pc)
	return nil
}

// compileCondJumpFalse emits a fused compare-and-jump instruction when possible,
// returning the PC whose C field must be patched with the false-branch target.
func (c *compiler) compileCondJumpFalse(cond *ast.Node) (int, error) {
	if c.optimizationsEnabled() && cond != nil {
		if val, foldedStr, ok := tryFoldConstExpr(cond, c.prog.CompatFloatIntEq, 0); ok && !foldedStr {
			saved := c.nextReg
			condReg, err := c.allocReg(cond.StartPos())
			if err != nil {
				return 0, err
			}
			if err := c.emitConstValue(val, false, condReg, cond.StartPos()); err != nil {
				return 0, err
			}
			jpc := c.emit(EncodeABC(OpJumpIfFalse, condReg, 0, 0, 0), cond.StartPos())
			c.restoreTemp(saved)
			return jpc, nil
		}
	}

	if cond != nil && cond.NodeType == ast.TypeConditionalExpr {
		ce := cond.ConditionalExpr()
		var fusedOp OpCode
		var immCmp uint8
		switch ce.Op {
		case ast.LT:
			fusedOp, immCmp = OpCmpLtJumpFalse, forLoopCmpLt
		case ast.LTE:
			fusedOp, immCmp = OpCmpLteJumpFalse, forLoopCmpLte
		case ast.GT:
			fusedOp, immCmp = OpCmpGtJumpFalse, forLoopCmpGt
		case ast.GTE:
			fusedOp, immCmp = OpCmpGteJumpFalse, forLoopCmpGte
		case ast.EQEQ:
			fusedOp, immCmp = OpCmpEqJumpFalse, cmpImmEq
		case ast.NEQ:
			fusedOp, immCmp = OpCmpNeqJumpFalse, cmpImmNeq
		}
		if fusedOp != OpNop {
			saved := c.nextReg
			if rv, ok := c.evalConstListElem(ce.RHS); ok && rv.Kind == KindInt {
				val := rv.Int()
				if val >= math.MinInt16 && val <= math.MaxInt16 {
					lReg, err := c.compileExprToReg(ce.LHS)
					if err != nil {
						return 0, err
					}
					jpc := c.emit(EncodeABC(OpCmpIntImmJumpFalse, lReg, uint16(int16(val)), 0, immCmp), ce.OpPos)
					c.restoreTemp(saved)
					return jpc, nil
				}
			}
			allowConstList := ce.Op == ast.EQEQ || ce.Op == ast.NEQ
			lReg, err := c.compileOperandToReg(ce.LHS, allowConstList)
			if err != nil {
				return 0, err
			}
			rReg, err := c.compileOperandToReg(ce.RHS, allowConstList)
			if err != nil {
				return 0, err
			}
			jpc := c.emit(EncodeABC(fusedOp, lReg, rReg, 0, 0), ce.OpPos)
			c.restoreTemp(saved)
			return jpc, nil
		}
	}

	saved := c.nextReg
	condReg, err := c.compileExprToReg(cond)
	if err != nil {
		return 0, err
	}
	jpc := c.emit(EncodeABC(OpJumpIfFalse, condReg, 0, 0, 0), cond.StartPos())
	c.restoreTemp(saved)
	return jpc, nil
}

// compileExprToReg avoids an extra OpMove when node is an already-bound local var.
func (c *compiler) compileExprToReg(node *ast.Node) (uint16, error) {
	if node != nil && node.NodeType == ast.TypeIdentifier {
		if slot, ok := c.resolveVar(node.Identifier().Name); ok && !c.maybeUnbound[slot] {
			return slot, nil
		}
	}
	pos := token.InvalidLnColPos
	if node != nil {
		pos = node.StartPos()
	}
	dst, err := c.allocReg(pos)
	if err != nil {
		return 0, err
	}
	if err := c.compileExpr(node, dst); err != nil {
		return 0, err
	}
	return dst, nil
}

// compileOperandToReg compiles a read-only comparison operand, optionally
// hoisting constant list literals to Program.ConstLists without heap allocation.
func (c *compiler) compileOperandToReg(node *ast.Node, allowConstList bool) (uint16, error) {
	if allowConstList {
		unwrapped := unwrapParens(node)
		if unwrapped != nil && unwrapped.NodeType == ast.TypeListLiteral && c.isConstListNode(unwrapped.ListLiteral(), true) {
			listID, err := c.materializeConstList(unwrapped.ListLiteral(), true, unwrapped.StartPos())
			if err != nil {
				return 0, err
			}
			constIdx, err := c.internConst(ConstListRefValue(uint32(listID)+1), unwrapped.StartPos())
			if err != nil {
				return 0, err
			}
			dst, err := c.allocReg(unwrapped.StartPos())
			if err != nil {
				return 0, err
			}
			c.emit(EncodeABC(OpLoadConst, dst, constIdx, 0, 0), unwrapped.StartPos())
			return dst, nil
		}
	}
	return c.compileExprToReg(node)
}

func isCallNode(node *ast.Node) bool {
	u := unwrapParens(node)
	return u != nil && (u.NodeType == ast.TypeCallExpr || u.NodeType == ast.TypeQualifiedCallExpr)
}

func (c *compiler) compileAssignTarget(lhs *ast.Node, valReg uint16, pos token.LnColPos) error {
	switch lhs.NodeType {
	case ast.TypeIdentifier:
		slot, err := c.declareOrResolveVar(lhs.Identifier().Name, lhs.StartPos())
		if err != nil {
			return err
		}
		c.emit(EncodeABC(OpMove, slot, valReg, 0, 0), pos)
		return nil
	case ast.TypeIndexExpr:
		return c.compileIndexAssignVal(lhs.IndexExpr(), valReg, pos)
	default:
		return c.compileErr(lhs.StartPos(), "unsupported assignment target %s", lhs.NodeType)
	}
}

func (c *compiler) compileAssignment(expr *ast.AssignmentExpr, dst uint16) error {
	if len(expr.LHS) == 0 || len(expr.RHS) == 0 {
		return c.compileErr(expr.OpPos, "invalid empty assignment")
	}

	// Multi-return unpacking / multi-assignment:
	// a, b = fn(...), a[0], b[0] = pair(1, 2), a, b, c = pair(1, 2), 3, a, b = 1, 2
	if len(expr.LHS) > 1 {
		if expr.Op != ast.EQ {
			return c.compileErr(expr.OpPos, "multi-assignment only supports '='")
		}
		if len(expr.LHS) >= int(MultiBufRetCount) {
			return c.compileErr(expr.OpPos, "too many assignment targets: %d (max %d)", len(expr.LHS), int(MultiBufRetCount)-1)
		}
		// Single call RHS: fast direct register unpacking without multiBuf.
		if len(expr.RHS) == 1 && isCallNode(expr.RHS[0]) {
			retBase, err := c.allocBlockRegs(len(expr.LHS), expr.OpPos)
			if err != nil {
				return err
			}
			rhsCall := unwrapParens(expr.RHS[0])
			if rhsCall.NodeType == ast.TypeCallExpr {
				if err := c.compileCall(rhsCall.CallExpr(), retBase, uint8(len(expr.LHS))); err != nil {
					return err
				}
			} else {
				if err := c.compileQualifiedCall(rhsCall.QualifiedCallExpr(), retBase, uint8(len(expr.LHS))); err != nil {
					return err
				}
			}
			for i, lhs := range expr.LHS {
				if err := c.compileAssignTarget(lhs, retBase+uint16(i), expr.OpPos); err != nil {
					return err
				}
			}
			if dst != NoReg {
				c.emit(EncodeABC(OpMove, dst, retBase, 0, 0), expr.OpPos)
			}
			return nil
		}

		hasCallRHS := false
		for _, rhs := range expr.RHS {
			if isCallNode(rhs) {
				hasCallRHS = true
				break
			}
		}

		// Mixed RHS containing call(s): accumulate all RHS return values dynamically.
		if hasCallRHS && len(expr.RHS) <= len(expr.LHS) {
			c.emit(EncodeABC(OpMultiMark, 0, 0, 0, 0), expr.OpPos)
			for _, rhs := range expr.RHS {
				u := unwrapParens(rhs)
				if u != nil && u.NodeType == ast.TypeCallExpr {
					if err := c.compileCall(u.CallExpr(), uint16(len(expr.LHS)), MultiBufRetCount); err != nil {
						return err
					}
					continue
				}
				if u != nil && u.NodeType == ast.TypeQualifiedCallExpr {
					if err := c.compileQualifiedCall(u.QualifiedCallExpr(), uint16(len(expr.LHS)), MultiBufRetCount); err != nil {
						return err
					}
					continue
				}
				saved := c.nextReg
				r, err := c.compileExprToReg(rhs)
				if err != nil {
					return err
				}
				c.emit(EncodeABC(OpMultiPush, r, 0, 0, 0), rhs.StartPos())
				c.restoreTemp(saved)
			}
			tmpBase, err := c.allocBlockRegs(len(expr.LHS), expr.OpPos)
			if err != nil {
				return err
			}
			c.emit(EncodeABC(OpMultiUnpack, tmpBase, uint16(len(expr.LHS)), 0, 0), expr.OpPos)
			for i, lhs := range expr.LHS {
				if err := c.compileAssignTarget(lhs, tmpBase+uint16(i), expr.OpPos); err != nil {
					return err
				}
			}
			if dst != NoReg {
				c.emit(EncodeABC(OpMove, dst, tmpBase, 0, 0), expr.OpPos)
			}
			return nil
		}

		if len(expr.LHS) != len(expr.RHS) {
			return c.compileErr(expr.OpPos, "assignment count mismatch: %d = %d", len(expr.LHS), len(expr.RHS))
		}
		tmpBase, err := c.allocBlockRegs(len(expr.RHS), expr.OpPos)
		if err != nil {
			return err
		}
		for i, rhs := range expr.RHS {
			if err := c.compileExpr(rhs, tmpBase+uint16(i)); err != nil {
				return err
			}
		}
		for i, lhs := range expr.LHS {
			if err := c.compileAssignTarget(lhs, tmpBase+uint16(i), expr.OpPos); err != nil {
				return err
			}
		}
		if dst != NoReg {
			c.emit(EncodeABC(OpMove, dst, tmpBase, 0, 0), expr.OpPos)
		}
		return nil
	}

	if len(expr.RHS) != 1 {
		return c.compileErr(expr.OpPos, "assignment count mismatch: %d = %d", len(expr.LHS), len(expr.RHS))
	}

	lhs := expr.LHS[0]
	rhs := expr.RHS[0]

	// Indexed assignment: container[idx1][idx2] = val
	if lhs.NodeType == ast.TypeIndexExpr {
		return c.compileIndexAssign(lhs.IndexExpr(), expr.Op, rhs, expr.OpPos, dst)
	}

	if lhs.NodeType != ast.TypeIdentifier {
		return c.compileErr(lhs.StartPos(), "unsupported assignment target %s", lhs.NodeType)
	}
	name := lhs.Identifier().Name

	// Plain assignment: x = rhs
	// Evaluate RHS before declaring a brand-new local so `x = x + 1` reads
	// an Input field (Pipeline v1) instead of seeing an uninitialized local slot.
	if expr.Op == ast.EQ {
		if slot, existed := c.resolveVar(name); existed {
			if err := c.compileExpr(rhs, slot); err != nil {
				return err
			}
			if dst != NoReg {
				c.emit(EncodeABC(OpMove, dst, slot, 0, 0), expr.OpPos)
			}
			return nil
		}
		tmp, err := c.allocReg(expr.OpPos)
		if err != nil {
			return err
		}
		if err := c.compileExpr(rhs, tmp); err != nil {
			return err
		}
		if c.localHigh <= tmp {
			c.nextReg = tmp
		}
		slot, err := c.declareOrResolveVar(name, lhs.StartPos())
		if err != nil {
			return err
		}
		if slot != tmp {
			c.emit(EncodeABC(OpMove, slot, tmp, 0, 0), expr.OpPos)
		}
		if dst != NoReg {
			c.emit(EncodeABC(OpMove, dst, slot, 0, 0), expr.OpPos)
		}
		return nil
	}

	// Compound assignment: x += rhs, x -= rhs, ...
	arithOp, err := compoundAssignOp(expr.Op)
	if err != nil {
		return c.compileErr(expr.OpPos, "%s", err.Error())
	}

	slot, declared := c.resolveVar(name)
	if !declared || c.maybeUnbound[slot] {
		if c.prog.Profile != ProfilePipelineV1 {
			if !declared {
				return c.compileErr(lhs.StartPos(), "key not found: %s", name)
			}
			// Arbiter v2 maybeUnbound slot (e.g. declared in for-loop post stmt):
			// evaluate RHS first, require LHS bound at runtime, then compute.
			rhsReg, rErr := c.allocReg(expr.OpPos)
			if rErr != nil {
				return rErr
			}
			if err := c.compileExpr(rhs, rhsReg); err != nil {
				return err
			}
			c.emit(EncodeABC(OpRequireBound, slot, 0, 0, 0), lhs.StartPos())
			c.emit(EncodeABC(arithOp, slot, slot, rhsReg, 0), expr.OpPos)
			if dst != NoReg {
				c.emit(EncodeABC(OpMove, dst, slot, 0, 0), expr.OpPos)
			}
			return nil
		}

		// Pipeline v1 semantics: always evaluate RHS first; then probe local slot
		// or Input. If found, compute and store to local scope; if missing, no-op.
		rhsReg, rErr := c.allocReg(expr.OpPos)
		if rErr != nil {
			return rErr
		}
		if err := c.compileExpr(rhs, rhsReg); err != nil {
			return err
		}
		if !declared {
			slot, err = c.declareOrResolveVar(name, lhs.StartPos())
			if err != nil {
				return err
			}
			c.maybeUnbound[slot] = true
			// Clear any stale temporary value that may have occupied this register
			// slot earlier in the function before probing it.
			c.emit(EncodeABC(OpLoadUnbound, slot, 0, 0, 0), lhs.StartPos())
		}
		keyID, err := c.internKey(name, lhs.StartPos())
		if err != nil {
			return err
		}
		lReg, err := c.allocReg(expr.OpPos)
		if err != nil {
			return err
		}
		// Aux=1 leaves lReg as KindUnbound when key is absent from both local and Input.
		c.emit(EncodeABC(OpLoadVarOrInput, slot, keyID, lReg, 1), lhs.StartPos())
		jSkip := c.emit(EncodeABC(OpJumpIfUnbound, lReg, 0, 0, 0), expr.OpPos)
		c.emit(EncodeABC(arithOp, slot, lReg, rhsReg, 0), expr.OpPos)
		if dst != NoReg {
			c.emit(EncodeABC(OpMove, dst, slot, 0, 0), expr.OpPos)
			jEnd := c.emit(EncodeABC(OpJump, 0, 0, 0, 0), expr.OpPos)
			if err := c.patchJump(jSkip, len(c.prog.Code), expr.OpPos); err != nil {
				return err
			}
			c.emit(EncodeABC(OpLoadNil, dst, 0, 0, 0), expr.OpPos)
			if err := c.patchJump(jEnd, len(c.prog.Code), expr.OpPos); err != nil {
				return err
			}
		} else {
			if err := c.patchJump(jSkip, len(c.prog.Code), expr.OpPos); err != nil {
				return err
			}
		}
		return nil
	}

	// Fast path for definitely bound local variable: x += smallIntLiteral
	if expr.Op == ast.ADDEQ && rhs.NodeType == ast.TypeIntegerLiteral {
		val := rhs.IntegerLiteral().Val
		if val >= math.MinInt16 && val <= math.MaxInt16 {
			c.emit(EncodeABC(OpAddIntImm, slot, slot, uint16(int16(val)), 0), expr.OpPos)
			if dst != NoReg {
				c.emit(EncodeABC(OpMove, dst, slot, 0, 0), expr.OpPos)
			}
			return nil
		}
	}
	if expr.Op == ast.SUBEQ && rhs.NodeType == ast.TypeIntegerLiteral {
		val := -rhs.IntegerLiteral().Val
		if val >= math.MinInt16 && val <= math.MaxInt16 {
			c.emit(EncodeABC(OpAddIntImm, slot, slot, uint16(int16(val)), 0), expr.OpPos)
			if dst != NoReg {
				c.emit(EncodeABC(OpMove, dst, slot, 0, 0), expr.OpPos)
			}
			return nil
		}
	}

	rhsReg, err := c.allocReg(expr.OpPos)
	if err != nil {
		return err
	}
	if err := c.compileExpr(rhs, rhsReg); err != nil {
		return err
	}
	c.emit(EncodeABC(arithOp, slot, slot, rhsReg, 0), expr.OpPos)
	if dst != NoReg {
		c.emit(EncodeABC(OpMove, dst, slot, 0, 0), expr.OpPos)
	}
	return nil
}

func compoundAssignOp(op ast.Op) (OpCode, error) {
	switch op {
	case ast.ADDEQ:
		return OpAdd, nil
	case ast.SUBEQ:
		return OpSub, nil
	case ast.MULEQ:
		return OpMul, nil
	case ast.DIVEQ:
		return OpDiv, nil
	case ast.MODEQ:
		return OpMod, nil
	default:
		return OpNop, fmt.Errorf("unsupported assignment op %s", op)
	}
}

func (c *compiler) compileIndexTarget(idxExpr *ast.IndexExpr, pos token.LnColPos) (uint16, uint16, error) {
	if idxExpr.Obj == nil || len(idxExpr.Index) == 0 {
		return 0, 0, c.compileErr(pos, "invalid index assignment target")
	}
	containerReg, err := c.allocReg(idxExpr.Obj.Start)
	if err != nil {
		return 0, 0, err
	}
	if err := c.compileIdentifier(idxExpr.Obj, containerReg); err != nil {
		return 0, 0, err
	}
	// Traverse intermediate indices to locate final parent container.
	for i := 0; i < len(idxExpr.Index)-1; i++ {
		idxSaved := c.nextReg
		kReg, err := c.allocReg(idxExpr.LBracket[i])
		if err != nil {
			return 0, 0, err
		}
		if err := c.compileExpr(idxExpr.Index[i], kReg); err != nil {
			return 0, 0, err
		}
		c.emit(EncodeABC(OpIndexGet, containerReg, containerReg, kReg, 0), idxExpr.LBracket[i])
		c.restoreTemp(idxSaved)
	}
	lastKeyReg, err := c.allocReg(idxExpr.LBracket[len(idxExpr.Index)-1])
	if err != nil {
		return 0, 0, err
	}
	if err := c.compileExpr(idxExpr.Index[len(idxExpr.Index)-1], lastKeyReg); err != nil {
		return 0, 0, err
	}
	return containerReg, lastKeyReg, nil
}

func (c *compiler) compileIndexAssignVal(idxExpr *ast.IndexExpr, valReg uint16, pos token.LnColPos) error {
	saved := c.nextReg
	containerReg, lastKeyReg, err := c.compileIndexTarget(idxExpr, pos)
	if err != nil {
		return err
	}
	c.emit(EncodeABC(OpIndexSet, containerReg, lastKeyReg, valReg, 0), pos)
	c.restoreTemp(saved)
	return nil
}

func (c *compiler) compileIndexAssign(idxExpr *ast.IndexExpr, op ast.Op, rhs *ast.Node, pos token.LnColPos, dst uint16) error {
	// Evaluate RHS before target indices to match legacy AST RunAssignmentExpr order.
	rhsReg, err := c.allocReg(pos)
	if err != nil {
		return err
	}
	if err := c.compileExpr(rhs, rhsReg); err != nil {
		return err
	}
	containerReg, lastKeyReg, err := c.compileIndexTarget(idxExpr, pos)
	if err != nil {
		return err
	}
	valReg := rhsReg
	if op != ast.EQ {
		curReg, err := c.allocReg(pos)
		if err != nil {
			return err
		}
		c.emit(EncodeABC(OpIndexGet, curReg, containerReg, lastKeyReg, 0), pos)
		arith, err := compoundAssignOp(op)
		if err != nil {
			return c.compileErr(pos, "unsupported index assign op %s", op)
		}
		valReg, err = c.allocReg(pos)
		if err != nil {
			return err
		}
		c.emit(EncodeABC(arith, valReg, curReg, rhsReg, 0), pos)
	}
	c.emit(EncodeABC(OpIndexSet, containerReg, lastKeyReg, valReg, 0), pos)
	if dst != NoReg {
		c.emit(EncodeABC(OpMove, dst, valReg, 0, 0), pos)
	}
	return nil
}

func (c *compiler) compileIdentifier(id *ast.Identifier, dst uint16) error {
	if slot, ok := c.resolveVar(id.Name); ok {
		if c.maybeUnbound[slot] {
			if c.prog.Profile == ProfilePipelineV1 {
				keyID, err := c.internKey(id.Name, id.Start)
				if err != nil {
					return err
				}
				c.emit(EncodeABC(OpLoadVarOrInput, slot, keyID, dst, 0), id.Start)
				return nil
			}
			c.emit(EncodeABC(OpRequireBound, slot, 0, 0, 0), id.Start)
		}
		if dst != slot {
			c.emit(EncodeABC(OpMove, dst, slot, 0, 0), id.Start)
		}
		return nil
	}

	// Undeclared identifier: Pipeline v1 looks up Input then Nil; Arbiter v2 errors.
	if c.prog.Profile == ProfilePipelineV1 {
		keyID, err := c.internKey(id.Name, id.Start)
		if err != nil {
			return err
		}
		// Using NoReg as slot signals direct Input lookup.
		c.emit(EncodeABC(OpLoadVarOrInput, NoReg, keyID, dst, 0), id.Start)
		return nil
	}
	return c.compileErr(id.Start, errUndefinedVarFmt, id.Name)
}

func (c *compiler) compileExpr(node *ast.Node, dst uint16) error {
	if node == nil {
		c.emit(EncodeABC(OpLoadNil, dst, 0, 0, 0), token.InvalidLnColPos)
		return nil
	}
	if err := c.checkCompileBudget(node.StartPos()); err != nil {
		return err
	}
	if err := c.enterCompileDepth(node.StartPos()); err != nil {
		c.leaveCompileDepth()
		return err
	}
	defer c.leaveCompileDepth()

	if c.optimizationsEnabled() {
		switch node.NodeType {
		case ast.TypeUnaryExpr, ast.TypeArithmeticExpr, ast.TypeConditionalExpr:
			if val, foldedStr, ok := tryFoldConstExpr(node, c.prog.CompatFloatIntEq, 0); ok {
				return c.emitConstValue(val, foldedStr, dst, node.StartPos())
			}
		}
	}

	switch node.NodeType {
	case ast.TypeIntegerLiteral:
		lit := node.IntegerLiteral()
		if lit.Val >= math.MinInt32 && lit.Val <= math.MaxInt32 {
			c.emit(EncodeABx(OpLoadIntImm, dst, uint32(int32(lit.Val)), 0), lit.Start)
		} else {
			k, err := c.internConst(IntValue(lit.Val), lit.Start)
			if err != nil {
				return err
			}
			c.emit(EncodeABC(OpLoadConst, dst, k, 0, 0), lit.Start)
		}
		return nil

	case ast.TypeFloatLiteral:
		lit := node.FloatLiteral()
		k, err := c.internConst(FloatValue(lit.Val), lit.Start)
		if err != nil {
			return err
		}
		c.emit(EncodeABC(OpLoadConst, dst, k, 0, 0), lit.Start)
		return nil

	case ast.TypeStringLiteral:
		lit := node.StringLiteral()
		k, err := c.internConst(StringValue(lit.Val), lit.Start)
		if err != nil {
			return err
		}
		c.emit(EncodeABC(OpLoadConst, dst, k, 0, 0), lit.Start)
		return nil

	case ast.TypeBoolLiteral:
		lit := node.BoolLiteral()
		var b uint16
		if lit.Val {
			b = 1
		}
		c.emit(EncodeABC(OpLoadBool, dst, b, 0, 0), lit.Start)
		return nil

	case ast.TypeNilLiteral:
		c.emit(EncodeABC(OpLoadNil, dst, 0, 0, 0), node.NilLiteral().Start)
		return nil

	case ast.TypeIdentifier:
		return c.compileIdentifier(node.Identifier(), dst)

	case ast.TypeParenExpr:
		return c.compileExpr(node.ParenExpr().Param, dst)

	case ast.TypeAttrExpr:
		if c.prog.Profile == ProfileArbiterV2 {
			return c.compileErr(node.AttrExpr().Start, "no return value")
		}
		// Legacy Pipeline v1 semantics (locked by DataKit oracle): AttrExpr evaluated
		// as a value expression yields nil (e.g. obj.name -> nil).
		c.emit(EncodeABC(OpLoadNil, dst, 0, 0, 0), node.AttrExpr().Start)
		return nil

	case ast.TypeUnaryExpr:
		ue := node.UnaryExpr()
		if err := c.compileExpr(ue.RHS, dst); err != nil {
			return err
		}
		switch ue.Op {
		case ast.SUB:
			c.emit(EncodeABC(OpNeg, dst, dst, 0, 0), ue.OpPos)
		case ast.ADD:
			c.emit(EncodeABC(OpPos, dst, dst, 0, 0), ue.OpPos)
		case ast.NOT:
			c.emit(EncodeABC(OpNot, dst, dst, 0, 0), ue.OpPos)
		default:
			return c.compileErr(ue.OpPos, "unsupported unary op: %s", ue.Op)
		}
		return nil

	case ast.TypeArithmeticExpr:
		ae := node.ArithmeticExpr()
		saved := c.nextReg
		if ae.Op == ast.ADD && c.optimizationsEnabled() {
			chain := collectAddChain(node)
			if c.canEmitConcatN(chain) {
				base, err := c.allocBlockRegs(len(chain), ae.OpPos)
				if err != nil {
					return err
				}
				for i, opNode := range chain {
					if err := c.compileExpr(opNode, base+uint16(i)); err != nil {
						return err
					}
				}
				c.emit(EncodeABC(OpConcatN, dst, uint16(len(chain)), base, 0), ae.OpPos)
				c.restoreTemp(saved)
				return nil
			}
		}
		if rv, ok := c.evalConstListElem(ae.RHS); ok && rv.Kind == KindInt {
			val := rv.Int()
			if val >= math.MinInt16 && val <= math.MaxInt16 {
				var immOp OpCode
				switch ae.Op {
				case ast.ADD:
					immOp = OpAddIntImm
				case ast.MUL:
					immOp = OpMulIntImm
				case ast.MOD:
					immOp = OpModIntImm
				}
				if immOp != OpNop {
					lReg, err := c.compileExprToReg(ae.LHS)
					if err != nil {
						return err
					}
					c.emit(EncodeABC(immOp, dst, lReg, uint16(int16(val)), 0), ae.OpPos)
					c.restoreTemp(saved)
					return nil
				}
			}
		}
		lReg, err := c.compileExprToReg(ae.LHS)
		if err != nil {
			return err
		}
		rReg, err := c.compileExprToReg(ae.RHS)
		if err != nil {
			return err
		}
		var op OpCode
		switch ae.Op {
		case ast.ADD:
			op = OpAdd
		case ast.SUB:
			op = OpSub
		case ast.MUL:
			op = OpMul
		case ast.DIV:
			op = OpDiv
		case ast.MOD:
			op = OpMod
		default:
			return c.compileErr(ae.OpPos, "unsupported arithmetic op: %s", ae.Op)
		}
		c.emit(EncodeABC(op, dst, lReg, rReg, 0), ae.OpPos)
		c.restoreTemp(saved)
		return nil

	case ast.TypeConditionalExpr:
		ce := node.ConditionalExpr()
		// Short-circuit && and || with strict bool operand checks and temp
		// isolation so self-referential assignments (`x = (x == 1) && (x > 0)`)
		// never clobber dst before evaluating RHS.
		if ce.Op == ast.AND {
			saved := c.nextReg
			tmp, err := c.allocReg(ce.OpPos)
			if err != nil {
				return err
			}
			if err := c.compileExpr(ce.LHS, tmp); err != nil {
				return err
			}
			jFalse := c.emit(EncodeABC(OpJumpIfBoolFalse, tmp, 0, 0, 0), ce.OpPos)
			if err := c.compileExpr(ce.RHS, tmp); err != nil {
				return err
			}
			c.emit(EncodeABC(OpRequireBool, tmp, 0, 0, 0), ce.OpPos)
			c.emit(EncodeABC(OpMove, dst, tmp, 0, 0), ce.OpPos)
			jEnd := c.emit(EncodeABC(OpJump, 0, 0, 0, 0), ce.OpPos)
			if err := c.patchJump(jFalse, len(c.prog.Code), ce.OpPos); err != nil {
				return err
			}
			c.emit(EncodeABC(OpLoadBool, dst, 0, 0, 0), ce.OpPos)
			if err := c.patchJump(jEnd, len(c.prog.Code), ce.OpPos); err != nil {
				return err
			}
			c.restoreTemp(saved)
			return nil
		}
		if ce.Op == ast.OR {
			saved := c.nextReg
			tmp, err := c.allocReg(ce.OpPos)
			if err != nil {
				return err
			}
			if err := c.compileExpr(ce.LHS, tmp); err != nil {
				return err
			}
			jTrue := c.emit(EncodeABC(OpJumpIfBoolTrue, tmp, 0, 0, 1), ce.OpPos)
			if err := c.compileExpr(ce.RHS, tmp); err != nil {
				return err
			}
			c.emit(EncodeABC(OpRequireBool, tmp, 0, 0, 1), ce.OpPos)
			c.emit(EncodeABC(OpMove, dst, tmp, 0, 0), ce.OpPos)
			jEnd := c.emit(EncodeABC(OpJump, 0, 0, 0, 0), ce.OpPos)
			if err := c.patchJump(jTrue, len(c.prog.Code), ce.OpPos); err != nil {
				return err
			}
			c.emit(EncodeABC(OpLoadBool, dst, 1, 0, 0), ce.OpPos)
			if err := c.patchJump(jEnd, len(c.prog.Code), ce.OpPos); err != nil {
				return err
			}
			c.restoreTemp(saved)
			return nil
		}

		saved := c.nextReg
		allowConstList := ce.Op == ast.EQEQ || ce.Op == ast.NEQ
		lReg, err := c.compileOperandToReg(ce.LHS, allowConstList)
		if err != nil {
			return err
		}
		rReg, err := c.compileOperandToReg(ce.RHS, allowConstList)
		if err != nil {
			return err
		}
		var op OpCode
		switch ce.Op {
		case ast.EQEQ:
			op = OpEq
		case ast.NEQ:
			op = OpNeq
		case ast.LT:
			op = OpLt
		case ast.LTE:
			op = OpLte
		case ast.GT:
			op = OpGt
		case ast.GTE:
			op = OpGte
		default:
			return c.compileErr(ce.OpPos, "unsupported conditional op: %s", ce.Op)
		}
		c.emit(EncodeABC(op, dst, lReg, rReg, 0), ce.OpPos)
		c.restoreTemp(saved)
		return nil

	case ast.TypeInExpr:
		ie := node.InExpr()
		saved := c.nextReg
		rhsNode := unwrapParens(ie.RHS)
		if rhsNode != nil && rhsNode.NodeType == ast.TypeListLiteral && c.isConstListNode(rhsNode.ListLiteral(), true) {
			lReg, err := c.compileExprToReg(ie.LHS)
			if err != nil {
				return err
			}
			if c.optimizationsEnabled() {
				if cs, ok := tryBuildConstSet(rhsNode.ListLiteral(), c.evalConstListElem); ok {
					setID, err := c.internConstSet(cs, rhsNode.StartPos())
					if err != nil {
						return err
					}
					var aux uint8
					if ie.Negated {
						c.markWave1()
						aux = 1
					}
					c.emit(EncodeABC(OpInConstSet, dst, lReg, setID, aux), ie.OpPos)
					c.restoreTemp(saved)
					return nil
				}
			}
			listID, err := c.materializeConstList(rhsNode.ListLiteral(), true, rhsNode.StartPos())
			if err != nil {
				return err
			}
			c.emit(EncodeABC(OpInConstList, dst, lReg, listID, 0), ie.OpPos)
			if ie.Negated {
				c.markWave1()
				c.emit(EncodeABC(OpNot, dst, dst, 0, 0), ie.OpPos)
			}
			c.restoreTemp(saved)
			return nil
		}
		lReg, err := c.compileExprToReg(ie.LHS)
		if err != nil {
			return err
		}
		rReg, err := c.compileExprToReg(ie.RHS)
		if err != nil {
			return err
		}
		c.emit(EncodeABC(OpIn, dst, lReg, rReg, 0), ie.OpPos)
		if ie.Negated {
			c.markWave1()
			c.emit(EncodeABC(OpNot, dst, dst, 0, 0), ie.OpPos)
		}
		c.restoreTemp(saved)
		return nil

	case ast.TypeNullCoalesceExpr:
		c.markWave1()
		nc := node.NullCoalesceExpr()
		// Evaluate LHS into a fresh temp register so self-referential assignments
		// (`x = nil ?? (x + 1)`) never clobber dst before evaluating RHS.
		saved := c.nextReg
		tmp, err := c.allocReg(nc.OpPos)
		if err != nil {
			return err
		}
		if err := c.compileExpr(nc.LHS, tmp); err != nil {
			return err
		}
		jNotNil := c.emit(EncodeABC(OpJumpIfNotNil, tmp, 0, 0, 0), nc.OpPos)
		if err := c.compileExpr(nc.RHS, tmp); err != nil {
			return err
		}
		if err := c.patchJump(jNotNil, len(c.prog.Code), nc.OpPos); err != nil {
			return err
		}
		if dst != tmp {
			c.emit(EncodeABC(OpMove, dst, tmp, 0, 0), nc.OpPos)
		}
		c.restoreTemp(saved)
		return nil

	case ast.TypeSubscriptExpr:
		c.markWave1()
		se := node.SubscriptExpr()
		saved := c.nextReg
		objReg, err := c.compileExprToReg(se.Obj)
		if err != nil {
			return err
		}
		idxReg, err := c.compileExprToReg(se.Index)
		if err != nil {
			return err
		}
		c.emit(EncodeABC(OpIndexGet, dst, objReg, idxReg, 0), se.LBracket)
		c.restoreTemp(saved)
		return nil

	case ast.TypeQualifiedCallExpr:
		return c.compileQualifiedCall(node.QualifiedCallExpr(), dst, 1)

	case ast.TypeListLiteral:
		ll := node.ListLiteral()
		if len(ll.List) > math.MaxUint16 {
			return c.compileErr(ll.LBracket, "list literal too large: %d", len(ll.List))
		}
		saved := c.nextReg
		base, err := c.allocBlockRegs(len(ll.List), ll.LBracket)
		if err != nil {
			return err
		}
		for i, elem := range ll.List {
			if err := c.compileExpr(elem, base+uint16(i)); err != nil {
				return err
			}
		}
		c.emit(EncodeABC(OpNewList, dst, uint16(len(ll.List)), base, 0), ll.LBracket)
		c.restoreTemp(saved)
		return nil

	case ast.TypeMapLiteral:
		ml := node.MapLiteral()
		n := len(ml.KeyValeList)
		if n > math.MaxUint16 {
			return c.compileErr(ml.LBrace, "map literal too large: %d", n)
		}
		for _, kv := range ml.KeyValeList {
			if err := c.checkMapKeyLiteral(kv[0]); err != nil {
				return err
			}
		}
		if n > 0 && c.optimizationsEnabled() {
			if ok, err := c.tryCompileConstMap(ml, dst); ok || err != nil {
				return err
			}
			if ok, err := c.tryCompileMapShape(ml, dst); ok || err != nil {
				return err
			}
		}
		saved := c.nextReg
		base, err := c.allocBlockRegs(n*2, ml.LBrace)
		if err != nil {
			return err
		}
		for i, kv := range ml.KeyValeList {
			if err := c.compileExpr(kv[0], base+uint16(i*2)); err != nil {
				return err
			}
			if err := c.compileExpr(kv[1], base+uint16(i*2+1)); err != nil {
				return err
			}
		}
		c.emit(EncodeABC(OpNewMap, dst, uint16(n), base, 0), ml.LBrace)
		c.restoreTemp(saved)
		return nil

	case ast.TypeIndexExpr:
		ie := node.IndexExpr()
		if ie.Obj == nil {
			c.emit(EncodeABC(OpLoadNil, dst, 0, 0, 0), node.StartPos())
			return nil
		}
		if len(ie.Index) == 0 {
			return c.compileIdentifier(ie.Obj, dst)
		}
		// Evaluate container into a fresh temp register and write into dst only on
		// the final OpIndexGet so self-referential assignments (`i = a[i]`,
		// `k = m[k]`, `i = a[i][i]`) never clobber dst before reading index exprs.
		saved := c.nextReg
		curReg, err := c.allocReg(ie.Obj.Start)
		if err != nil {
			return err
		}
		if err := c.compileIdentifier(ie.Obj, curReg); err != nil {
			return err
		}
		var shortJumps []int
		for i, idxNode := range ie.Index {
			idxSaved := c.nextReg
			kReg, err := c.compileExprToReg(idxNode)
			if err != nil {
				return err
			}
			isLast := i == len(ie.Index)-1
			target := curReg
			var aux uint8
			if isLast {
				target = dst
			} else {
				aux = 1 // signal missing intermediate map key as Unbound to short-circuit
			}
			c.emit(EncodeABC(OpIndexGet, target, curReg, kReg, aux), ie.LBracket[i])
			c.restoreTemp(idxSaved)
			if !isLast {
				jmpPC := c.emit(EncodeABC(OpJumpIfUnbound, curReg, 0, 0, 0), ie.LBracket[i])
				shortJumps = append(shortJumps, jmpPC)
			}
		}
		if len(shortJumps) > 0 {
			doneJmp := c.emit(EncodeABC(OpJump, 0, 0, 0, 0), ie.LBracket[len(ie.LBracket)-1])
			nilPC := c.emit(EncodeABC(OpLoadNil, dst, 0, 0, 0), ie.LBracket[len(ie.LBracket)-1])
			for _, jmpPC := range shortJumps {
				if err := c.patchJump(jmpPC, nilPC, ie.LBracket[0]); err != nil {
					return err
				}
			}
			if err := c.patchJump(doneJmp, len(c.prog.Code), ie.LBracket[len(ie.LBracket)-1]); err != nil {
				return err
			}
		}
		c.restoreTemp(saved)
		return nil

	case ast.TypeSliceExpr:
		se := node.SliceExpr()
		if se.Obj != nil {
			switch se.Obj.NodeType {
			case ast.TypeIndexExpr, ast.TypeSubscriptExpr, ast.TypeQualifiedCallExpr, ast.TypeParenExpr:
				c.markWave1()
			}
		}
		saved := c.nextReg
		objReg, err := c.compileExprToReg(se.Obj)
		if err != nil {
			return err
		}
		spec := SliceSpec{StartReg: NoReg, EndReg: NoReg, StepReg: NoReg}
		if se.Start != nil {
			spec.StartReg, err = c.compileExprToReg(se.Start)
			if err != nil {
				return err
			}
		}
		if se.End != nil {
			spec.EndReg, err = c.compileExprToReg(se.End)
			if err != nil {
				return err
			}
		}
		if se.Step != nil {
			spec.StepReg, err = c.compileExprToReg(se.Step)
			if err != nil {
				return err
			}
		}
		if len(c.prog.SliceSpecs) > math.MaxUint16 {
			return c.compileErr(se.LBracket, "slice spec limit exceeded")
		}
		specID := uint16(len(c.prog.SliceSpecs))
		c.prog.SliceSpecs = append(c.prog.SliceSpecs, spec)
		c.emit(EncodeABC(OpSlice, dst, objReg, specID, 0), se.LBracket)
		c.restoreTemp(saved)
		return nil

	case ast.TypeAssignmentExpr:
		return c.compileAssignment(node.AssignmentExpr(), dst)

	case ast.TypeCallExpr:
		return c.compileCall(node.CallExpr(), dst, 1)

	default:
		return c.compileErr(node.StartPos(), "unsupported AST node type: %s", node.NodeType)
	}
}

// bindUserFnCallArgs validates positional and named (k=v) arguments for a
// Wave 1 user fn call, returning boundExpr indexed by parameter slot (nil means
// omitted default parameter) and evalOrder in exact left-to-right source order.
// Shared between compile-time direct calls and runtime Tier-2 bridge adapters.
func bindUserFnCallArgs(
	fnName string,
	paramNames []string,
	totalParams, minParams int,
	hasDefault func(slot int) bool,
	normalize func(string) string,
	expr *ast.CallExpr,
) ([]*ast.Node, []int, token.LnColPos, error) {
	return bindUserFnCallArgsWithIndex(fnName, paramNames, nil, totalParams, minParams, hasDefault, normalize, expr)
}

func bindUserFnCallArgsWithIndex(
	fnName string,
	paramNames []string,
	paramIndex map[string]int,
	totalParams, minParams int,
	hasDefault func(slot int) bool,
	normalize func(string) string,
	expr *ast.CallExpr,
) ([]*ast.Node, []int, token.LnColPos, error) {
	boundExpr := make([]*ast.Node, totalParams)
	evalOrder := make([]int, 0, len(expr.Param))
	seenNamed := false

	findSlot := func(rawName string) (int, bool) {
		norm := normalize(rawName)
		if paramIndex != nil {
			s, ok := paramIndex[norm]
			return s, ok && s >= 0 && s < totalParams
		}
		for s := 0; s < totalParams && s < len(paramNames); s++ {
			if normalize(paramNames[s]) == norm {
				return s, true
			}
		}
		return 0, false
	}

	arityErr := func() error {
		if minParams == totalParams {
			return fmt.Errorf("fn `%s` expects %d args, got %d", fnName, totalParams, len(expr.Param))
		}
		return fmt.Errorf("fn `%s` expects %d..%d args, got %d", fnName, minParams, totalParams, len(expr.Param))
	}

	for i, arg := range expr.Param {
		if arg != nil && arg.NodeType == ast.TypeAssignmentExpr {
			seenNamed = true
			ae := arg.AssignmentExpr()
			if ae.Op != ast.EQ || len(ae.LHS) != 1 || len(ae.RHS) != 1 ||
				ae.LHS[0] == nil || ae.LHS[0].NodeType != ast.TypeIdentifier {
				return nil, nil, ae.OpPos, fmt.Errorf("invalid named argument in call to fn `%s`", fnName)
			}
			rawName := ae.LHS[0].Identifier().Name
			slot, ok := findSlot(rawName)
			if !ok {
				return nil, nil, ae.LHS[0].StartPos(), fmt.Errorf("fn `%s` has no parameter named `%s`", fnName, rawName)
			}
			if boundExpr[slot] != nil {
				return nil, nil, ae.LHS[0].StartPos(), fmt.Errorf("fn `%s` got multiple values for parameter `%s`", fnName, rawName)
			}
			boundExpr[slot] = ae.RHS[0]
			evalOrder = append(evalOrder, slot)
			continue
		}
		argPos := expr.NamePos
		if arg != nil {
			argPos = arg.StartPos()
		}
		if seenNamed {
			return nil, nil, argPos, fmt.Errorf("positional argument follows named argument in call to fn `%s`", fnName)
		}
		if i >= totalParams {
			return nil, nil, expr.NamePos, arityErr()
		}
		boundExpr[i] = arg
		evalOrder = append(evalOrder, i)
	}

	for slot := 0; slot < totalParams; slot++ {
		if boundExpr[slot] == nil && !hasDefault(slot) {
			if !seenNamed {
				return nil, nil, expr.NamePos, arityErr()
			}
			paramName := fmt.Sprintf("#%d", slot)
			if slot < len(paramNames) && paramNames[slot] != "" {
				paramName = paramNames[slot]
			}
			return nil, nil, expr.NamePos, fmt.Errorf("fn `%s` missing required argument `%s`", fnName, paramName)
		}
	}
	return boundExpr, evalOrder, expr.NamePos, nil
}

// resolveUserFnArgs validates positional and named arguments for a Wave 1 user
// fn call, returning boundExpr (indexed by parameter slot; nil means omitted
// default parameter) and evalOrder (target parameter slots in exact left-to-right
// source evaluation order).
func (c *compiler) resolveUserFnArgs(info *userFnInfo, expr *ast.CallExpr) ([]*ast.Node, []int, error) {
	totalParams := len(info.decl.Params)
	boundExpr, evalOrder, errPos, err := bindUserFnCallArgsWithIndex(
		expr.Name,
		info.paramNames,
		info.paramIndex,
		totalParams,
		info.minArgs,
		func(slot int) bool { return info.decl.Params[slot].Default != nil },
		c.normalizeVarName,
		expr,
	)
	if err != nil {
		return nil, nil, c.compileErr(errPos, "%s", err.Error())
	}
	return boundExpr, evalOrder, nil
}

func (c *compiler) compileDefaultParam(info *userFnInfo, paramIdx int, dst uint16, pos token.LnColPos) error {
	if err := c.checkCompileBudget(pos); err != nil {
		return err
	}
	key := defaultParamKey{fnID: info.id, paramIdx: paramIdx}
	if c.compilingDefault[key] {
		return c.compileErr(pos, "cyclic default parameter expression in fn `%s`", info.decl.Name)
	}
	if c.compilingDefault == nil {
		c.compilingDefault = make(map[defaultParamKey]bool)
	}
	c.compilingDefault[key] = true
	err := c.compileInIsolatedScope(info.decl.Params[paramIdx].Default, dst)
	delete(c.compilingDefault, key)
	return err
}

func (c *compiler) compileCall(expr *ast.CallExpr, retBase uint16, retCount uint8) error {
	// User-defined Wave 1 fn call (takes precedence over builtins if declared).
	if info, isUserFn := c.userFns[expr.Name]; isUserFn {
		c.markWave1()
		totalParams := len(info.decl.Params)
		boundExpr, evalOrder, err := c.resolveUserFnArgs(info, expr)
		if err != nil {
			return err
		}
		var aux uint8
		var rb uint16
		if retCount == MultiBufRetCount {
			aux = MultiBufRetCount
			rb = NoReg
		} else {
			if retCount > 0x0f {
				return c.compileErr(expr.NamePos, "fn `%s` return target count exceeds max 15: %d", expr.Name, retCount)
			}
			aux = retCount
			rb = retBase
			if rb == NoReg {
				rb = 0
			}
		}
		saved := c.nextReg
		argBase, err := c.allocBlockRegs(totalParams, expr.NamePos)
		if err != nil {
			return err
		}
		// Evaluate explicitly provided arguments in exact left-to-right source order.
		for _, slot := range evalOrder {
			if err := c.compileExpr(boundExpr[slot], argBase+uint16(slot)); err != nil {
				return err
			}
		}
		// Evaluate omitted default parameters in declaration order inside isolated scope.
		for slot := 0; slot < totalParams; slot++ {
			if boundExpr[slot] == nil {
				if err := c.compileDefaultParam(info, slot, argBase+uint16(slot), expr.NamePos); err != nil {
					return err
				}
			}
		}
		c.emit(EncodeABC(OpCallFn, argBase, info.id, rb, aux), expr.NamePos)
		c.restoreTemp(saved)
		return nil
	}

	// Built-in exit() with optional registry Check validation (e.g. Arbiter v2 0-arg check).
	if expr.Name == "exit" {
		if spec, ok := c.reg.Lookup("exit"); ok {
			if err := c.validateBuiltinArgs(spec, expr.Name, len(expr.Param), expr.NamePos); err != nil {
				return err
			}
			if spec.Check != nil {
				if _, err := c.runBuiltinCheck(spec, expr); err != nil {
					return err
				}
			}
			c.prog.Effects |= spec.Effects
		}
		c.emitDebugHook(DebugHookReturn, 0, 0, 1, expr.NamePos)
		c.emit(EncodeABC(OpExit, 0, 0, 0, 0), expr.NamePos)
		return nil
	}

	// Built-in use("child.p") multi-script reference call.
	if expr.Name == "use" {
		spec, registered := c.reg.Lookup("use")
		if (!registered && c.prog.Profile == ProfilePipelineV1) || (registered && spec.legacyKind == legacyKindV1) {
			if registered {
				if spec.Check != nil {
					if _, err := c.runBuiltinCheck(spec, expr); err != nil {
						return err
					}
				}
				c.prog.Effects |= spec.Effects
			}
			if len(expr.Param) != 1 {
				return c.compileErr(expr.NamePos, "func %s expects 1 args", expr.Name)
			}
			if expr.Param[0] == nil || expr.Param[0].NodeType != ast.TypeStringLiteral {
				nt := ast.TypeInvalid
				pos := expr.NamePos
				if expr.Param[0] != nil {
					nt = expr.Param[0].NodeType
					pos = expr.Param[0].StartPos()
				}
				return c.compileErr(pos, "param key expects StringLiteral, got %s", nt)
			}
			refName := expr.Param[0].StringLiteral().Val
			refID, ok := c.registerRefScript(refName, expr.NamePos)
			if !ok {
				return c.compileErr(expr.NamePos, "invalid use script reference: %q", refName)
			}
			c.prog.HasHostCalls = true
			c.emit(EncodeABC(OpCallRef, refID, 0, 0, 0), expr.NamePos)
			if retCount == MultiBufRetCount {
				saved := c.nextReg
				nilReg, err := c.allocReg(expr.NamePos)
				if err != nil {
					return err
				}
				c.emit(EncodeABC(OpLoadNil, nilReg, 0, 0, 0), expr.NamePos)
				c.emit(EncodeABC(OpMultiPush, nilReg, 0, 0, 0), expr.NamePos)
				c.restoreTemp(saved)
			} else if retBase != NoReg && retCount > 0 {
				for i := uint8(0); i < retCount; i++ {
					c.emit(EncodeABC(OpLoadNil, retBase+uint16(i), 0, 0, 0), expr.NamePos)
				}
			}
			return nil
		}
	}

	return c.compileBuiltinCall(expr.Name, expr.NamePos, expr, expr.Param, retBase, retCount)
}

func (c *compiler) compileQualifiedCall(expr *ast.QualifiedCallExpr, retBase uint16, retCount uint8) error {
	c.markWave1()
	fullName := expr.Namespace + "." + expr.Name
	rawExpr := &ast.CallExpr{
		Name:    fullName,
		NamePos: expr.NamePos,
		Param:   expr.Param,
		LParen:  expr.LParen,
		RParen:  expr.RParen,
	}
	return c.compileBuiltinCall(fullName, expr.NamePos, rawExpr, expr.Param, retBase, retCount)
}

func (c *compiler) validateBuiltinArgs(spec *FunctionSpec, name string, argc int, pos token.LnColPos) error {
	if argc > math.MaxUint8 {
		return c.compileErr(pos, "func `%s` has too many args: %d (max %d)", name, argc, math.MaxUint8)
	}
	if argc < int(spec.MinArgs) {
		return c.compileErr(pos, "func `%s` expects at least %d args, got %d", name, spec.MinArgs, argc)
	}
	if spec.MaxArgs != VariadicArgs && argc > int(spec.MaxArgs) {
		return c.compileErr(pos, "func `%s` expects at most %d args, got %d", name, spec.MaxArgs, argc)
	}
	return nil
}

func (c *compiler) runBuiltinCheck(spec *FunctionSpec, expr *ast.CallExpr) (any, error) {
	savedPos := c.curCallPos
	c.curCallPos = expr.NamePos
	constData, err := spec.Check(c.compileCtx, expr)
	c.curCallPos = savedPos
	if err != nil {
		var plErr *errchain.PlError
		if errors.As(err, &plErr) {
			return nil, plErr
		}
		return nil, c.compileErr(expr.NamePos, "%s", err.Error())
	}
	return constData, nil
}

func (c *compiler) checkMapKeyLiteral(key *ast.Node) error {
	if key == nil {
		return nil
	}
	switch key.NodeType {
	case ast.TypeFloatLiteral, ast.TypeIntegerLiteral,
		ast.TypeBoolLiteral, ast.TypeNilLiteral,
		ast.TypeListLiteral, ast.TypeMapLiteral:
		return c.compileErr(key.StartPos(), "map key expect string")
	}
	return nil
}

// checkRawNodes recursively validates and runs compile-time Check hooks on
// nested call expressions inside arguments of a RawInvoke builtin call.
func (c *compiler) checkRawNodes(nodes []*ast.Node) error {
	for _, n := range nodes {
		if err := c.checkRawNode(n); err != nil {
			return err
		}
	}
	return nil
}

func (c *compiler) checkRawNode(node *ast.Node) error {
	if node == nil {
		return nil
	}
	if err := c.enterCompileDepth(node.StartPos()); err != nil {
		c.leaveCompileDepth()
		return err
	}
	defer c.leaveCompileDepth()
	switch node.NodeType {
	case ast.TypeCallExpr:
		ce := node.CallExpr()
		if ce.Name == "exit" {
			if spec, ok := c.reg.Lookup("exit"); ok && spec.Check != nil {
				_, err := c.runBuiltinCheck(spec, ce)
				return err
			}
			return nil
		}
		if info, isUserFn := c.userFns[ce.Name]; isUserFn {
			if _, _, err := c.resolveUserFnArgs(info, ce); err != nil {
				return err
			}
			return c.checkRawNodes(ce.Param)
		}
		_, spec, err := c.internBuiltin(ce.Name, ce.NamePos)
		if err != nil {
			return err
		}
		if err := c.validateBuiltinArgs(spec, ce.Name, len(ce.Param), ce.NamePos); err != nil {
			return err
		}
		if err := c.checkRawNodes(ce.Param); err != nil {
			var plErr *errchain.PlError
			if errors.As(err, &plErr) {
				return plErr.Copy().ChainAppend(c.prog.Name, ce.NamePos)
			}
			return err
		}
		if spec.Check != nil {
			if _, err := c.runBuiltinCheck(spec, ce); err != nil {
				return err
			}
		}
		return nil
	case ast.TypeQualifiedCallExpr:
		c.markWave1()
		qce := node.QualifiedCallExpr()
		fullName := qce.Namespace + "." + qce.Name
		_, spec, err := c.internBuiltin(fullName, qce.NamePos)
		if err != nil {
			return err
		}
		if err := c.validateBuiltinArgs(spec, fullName, len(qce.Param), qce.NamePos); err != nil {
			return err
		}
		if err := c.checkRawNodes(qce.Param); err != nil {
			return err
		}
		if spec.Check != nil {
			rawExpr := &ast.CallExpr{Name: fullName, NamePos: qce.NamePos, Param: qce.Param, LParen: qce.LParen, RParen: qce.RParen}
			if _, err := c.runBuiltinCheck(spec, rawExpr); err != nil {
				return err
			}
		}
		return nil
	case ast.TypeListLiteral:
		return c.checkRawNodes(node.ListLiteral().List)
	case ast.TypeMapLiteral:
		for _, kv := range node.MapLiteral().KeyValeList {
			if err := c.checkMapKeyLiteral(kv[0]); err != nil {
				return err
			}
			if err := c.checkRawNode(kv[0]); err != nil {
				return err
			}
			if err := c.checkRawNode(kv[1]); err != nil {
				return err
			}
		}
	case ast.TypeParenExpr:
		return c.checkRawNode(node.ParenExpr().Param)
	case ast.TypeAttrExpr:
		ae := node.AttrExpr()
		return c.checkRawNodes([]*ast.Node{ae.Obj, ae.Attr})
	case ast.TypeIndexExpr:
		return c.checkRawNodes(node.IndexExpr().Index)
	case ast.TypeSubscriptExpr:
		se := node.SubscriptExpr()
		return c.checkRawNodes([]*ast.Node{se.Obj, se.Index})
	case ast.TypeInExpr:
		ie := node.InExpr()
		return c.checkRawNodes([]*ast.Node{ie.RHS, ie.LHS})
	case ast.TypeArithmeticExpr:
		ae := node.ArithmeticExpr()
		return c.checkRawNodes([]*ast.Node{ae.LHS, ae.RHS})
	case ast.TypeConditionalExpr:
		ce := node.ConditionalExpr()
		return c.checkRawNodes([]*ast.Node{ce.LHS, ce.RHS})
	case ast.TypeNullCoalesceExpr:
		nc := node.NullCoalesceExpr()
		return c.checkRawNodes([]*ast.Node{nc.LHS, nc.RHS})
	case ast.TypeUnaryExpr:
		return c.checkRawNode(node.UnaryExpr().RHS)
	case ast.TypeAssignmentExpr:
		ae := node.AssignmentExpr()
		if err := c.checkRawNodes(ae.LHS); err != nil {
			return err
		}
		return c.checkRawNodes(ae.RHS)
	case ast.TypeSliceExpr:
		se := node.SliceExpr()
		return c.checkRawNodes([]*ast.Node{se.Obj, se.Start, se.End, se.Step})
	}
	return nil
}

func (c *compiler) compileBuiltinCall(name string, pos token.LnColPos, rawExpr *ast.CallExpr, params []*ast.Node, retBase uint16, retCount uint8) error {
	// Strict case-sensitive lookup matching legacy runtime & runtimev2.
	builtinID, spec, err := c.internBuiltin(name, pos)
	if err != nil {
		return err
	}

	argc := len(params)
	if err := c.validateBuiltinArgs(spec, name, argc, pos); err != nil {
		return err
	}

	// RawInvoke path (no eager argument evaluation): supports legacy v1/v2 bridge,
	// ArgEvalIdentRef, ArgEvalLazy, ArgEvalCatchErr, AttrExpr paths, named-arg side-effects.
	if spec.RawInvoke != nil {
		if err := c.checkRawNodes(params); err != nil {
			var plErr *errchain.PlError
			if errors.As(err, &plErr) {
				return plErr.Copy().ChainAppend(c.prog.Name, pos)
			}
			return err
		}
		var constData any
		if spec.Check != nil {
			constData, err = c.runBuiltinCheck(spec, rawExpr)
			if err != nil {
				return err
			}
		}
		siteID, err := c.appendCallSite(name, pos, retBase, retCount, params, nil, rawExpr, constData, spec.DropRawExpr)
		if err != nil {
			return err
		}
		c.hasRawBuiltins = true
		c.prog.HasHostCalls = true
		c.emitDebugHook(DebugHookBuiltinPre, NoReg, builtinID, siteID, pos)
		c.emit(EncodeABC(OpCallRawBuiltin, 0, builtinID, siteID, 0), pos)
		c.emitDebugHook(DebugHookBuiltinPost, retBase, builtinID, siteID, pos)
		return nil
	}

	// Tier 1 eager Invoke path.
	var constData any
	if spec.Check != nil {
		constData, err = c.runBuiltinCheck(spec, rawExpr)
		if err != nil {
			return err
		}
	}

	saved := c.nextReg
	argBase, err := c.allocBlockRegs(argc, pos)
	if err != nil {
		return err
	}
	var argNames []string
	for i, arg := range params {
		if arg != nil && arg.NodeType == ast.TypeAssignmentExpr {
			// Named argument (`f(a=1)`): compile only the value expression into the
			// argument register without allocating a local variable in caller scope.
			ae := arg.AssignmentExpr()
			if ae.Op != ast.EQ || len(ae.LHS) != 1 || len(ae.RHS) != 1 || ae.LHS[0].NodeType != ast.TypeIdentifier {
				return c.compileErr(ae.OpPos, "invalid named argument in call to `%s`", name)
			}
			if argNames == nil {
				argNames = make([]string, argc)
			}
			argNames[i] = ae.LHS[0].Identifier().Name
			if err := c.compileExpr(ae.RHS[0], argBase+uint16(i)); err != nil {
				return err
			}
			continue
		}
		if err := c.compileExpr(arg, argBase+uint16(i)); err != nil {
			return err
		}
	}

	siteID, err := c.appendCallSite(name, pos, retBase, retCount, params, argNames, rawExpr, constData, spec.DropRawExpr)
	if err != nil {
		return err
	}

	c.prog.HasHostCalls = true
	c.emitDebugHook(DebugHookBuiltinPre, argBase, builtinID, siteID, pos)
	c.emit(EncodeABC(OpCallBuiltin, argBase, builtinID, siteID, uint8(argc)), pos)
	c.emitDebugHook(DebugHookBuiltinPost, retBase, builtinID, siteID, pos)
	c.restoreTemp(saved)
	return nil
}

func (c *compiler) appendCallSite(
	name string,
	pos token.LnColPos,
	retBase uint16,
	retCount uint8,
	params []*ast.Node,
	argNames []string,
	rawExpr *ast.CallExpr,
	constData any,
	dropRaw bool,
) (uint16, error) {
	if len(c.prog.CallSites) > math.MaxUint16 {
		return 0, c.compileErr(pos, "call site limit exceeded")
	}
	siteID := uint16(len(c.prog.CallSites))
	siteRawExpr := rawExpr
	var argPos []token.LnColPos
	if dropRaw {
		siteRawExpr = nil
		if len(params) > 0 {
			argPos = make([]token.LnColPos, len(params))
			for i, arg := range params {
				if arg != nil {
					argPos[i] = arg.StartPos()
				} else {
					argPos[i] = pos
				}
			}
		}
	}
	c.prog.CallSites = append(c.prog.CallSites, CallSite{
		Name:      name,
		Pos:       pos,
		RetBase:   retBase,
		RetCount:  retCount,
		ArgCount:  uint8(len(params)),
		ArgNames:  argNames,
		ArgPos:    argPos,
		RawExpr:   siteRawExpr,
		ConstData: constData,
	})
	return siteID, nil
}
