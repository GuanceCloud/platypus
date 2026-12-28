// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package vm

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func findActiveLocalSlotLinearRef(proto *FunctionProto, curPC uint32, name string) (uint16, bool) {
	var bestSlot uint16
	bestDepth := -1
	for i := range proto.Locals {
		desc := &proto.Locals[i]
		if desc.Name == name && desc.StartPC <= curPC && curPC < desc.EndPC {
			if int(desc.Depth) >= bestDepth {
				bestDepth = int(desc.Depth)
				bestSlot = desc.Slot
			}
		}
	}
	return bestSlot, bestDepth >= 0
}

func TestFindActiveLocalSlotIndexParity(t *testing.T) {
	locals := make([]LocalVarDesc, 0, 64)
	for i := 0; i < 40; i++ {
		locals = append(locals, LocalVarDesc{
			Name:    fmt.Sprintf("v_%02d", i),
			Slot:    uint16(i),
			Depth:   0,
			StartPC: 0,
			EndPC:   100,
		})
	}
	// Shadowed variable across nested scopes, disjoint scopes, and same-depth tie-break.
	locals = append(locals,
		LocalVarDesc{Name: "shadow", Slot: 40, Depth: 0, StartPC: 0, EndPC: 100},
		LocalVarDesc{Name: "shadow", Slot: 41, Depth: 1, StartPC: 10, EndPC: 50},
		LocalVarDesc{Name: "shadow", Slot: 42, Depth: 2, StartPC: 20, EndPC: 30},
		LocalVarDesc{Name: "shadow", Slot: 43, Depth: 1, StartPC: 60, EndPC: 80},
		LocalVarDesc{Name: "tie", Slot: 44, Depth: 1, StartPC: 5, EndPC: 50},
		LocalVarDesc{Name: "tie", Slot: 45, Depth: 1, StartPC: 15, EndPC: 40},
	)

	proto := FunctionProto{Name: "entry", Locals: locals}
	// Unindexed fallback parity first.
	assert.Nil(t, proto.localIndex)
	for _, name := range []string{"v_00", "v_39", "shadow", "tie", "missing"} {
		for pc := uint32(0); pc <= 105; pc += 5 {
			gotSlot, gotOK := findActiveLocalSlot(&proto, pc, name)
			wantSlot, wantOK := findActiveLocalSlotLinearRef(&proto, pc, name)
			assert.Equal(t, wantOK, gotOK, "fallback name=%s pc=%d", name, pc)
			assert.Equal(t, wantSlot, gotSlot, "fallback name=%s pc=%d", name, pc)
		}
	}

	// Indexed lookup parity across all PCs and names.
	proto.buildLocalIndex()
	require.NotNil(t, proto.localIndex)
	for _, name := range []string{"v_00", "v_19", "v_39", "shadow", "tie", "missing"} {
		for pc := uint32(0); pc <= 105; pc++ {
			gotSlot, gotOK := findActiveLocalSlot(&proto, pc, name)
			wantSlot, wantOK := findActiveLocalSlotLinearRef(&proto, pc, name)
			assert.Equal(t, wantOK, gotOK, "indexed name=%s pc=%d", name, pc)
			assert.Equal(t, wantSlot, gotSlot, "indexed name=%s pc=%d", name, pc)
		}
	}
}

func TestCompiledAndDebugInstrumentedLocalIndex(t *testing.T) {
	var src string
	for i := 0; i < 20; i++ {
		src += fmt.Sprintf("x%d = %d\n", i, i)
	}
	src += "if x0 == 0 {\n  x1 = 99\n}\n"

	prog, err := CompileSource("idx_test.p", src, CompileOptions{Profile: ProfilePipelineV1})
	require.NoError(t, err)
	require.NotEmpty(t, prog.Functions)
	require.Greater(t, len(prog.Functions[0].Locals), localIndexMinLen)
	assert.NotNil(t, prog.Functions[0].localIndex)

	// Verify debug instrumentation rebuilds localIndex with remapped PCs.
	dbgProg, err := CompileSource("idx_test.p", src, CompileOptions{Profile: ProfilePipelineV1, Debug: true})
	require.NoError(t, err)
	require.NotEmpty(t, dbgProg.Functions)
	assert.NotNil(t, dbgProg.Functions[0].localIndex)

	fn := &dbgProg.Functions[0]
	for pc := uint32(0); pc <= uint32(len(dbgProg.Code)); pc++ {
		for _, lv := range fn.Locals {
			gotSlot, gotOK := findActiveLocalSlot(fn, pc, lv.Name)
			wantSlot, wantOK := findActiveLocalSlotLinearRef(fn, pc, lv.Name)
			assert.Equal(t, wantOK, gotOK)
			assert.Equal(t, wantSlot, gotSlot)
		}
	}
}

func BenchmarkFindActiveLocalSlot250(b *testing.B) {
	locals := make([]LocalVarDesc, 250)
	for i := range locals {
		locals[i] = LocalVarDesc{
			Name:    fmt.Sprintf("field_var_%03d", i),
			Slot:    uint16(i),
			Depth:   0,
			StartPC: 0,
			EndPC:   5000,
		}
	}
	unindexed := FunctionProto{Name: "siem", Locals: locals}
	indexed := FunctionProto{Name: "siem", Locals: locals}
	indexed.buildLocalIndex()

	b.Run("Linear/HitTail", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_, _ = findActiveLocalSlot(&unindexed, 2500, "field_var_240")
		}
	})
	b.Run("Indexed/HitTail", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_, _ = findActiveLocalSlot(&indexed, 2500, "field_var_240")
		}
	})
	b.Run("Linear/Miss", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_, _ = findActiveLocalSlot(&unindexed, 2500, "point_field_not_local")
		}
	})
	b.Run("Indexed/Miss", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_, _ = findActiveLocalSlot(&indexed, 2500, "point_field_not_local")
		}
	})
}
