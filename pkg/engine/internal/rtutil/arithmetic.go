package rtutil

import (
	"fmt"

	"github.com/GuanceCloud/platypus/pkg/ast"
)

// AssignmentOp maps a compound assignment to its arithmetic operator.
func AssignmentOp(op ast.Op) (ast.Op, bool) {
	switch op {
	case ast.ADDEQ:
		return ast.ADD, true
	case ast.SUBEQ:
		return ast.SUB, true
	case ast.MULEQ:
		return ast.MUL, true
	case ast.DIVEQ:
		return ast.DIV, true
	case ast.MODEQ:
		return ast.MOD, true
	default:
		return "", false
	}
}

func IsArithmeticType(t ast.DType) bool {
	return numeric(t) || t == ast.String
}

func ArithmeticInt(l int64, r int64, op ast.Op) (int64, ast.DType, error) {
	switch op { //nolint:exhaustive
	case ast.ADD:
		return l + r, ast.Int, nil
	case ast.SUB:
		return l - r, ast.Int, nil
	case ast.MUL:
		return l * r, ast.Int, nil
	case ast.DIV:
		if r == 0 {
			return 0, ast.Invalid, fmt.Errorf("integer division by zero")
		}
		return l / r, ast.Int, nil
	case ast.MOD:
		if r == 0 {
			return 0, ast.Invalid, fmt.Errorf("integer modulo by zero")
		}
		return l % r, ast.Int, nil
	default:
		return 0, ast.Invalid, fmt.Errorf("unsupported op: %s", op)
	}
}

func ArithmeticFloat(l float64, r float64, op ast.Op) (float64, ast.DType, error) {
	switch op { //nolint:exhaustive
	case ast.ADD:
		return l + r, ast.Float, nil
	case ast.SUB:
		return l - r, ast.Float, nil
	case ast.MUL:
		return l * r, ast.Float, nil
	case ast.DIV:
		if r == 0 {
			return 0, ast.Invalid, fmt.Errorf("float division by zero")
		}
		return l / r, ast.Float, nil
	default:
		return 0, ast.Invalid, fmt.Errorf("float does not support modulo operations")
	}
}
