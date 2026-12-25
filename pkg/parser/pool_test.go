package parser

import (
	"reflect"
	"testing"

	"github.com/GuanceCloud/platypus/internal/logger"
	plToken "github.com/GuanceCloud/platypus/pkg/token"
)

type escapeLogger struct {
	logger.Logger
	calls int
}

func (l *escapeLogger) Debugf(string, ...any) { l.calls++ }

func TestEscapesWithoutDebugOutput(t *testing.T) {
	previous := log
	defer InitLog(previous)
	spy := &escapeLogger{}
	InitLog(spy)
	stmts, err := ParsePipeline("esc.p", `f("\x41\u4e2d\U0001F600\000")`)
	if err != nil {
		t.Fatal(err)
	}
	got := stmts[0].CallExpr().Param[0].StringLiteral().Val
	if got != "A中😀\x00" || spy.calls != 0 {
		t.Fatalf("decoded %q with %d debug calls", got, spy.calls)
	}
}

func TestParserResetReleasesInput(t *testing.T) {
	for _, source := range []string{`f("ok")`, `f("bad\q")`} {
		p := newParser(source)
		p.InjectItem(START_STMTS)
		p.yyParser.Parse(p)
		p.resetForPool()
		if p.posCache.LnCol(0) != plToken.InvalidLnColPos {
			t.Fatal("parser retained posCache after reset")
		}
		if !reflect.DeepEqual(*p, parser{posCache: p.posCache}) {
			t.Fatal("parser retained state after reset")
		}
		parserPool.Put(p)
	}
}
