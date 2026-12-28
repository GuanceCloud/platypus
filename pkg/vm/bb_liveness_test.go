// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// computeFuncLivenessRef is a simple instruction-level backward liveness oracle
// used only in tests to verify exact equivalence of basic-block liveness.
func computeFuncLivenessRef(prog *Program, fnIdx int) []regBitset {
	fnStart, fnEnd := funcBodyBounds(prog, fnIdx)
	fnLen := int(fnEnd - fnStart)
	proto := &prog.Functions[fnIdx]
	isTop := fnIdx == 0
	numWords := (int(proto.MaxRegs) + 64) / 64
	if numWords < 1 {
		numWords = 1
	}

	slab := make([]uint64, 4*fnLen*numWords)
	uses := make([]regBitset, fnLen)
	defs := make([]regBitset, fnLen)
	liveIn := make([]regBitset, fnLen)
	liveOut := make([]regBitset, fnLen)

	for rel := 0; rel < fnLen; rel++ {
		base := rel * 4 * numWords
		uses[rel] = regBitset{words: slab[base : base+numWords]}
		defs[rel] = regBitset{words: slab[base+numWords : base+2*numWords]}
		liveIn[rel] = regBitset{words: slab[base+2*numWords : base+3*numWords]}
		liveOut[rel] = regBitset{words: slab[base+3*numWords : base+4*numWords]}
		pc := fnStart + uint32(rel)
		instLivenessReadsWrites(prog, proto, pc, prog.Code[pc], isTop,
			func(r uint16) { uses[rel].set(r) },
			func(w uint16) { defs[rel].set(w) },
		)
	}

	changed := true
	for changed {
		changed = false
		for rel := fnLen - 1; rel >= 0; rel-- {
			pc := fnStart + uint32(rel)
			inst := prog.Code[pc]
			op := inst.Op()
			outW := liveOut[rel].words
			inW := liveIn[rel].words
			useW := uses[rel].words
			defW := defs[rel].words

			for w := 0; w < numWords; w++ {
				var newOut uint64
				if !instIsUnconditionalTerminator(op) && rel+1 < fnLen {
					fallW := liveIn[rel+1].words[w]
					if op == OpForIterNxt || op == OpForIterNxtKV {
						b := inst.B()
						if int(b)>>6 == w {
							fallW &^= uint64(1) << (b & 63)
						}
						if op == OpForIterNxtKV && int(b+1)>>6 == w {
							fallW &^= uint64(1) << ((b + 1) & 63)
						}
					}
					newOut |= fallW
				}
				if instHasJumpTarget(op) {
					t := int(inst.C()) - int(fnStart)
					if t >= 0 && t < fnLen {
						newOut |= liveIn[t].words[w]
					}
				}
				if newOut != outW[w] {
					outW[w] = newOut
					changed = true
				}
				newIn := useW[w] | (outW[w] &^ defW[w])
				if newIn != inW[w] {
					inW[w] = newIn
					changed = true
				}
			}
		}
	}
	return liveOut
}

func TestBlockLivenessMatchesInstructionOracle(t *testing.T) {
	src := `
fn helper(a int, b int) -> int {
    s = a
    for x in [1, 2, 3, 4] {
        if x % 2 == 0 {
            s = s + x + b
        } else {
            s = s + 1
        }
    }
    return s
}

m = {"k1": 10, "k2": 20, "k3": 30}
total = 0
for k, v in m {
    if v > 15 {
        total = total + helper(v, 2)
    } else {
        total = total + v
    }
}
i = 0
while i < 5 {
    total = total + i
    i = i + 1
    if i == 3 {
        continue
    }
    if i == 4 {
        break
    }
}
`
	prog, err := CompileSource("bb_liveness_parity.p", src, CompileOptions{
		Profile:              ProfileArbiterV2,
		LanguageABI:          parser.LanguageABIWave1,
		DisableOptimizations: true,
	})
	require.NoError(t, err)
	targets := computeJumpTargets(prog)

	for fnIdx := range prog.Functions {
		fnStart, fnEnd := funcBodyBounds(prog, fnIdx)
		if fnStart >= fnEnd {
			continue
		}
		proto := &prog.Functions[fnIdx]
		isTop := fnIdx == 0

		refOut := computeFuncLivenessRef(prog, fnIdx)
		blocks, blkLiveOut, numWords, ok := computeFuncBlockLiveness(prog, fnIdx, targets)
		require.True(t, ok, "fnIdx=%d", fnIdx)

		live := make([]uint64, numWords)
		stepUse := regBitset{words: make([]uint64, numWords)}
		stepDef := regBitset{words: make([]uint64, numWords)}

		for b, blk := range blocks {
			copy(live, blkLiveOut[b].words)
			for rel := int(blk.endRel) - 1; rel >= int(blk.startRel); rel-- {
				assert.Equal(t, refOut[rel].words, live, "fnIdx=%d block=%d rel=%d", fnIdx, b, rel)
				for w := 0; w < numWords; w++ {
					stepUse.words[w] = 0
					stepDef.words[w] = 0
				}
				pc := fnStart + uint32(rel)
				instLivenessReadsWrites(prog, proto, pc, prog.Code[pc], isTop,
					func(r uint16) { stepUse.set(r) },
					func(w uint16) { stepDef.set(w) },
				)
				for w := 0; w < numWords; w++ {
					live[w] = stepUse.words[w] | (live[w] &^ stepDef.words[w])
				}
			}
		}
	}
}

func BenchmarkOptimizeLargeScriptCompile(b *testing.B) {
	var sb strings.Builder
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&sb, "v%d = %d\n", i, i)
		fmt.Fprintf(&sb, "if v%d > %d { v%d = v%d + 1 }\n", i, i-1, i, i)
	}
	src := sb.String()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		prog, err := CompileSource("large_opt.p", src, CompileOptions{Profile: ProfilePipelineV1})
		if err != nil || prog == nil {
			b.Fatal(err)
		}
	}
}
