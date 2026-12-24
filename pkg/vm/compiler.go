// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"fmt"
	"math"
	"strings"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/token"
)

// CompileOptions configures AST-to-bytecode compilation.
type CompileOptions struct {
	Profile          EvalProfile
	Registry         *FunctionRegistry
	CompatFloatIntEq bool
}

// CompileSource parses Platypus source and compiles its AST into an immutable Program.
func CompileSource(name, src string, opts CompileOptions) (*Program, error) {
	stmts, err := parser.ParsePipeline(name, src)
	if err != nil {
		return nil, err
	}
	return CompileAST(name, stmts, opts)
}

// CompileAST compiles an existing Platypus AST directly into an immutable Program.
func CompileAST(name string, stmts ast.Stmts, opts CompileOptions) (*Program, error) {
	c := &compiler{
		prog: &Program{
			Name:             name,
			Profile:          opts.Profile,
			CompatFloatIntEq: opts.CompatFloatIntEq,
		},
		reg:        opts.Registry,
		constIndex: make(map[constKey]uint16),
		keyIndex:   make(map[string]uint16),
		builtinIDs: make(map[string]uint16),
		inputSet:   make(map[string]struct{}),
	}

	c.pushScope(false) // top-level scope

	if err := c.compileStmts(stmts); err != nil {
		return nil, err
	}
	c.emit(EncodeABC(OpHalt, 0, 0, 0, 0), token.InvalidLnColPos)

	c.prog.Functions = []FunctionProto{
		{
			Name:       name,
			StartPC:    0,
			NumParams:  0,
			MaxRegs:    c.maxRegs,
			NumIters:   c.maxIters,
			LocalNames: c.localNames,
		},
	}

	if len(c.inputSet) > 0 {
		keys := make([]string, 0, len(c.inputSet))
		for k := range c.inputSet {
			keys = append(keys, k)
		}
		c.prog.InputKeys = keys
	}

	return c.prog, nil
}

type constKey struct {
	kind Kind
	bits uint64
	str  string
}

type lexicalScope struct {
	vars    map[string]uint16
	varList []uint16
	isLoop  bool
}

type loopContext struct {
	scopeDepth int
	breaks     []int
	continues  []int
}

type compiler struct {
	prog *Program
	reg  *FunctionRegistry

	scopes     []lexicalScope
	localNames []string
	nextReg    uint16
	maxRegs    uint16

	nextIter uint16
	maxIters uint16

	loops []loopContext

	constIndex map[constKey]uint16
	keyIndex   map[string]uint16
	builtinIDs map[string]uint16
	inputSet   map[string]struct{}
}

func (c *compiler) compileErr(pos token.LnColPos, format string, args ...any) error {
	return errchain.NewErr(c.prog.Name, pos, fmt.Sprintf(format, args...))
}

func (c *compiler) pushScope(isLoop bool) {
	c.scopes = append(c.scopes, lexicalScope{
		vars:   make(map[string]uint16),
		isLoop: isLoop,
	})
}

func (c *compiler) popScope(emitClear bool, pos token.LnColPos) {
	idx := len(c.scopes) - 1
	sc := c.scopes[idx]
	if emitClear {
		for _, slot := range sc.varList {
			c.emit(EncodeABC(OpLoadUnbound, slot, 0, 0, 0), pos)
		}
	}
	c.scopes = c.scopes[:idx]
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

func (c *compiler) allocReg() uint16 {
	r := c.nextReg
	c.nextReg++
	if c.nextReg > c.maxRegs {
		c.maxRegs = c.nextReg
	}
	return r
}

func (c *compiler) allocBlockRegs(n uint16) uint16 {
	base := c.nextReg
	c.nextReg += n
	if c.nextReg > c.maxRegs {
		c.maxRegs = c.nextReg
	}
	return base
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
func (c *compiler) declareOrResolveVar(name string) uint16 {
	if c.prog.Profile == ProfilePipelineV1 && name == "_" {
		name = "message"
	}
	for i := len(c.scopes) - 1; i >= 0; i-- {
		if slot, ok := c.scopes[i].vars[name]; ok {
			return slot
		}
	}
	slot := c.allocReg()
	cur := &c.scopes[len(c.scopes)-1]
	cur.vars[name] = slot
	cur.varList = append(cur.varList, slot)
	// Keep localNames aligned up to slot index.
	for len(c.localNames) <= int(slot) {
		c.localNames = append(c.localNames, "")
	}
	c.localNames[slot] = name
	return slot
}

func (c *compiler) internConst(v Value) uint16 {
	k := constKey{kind: v.Kind, bits: v.Bits, str: v.Str}
	if idx, ok := c.constIndex[k]; ok {
		return idx
	}
	idx := uint16(len(c.prog.Consts))
	c.prog.Consts = append(c.prog.Consts, v)
	c.constIndex[k] = idx
	return idx
}

func (c *compiler) internKey(name string) uint16 {
	if c.prog.Profile == ProfilePipelineV1 && name == "_" {
		name = "message"
	}
	if idx, ok := c.keyIndex[name]; ok {
		return idx
	}
	idx := uint16(len(c.prog.Keys))
	c.prog.Keys = append(c.prog.Keys, name)
	c.keyIndex[name] = idx
	c.inputSet[name] = struct{}{}
	return idx
}

func (c *compiler) internBuiltin(name string, pos token.LnColPos) (uint16, *FunctionSpec, error) {
	if id, ok := c.builtinIDs[name]; ok {
		return id, c.prog.Builtins[id], nil
	}
	spec, ok := c.reg.Lookup(name)
	if !ok {
		return 0, nil, c.compileErr(pos, "unsupported func: `%s`", name)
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
	c.prog.Positions = append(c.prog.Positions, pos)
	return pc
}

func (c *compiler) patchJump(pc int, target int) {
	c.prog.Code[pc] = c.prog.Code[pc].SetC(uint16(target))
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
	if node == nil {
		return nil
	}
	savedTemp := c.nextReg
	// Only reclaim temporary registers above declared locals when no new locals
	// were introduced by this statement.
	localsBefore := len(c.scopes[len(c.scopes)-1].varList)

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
	case ast.TypeBreakStmt:
		err = c.compileBreak(node.BreakStmt())
	case ast.TypeContinueStmt:
		err = c.compileContinue(node.ContinueStmt())
	case ast.TypeAssignmentExpr:
		err = c.compileAssignment(node.AssignmentExpr(), NoReg)
	case ast.TypeCallExpr:
		err = c.compileCall(node.CallExpr(), NoReg, 0)
	default:
		// Expression statement (evaluate for side effects, discard result).
		dst := c.allocReg()
		err = c.compileExpr(node, dst)
	}

	if len(c.scopes[len(c.scopes)-1].varList) == localsBefore && c.nextReg > savedTemp {
		c.nextReg = savedTemp
	}
	return err
}

func (c *compiler) compileIfElse(stmt *ast.IfelseStmt) error {
	endJumps := make([]int, 0, len(stmt.IfList))
	c.pushScope(false)

	for _, branch := range stmt.IfList {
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
		c.patchJump(jumpFalsePC, len(c.prog.Code))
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
		c.patchJump(jpc, endPC)
	}
	c.popScope(true, stmt.ElsePos)
	return nil
}

func (c *compiler) compileFor(stmt *ast.ForStmt) error {
	c.pushScope(true)
	loopScopeDepth := len(c.scopes) // body scopes start strictly deeper than this

	if stmt.Init != nil {
		if err := c.compileStmt(stmt.Init); err != nil {
			return err
		}
	}

	c.loops = append(c.loops, loopContext{scopeDepth: loopScopeDepth})

	condPC := len(c.prog.Code)
	c.emit(EncodeABC(OpCheckFuel, 0, 0, 0, 0), stmt.ForPos)

	var exitJumpPC = -1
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
		if err := c.compileStmt(stmt.Loop); err != nil {
			return err
		}
	}

	c.emit(EncodeABC(OpJump, 0, 0, uint16(condPC), 0), stmt.ForPos)
	endPC := len(c.prog.Code)

	if exitJumpPC >= 0 {
		c.patchJump(exitJumpPC, endPC)
	}

	loop := c.loops[len(c.loops)-1]
	c.loops = c.loops[:len(c.loops)-1]
	for _, bpc := range loop.breaks {
		c.patchJump(bpc, endPC)
	}
	for _, cpc := range loop.continues {
		c.patchJump(cpc, postPC)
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

	iterReg := c.allocReg()
	if err := c.compileExpr(stmt.Iter, iterReg); err != nil {
		return err
	}

	iterSlot := c.nextIter
	c.nextIter++
	if c.nextIter > c.maxIters {
		c.maxIters = c.nextIter
	}

	c.emit(EncodeABC(OpForIterNew, iterSlot, iterReg, 0, 0), stmt.InPos)

	varSlot := c.declareOrResolveVar(stmt.Varb.Identifier().Name)
	c.loops = append(c.loops, loopContext{scopeDepth: loopScopeDepth})

	loopPC := len(c.prog.Code)
	c.emit(EncodeABC(OpCheckFuel, 0, 0, 0, 0), stmt.ForPos)
	nextPC := c.emit(EncodeABC(OpForIterNxt, iterSlot, varSlot, 0, 0), stmt.ForPos)

	if stmt.Body != nil {
		c.pushScope(false)
		if err := c.compileStmts(stmt.Body.Stmts); err != nil {
			return err
		}
		c.popScope(true, stmt.Body.RBracePos)
	}

	c.emit(EncodeABC(OpJump, 0, 0, uint16(loopPC), 0), stmt.ForPos)
	endPC := len(c.prog.Code)
	c.patchJump(nextPC, endPC)

	loop := c.loops[len(c.loops)-1]
	c.loops = c.loops[:len(c.loops)-1]
	for _, bpc := range loop.breaks {
		c.patchJump(bpc, endPC)
	}
	for _, cpc := range loop.continues {
		c.patchJump(cpc, loopPC)
	}

	c.nextIter--
	c.popScope(true, stmt.ForPos)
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
	if cond != nil && cond.NodeType == ast.TypeConditionalExpr {
		ce := cond.ConditionalExpr()
		var fusedOp OpCode
		switch ce.Op {
		case ast.LT:
			fusedOp = OpCmpLtJumpFalse
		case ast.LTE:
			fusedOp = OpCmpLteJumpFalse
		case ast.GT:
			fusedOp = OpCmpGtJumpFalse
		case ast.GTE:
			fusedOp = OpCmpGteJumpFalse
		case ast.EQEQ:
			fusedOp = OpCmpEqJumpFalse
		case ast.NEQ:
			fusedOp = OpCmpNeqJumpFalse
		}
		if fusedOp != OpNop {
			saved := c.nextReg
			lReg, err := c.compileExprToReg(ce.LHS)
			if err != nil {
				return 0, err
			}
			rReg, err := c.compileExprToReg(ce.RHS)
			if err != nil {
				return 0, err
			}
			jpc := c.emit(EncodeABC(fusedOp, lReg, rReg, 0, 0), ce.OpPos)
			c.nextReg = saved
			return jpc, nil
		}
	}

	saved := c.nextReg
	condReg, err := c.compileExprToReg(cond)
	if err != nil {
		return 0, err
	}
	jpc := c.emit(EncodeABC(OpJumpIfFalse, condReg, 0, 0, 0), cond.StartPos())
	c.nextReg = saved
	return jpc, nil
}

// compileExprToReg avoids an extra OpMove when node is an already-bound local var.
func (c *compiler) compileExprToReg(node *ast.Node) (uint16, error) {
	if node != nil && node.NodeType == ast.TypeIdentifier {
		if slot, ok := c.resolveVar(node.Identifier().Name); ok {
			return slot, nil
		}
	}
	dst := c.allocReg()
	if err := c.compileExpr(node, dst); err != nil {
		return 0, err
	}
	return dst, nil
}

func (c *compiler) compileAssignment(expr *ast.AssignmentExpr, dst uint16) error {
	// Multi-return unpacking: a, b = fn(...)
	if len(expr.LHS) > 1 {
		if expr.Op != ast.EQ {
			return c.compileErr(expr.OpPos, "multi-assignment only supports '='")
		}
		if len(expr.RHS) == 1 && expr.RHS[0].NodeType == ast.TypeCallExpr {
			retBase := c.allocBlockRegs(uint16(len(expr.LHS)))
			if err := c.compileCall(expr.RHS[0].CallExpr(), retBase, uint8(len(expr.LHS))); err != nil {
				return err
			}
			for i, lhs := range expr.LHS {
				if lhs.NodeType != ast.TypeIdentifier {
					return c.compileErr(lhs.StartPos(), "multi-assignment target must be an identifier")
				}
				slot := c.declareOrResolveVar(lhs.Identifier().Name)
				c.emit(EncodeABC(OpMove, slot, retBase+uint16(i), 0, 0), expr.OpPos)
			}
			if dst != NoReg {
				c.emit(EncodeABC(OpMove, dst, retBase, 0, 0), expr.OpPos)
			}
			return nil
		}
		if len(expr.LHS) != len(expr.RHS) {
			return c.compileErr(expr.OpPos, "assignment count mismatch: %d = %d", len(expr.LHS), len(expr.RHS))
		}
		tmpBase := c.allocBlockRegs(uint16(len(expr.RHS)))
		for i, rhs := range expr.RHS {
			if err := c.compileExpr(rhs, tmpBase+uint16(i)); err != nil {
				return err
			}
		}
		for i, lhs := range expr.LHS {
			if lhs.NodeType != ast.TypeIdentifier {
				return c.compileErr(lhs.StartPos(), "multi-assignment target must be an identifier")
			}
			slot := c.declareOrResolveVar(lhs.Identifier().Name)
			c.emit(EncodeABC(OpMove, slot, tmpBase+uint16(i), 0, 0), expr.OpPos)
		}
		return nil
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
		tmp := c.allocReg()
		if err := c.compileExpr(rhs, tmp); err != nil {
			return err
		}
		slot := c.declareOrResolveVar(name)
		if slot != tmp {
			c.emit(EncodeABC(OpMove, slot, tmp, 0, 0), expr.OpPos)
		}
		if dst != NoReg {
			c.emit(EncodeABC(OpMove, dst, slot, 0, 0), expr.OpPos)
		}
		return nil
	}

	// Compound assignment: x += rhs, x -= rhs, ...
	slot, declared := c.resolveVar(name)
	if !declared {
		if c.prog.Profile == ProfilePipelineV1 {
			// Pipeline v1 semantics: compound assignment on undeclared var is a silent no-op.
			if dst != NoReg {
				c.emit(EncodeABC(OpLoadNil, dst, 0, 0, 0), expr.OpPos)
			}
			return nil
		}
		return c.compileErr(lhs.StartPos(), "key not found: %s", name)
	}

	// Fast path: x += smallIntLiteral -> single OpAddIntImm instruction!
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

	rhsReg := c.allocReg()
	if err := c.compileExpr(rhs, rhsReg); err != nil {
		return err
	}
	var op OpCode
	switch expr.Op {
	case ast.ADDEQ:
		op = OpAdd
	case ast.SUBEQ:
		op = OpSub
	case ast.MULEQ:
		op = OpMul
	case ast.DIVEQ:
		op = OpDiv
	case ast.MODEQ:
		op = OpMod
	default:
		return c.compileErr(expr.OpPos, "unsupported assignment op %s", expr.Op)
	}
	c.emit(EncodeABC(op, slot, slot, rhsReg, 0), expr.OpPos)
	if dst != NoReg {
		c.emit(EncodeABC(OpMove, dst, slot, 0, 0), expr.OpPos)
	}
	return nil
}

func (c *compiler) compileIndexAssign(idxExpr *ast.IndexExpr, op ast.Op, rhs *ast.Node, pos token.LnColPos, dst uint16) error {
	if idxExpr.Obj == nil || len(idxExpr.Index) == 0 {
		return c.compileErr(pos, "invalid index assignment target")
	}
	containerReg := c.allocReg()
	if err := c.compileIdentifier(idxExpr.Obj, containerReg); err != nil {
		return err
	}
	// Traverse intermediate indices to locate final parent container.
	for i := 0; i < len(idxExpr.Index)-1; i++ {
		kReg := c.allocReg()
		if err := c.compileExpr(idxExpr.Index[i], kReg); err != nil {
			return err
		}
		c.emit(EncodeABC(OpIndexGet, containerReg, containerReg, kReg, 0), idxExpr.LBracket[i])
	}
	lastKeyReg := c.allocReg()
	if err := c.compileExpr(idxExpr.Index[len(idxExpr.Index)-1], lastKeyReg); err != nil {
		return err
	}
	valReg := c.allocReg()
	if op == ast.EQ {
		if err := c.compileExpr(rhs, valReg); err != nil {
			return err
		}
	} else {
		curReg := c.allocReg()
		c.emit(EncodeABC(OpIndexGet, curReg, containerReg, lastKeyReg, 0), pos)
		rhsReg := c.allocReg()
		if err := c.compileExpr(rhs, rhsReg); err != nil {
			return err
		}
		var arith OpCode
		switch op {
		case ast.ADDEQ:
			arith = OpAdd
		case ast.SUBEQ:
			arith = OpSub
		case ast.MULEQ:
			arith = OpMul
		case ast.DIVEQ:
			arith = OpDiv
		case ast.MODEQ:
			arith = OpMod
		default:
			return c.compileErr(pos, "unsupported index assign op %s", op)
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
		if dst != slot {
			c.emit(EncodeABC(OpMove, dst, slot, 0, 0), id.Start)
		}
		return nil
	}

	// Undeclared identifier: Pipeline v1 looks up Input then Nil; Arbiter v2 errors.
	if c.prog.Profile == ProfilePipelineV1 {
		keyID := c.internKey(id.Name)
		// Using NoReg as slot signals direct Input lookup.
		c.emit(EncodeABC(OpLoadVarOrInput, NoReg, keyID, dst, 0), id.Start)
		return nil
	}
	return c.compileErr(id.Start, "undefined variable: %s", id.Name)
}

func (c *compiler) compileExpr(node *ast.Node, dst uint16) error {
	if node == nil {
		c.emit(EncodeABC(OpLoadNil, dst, 0, 0, 0), token.InvalidLnColPos)
		return nil
	}

	switch node.NodeType {
	case ast.TypeIntegerLiteral:
		lit := node.IntegerLiteral()
		if lit.Val >= math.MinInt32 && lit.Val <= math.MaxInt32 {
			c.emit(EncodeABx(OpLoadIntImm, dst, uint32(int32(lit.Val)), 0), lit.Start)
		} else {
			k := c.internConst(IntValue(lit.Val))
			c.emit(EncodeABC(OpLoadConst, dst, k, 0, 0), lit.Start)
		}
		return nil

	case ast.TypeFloatLiteral:
		lit := node.FloatLiteral()
		k := c.internConst(FloatValue(lit.Val))
		c.emit(EncodeABC(OpLoadConst, dst, k, 0, 0), lit.Start)
		return nil

	case ast.TypeStringLiteral:
		lit := node.StringLiteral()
		k := c.internConst(StringValue(lit.Val))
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
		if ae.Op == ast.ADD && ae.RHS.NodeType == ast.TypeIntegerLiteral {
			val := ae.RHS.IntegerLiteral().Val
			if val >= math.MinInt16 && val <= math.MaxInt16 {
				lReg, err := c.compileExprToReg(ae.LHS)
				if err != nil {
					return err
				}
				c.emit(EncodeABC(OpAddIntImm, dst, lReg, uint16(int16(val)), 0), ae.OpPos)
				c.nextReg = saved
				return nil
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
		c.nextReg = saved
		return nil

	case ast.TypeConditionalExpr:
		ce := node.ConditionalExpr()
		// Short-circuit && and ||
		if ce.Op == ast.AND {
			if err := c.compileExpr(ce.LHS, dst); err != nil {
				return err
			}
			jFalse := c.emit(EncodeABC(OpJumpIfFalse, dst, 0, 0, 0), ce.OpPos)
			if err := c.compileExpr(ce.RHS, dst); err != nil {
				return err
			}
			jEnd := c.emit(EncodeABC(OpJump, 0, 0, 0, 0), ce.OpPos)
			c.patchJump(jFalse, len(c.prog.Code))
			c.emit(EncodeABC(OpLoadBool, dst, 0, 0, 0), ce.OpPos)
			c.patchJump(jEnd, len(c.prog.Code))
			// Normalize final result to bool (matching Platypus AND semantics).
			c.emit(EncodeABC(OpNot, dst, dst, 0, 0), ce.OpPos)
			c.emit(EncodeABC(OpNot, dst, dst, 0, 0), ce.OpPos)
			return nil
		}
		if ce.Op == ast.OR {
			if err := c.compileExpr(ce.LHS, dst); err != nil {
				return err
			}
			jTrue := c.emit(EncodeABC(OpJumpIfTrue, dst, 0, 0, 0), ce.OpPos)
			if err := c.compileExpr(ce.RHS, dst); err != nil {
				return err
			}
			jEnd := c.emit(EncodeABC(OpJump, 0, 0, 0, 0), ce.OpPos)
			c.patchJump(jTrue, len(c.prog.Code))
			c.emit(EncodeABC(OpLoadBool, dst, 1, 0, 0), ce.OpPos)
			c.patchJump(jEnd, len(c.prog.Code))
			c.emit(EncodeABC(OpNot, dst, dst, 0, 0), ce.OpPos)
			c.emit(EncodeABC(OpNot, dst, dst, 0, 0), ce.OpPos)
			return nil
		}

		saved := c.nextReg
		lReg, err := c.compileExprToReg(ce.LHS)
		if err != nil {
			return err
		}
		rReg, err := c.compileExprToReg(ce.RHS)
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
		c.nextReg = saved
		return nil

	case ast.TypeInExpr:
		ie := node.InExpr()
		saved := c.nextReg
		lReg, err := c.compileExprToReg(ie.LHS)
		if err != nil {
			return err
		}
		rReg, err := c.compileExprToReg(ie.RHS)
		if err != nil {
			return err
		}
		c.emit(EncodeABC(OpIn, dst, lReg, rReg, 0), ie.OpPos)
		c.nextReg = saved
		return nil

	case ast.TypeListLiteral:
		ll := node.ListLiteral()
		saved := c.nextReg
		base := c.allocBlockRegs(uint16(len(ll.List)))
		for i, elem := range ll.List {
			if err := c.compileExpr(elem, base+uint16(i)); err != nil {
				return err
			}
		}
		c.emit(EncodeABC(OpNewList, dst, uint16(len(ll.List)), base, 0), ll.LBracket)
		c.nextReg = saved
		return nil

	case ast.TypeMapLiteral:
		ml := node.MapLiteral()
		saved := c.nextReg
		n := len(ml.KeyValeList)
		base := c.allocBlockRegs(uint16(n * 2))
		for i, kv := range ml.KeyValeList {
			if err := c.compileExpr(kv[0], base+uint16(i*2)); err != nil {
				return err
			}
			if err := c.compileExpr(kv[1], base+uint16(i*2+1)); err != nil {
				return err
			}
		}
		c.emit(EncodeABC(OpNewMap, dst, uint16(n), base, 0), ml.LBrace)
		c.nextReg = saved
		return nil

	case ast.TypeIndexExpr:
		ie := node.IndexExpr()
		if ie.Obj == nil {
			c.emit(EncodeABC(OpLoadNil, dst, 0, 0, 0), node.StartPos())
			return nil
		}
		saved := c.nextReg
		if err := c.compileIdentifier(ie.Obj, dst); err != nil {
			return err
		}
		for i, idxNode := range ie.Index {
			kReg := c.allocReg()
			if err := c.compileExpr(idxNode, kReg); err != nil {
				return err
			}
			c.emit(EncodeABC(OpIndexGet, dst, dst, kReg, 0), ie.LBracket[i])
		}
		c.nextReg = saved
		return nil

	case ast.TypeSliceExpr:
		se := node.SliceExpr()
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
		specID := uint16(len(c.prog.SliceSpecs))
		c.prog.SliceSpecs = append(c.prog.SliceSpecs, spec)
		c.emit(EncodeABC(OpSlice, dst, objReg, specID, 0), se.LBracket)
		c.nextReg = saved
		return nil

	case ast.TypeAssignmentExpr:
		return c.compileAssignment(node.AssignmentExpr(), dst)

	case ast.TypeCallExpr:
		return c.compileCall(node.CallExpr(), dst, 1)

	default:
		return c.compileErr(node.StartPos(), "unsupported AST node type: %s", node.NodeType)
	}
}

func (c *compiler) compileCall(expr *ast.CallExpr, retBase uint16, retCount uint8) error {
	fnName := strings.ToLower(expr.Name)
	if fnName == "exit" {
		c.emit(EncodeABC(OpExit, 0, 0, 0, 0), expr.NamePos)
		return nil
	}

	builtinID, spec, err := c.internBuiltin(fnName, expr.NamePos)
	if err != nil {
		// Also try exact case if registry registered case-sensitively.
		builtinID, spec, err = c.internBuiltin(expr.Name, expr.NamePos)
		if err != nil {
			return err
		}
	}

	argc := len(expr.Param)
	if argc < int(spec.MinArgs) {
		return c.compileErr(expr.NamePos, "func `%s` expects at least %d args, got %d", expr.Name, spec.MinArgs, argc)
	}
	if spec.MaxArgs != VariadicArgs && argc > int(spec.MaxArgs) {
		return c.compileErr(expr.NamePos, "func `%s` expects at most %d args, got %d", expr.Name, spec.MaxArgs, argc)
	}

	saved := c.nextReg
	argBase := c.allocBlockRegs(uint16(argc))
	for i, arg := range expr.Param {
		if err := c.compileExpr(arg, argBase+uint16(i)); err != nil {
			return err
		}
	}

	siteID := uint16(len(c.prog.CallSites))
	c.prog.CallSites = append(c.prog.CallSites, CallSite{
		Name:     expr.Name,
		Pos:      expr.NamePos,
		RetBase:  retBase,
		RetCount: retCount,
		ArgCount: uint8(argc),
		RawExpr:  expr,
	})

	c.emit(EncodeABC(OpCallBuiltin, argBase, builtinID, siteID, uint8(argc)), expr.NamePos)
	c.nextReg = saved
	return nil
}
