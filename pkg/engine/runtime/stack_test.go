package runtime

import (
	"strconv"
	"testing"

	"github.com/GuanceCloud/platypus/pkg/ast"
)

func TestStackPoolResetAndLimits(t *testing.T) {
	var pool StackPool
	root := pool.Current()
	root.Set("outer", 1, ast.Int)
	pool.Enter()
	inner := pool.Current()
	inner.Set("local", 2, ast.Int)
	inner.SetPattern("pattern", nil)
	pool.Reset()
	if pool.Current() != root || len(root.Data) != 0 {
		t.Fatal("root scope was not reset")
	}
	pool.Enter()
	if pool.Current() != inner || len(inner.Data) != 0 || inner.CheckPattern != nil || inner.Before != root {
		t.Fatal("nested scope was not cleared and reused")
	}
	for i := 0; i <= maxCachedStackVars; i++ {
		key := strconv.Itoa(i)
		inner.Set(key, i, ast.Int)
		root.Set(key, i, ast.Int)
	}
	pool.Reset()
	if pool.Current() == root || pool.freeCount != 0 {
		t.Fatal("oversized scopes were retained")
	}
	for i := 0; i < maxCachedStacks+2; i++ {
		pool.Enter()
	}
	pool.Reset()
	if pool.freeCount != maxCachedStacks {
		t.Fatalf("cached %d scopes", pool.freeCount)
	}
}
