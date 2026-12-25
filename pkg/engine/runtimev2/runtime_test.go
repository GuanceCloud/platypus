package runtimev2

import (
	"testing"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/stretchr/testify/require"
)

type testSignal struct {
	exit bool
}

func (s *testSignal) ExitSignal() bool {
	return s.exit
}

func TestScriptRunSetsSignal(t *testing.T) {
	sig := &testSignal{}
	script := &Script{Name: "test.p"}

	var got Signal
	err := script.Run(sig, func(task *Task) {
		got = task.signal
	})

	require.Nil(t, err)
	require.Same(t, sig, got)
}

func TestRunForStmtStopsWhenSignalSet(t *testing.T) {
	ctx := NewTask("test.p", nil)
	ctx.signal = &testSignal{exit: true}

	err := RunStmts(ctx, ast.Stmts{
		ast.WrapForStmt(&ast.ForStmt{
			Body: &ast.BlockStmt{},
		}),
	})

	require.Nil(t, err)
	require.True(t, ctx.procExit)
}

func TestVoidExpressionsClearRegisters(t *testing.T) {
	called := false
	task := NewTask("void.p", map[string]*Fn{
		"void": {Call: func(ctx *Task, _ *ast.CallExpr) *errchain.PlError {
			called = true
			require.Zero(t, ctx.Regs.Count())
			return nil
		}},
	})
	for _, node := range []*ast.Node{
		ast.WrapCallExpr(&ast.CallExpr{Name: "void"}),
		ast.WrapAttrExpr(&ast.AttrExpr{}),
	} {
		task.Regs.ReturnAppend(V{int64(1), ast.Int}, V{"old", ast.String})
		require.Nil(t, RunExpr(task, node))
		require.Zero(t, task.Regs.Count())
		_, err := task.Regs.GetRet()
		require.ErrorContains(t, err, "no return value")
	}
	require.True(t, called)
}

func TestParameterValidation(t *testing.T) {
	require.NoError(t, CheckFnParamDef([]*Param{{Name: "数量_1"}, {Name: "é"}}))
	require.ErrorContains(t, CheckFnParamDef([]*Param{{Name: "x"}, {Name: "x"}}), "repeated parameters")
	require.Error(t, CheckFnParamDef([]*Param{{Name: "数!"}}))

	task := NewTask("params.p", nil)
	arg := ast.WrapIntegerLiteral(&ast.IntegerLiteral{Val: 1})
	call := &ast.CallExpr{Param: []*ast.Node{arg, arg}}
	for _, params := range [][]*Param{nil, {{Name: "x"}}, {{Name: "x", Val: func() any { return 1 }}}} {
		err := CheckPassParam(task, call, params)
		require.NotNil(t, err)
		require.Equal(t, "too many positional arguments", err.Err)
		require.Nil(t, call.ParamNormalized)
	}
	require.Nil(t, CheckPassParam(task, call, []*Param{{Name: "xs", Variable: true}}))
	require.Equal(t, call.Param, call.ParamNormalized)
	require.Nil(t, CheckPassParam(task, call, []*Param{{Name: "x"}, {Name: "y"}}))
}

func TestGetParamClearsRegistersForVoidFn(t *testing.T) {
	params := []*Param{{Name: "k", Typs: []ast.DType{ast.String}}}
	call := &ast.CallExpr{
		Name:  "void_with_arg",
		Param: []*ast.Node{ast.WrapStringLiteral(&ast.StringLiteral{Val: "abc"})},
	}
	task := NewTask("void_arg.p", map[string]*Fn{
		"void_with_arg": {
			Call: func(ctx *Task, expr *ast.CallExpr) *errchain.PlError {
				got, err := GetParamString(ctx, expr, params, 0)
				if err != nil {
					return err
				}
				require.Equal(t, "abc", got)
				return nil
			},
		},
	})
	require.Nil(t, CheckPassParam(task, call, params))
	require.Nil(t, RunExpr(task, ast.WrapCallExpr(call)))
	require.Zero(t, task.Regs.Count())
	_, err := task.Regs.GetRet()
	require.ErrorContains(t, err, "no return value")
}
