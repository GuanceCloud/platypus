// Package rtutil implements shared expression semantics for both runtimes.
package rtutil

import (
	"fmt"
	"reflect"

	"github.com/GuanceCloud/platypus/pkg/ast"
)

func numeric(t ast.DType) bool {
	return t == ast.Int || t == ast.Bool || t == ast.Float
}

// integer normalizes integer inputs from the host and promotes booleans to 0 or 1.
func integer(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case bool:
		if x {
			return 1
		}
		return 0
	default:
		n, _ := ast.DectDataType(v)
		i, _ := n.(int64)
		return i
	}
}

func floating(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case float32:
		return float64(x)
	default:
		return float64(integer(v))
	}
}

func stringValue(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	case nil:
		return ""
	default:
		return fmt.Sprint(x)
	}
}

func compareNumbers[T int64 | float64](l, r T, op ast.Op) (bool, error) {
	switch op {
	case ast.EQEQ:
		return l == r, nil
	case ast.NEQ:
		return l != r, nil
	case ast.LT:
		return l < r, nil
	case ast.LTE:
		return l <= r, nil
	case ast.GT:
		return l > r, nil
	case ast.GTE:
		return l >= r, nil
	default:
		return false, fmt.Errorf("op error")
	}
}

// LogicalLHS validates the left operand of && / || before RHS evaluation.
// It returns (result, shortCircuit, err) so non-bool left operands fail
// immediately without executing RHS side effects, matching VM semantics.
func LogicalLHS(lhs any, lt ast.DType, op ast.Op) (bool, bool, error) {
	if lt != ast.Bool {
		return false, false, fmt.Errorf("unsupported operand type for %s: %s", op, lt)
	}
	b, ok := lhs.(bool)
	if !ok {
		b = integer(lhs) != 0
	}
	if op == ast.OR && b {
		return true, true, nil
	}
	if op == ast.AND && !b {
		return false, true, nil
	}
	return false, false, nil
}

// LogicalRHS validates the right operand of && / || after short-circuit checks.
func LogicalRHS(rhs any, rt ast.DType, op ast.Op) (bool, error) {
	if rt != ast.Bool {
		return false, fmt.Errorf("unsupported operand type for %s: %s", op, rt)
	}
	b, ok := rhs.(bool)
	if !ok {
		b = integer(rhs) != 0
	}
	return b, nil
}

// Compare keeps integer comparisons exact even above the precision of float64.
func Compare(lhs, rhs any, lt, rt ast.DType, op ast.Op) (bool, error) {
	if numeric(lt) && numeric(rt) {
		if op == ast.AND || op == ast.OR {
			if lt != ast.Bool || rt != ast.Bool {
				return false, fmt.Errorf("unsupported operand type(s) for %s: %s and %s", op, lt, rt)
			}
			l, r := integer(lhs) != 0, integer(rhs) != 0
			if op == ast.AND {
				return l && r, nil
			}
			return l || r, nil
		}
		if lt == ast.Float || rt == ast.Float {
			return compareNumbers(floating(lhs), floating(rhs), op)
		}
		return compareNumbers(integer(lhs), integer(rhs), op)
	}

	if op != ast.EQEQ && op != ast.NEQ {
		return false, fmt.Errorf("not compareable")
	}
	var equal bool
	switch lt {
	case ast.String:
		equal = rt == ast.String && stringValue(lhs) == stringValue(rhs)
	case ast.Nil:
		equal = rt == ast.Nil
	case ast.Int, ast.Float, ast.Bool:
		equal = false
	default:
		equal = reflect.DeepEqual(lhs, rhs)
	}
	if op == ast.NEQ {
		return !equal, nil
	}
	return equal, nil
}
