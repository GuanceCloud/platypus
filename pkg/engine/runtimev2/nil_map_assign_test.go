package runtimev2

import (
	"strings"
	"testing"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
)

func TestRuntimeV2NilMapAssignReturnsPlErrorInsteadOfPanic(t *testing.T) {
	fnNilMap := func(ctx *Task, _ *ast.CallExpr) *errchain.PlError {
		var m map[string]any
		ctx.Regs.ReturnAppend(V{V: m, T: ast.Map})
		return nil
	}
	funcs := map[string]*Fn{
		"nil_map": {
			CallCheck: func(*Task, *ast.CallExpr) *errchain.PlError { return nil },
			Call:      fnNilMap,
		},
	}

	stmts, err := parser.ParsePipeline("nilmap.p", "m = nil_map()\nm[\"k\"] = \"v\"")
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	sc := &Script{
		Name:  "nilmap.p",
		Stmts: stmts,
		Fn:    funcs,
	}
	if plErr := sc.Check(); plErr != nil {
		t.Fatalf("check failed: %v", plErr)
	}

	runErr := sc.Run(nil)
	if runErr == nil {
		t.Fatal("expected PlError when assigning to typed nil map")
	}
	if !strings.Contains(runErr.Error(), "cannot assign to nil map") {
		t.Fatalf("unexpected error: %v", runErr)
	}
}
