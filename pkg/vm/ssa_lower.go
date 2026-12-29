// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"fmt"
	"math"
	"math/bits"
	"sort"
	"strings"

	"github.com/GuanceCloud/platypus/pkg/token"
)

type valBitset struct {
	words []uint64
}

func newValBitset(numWords int) valBitset {
	return valBitset{words: make([]uint64, numWords)}
}

func (b *valBitset) set(id int32) {
	if id < 0 {
		return
	}
	w := int(id) >> 6
	if w < len(b.words) {
		b.words[w] |= uint64(1) << (uint(id) & 63)
	}
}

func (b *valBitset) clear(id int32) {
	if id < 0 {
		return
	}
	w := int(id) >> 6
	if w < len(b.words) {
		b.words[w] &^= uint64(1) << (uint(id) & 63)
	}
}

func (b *valBitset) has(id int32) bool {
	if id < 0 {
		return false
	}
	w := int(id) >> 6
	if w >= len(b.words) {
		return false
	}
	return (b.words[w] & (uint64(1) << (uint(id) & 63))) != 0
}

func (b *valBitset) clone() valBitset {
	cp := make([]uint64, len(b.words))
	copy(cp, b.words)
	return valBitset{words: cp}
}

func (b *valBitset) forEach(fn func(int32)) {
	for wi, word := range b.words {
		for word != 0 {
			tz := bits.TrailingZeros64(word)
			fn(int32(wi*64 + tz))
			word &^= uint64(1) << uint(tz)
		}
	}
}

type regCopy struct {
	dst uint16
	src uint16
}

type ssaLiveness struct {
	liveIn    []valBitset
	liveOut   []valBitset
	interf    []valBitset
	usedVals  valBitset              // values referenced by any non-dead instruction or Phi
	liveAtOp  map[*SSAInst]valBitset // live values across contiguous-range / call ops
	liveOutOp map[*SSAInst]valBitset // live-out values strictly after OpCallFn / OpCallBuiltin (excl. own defs)
}

type siteRetBaseUpdate struct {
	siteID  uint16
	retBase uint16
}

type loweredFunc struct {
	code        []Inst
	pos         []token.LnColPos
	pcMap       []uint32 // relative oldPC [0..origLen] -> relative newPC
	maxRegs     uint16
	siteUpdates []siteRetBaseUpdate
	extraSites  []CallSite
	extraSlices []SliceSpec
	extraConsts []Value
	status      ssaStatus
	errMsg      string
	ok          bool
}

func blockHasLivePhis(blk *SSABlock) bool {
	for _, phi := range blk.Phis {
		if !phi.Dead {
			return true
		}
	}
	return false
}

// splitCriticalEdges splits every CFG edge P -> S where len(P.Succs) >= 2,
// len(S.Preds) >= 2, and S has live Phi nodes, guaranteeing every Phi
// predecessor has a single outgoing edge for parallel copy placement.
func (f *SSAFunc) splitCriticalEdges() []int32 {
	var splitIDs []int32
	origCount := len(f.Blocks)

	for bi := 0; bi < origCount; bi++ {
		pBlk := f.Blocks[bi]
		if pBlk.Dead || len(pBlk.Succs) < 2 {
			continue
		}
		for si, sID := range pBlk.Succs {
			if sID < 0 || int(sID) >= len(f.Blocks) {
				continue
			}
			sBlk := f.Blocks[sID]
			if sBlk.Dead || !blockHasLivePhis(sBlk) {
				continue
			}

			eID := int32(len(f.Blocks))
			eBlk := &SSABlock{
				ID:          eID,
				OrigStartPC: noOrigPC,
				OrigEndPC:   noOrigPC,
				Synthetic:   true,
				PreheaderOf: -1,
				Preds:       []int32{pBlk.ID},
				Succs:       []int32{sID},
				Insts: []*SSAInst{
					{
						Kind:   ssaInstNormal,
						Op:     OpJump,
						Def:    noSSAVal,
						OrigPC: noOrigPC,
						Pos:    token.InvalidLnColPos,
					},
				},
			}
			f.Blocks = append(f.Blocks, eBlk)
			pBlk.Succs[si] = eID

			// Replace the first matching predecessor slot in sBlk.Preds with eID.
			for pi, pred := range sBlk.Preds {
				if pred == pBlk.ID {
					sBlk.Preds[pi] = eID
					break
				}
			}
			splitIDs = append(splitIDs, eID)
		}
	}

	if len(splitIDs) > 0 {
		f.pruneUnreachableBlocks()
	}
	return splitIDs
}

func instNeedsLiveSnapshot(op OpCode) bool {
	switch op {
	case OpNewList, OpConcatN, OpNewMap, OpNewMapShape,
		OpCallBuiltin, OpCallRawBuiltin, OpCallFn, OpReturn, OpMultiUnpack:
		return true
	default:
		return false
	}
}

func (f *SSAFunc) computeSSALiveness() ssaLiveness {
	numBlocks := len(f.Blocks)
	numVals := len(f.Values)
	numWords := (numVals + 63) / 64
	if numWords < 1 {
		numWords = 1
	}

	liveIn := make([]valBitset, numBlocks)
	liveOut := make([]valBitset, numBlocks)
	phiDefs := make([]valBitset, numBlocks)

	for _, bid := range f.RPOOrder {
		liveIn[bid] = newValBitset(numWords)
		liveOut[bid] = newValBitset(numWords)
		phiDefs[bid] = newValBitset(numWords)
		for _, phi := range f.Blocks[bid].Phis {
			if !phi.Dead && phi.Def >= 0 {
				phiDefs[bid].set(phi.Def)
			}
		}
	}

	// Backward SSA liveness fixpoint.
	changed := true
	for changed {
		changed = false
		for i := len(f.RPOOrder) - 1; i >= 0; i-- {
			bid := f.RPOOrder[i]
			blk := f.Blocks[bid]
			if blk.Dead {
				continue
			}

			out := newValBitset(numWords)
			for _, sID := range blk.Succs {
				if sID < 0 || int(sID) >= numBlocks || f.Blocks[sID].Dead {
					continue
				}
				sBlk := f.Blocks[sID]
				for w := 0; w < numWords; w++ {
					out.words[w] |= liveIn[sID].words[w] &^ phiDefs[sID].words[w]
				}
				for pi, pred := range sBlk.Preds {
					if pred != bid {
						continue
					}
					for _, phi := range sBlk.Phis {
						if !phi.Dead && pi < len(phi.Args) && phi.Args[pi] >= 0 {
							out.set(phi.Args[pi])
						}
					}
				}
			}

			outChanged := false
			for w := 0; w < numWords; w++ {
				if out.words[w] != liveOut[bid].words[w] {
					liveOut[bid].words[w] = out.words[w]
					outChanged = true
				}
			}

			cur := out.clone()
			for ii := len(blk.Insts) - 1; ii >= 0; ii-- {
				inst := blk.Insts[ii]
				if inst.Dead {
					continue
				}
				inst.allDefs(func(d int32) { cur.clear(d) })
				inst.allUses(func(u int32) { cur.set(u) })
			}

			inChanged := false
			for w := 0; w < numWords; w++ {
				if cur.words[w] != liveIn[bid].words[w] {
					liveIn[bid].words[w] = cur.words[w]
					inChanged = true
				}
			}
			if outChanged || inChanged {
				changed = true
			}
		}
	}

	// Build symmetric interference graph & per-instruction live snapshots.
	interf := make([]valBitset, numVals)
	for i := 0; i < numVals; i++ {
		interf[i] = newValBitset(numWords)
	}
	addInterf := func(a, b int32) {
		if a == b || a < 0 || b < 0 || int(a) >= numVals || int(b) >= numVals {
			return
		}
		interf[a].set(b)
		interf[b].set(a)
	}

	liveAtOp := make(map[*SSAInst]valBitset)
	liveOutOp := make(map[*SSAInst]valBitset)
	usedVals := newValBitset(numWords)

	for _, bid := range f.RPOOrder {
		blk := f.Blocks[bid]
		if blk.Dead {
			continue
		}
		for _, phi := range blk.Phis {
			if phi.Dead {
				continue
			}
			for _, a := range phi.Args {
				if a >= 0 {
					usedVals.set(a)
				}
			}
		}
		cur := liveOut[bid].clone()

		for ii := len(blk.Insts) - 1; ii >= 0; ii-- {
			inst := blk.Insts[ii]
			if inst.Dead {
				continue
			}
			var defs []int32
			inst.allDefs(func(d int32) { defs = append(defs, d) })

			if inst.Kind == ssaInstNormal && (inst.Op == OpCallFn || inst.Op == OpCallBuiltin) {
				lo := cur.clone()
				for _, d := range defs {
					lo.clear(d)
				}
				liveOutOp[inst] = lo
			}

			for _, d := range defs {
				cur.forEach(func(x int32) { addInterf(d, x) })
				for _, d2 := range defs {
					addInterf(d, d2)
				}
			}
			// Read-modify-write OpForLoopInt def must not share a reg with its limit operand.
			if inst.Kind == ssaInstNormal && inst.Op == OpForLoopInt && inst.Def >= 0 && len(inst.Args) >= 2 {
				addInterf(inst.Def, inst.Args[1])
			}

			for _, d := range defs {
				cur.clear(d)
			}
			inst.allUses(func(u int32) {
				cur.set(u)
				usedVals.set(u)
			})

			if inst.Kind == ssaInstNormal && instNeedsLiveSnapshot(inst.Op) {
				liveAtOp[inst] = cur.clone()
			}
		}

		// Simultaneous Phi definitions interfere with each other and with live-through values.
		pDefs := make([]int32, 0, len(blk.Phis))
		for _, phi := range blk.Phis {
			if !phi.Dead && phi.Def >= 0 {
				pDefs = append(pDefs, phi.Def)
			}
		}
		for _, p1 := range pDefs {
			cur.forEach(func(x int32) { addInterf(p1, x) })
			for _, p2 := range pDefs {
				addInterf(p1, p2)
			}
		}
		for _, p := range pDefs {
			cur.clear(p)
		}

		// Entry block: all entry defs (Params + live InitUnbounds) are simultaneously defined.
		if bid == f.EntryID {
			liveEntry := make([]int32, 0, len(f.EntryDefs))
			for _, ed := range f.EntryDefs {
				if ed >= 0 && (cur.has(ed) || f.Values[ed].Kind == ssaValParam) {
					liveEntry = append(liveEntry, ed)
				}
			}
			for _, e1 := range liveEntry {
				cur.forEach(func(x int32) { addInterf(e1, x) })
				for _, e2 := range liveEntry {
					addInterf(e1, e2)
				}
			}
		}
	}

	return ssaLiveness{
		liveIn:    liveIn,
		liveOut:   liveOut,
		interf:    interf,
		usedVals:  usedVals,
		liveAtOp:  liveAtOp,
		liveOutOp: liveOutOp,
	}
}

// isBuiltinPinnedContigRet reports whether a builtin call's return values are
// all pinned to contiguous OrigRegs matching the original CallSite.RetBase.
// Keeping RetBase pinned preserves exact dst[i] vs v.SetLocal(...) ordering
// inside host builtins when an older version of the same local interferes.
func (f *SSAFunc) isBuiltinPinnedContigRet(inst *SSAInst) (uint16, bool) {
	if inst.Kind != ssaInstNormal || (inst.Op != OpCallBuiltin && inst.Op != OpCallRawBuiltin) {
		return NoReg, false
	}
	defs := collectPrimaryAndExtraDefs(inst)
	if len(defs) == 0 || int(inst.ImmC) >= len(f.Prog.CallSites) {
		return NoReg, false
	}
	origRetBase := f.Prog.CallSites[inst.ImmC].RetBase
	if origRetBase == NoReg {
		return NoReg, false
	}
	for i, d := range defs {
		if d < 0 || !f.Values[d].Pinned || f.Values[d].OrigReg != origRetBase+uint16(i) {
			return NoReg, false
		}
	}
	return origRetBase, true
}

type regAllocResult struct {
	phys              []uint16
	needsMirrorToOrig []bool // pinned def got temp reg -> emit Move origReg, phys[v] after def
	needsCopyFromOrig []bool // hardware-written pinned def got temp reg -> emit Move phys[v], origReg after def
	maxPinnedPlus1    uint16
	maxReg            uint16
}

func (f *SSAFunc) allocateRegisters(liv *ssaLiveness) regAllocResult {
	numVals := len(f.Values)
	phys := make([]uint16, numVals)
	for i := range phys {
		phys[i] = NoReg
	}
	needsMirror := make([]bool, numVals)
	needsCopyFrom := make([]bool, numVals)

	var maxPinnedPlus1 uint16
	for r, isPin := range f.PinnedSlots {
		if isPin && uint16(r+1) > maxPinnedPlus1 {
			maxPinnedPlus1 = uint16(r + 1)
		}
	}

	// Mark which values are produced by hardware/VM directly into their OrigReg.
	isHardwareDef := make([]bool, numVals)
	for _, v := range f.Values {
		if v.Kind == ssaValParam || v.Kind == ssaValInit || v.Kind == ssaValClob {
			isHardwareDef[v.ID] = true
		}
	}
	for _, bid := range f.RPOOrder {
		blk := f.Blocks[bid]
		if blk.Dead {
			continue
		}
		for _, inst := range blk.Insts {
			if inst.Dead {
				continue
			}
			if inst.Kind == ssaInstIterDef {
				inst.allDefs(func(d int32) { isHardwareDef[d] = true })
			} else if _, pinnedRet := f.isBuiltinPinnedContigRet(inst); pinnedRet {
				for _, d := range collectPrimaryAndExtraDefs(inst) {
					isHardwareDef[d] = true
				}
			}
		}
	}

	// Step 1: Assign pinned values to their OrigReg whenever they do NOT
	// interfere with any other pinned value for the same OrigReg (Pinned Local Mirror Theorem).
	for id, v := range f.Values {
		if v.Dead || !v.Pinned || v.OrigReg == NoReg {
			continue
		}
		conflict := false
		liv.interf[id].forEach(func(other int32) {
			ov := f.Values[other]
			if !ov.Dead && ov.Pinned && ov.OrigReg == v.OrigReg {
				conflict = true
			}
		})
		if !conflict {
			phys[id] = v.OrigReg
		} else if v.Kind == ssaValInit && f.IsTopLevel {
			// Fresh top-level non-parameter registers already start as KindUnbound,
			// so a spilled top-level ssaValInit needs no entry copy from OrigReg.
		} else if isHardwareDef[id] {
			needsCopyFrom[id] = true
		} else {
			needsMirror[id] = true
		}
	}

	// Step 2: Collect move/phi coalescing preferences for uncolored values.
	prefs := make([][]int32, numVals)
	addPref := func(a, b int32) {
		if a == b || a < 0 || b < 0 || int(a) >= numVals || int(b) >= numVals {
			return
		}
		if liv.interf[a].has(b) {
			return
		}
		prefs[a] = append(prefs[a], b)
		prefs[b] = append(prefs[b], a)
	}
	for _, bid := range f.RPOOrder {
		blk := f.Blocks[bid]
		if blk.Dead {
			continue
		}
		for _, phi := range blk.Phis {
			if phi.Dead || phi.Def < 0 {
				continue
			}
			for _, a := range phi.Args {
				addPref(phi.Def, a)
			}
		}
		for _, inst := range blk.Insts {
			if inst.Dead || inst.Kind != ssaInstNormal {
				continue
			}
			switch inst.Op {
			case OpMove, OpCheckType, OpRequireBool, OpForLoopInt:
				if inst.Def >= 0 && len(inst.Args) >= 1 {
					addPref(inst.Def, inst.Args[0])
				}
			}
		}
	}

	// Collect all values that are actually referenced or defined by non-dead code.
	usedOrDef := make([]bool, numVals)
	for _, bid := range f.RPOOrder {
		blk := f.Blocks[bid]
		if blk.Dead {
			continue
		}
		for _, phi := range blk.Phis {
			if phi.Dead {
				continue
			}
			if phi.Def >= 0 {
				usedOrDef[phi.Def] = true
			}
			for _, a := range phi.Args {
				if a >= 0 {
					usedOrDef[a] = true
				}
			}
		}
		for _, inst := range blk.Insts {
			if inst.Dead {
				continue
			}
			inst.allDefs(func(d int32) {
				if d >= 0 && int(d) < numVals {
					usedOrDef[d] = true
				}
			})
			inst.allUses(func(u int32) {
				if u >= 0 && int(u) < numVals {
					usedOrDef[u] = true
				}
			})
		}
	}

	// For non-top-level callees, any live unpinned ssaValInit reads whatever value
	// already sat in OrigReg of the sliding register window; mark it for entry copy.
	if !f.IsTopLevel {
		for id, v := range f.Values {
			if !v.Dead && !v.Pinned && v.Kind == ssaValInit && v.OrigReg != NoReg && usedOrDef[id] {
				needsCopyFrom[id] = true
			}
		}
	}

	// Step 3: Greedy graph coloring into smallest available non-pinned register.
	for id := 0; id < numVals; id++ {
		if phys[id] != NoReg || f.Values[id].Dead || !usedOrDef[id] {
			continue
		}
		forbidden := make(map[uint16]bool)
		liv.interf[id].forEach(func(nb int32) {
			if phys[nb] != NoReg {
				forbidden[phys[nb]] = true
			}
		})

		chosen := NoReg
		// First try coalescing preference colors (non-pinned only).
		for _, pID := range prefs[id] {
			c := phys[pID]
			if c != NoReg && !f.isPinnedSlot(c) && !forbidden[c] {
				chosen = c
				break
			}
		}
		if chosen == NoReg {
			for r := uint32(0); r < uint32(NoReg); r++ {
				cand := uint16(r)
				if !f.isPinnedSlot(cand) && !forbidden[cand] {
					chosen = cand
					break
				}
			}
		}
		phys[id] = chosen
	}

	maxReg := maxPinnedPlus1
	for id, r := range phys {
		if r != NoReg && !f.Values[id].Dead && r+1 > maxReg {
			maxReg = r + 1
		}
	}
	return regAllocResult{
		phys:              phys,
		needsMirrorToOrig: needsMirror,
		needsCopyFromOrig: needsCopyFrom,
		maxPinnedPlus1:    maxPinnedPlus1,
		maxReg:            maxReg,
	}
}

// emitParallelCopies emits an equivalent sequence of OpMove instructions for
// the simultaneous assignment { dst_i <- src_i } (all dst_i distinct).
// If any cycle exists (e.g. a, b = b, a or 3-way rotation), it breaks cycles
// safely using scratchReg without clobbering any live register.
func emitParallelCopies(
	copies []regCopy,
	scratchReg uint16,
	emit func(Inst, token.LnColPos),
	pos token.LnColPos,
) {
	pending := make([]regCopy, 0, len(copies))
	for _, cp := range copies {
		if cp.dst != cp.src && cp.dst != NoReg && cp.src != NoReg {
			pending = append(pending, cp)
		}
	}

	for len(pending) > 0 {
		// Look for a copy whose destination is NOT read by any remaining copy.
		freeIdx := -1
		for i, cp := range pending {
			isSrc := false
			for _, other := range pending {
				if other.src == cp.dst {
					isSrc = true
					break
				}
			}
			if !isSrc {
				freeIdx = i
				break
			}
		}
		if freeIdx >= 0 {
			cp := pending[freeIdx]
			emit(EncodeABC(OpMove, cp.dst, cp.src, 0, 0), pos)
			pending = append(pending[:freeIdx], pending[freeIdx+1:]...)
			continue
		}

		// Every remaining copy lies in a cycle: break the first cycle via scratchReg.
		cycleDst := pending[0].dst
		emit(EncodeABC(OpMove, scratchReg, cycleDst, 0, 0), pos)
		for i := range pending {
			if pending[i].src == cycleDst {
				pending[i].src = scratchReg
			}
		}
	}
}

func (f *SSAFunc) pickScratchReg(busy map[uint16]bool, maxReg *uint16) (uint16, bool) {
	for r := uint32(0); r < uint32(NoReg); r++ {
		cand := uint16(r)
		if !f.isPinnedSlot(cand) && !busy[cand] {
			if cand+1 > *maxReg {
				*maxReg = cand + 1
			}
			return cand, true
		}
	}
	return NoReg, false
}

func (f *SSAFunc) allocContigWindow(count int, minBase uint16, busy map[uint16]bool, maxReg *uint16) (uint16, bool) {
	if count <= 0 {
		return minBase, true
	}
	for start := uint32(minBase); start+uint32(count) < uint32(NoReg); start++ {
		ok := true
		for j := 0; j < count; j++ {
			cand := uint16(start + uint32(j))
			if f.isPinnedSlot(cand) || busy[cand] {
				ok = false
				break
			}
		}
		if ok {
			end := uint16(start + uint32(count))
			if end > *maxReg {
				*maxReg = end
			}
			return uint16(start), true
		}
	}
	return NoReg, false
}

const errSSAMissingRegFmt = "%s missing allocated register"

func (f *SSAFunc) lower(progSiteRefCount map[uint16]int) loweredFunc {
	if f.budgetExceeded || len(f.Values) > maxSSAValues || len(f.Blocks) > maxSSABlocks {
		return loweredFunc{status: ssaSkipBudget, errMsg: ssaSkipBudget.String()}
	}
	splitIDs := f.splitCriticalEdges()
	if len(f.Blocks) > maxSSABlocks {
		return loweredFunc{status: ssaSkipBudget, errMsg: "exceeds SSA block budget"}
	}

	liv := f.computeSSALiveness()
	alloc := f.allocateRegisters(&liv)
	phys := alloc.phys
	maxReg := alloc.maxReg

	// Gather parallel copies on each predecessor edge of blocks with live Phis.
	edgeCopies := make(map[int32][]regCopy)
	for _, sID := range f.RPOOrder {
		sBlk := f.Blocks[sID]
		if sBlk.Dead || !blockHasLivePhis(sBlk) {
			continue
		}
		for pi, pID := range sBlk.Preds {
			copies := make([]regCopy, 0, len(sBlk.Phis))
			for _, phi := range sBlk.Phis {
				if phi.Dead || phi.Def < 0 || pi >= len(phi.Args) || phi.Args[pi] < 0 {
					continue
				}
				dst := phys[phi.Def]
				src := phys[phi.Args[pi]]
				if dst != NoReg && src != NoReg && dst != src {
					copies = append(copies, regCopy{dst: dst, src: src})
				}
			}
			if len(copies) > 0 {
				edgeCopies[pID] = append(edgeCopies[pID], copies...)
			}
		}
	}

	// Elide synthetic split-edge blocks that ended up with zero parallel copies.
	for _, eID := range splitIDs {
		eBlk := f.Blocks[eID]
		if eBlk.Dead || len(edgeCopies[eID]) > 0 {
			continue
		}
		if len(eBlk.Preds) == 1 && len(eBlk.Succs) == 1 {
			pBlk := f.Blocks[eBlk.Preds[0]]
			sID := eBlk.Succs[0]
			for si, s := range pBlk.Succs {
				if s == eID {
					pBlk.Succs[si] = sID
				}
			}
			sBlk := f.Blocks[sID]
			for pi, pred := range sBlk.Preds {
				if pred == eID {
					sBlk.Preds[pi] = pBlk.ID
				}
			}
			eBlk.Dead = true
		}
	}

	// Build block emission order:
	// - Original blocks in ascending OrigStartPC order (keeps Locals/Scopes PC ranges monotonic!)
	// - LICM preheaders placed immediately BEFORE their loop header
	// - Iter fallthrough pads placed immediately AFTER their predecessor
	// - Fallthrough split-edge blocks placed immediately AFTER their predecessor; others at end.
	origBlocks := make([]*SSABlock, 0, len(f.Blocks))
	preheadersByHdr := make(map[int32][]*SSABlock)
	afterPred := make(map[int32][]*SSABlock)
	tailSynthetic := make([]*SSABlock, 0, len(f.Blocks))

	for _, blk := range f.Blocks {
		if blk.Dead {
			continue
		}
		if blk.ID == f.EntryID && blk.Synthetic {
			// Synthetic predecessor-free entry block is emitted first before origBlocks.
			continue
		}
		if !blk.Synthetic {
			origBlocks = append(origBlocks, blk)
			continue
		}
		if blk.PreheaderOf >= 0 && !f.Blocks[blk.PreheaderOf].Dead {
			preheadersByHdr[blk.PreheaderOf] = append(preheadersByHdr[blk.PreheaderOf], blk)
			continue
		}
		if len(blk.Preds) == 1 && !f.Blocks[blk.Preds[0]].Dead {
			pBlk := f.Blocks[blk.Preds[0]]
			if len(pBlk.Succs) >= 1 && pBlk.Succs[0] == blk.ID {
				afterPred[pBlk.ID] = append(afterPred[pBlk.ID], blk)
				continue
			}
		}
		tailSynthetic = append(tailSynthetic, blk)
	}

	sort.Slice(origBlocks, func(i, j int) bool {
		if origBlocks[i].OrigStartPC != origBlocks[j].OrigStartPC {
			return origBlocks[i].OrigStartPC < origBlocks[j].OrigStartPC
		}
		return origBlocks[i].ID < origBlocks[j].ID
	})

	emitOrder := make([]int32, 0, len(f.Blocks))
	emittedSet := make(map[int32]bool, len(f.Blocks))
	var appendBlock func(id int32)
	appendBlock = func(id int32) {
		if emittedSet[id] || f.Blocks[id].Dead {
			return
		}
		for _, ph := range preheadersByHdr[id] {
			appendBlock(ph.ID)
		}
		emittedSet[id] = true
		emitOrder = append(emitOrder, id)
		for _, after := range afterPred[id] {
			appendBlock(after.ID)
		}
	}
	if f.Blocks[f.EntryID].Synthetic {
		appendBlock(f.EntryID)
	}
	for _, blk := range origBlocks {
		appendBlock(blk.ID)
	}
	for _, syn := range tailSynthetic {
		appendBlock(syn.ID)
	}

	// Stage CallSite RetBase updates and new SliceSpecs locally so lowering never
	// mutates f.Prog unless optimizeProgramSSA commits the lowered function.
	// Read program-wide CallSite reference counts without copying the map per function
	// (sparse localSiteDelta tracks decrements from clones within this function).
	baseSiteCount := len(f.Prog.CallSites)
	var localSiteDelta map[uint16]int
	var siteUpdates []siteRetBaseUpdate
	var extraSites []CallSite
	stagedRetBase := make(map[uint16]uint16)
	cloneOrUpdateSiteRetBase := func(siteID uint16, newRetBase uint16) (uint16, bool) {
		if int(siteID) >= baseSiteCount+len(extraSites) {
			return siteID, true
		}
		var curRetBase uint16
		if rb, ok := stagedRetBase[siteID]; ok {
			curRetBase = rb
		} else if int(siteID) < baseSiteCount {
			curRetBase = f.Prog.CallSites[siteID].RetBase
		} else {
			curRetBase = extraSites[int(siteID)-baseSiteCount].RetBase
		}
		if curRetBase == newRetBase {
			return siteID, true
		}
		refs := 1
		if int(siteID) < baseSiteCount {
			refs = progSiteRefCount[siteID] + localSiteDelta[siteID]
		}
		if refs <= 1 {
			stagedRetBase[siteID] = newRetBase
			siteUpdates = append(siteUpdates, siteRetBaseUpdate{siteID: siteID, retBase: newRetBase})
			return siteID, true
		}
		totalSites := baseSiteCount + len(extraSites)
		if totalSites > math.MaxUint16 {
			return 0, false
		}
		var cp CallSite
		if int(siteID) < baseSiteCount {
			cp = f.Prog.CallSites[siteID]
		} else {
			cp = extraSites[int(siteID)-baseSiteCount]
		}
		cp.RetBase = newRetBase
		newID := uint16(totalSites)
		extraSites = append(extraSites, cp)
		stagedRetBase[newID] = newRetBase
		if int(siteID) < baseSiteCount {
			if localSiteDelta == nil {
				localSiteDelta = make(map[uint16]int, 4)
			}
			localSiteDelta[siteID]--
		}
		return newID, true
	}

	baseSliceCount := len(f.Prog.SliceSpecs)
	var extraSlices []SliceSpec
	resolveSliceSpec := func(origID uint16, sp SliceSpec) (uint16, bool) {
		if int(origID) < baseSliceCount && f.Prog.SliceSpecs[origID] == sp {
			return origID, true
		}
		for i, existing := range extraSlices {
			if existing == sp {
				return uint16(baseSliceCount + i), true
			}
		}
		totalSlices := baseSliceCount + len(extraSlices)
		if totalSlices > math.MaxUint16 {
			return 0, false
		}
		extraSlices = append(extraSlices, sp)
		return uint16(totalSlices), true
	}

	outCode := make([]Inst, 0, int(f.OrigEndPC-f.OrigStartPC)+16)
	outPos := make([]token.LnColPos, 0, int(f.OrigEndPC-f.OrigStartPC)+16)
	origLen := int(f.OrigEndPC - f.OrigStartPC)
	origEmittedPC := make([]int32, origLen)
	for i := range origEmittedPC {
		origEmittedPC[i] = -1
	}

	type pendingBlockJump struct {
		outIdx      int
		targetBlock int32
	}
	var pendingJumps []pendingBlockJump
	blockStartPC := make([]uint32, len(f.Blocks))

	emit := func(in Inst, pos token.LnColPos) int {
		idx := len(outCode)
		outCode = append(outCode, in)
		outPos = append(outPos, pos)
		return idx
	}

	emitEdgeCopiesFor := func(bid int32) bool {
		copies := edgeCopies[bid]
		if len(copies) == 0 {
			return true
		}
		busy := make(map[uint16]bool)
		liv.liveOut[bid].forEach(func(v int32) {
			if phys[v] != NoReg {
				busy[phys[v]] = true
			}
		})
		for _, sID := range f.Blocks[bid].Succs {
			if !f.Blocks[sID].Dead {
				liv.liveIn[sID].forEach(func(v int32) {
					if phys[v] != NoReg {
						busy[phys[v]] = true
					}
				})
			}
		}
		for _, cp := range copies {
			busy[cp.dst] = true
			busy[cp.src] = true
		}
		scratch, ok := f.pickScratchReg(busy, &maxReg)
		if !ok {
			return false
		}
		emitParallelCopies(copies, scratch, func(in Inst, p token.LnColPos) {
			emit(in, p)
		}, token.InvalidLnColPos)
		return true
	}

	emitContigArgs := func(args []int32, inst *SSAInst, minBase uint16, forceMinBase bool, forceCopy bool) (uint16, ssaStatus, string) {
		k := len(args)
		if k == 0 {
			return minBase, ssaOK, ""
		}
		for _, a := range args {
			if a < 0 || int(a) >= len(phys) || phys[a] == NoReg {
				return NoReg, ssaInternalError, fmt.Sprintf("unallocated operand v%d in %s", a, inst.Op)
			}
		}
		// Fast path: check if operands already sit in contiguous registers (and >= minBase if required).
		base0 := phys[args[0]]
		if !forceCopy && base0 != NoReg && (!forceMinBase || base0 >= minBase) {
			contig := true
			for i := 1; i < k; i++ {
				if phys[args[i]] != base0+uint16(i) {
					contig = false
					break
				}
			}
			if contig {
				if base0+uint16(k) > maxReg {
					maxReg = base0 + uint16(k)
				}
				return base0, ssaOK, ""
			}
		}

		busy := buildBusyRegs(inst, args, phys, &liv)
		winBase, ok := f.allocContigWindow(k, minBase, busy, &maxReg)
		if !ok {
			return NoReg, ssaSkipBudget, "register file exhausted allocating contiguous argument window"
		}
		for i, a := range args {
			emit(EncodeABC(OpMove, winBase+uint16(i), phys[a], 0, 0), inst.Pos)
		}
		return winBase, ssaOK, ""
	}

	for ordIdx, bid := range emitOrder {
		blk := f.Blocks[bid]
		blockStartPC[bid] = uint32(len(outCode))

		nextBlock := int32(-1)
		if ordIdx+1 < len(emitOrder) {
			nextBlock = emitOrder[ordIdx+1]
		}

		// Entry spill saves (runs once in the predecessor-free entry block).
		if bid == f.EntryID {
			entryCopies := make([]regCopy, 0, len(f.EntryDefs))
			for _, ed := range f.EntryDefs {
				if ed >= 0 && alloc.needsCopyFromOrig[ed] && phys[ed] != NoReg {
					src := f.Values[ed].OrigReg
					dst := phys[ed]
					if dst != src {
						entryCopies = append(entryCopies, regCopy{dst: dst, src: src})
						if src+1 > maxReg {
							maxReg = src + 1
						}
					}
				}
			}
			if len(entryCopies) > 0 {
				busy := make(map[uint16]bool, len(entryCopies)*2+len(f.EntryDefs))
				for _, ed := range f.EntryDefs {
					if ed >= 0 && phys[ed] != NoReg {
						busy[phys[ed]] = true
					}
				}
				for _, cp := range entryCopies {
					busy[cp.dst] = true
					busy[cp.src] = true
				}
				scratch, ok := f.pickScratchReg(busy, &maxReg)
				if !ok {
					return loweredFunc{status: ssaSkipBudget, errMsg: "register file exhausted picking entry scratch register"}
				}
				emitParallelCopies(entryCopies, scratch, func(in Inst, p token.LnColPos) {
					emit(in, p)
				}, token.InvalidLnColPos)
			}
		}

		// Mirror any Phi pinned defs whose allocated physical register differs from OrigReg.
		for _, phi := range blk.Phis {
			if !phi.Dead && phi.Def >= 0 && alloc.needsMirrorToOrig[phi.Def] {
				if phys[phi.Def] == NoReg {
					return loweredFunc{status: ssaInternalError, errMsg: fmt.Sprintf("unallocated phi def v%d", phi.Def)}
				}
				emit(EncodeABC(OpMove, phi.OrigReg, phys[phi.Def], 0, 0), token.InvalidLnColPos)
			}
		}

		emittedTerminator := false
		for _, inst := range blk.Insts {
			if inst.Dead {
				continue
			}

			if isTerminatorInst(inst) {
				if !emitEdgeCopiesFor(bid) {
					return loweredFunc{status: ssaSkipBudget, errMsg: "register file exhausted emitting edge copies"}
				}
				emittedTerminator = true
			}

			startIdx := len(outCode)
			if inst.Kind == ssaInstIterDef {
				// OpForIterNxt / OpForIterNxtKV already wrote into OrigReg (ImmB / ImmB+1).
				if inst.Def >= 0 && alloc.needsCopyFromOrig[inst.Def] {
					if phys[inst.Def] == NoReg {
						return loweredFunc{status: ssaInternalError, errMsg: fmt.Sprintf("unallocated iter def v%d", inst.Def)}
					}
					emit(EncodeABC(OpMove, phys[inst.Def], f.Values[inst.Def].OrigReg, 0, 0), token.InvalidLnColPos)
				}
				for _, ed := range inst.ExtraDefs {
					if ed >= 0 && alloc.needsCopyFromOrig[ed] {
						if phys[ed] == NoReg {
							return loweredFunc{status: ssaInternalError, errMsg: fmt.Sprintf("unallocated iter extra def v%d", ed)}
						}
						emit(EncodeABC(OpMove, phys[ed], f.Values[ed].OrigReg, 0, 0), token.InvalidLnColPos)
					}
				}
				continue
			}

			emitStatus, emitErr := f.emitLoweredInst(
				blk, inst, nextBlock,
				phys, &alloc, &liv, &maxReg,
				emit, emitContigArgs, cloneOrUpdateSiteRetBase, resolveSliceSpec,
				func(outIdx int, target int32) {
					pendingJumps = append(pendingJumps, pendingBlockJump{outIdx: outIdx, targetBlock: target})
				},
			)
			if emitStatus != ssaOK {
				return loweredFunc{status: emitStatus, errMsg: emitErr}
			}

			if inst.OrigPC != noOrigPC && inst.OrigPC >= f.OrigStartPC && inst.OrigPC < f.OrigEndPC && len(outCode) > startIdx {
				rel := int(inst.OrigPC - f.OrigStartPC)
				if origEmittedPC[rel] < 0 {
					origEmittedPC[rel] = int32(startIdx)
				}
			}
		}

		if !emittedTerminator {
			if !emitEdgeCopiesFor(bid) {
				return loweredFunc{status: ssaSkipBudget, errMsg: "register file exhausted emitting edge copies"}
			}
			if len(blk.Succs) == 1 && blk.Succs[0] != nextBlock {
				jIdx := emit(EncodeABC(OpJump, 0, 0, 0, 0), token.InvalidLnColPos)
				pendingJumps = append(pendingJumps, pendingBlockJump{outIdx: jIdx, targetBlock: blk.Succs[0]})
			}
		} else if len(blk.Succs) == 2 && blk.Succs[0] != nextBlock {
			// Conditional branch fell through to a non-adjacent block: add explicit jump.
			jIdx := emit(EncodeABC(OpJump, 0, 0, 0, 0), token.InvalidLnColPos)
			pendingJumps = append(pendingJumps, pendingBlockJump{outIdx: jIdx, targetBlock: blk.Succs[0]})
		}
	}

	if len(outCode) == 0 {
		return loweredFunc{status: ssaInternalError, errMsg: "lowered function produced zero instructions"}
	}
	if len(outCode) > maxCodeLen || maxReg >= NoReg {
		return loweredFunc{status: ssaSkipBudget, errMsg: "lowered function exceeds 16-bit code/register limit"}
	}

	// Patch all block jump targets (relative to function start; shifted on Program reassembly).
	for _, pj := range pendingJumps {
		if pj.targetBlock < 0 || int(pj.targetBlock) >= len(blockStartPC) {
			return loweredFunc{status: ssaInternalError, errMsg: fmt.Sprintf("invalid jump target block b%d", pj.targetBlock)}
		}
		targetPC := blockStartPC[pj.targetBlock]
		if targetPC > math.MaxUint16 {
			return loweredFunc{status: ssaSkipBudget, errMsg: "lowered jump target exceeds uint16"}
		}
		outCode[pj.outIdx] = outCode[pj.outIdx].SetC(uint16(targetPC))
	}

	// Build monotonic relative PC map [0..origLen] for Locals and Scopes remapping.
	pcMap := make([]uint32, origLen+1)
	pcMap[origLen] = uint32(len(outCode))
	nextKnown := uint32(len(outCode))
	for i := origLen - 1; i >= 0; i-- {
		if origEmittedPC[i] >= 0 {
			nextKnown = uint32(origEmittedPC[i])
		}
		pcMap[i] = nextKnown
	}
	if origLen > 0 {
		pcMap[0] = 0
	}

	return loweredFunc{
		code:        outCode,
		pos:         outPos,
		pcMap:       pcMap,
		maxRegs:     maxReg,
		siteUpdates: siteUpdates,
		extraSites:  extraSites,
		extraSlices: extraSlices,
		extraConsts: f.extraConsts,
		status:      ssaOK,
		ok:          true,
	}
}

func (f *SSAFunc) emitLoweredInst(
	blk *SSABlock,
	inst *SSAInst,
	nextBlock int32,
	phys []uint16,
	alloc *regAllocResult,
	liv *ssaLiveness,
	maxReg *uint16,
	emit func(Inst, token.LnColPos) int,
	emitContigArgs func([]int32, *SSAInst, uint16, bool, bool) (uint16, ssaStatus, string),
	cloneOrUpdateSiteRetBase func(uint16, uint16) (uint16, bool),
	resolveSliceSpec func(uint16, SliceSpec) (uint16, bool),
	addJump func(int, int32),
) (ssaStatus, string) {
	regOf := func(id int32) (uint16, bool) {
		if id < 0 || int(id) >= len(phys) {
			return NoReg, false
		}
		r := phys[id]
		if r == NoReg {
			return NoReg, false
		}
		return r, true
	}
	argReg := func(idx int) (uint16, bool) {
		if idx < 0 || idx >= len(inst.Args) {
			return NoReg, false
		}
		return regOf(inst.Args[idx])
	}
	defReg := func() (uint16, bool) {
		return regOf(inst.Def)
	}
	mirrorDef := func(id int32) {
		if id >= 0 && alloc.needsMirrorToOrig[id] {
			emit(EncodeABC(OpMove, f.Values[id].OrigReg, phys[id], 0, 0), token.InvalidLnColPos)
		}
	}
	pos := inst.Pos

	switch inst.Op {
	case OpNop:
		return ssaOK, ""

	case OpHalt, OpExit, OpMultiMark:
		emit(EncodeABC(inst.Op, 0, 0, 0, 0), pos)

	case OpCheckFuel:
		emit(EncodeABC(OpCheckFuel, inst.ImmA, 0, 0, inst.Aux), pos)

	case OpDebugHook:
		emit(EncodeABC(OpDebugHook, inst.ImmA, inst.ImmB, inst.ImmC, inst.Aux), pos)

	case OpJump:
		if len(blk.Succs) < 1 {
			return ssaInternalError, "OpJump missing successor block"
		}
		if blk.Succs[0] != nextBlock {
			idx := emit(EncodeABC(OpJump, 0, 0, 0, 0), pos)
			addJump(idx, blk.Succs[0])
		}

	case OpLoadConst:
		dst, ok := defReg()
		if !ok {
			return ssaInternalError, "OpLoadConst missing allocated def register"
		}
		emit(EncodeABC(OpLoadConst, dst, inst.ImmB, 0, inst.Aux), pos)
		mirrorDef(inst.Def)

	case OpLoadConstMap:
		dst, ok := defReg()
		if !ok {
			return ssaInternalError, "OpLoadConstMap missing allocated def register"
		}
		emit(EncodeABC(OpLoadConstMap, dst, inst.ImmB, 0, inst.Aux), pos)
		mirrorDef(inst.Def)

	case OpLoadIntImm:
		dst, ok := defReg()
		if !ok {
			return ssaInternalError, "OpLoadIntImm missing allocated def register"
		}
		emit(EncodeABx(OpLoadIntImm, dst, uint32(inst.ImmBx), 0), pos)
		mirrorDef(inst.Def)

	case OpLoadNil, OpLoadUnbound:
		dst, ok := defReg()
		if !ok {
			return ssaInternalError, fmt.Sprintf("%s missing allocated def register", inst.Op)
		}
		emit(EncodeABC(inst.Op, dst, 0, 0, 0), pos)
		mirrorDef(inst.Def)

	case OpLoadBool:
		dst, ok := defReg()
		if !ok {
			return ssaInternalError, "OpLoadBool missing allocated def register"
		}
		emit(EncodeABC(OpLoadBool, dst, inst.ImmB, 0, 0), pos)
		mirrorDef(inst.Def)

	case OpMove:
		dst, okD := defReg()
		src, okS := argReg(0)
		if !okD || !okS {
			return ssaInternalError, "OpMove missing allocated register"
		}
		if dst != src {
			emit(EncodeABC(OpMove, dst, src, 0, 0), pos)
		}
		mirrorDef(inst.Def)

	case OpNeg, OpPos, OpNot:
		dst, okD := defReg()
		src, okS := argReg(0)
		if !okD || !okS {
			return ssaInternalError, fmt.Sprintf(errSSAMissingRegFmt, inst.Op)
		}
		emit(EncodeABC(inst.Op, dst, src, 0, 0), pos)
		mirrorDef(inst.Def)

	case OpAddIntImm, OpMulIntImm, OpModIntImm, OpInConstList, OpInConstSet:
		dst, okD := defReg()
		src, okS := argReg(0)
		if !okD || !okS {
			return ssaInternalError, fmt.Sprintf(errSSAMissingRegFmt, inst.Op)
		}
		emit(EncodeABC(inst.Op, dst, src, inst.ImmC, inst.Aux), pos)
		mirrorDef(inst.Def)

	case OpLoadVarOrInput:
		dst, okD := defReg()
		if !okD {
			return ssaInternalError, "OpLoadVarOrInput missing allocated def register"
		}
		srcA := NoReg
		if len(inst.Args) == 1 {
			var okS bool
			srcA, okS = argReg(0)
			if !okS {
				return ssaInternalError, "OpLoadVarOrInput missing allocated arg register"
			}
		} else if len(inst.Args) > 1 {
			return ssaInternalError, "OpLoadVarOrInput unexpected argument count"
		}
		emit(EncodeABC(OpLoadVarOrInput, srcA, inst.ImmB, dst, inst.Aux), pos)
		mirrorDef(inst.Def)

	case OpRequireBound, OpMultiPush:
		src, ok := argReg(0)
		if !ok {
			return ssaInternalError, fmt.Sprintf("%s missing allocated arg register", inst.Op)
		}
		emit(EncodeABC(inst.Op, src, 0, 0, 0), pos)

	case OpCheckType:
		src, okS := argReg(0)
		dst, okD := defReg()
		if !okS || !okD {
			return ssaInternalError, "OpCheckType missing allocated register"
		}
		emit(EncodeABC(OpCheckType, src, inst.ImmB, 0, 0), pos)
		if dst != src {
			emit(EncodeABC(OpMove, dst, src, 0, 0), token.InvalidLnColPos)
		}
		mirrorDef(inst.Def)

	case OpRequireBool:
		src, okS := argReg(0)
		dst, okD := defReg()
		if !okS || !okD {
			return ssaInternalError, "OpRequireBool missing allocated register"
		}
		emit(EncodeABC(OpRequireBool, src, 0, 0, inst.Aux), pos)
		if dst != src {
			emit(EncodeABC(OpMove, dst, src, 0, 0), token.InvalidLnColPos)
		}
		mirrorDef(inst.Def)

	case OpAdd, OpSub, OpMul, OpAddInt, OpSubInt, OpMulInt, OpAddFloat, OpSubFloat, OpMulFloat,
		OpDiv, OpMod, OpEq, OpNeq, OpLt, OpLte, OpGt, OpGte, OpIn, OpIndexGet:
		dst, okD := defReg()
		lhs, okL := argReg(0)
		rhs, okR := argReg(1)
		if !okD || !okL || !okR {
			return ssaInternalError, fmt.Sprintf(errSSAMissingRegFmt, inst.Op)
		}
		emit(EncodeABC(inst.Op, dst, lhs, rhs, inst.Aux), pos)
		mirrorDef(inst.Def)

	case OpIndexSet:
		a, okA := argReg(0)
		b, okB := argReg(1)
		c, okC := argReg(2)
		if !okA || !okB || !okC {
			return ssaInternalError, "OpIndexSet missing allocated register"
		}
		emit(EncodeABC(OpIndexSet, a, b, c, 0), pos)

	case OpJumpIfFalse, OpJumpIfTrue, OpJumpIfBoolFalse, OpJumpIfBoolTrue,
		OpJumpIfUnbound, OpJumpIfNotNil:
		if len(blk.Succs) < 2 {
			return ssaInternalError, fmt.Sprintf("%s missing branch target successor", inst.Op)
		}
		cond, ok := argReg(0)
		if !ok {
			return ssaInternalError, fmt.Sprintf("%s missing allocated cond register", inst.Op)
		}
		idx := emit(EncodeABC(inst.Op, cond, 0, 0, 0), pos)
		addJump(idx, blk.Succs[1])

	case OpCmpIntImmJumpFalse:
		if len(blk.Succs) < 2 {
			return ssaInternalError, "OpCmpIntImmJumpFalse missing branch target successor"
		}
		lhs, ok := argReg(0)
		if !ok {
			return ssaInternalError, "OpCmpIntImmJumpFalse missing allocated operand register"
		}
		idx := emit(EncodeABC(OpCmpIntImmJumpFalse, lhs, inst.ImmB, 0, inst.Aux), pos)
		addJump(idx, blk.Succs[1])

	case OpCmpLtJumpFalse, OpCmpLteJumpFalse, OpCmpGtJumpFalse,
		OpCmpGteJumpFalse, OpCmpEqJumpFalse, OpCmpNeqJumpFalse,
		OpCmpLtIntJumpFalse, OpCmpLteIntJumpFalse, OpCmpGtIntJumpFalse,
		OpCmpGteIntJumpFalse, OpCmpEqIntJumpFalse, OpCmpNeqIntJumpFalse:
		if len(blk.Succs) < 2 {
			return ssaInternalError, fmt.Sprintf("%s missing branch target successor", inst.Op)
		}
		lhs, okL := argReg(0)
		rhs, okR := argReg(1)
		if !okL || !okR {
			return ssaInternalError, fmt.Sprintf("%s missing allocated operand register", inst.Op)
		}
		idx := emit(EncodeABC(inst.Op, lhs, rhs, 0, 0), pos)
		addJump(idx, blk.Succs[1])

	case OpForLoopInt:
		if len(blk.Succs) < 2 {
			return ssaInternalError, "OpForLoopInt missing loop body successor"
		}
		srcIdx, okS := argReg(0)
		limReg, okL := argReg(1)
		dstIdx, okD := defReg()
		if !okS || !okL || !okD {
			return ssaInternalError, "OpForLoopInt missing allocated register"
		}
		if dstIdx != srcIdx {
			emit(EncodeABC(OpMove, dstIdx, srcIdx, 0, 0), token.InvalidLnColPos)
		}
		idx := emit(EncodeABC(OpForLoopInt, dstIdx, limReg, 0, inst.Aux), pos)
		addJump(idx, blk.Succs[1])
		// If the updated loop index was allocated to a temp register due to interference,
		// mirror it back to its pinned OrigReg on the fallthrough exit path.
		if inst.Def >= 0 && alloc.needsMirrorToOrig[inst.Def] {
			emit(EncodeABC(OpMove, f.Values[inst.Def].OrigReg, dstIdx, 0, 0), token.InvalidLnColPos)
		}

	case OpNewList, OpConcatN, OpNewMap, OpNewMapShape:
		dst, okD := defReg()
		if !okD {
			return ssaInternalError, fmt.Sprintf("%s missing allocated def register", inst.Op)
		}
		srcBase, st, msg := emitContigArgs(inst.Args, inst, 0, false, false)
		if st != ssaOK {
			return st, msg
		}
		emit(EncodeABC(inst.Op, dst, inst.ImmB, srcBase, inst.Aux), pos)
		mirrorDef(inst.Def)

	case OpSlice:
		dst, okD := defReg()
		obj, okO := argReg(0)
		if !okD || !okO {
			return ssaInternalError, "OpSlice missing allocated register"
		}
		sp := SliceSpec{StartReg: NoReg, EndReg: NoReg, StepReg: NoReg}
		argIdx := 1
		mask := inst.ImmA
		if mask&(1<<0) != 0 {
			r, ok := argReg(argIdx)
			if !ok {
				return ssaInternalError, "OpSlice missing start register"
			}
			sp.StartReg = r
			argIdx++
		}
		if mask&(1<<1) != 0 {
			r, ok := argReg(argIdx)
			if !ok {
				return ssaInternalError, "OpSlice missing end register"
			}
			sp.EndReg = r
			argIdx++
		}
		if mask&(1<<2) != 0 {
			r, ok := argReg(argIdx)
			if !ok {
				return ssaInternalError, "OpSlice missing step register"
			}
			sp.StepReg = r
		}
		specID, ok := resolveSliceSpec(inst.ImmC, sp)
		if !ok {
			return ssaSkipBudget, "slice spec pool limit exceeded"
		}
		emit(EncodeABC(OpSlice, dst, obj, specID, 0), pos)
		mirrorDef(inst.Def)

	case OpForIterNew:
		iterVal, ok := argReg(0)
		if !ok {
			return ssaInternalError, "OpForIterNew missing allocated iterable register"
		}
		emit(EncodeABC(OpForIterNew, inst.ImmA, iterVal, 0, 0), pos)

	case OpForIterNxt, OpForIterNxtKV:
		if len(blk.Succs) < 2 {
			return ssaInternalError, fmt.Sprintf("%s missing exit successor", inst.Op)
		}
		// OpForIterNxt/KV writes directly to its pinned OrigReg (ImmB / ImmB+1).
		idx := emit(EncodeABC(inst.Op, inst.ImmA, inst.ImmB, 0, 0), pos)
		addJump(idx, blk.Succs[1])

	case OpCallBuiltin, OpCallRawBuiltin:
		return f.emitLoweredBuiltinCall(inst, phys, alloc, liv, maxReg, emit, emitContigArgs, cloneOrUpdateSiteRetBase)

	case OpCallRef:
		emit(EncodeABC(OpCallRef, inst.ImmA, 0, 0, 0), pos)

	case OpCallFn:
		return f.emitLoweredCallFn(inst, phys, alloc, liv, maxReg, emit, emitContigArgs)

	case OpReturn:
		if len(inst.Args) == 0 {
			emit(EncodeABC(OpReturn, 0, 0, 0, 0), pos)
		} else if len(inst.Args) == 1 {
			r, ok := argReg(0)
			if !ok {
				return ssaInternalError, "OpReturn missing allocated return register"
			}
			emit(EncodeABC(OpReturn, r, 1, 0, 0), pos)
		} else {
			base, st, msg := emitContigArgs(inst.Args, inst, 0, false, false)
			if st != ssaOK {
				return st, msg
			}
			emit(EncodeABC(OpReturn, base, uint16(len(inst.Args)), 0, 0), pos)
		}

	case OpMultiUnpack:
		defs := collectPrimaryAndExtraDefs(inst)
		if len(defs) == 0 {
			emit(EncodeABC(OpMultiUnpack, inst.ImmA, 0, 0, 0), pos)
			return ssaOK, ""
		}
		retBase, needPostMoves, st, msg := f.prepareContigDefs(defs, inst, phys, liv, maxReg, 0, 0)
		if st != ssaOK {
			return st, msg
		}
		emit(EncodeABC(OpMultiUnpack, retBase, uint16(len(defs)), 0, 0), pos)
		emitContigDefPostMoves(defs, retBase, needPostMoves, phys, alloc, f, emit, pos)

	default:
		return ssaInternalError, fmt.Sprintf("unhandled opcode %s in SSA lowering", inst.Op)
	}
	return ssaOK, ""
}

func collectPrimaryAndExtraDefs(inst *SSAInst) []int32 {
	if inst.Def == noSSAVal {
		return nil
	}
	defs := make([]int32, 0, 1+len(inst.ExtraDefs))
	defs = append(defs, inst.Def)
	defs = append(defs, inst.ExtraDefs...)
	return defs
}

func rangesOverlap(aStart, aEnd, bStart, bEnd uint16) bool {
	if aStart >= aEnd || bStart >= bEnd {
		return false
	}
	return aStart < bEnd && bStart < aEnd
}

func buildBusyRegs(inst *SSAInst, extra []int32, phys []uint16, liv *ssaLiveness) map[uint16]bool {
	busy := make(map[uint16]bool)
	if snap, ok := liv.liveAtOp[inst]; ok {
		snap.forEach(func(v int32) {
			if phys[v] != NoReg {
				busy[phys[v]] = true
			}
		})
	}
	for _, id := range extra {
		if id >= 0 && phys[id] != NoReg {
			busy[phys[id]] = true
		}
	}
	return busy
}

func (f *SSAFunc) prepareContigDefs(
	defs []int32,
	inst *SSAInst,
	phys []uint16,
	liv *ssaLiveness,
	maxReg *uint16,
	forbidStart uint16,
	forbidEnd uint16,
) (uint16, bool, ssaStatus, string) {
	k := len(defs)
	if k == 0 {
		return NoReg, false, ssaOK, ""
	}
	for _, d := range defs {
		if d < 0 || int(d) >= len(phys) || phys[d] == NoReg {
			return NoReg, false, ssaInternalError, fmt.Sprintf("unallocated def v%d in %s", d, inst.Op)
		}
	}
	if k == 1 {
		r := phys[defs[0]]
		if !rangesOverlap(r, r+1, forbidStart, forbidEnd) {
			return r, false, ssaOK, ""
		}
	} else {
		base0 := phys[defs[0]]
		if !rangesOverlap(base0, base0+uint16(k), forbidStart, forbidEnd) {
			contig := true
			for i := 1; i < k; i++ {
				if phys[defs[i]] != base0+uint16(i) {
					contig = false
					break
				}
			}
			if contig {
				return base0, false, ssaOK, ""
			}
		}
	}
	busy := buildBusyRegs(inst, defs, phys, liv)
	for r := forbidStart; r < forbidEnd; r++ {
		busy[r] = true
	}
	win, ok := f.allocContigWindow(k, 0, busy, maxReg)
	if !ok {
		return NoReg, false, ssaSkipBudget, "register file exhausted allocating contiguous result window"
	}
	return win, true, ssaOK, ""
}

func emitContigDefPostMoves(
	defs []int32,
	retBase uint16,
	needPostMoves bool,
	phys []uint16,
	alloc *regAllocResult,
	f *SSAFunc,
	emit func(Inst, token.LnColPos) int,
	pos token.LnColPos,
) {
	for i, d := range defs {
		if d < 0 {
			continue
		}
		if needPostMoves && phys[d] != retBase+uint16(i) {
			emit(EncodeABC(OpMove, phys[d], retBase+uint16(i), 0, 0), pos)
		}
		if alloc.needsMirrorToOrig[d] {
			emit(EncodeABC(OpMove, f.Values[d].OrigReg, phys[d], 0, 0), token.InvalidLnColPos)
		}
	}
}

func (f *SSAFunc) emitLoweredBuiltinCall(
	inst *SSAInst,
	phys []uint16,
	alloc *regAllocResult,
	liv *ssaLiveness,
	maxReg *uint16,
	emit func(Inst, token.LnColPos) int,
	emitContigArgs func([]int32, *SSAInst, uint16, bool, bool) (uint16, ssaStatus, string),
	cloneOrUpdateSiteRetBase func(uint16, uint16) (uint16, bool),
) (ssaStatus, string) {
	defs := collectPrimaryAndExtraDefs(inst)
	var argBase uint16
	var forbidStart, forbidEnd uint16
	if inst.Op == OpCallBuiltin && len(inst.Args) > 0 {
		// Builtin callbacks receive a writable `args []Value` slice into v.regs.
		// If any argument register remains live after the call (e.g. LICM-hoisted
		// constant/invariant), copy args into a fresh disposable window so builtin
		// mutations to args[i] cannot corrupt live values across loop iterations.
		forceCopy := false
		if lo, ok := liv.liveOutOp[inst]; ok {
			liveAfterPhys := make(map[uint16]bool)
			lo.forEach(func(v int32) {
				if phys[v] != NoReg {
					liveAfterPhys[phys[v]] = true
				}
			})
			for _, a := range inst.Args {
				if a >= 0 && phys[a] != NoReg && liveAfterPhys[phys[a]] {
					forceCopy = true
					break
				}
			}
		}
		var st ssaStatus
		var msg string
		// Keep builtin arg window outside pinned local slots so v.SetLocal(...)
		// inside a host builtin can never alias or mutate its own args slice.
		argBase, st, msg = emitContigArgs(inst.Args, inst, alloc.maxPinnedPlus1, true, forceCopy)
		if st != ssaOK {
			return st, msg
		}
		// Keep dst strictly disjoint from [argBase, argBase+argc) for ALL value-returning
		// builtin calls so an early write to dst[0] can never corrupt args[i].
		if len(defs) > 0 {
			forbidStart = argBase
			forbidEnd = argBase + uint16(len(inst.Args))
		}
	}

	siteID := inst.ImmC
	var retBase uint16 = NoReg
	needPostMoves := false
	origPinnedRetBase, pinnedRet := f.isBuiltinPinnedContigRet(inst)
	if len(defs) > 0 {
		if pinnedRet {
			// Keep CallSite.RetBase pinned at OrigReg (already < maxPinnedPlus1 <= argBase)
			// so dst[i] vs v.SetLocal(...) ordering inside host builtins stays exact.
			retBase = origPinnedRetBase
		} else {
			var st ssaStatus
			var msg string
			retBase, needPostMoves, st, msg = f.prepareContigDefs(defs, inst, phys, liv, maxReg, forbidStart, forbidEnd)
			if st != ssaOK {
				return st, msg
			}
			var ok bool
			siteID, ok = cloneOrUpdateSiteRetBase(siteID, retBase)
			if !ok {
				return ssaSkipBudget, "call site table limit exceeded"
			}
		}
	}

	if inst.Op == OpCallBuiltin {
		emit(EncodeABC(OpCallBuiltin, argBase, inst.ImmB, siteID, inst.Aux), inst.Pos)
	} else {
		emit(EncodeABC(OpCallRawBuiltin, 0, inst.ImmB, siteID, 0), inst.Pos)
	}

	if pinnedRet {
		for _, d := range defs {
			if d >= 0 && alloc.needsCopyFromOrig[d] {
				if phys[d] == NoReg {
					return ssaInternalError, fmt.Sprintf("unallocated pinned builtin def v%d", d)
				}
				emit(EncodeABC(OpMove, phys[d], f.Values[d].OrigReg, 0, 0), token.InvalidLnColPos)
			}
		}
	} else {
		emitContigDefPostMoves(defs, retBase, needPostMoves, phys, alloc, f, emit, inst.Pos)
	}

	// If any SetLocal-clobbered active local was allocated to a temp register, refresh it from OrigReg.
	for _, cid := range inst.ClobDefs {
		if cid >= 0 && alloc.needsCopyFromOrig[cid] {
			if phys[cid] == NoReg {
				return ssaInternalError, fmt.Sprintf("unallocated clobber def v%d", cid)
			}
			emit(EncodeABC(OpMove, phys[cid], f.Values[cid].OrigReg, 0, 0), token.InvalidLnColPos)
		}
	}
	return ssaOK, ""
}

func (f *SSAFunc) emitLoweredCallFn(
	inst *SSAInst,
	phys []uint16,
	alloc *regAllocResult,
	liv *ssaLiveness,
	maxReg *uint16,
	emit func(Inst, token.LnColPos) int,
	emitContigArgs func([]int32, *SSAInst, uint16, bool, bool) (uint16, ssaStatus, string),
) (ssaStatus, string) {
	defs := collectPrimaryAndExtraDefs(inst)
	isMultiBuf := inst.ImmC == NoReg && inst.Aux == MultiBufRetCount
	retBase := inst.ImmC
	needPostMoves := false
	if !isMultiBuf && len(defs) > 0 {
		var st ssaStatus
		var msg string
		retBase, needPostMoves, st, msg = f.prepareContigDefs(defs, inst, phys, liv, maxReg, 0, 0)
		if st != ssaOK {
			return st, msg
		}
	}

	// OpCallFn slides the callee window to argBase and popSingleFrame clears
	// [argBase, max(regHigh, argBase+callee.MaxRegs)) to KindUnbound.
	// Guarantee argBase lies strictly above ALL pinned slots, ALL values live
	// across OpCallFn, AND all return slots so nothing live is ever clobbered!
	minArgBase := alloc.maxPinnedPlus1
	if lo, ok := liv.liveOutOp[inst]; ok {
		lo.forEach(func(v int32) {
			if phys[v] != NoReg && phys[v]+1 > minArgBase {
				minArgBase = phys[v] + 1
			}
		})
	}
	if !isMultiBuf && len(defs) > 0 && retBase+uint16(len(defs)) > minArgBase {
		minArgBase = retBase + uint16(len(defs))
	}

	var argBase uint16
	if len(inst.Args) > 0 {
		var st ssaStatus
		var msg string
		argBase, st, msg = emitContigArgs(inst.Args, inst, minArgBase, true, false)
		if st != ssaOK {
			return st, msg
		}
	} else {
		argBase = minArgBase
		if argBase >= NoReg {
			return ssaSkipBudget, "register file exhausted allocating OpCallFn argBase"
		}
		if argBase+1 > *maxReg {
			*maxReg = argBase + 1
		}
	}

	emit(EncodeABC(OpCallFn, argBase, inst.ImmB, retBase, inst.Aux), inst.Pos)
	if !isMultiBuf && len(defs) > 0 {
		emitContigDefPostMoves(defs, retBase, needPostMoves, phys, alloc, f, emit, inst.Pos)
	}

	// Preserve exact sliding-window wipe semantics if any post-call clobbered slot
	// is actually read after OpCallFn (or is a pinned local wiped by the call).
	// Bail out cleanly if hand-assembled bytecode reads a register >= origArgBase + callee.MaxRegs
	// whose wipe depends on dynamic regHigh.
	var calleeMax uint32
	if int(inst.ImmB) < len(f.Prog.Functions) {
		calleeMax = uint32(f.Prog.Functions[inst.ImmB].MaxRegs)
	}
	guaranteedWipeEnd := uint32(inst.ImmA) + calleeMax
	for _, cid := range inst.ClobDefs {
		if cid < 0 || f.Values[cid].Dead {
			continue
		}
		used := liv.usedVals.has(cid)
		if !used && !f.Values[cid].Pinned {
			continue
		}
		origReg := f.Values[cid].OrigReg
		if uint32(origReg) >= guaranteedWipeEnd {
			if used {
				return ssaSkipUnsupported, "dynamic regHigh clobber read past guaranteed OpCallFn wipe range"
			}
			continue
		}
		// Unconditionally emit OpLoadUnbound rather than relying on pre-SSA calleeMax,
		// because the callee may compact its own MaxRegs in the same SSA pass.
		cr := phys[cid]
		if cr != NoReg {
			emit(EncodeABC(OpLoadUnbound, cr, 0, 0, 0), token.InvalidLnColPos)
		}
		if f.Values[cid].Pinned && origReg != cr {
			emit(EncodeABC(OpLoadUnbound, origReg, 0, 0, 0), token.InvalidLnColPos)
		}
	}
	return ssaOK, ""
}

// ---- Program-Level SSA Pipeline Integration ----

func optimizeProgramSSA(prog *Program, ssaOut *string) bool {
	committed, _ := optimizeProgramSSAInternal(prog, ssaOut)
	return committed
}

func optimizeProgramSSAInternal(prog *Program, ssaOut *string) (committed bool, anyBudgetSkipped bool) {
	if prog == nil || len(prog.Code) == 0 || len(prog.Functions) == 0 {
		return false, false
	}

	// Count CallSite references program-wide so sites shared across functions are
	// cloned rather than mutated in place during lowering.
	progSiteRefCount := make(map[uint16]int, len(prog.CallSites))
	for _, inst := range prog.Code {
		op := inst.Op()
		if op == OpCallBuiltin || op == OpCallRawBuiltin {
			progSiteRefCount[inst.C()]++
		}
	}

	numFns := len(prog.Functions)
	ssaFuncs := make([]*SSAFunc, numFns)
	fnStatus := make([]ssaStatus, numFns)
	fnReason := make([]string, numFns)
	lowered := make([]loweredFunc, numFns)
	stagedPasses := make([]string, numFns)

	anyChanged := false
	for fnIdx := range prog.Functions {
		f, st, reason := buildSSAFuncWithStatus(prog, fnIdx)
		if f == nil {
			fnStatus[fnIdx] = st
			fnReason[fnIdx] = reason
			if st == ssaSkipBudget {
				anyBudgetSkipped = true
			} else if st == ssaInternalError {
				reportSSAInternalError(prog, fnIdx, reason)
			}
			continue
		}
		optChanged, optSt := f.optimize()
		if optSt != ssaOK {
			fnStatus[fnIdx] = optSt
			fnReason[fnIdx] = optSt.String()
			if optSt == ssaSkipBudget {
				anyBudgetSkipped = true
			} else if optSt == ssaInternalError {
				reportSSAInternalError(prog, fnIdx, fnReason[fnIdx])
			}
			continue
		}

		lf := f.lower(progSiteRefCount)
		if !lf.ok {
			fnStatus[fnIdx] = lf.status
			fnReason[fnIdx] = lf.errMsg
			if lf.status == ssaSkipBudget {
				anyBudgetSkipped = true
			} else if lf.status == ssaInternalError {
				reportSSAInternalError(prog, fnIdx, lf.errMsg)
			}
			continue
		}

		ssaFuncs[fnIdx] = f
		fnStatus[fnIdx] = ssaOK
		minMaxRegs := lf.maxRegs
		if prog.Functions[fnIdx].trampolineMaxRegs > minMaxRegs {
			minMaxRegs = prog.Functions[fnIdx].trampolineMaxRegs
		}
		if optChanged || minMaxRegs < prog.Functions[fnIdx].MaxRegs {
			lowered[fnIdx] = lf
			stagedPasses[fnIdx] = strings.Join(f.Passes, "; ")
			anyChanged = true
		}
	}

	if !anyChanged {
		return false, anyBudgetSkipped
	}

	// Reassemble full Program.Code, Positions, Functions, CallSites, SliceSpecs,
	// and Consts transactionally so no partial mutation occurs if any limit check fails.
	origSiteCount := len(prog.CallSites)
	origSliceCount := len(prog.SliceSpecs)
	origConstCount := len(prog.Consts)
	totalLen := 0
	totalExtraSites := 0
	totalExtraSlices := 0
	totalExtraConsts := 0
	for fnIdx := range prog.Functions {
		_, oldBodyEnd := funcBodyBounds(prog, fnIdx)
		oldStart, oldEnd := funcCodeBounds(prog, fnIdx)
		trampLen := int(oldEnd - oldBodyEnd)
		if lowered[fnIdx].ok {
			totalLen += len(lowered[fnIdx].code) + trampLen
			totalExtraSites += len(lowered[fnIdx].extraSites)
			totalExtraSlices += len(lowered[fnIdx].extraSlices)
			totalExtraConsts += len(lowered[fnIdx].extraConsts)
		} else {
			totalLen += int(oldEnd - oldStart)
		}
	}
	if totalLen == 0 || totalLen > maxCodeLen ||
		origSiteCount+totalExtraSites > maxCodeLen ||
		origSliceCount+totalExtraSlices > maxCodeLen ||
		origConstCount+totalExtraConsts > maxCodeLen {
		return false, true
	}

	newCode := make([]Inst, 0, totalLen)
	initPosCap := len(prog.PosTable)
	if initPosCap < 8 {
		initPosCap = 8
	}
	newPosTable := make([]PosSpan, 0, initPosCap)
	newFuncs := make([]FunctionProto, len(prog.Functions))
	copy(newFuncs, prog.Functions)
	oldCode := prog.Code
	curPos := newPosCursor(prog)

	siteShift := 0
	sliceShift := 0
	constShift := 0
	allExtraSites := make([]CallSite, 0, totalExtraSites)
	allExtraSlices := make([]SliceSpec, 0, totalExtraSlices)
	allExtraConsts := make([]Value, 0, totalExtraConsts)
	var allSiteUpdates []siteRetBaseUpdate

	for fnIdx := range prog.Functions {
		fn := &newFuncs[fnIdx]
		oldStart, oldEnd := funcCodeBounds(prog, fnIdx)
		_, oldBodyEnd := funcBodyBounds(prog, fnIdx)
		trampLen := int(oldEnd - oldBodyEnd)
		newStart := uint32(len(newCode))

		var fnPCMap []uint32
		if lowered[fnIdx].ok {
			lf := &lowered[fnIdx]
			for i, inst := range lf.code {
				op := inst.Op()
				if instHasJumpTarget(op) {
					absTarget := newStart + uint32(inst.C())
					if absTarget > math.MaxUint16 {
						return false, true
					}
					inst = inst.SetC(uint16(absTarget))
				} else if (op == OpCallBuiltin || op == OpCallRawBuiltin) && int(inst.C()) >= origSiteCount {
					inst = inst.SetC(uint16(int(inst.C()) + siteShift))
				} else if op == OpSlice && int(inst.C()) >= origSliceCount {
					inst = inst.SetC(uint16(int(inst.C()) + sliceShift))
				} else if op == OpLoadConst && int(inst.B()) >= origConstCount {
					inst = setInstB(inst, uint16(int(inst.B())+constShift))
				}
				appendPosSpan(&newPosTable, uint32(len(newCode)), lf.pos[i])
				newCode = append(newCode, inst)
			}
			for _, u := range lf.siteUpdates {
				sid := u.siteID
				if int(sid) >= origSiteCount {
					sid = uint16(int(sid) + siteShift)
				}
				allSiteUpdates = append(allSiteUpdates, siteRetBaseUpdate{siteID: sid, retBase: u.retBase})
			}
			allExtraSites = append(allExtraSites, lf.extraSites...)
			allExtraSlices = append(allExtraSlices, lf.extraSlices...)
			allExtraConsts = append(allExtraConsts, lf.extraConsts...)
			siteShift += len(lf.extraSites)
			sliceShift += len(lf.extraSlices)
			constShift += len(lf.extraConsts)

			fn.MaxRegs = lf.maxRegs
			if fn.trampolineMaxRegs > fn.MaxRegs {
				fn.MaxRegs = fn.trampolineMaxRegs
			}
			fnPCMap = make([]uint32, len(lf.pcMap))
			for i, relNew := range lf.pcMap {
				fnPCMap[i] = newStart + relNew
			}
		} else {
			bodyLen := int(oldBodyEnd - oldStart)
			fnPCMap = make([]uint32, bodyLen+1)
			for rel := 0; rel < bodyLen; rel++ {
				oldPC := oldStart + uint32(rel)
				fnPCMap[rel] = newStart + uint32(rel)
				inst := oldCode[oldPC]
				if instHasJumpTarget(inst.Op()) {
					relTarget := uint32(inst.C()) - oldStart
					absTarget := newStart + relTarget
					if absTarget > math.MaxUint16 {
						return false, true
					}
					inst = inst.SetC(uint16(absTarget))
				}
				appendPosSpan(&newPosTable, uint32(len(newCode)), curPos.at(oldPC))
				newCode = append(newCode, inst)
			}
			fnPCMap[bodyLen] = newStart + uint32(bodyLen)
		}

		// Preserve trailing default-arg entry trampolines [oldBodyEnd, oldEnd) verbatim,
		// remapping internal jumps and the final OpJump StartPC cleanly.
		if trampLen > 0 {
			newBodyEnd := uint32(len(newCode))
			for oldPC := oldBodyEnd; oldPC < oldEnd; oldPC++ {
				inst := oldCode[oldPC]
				if instHasJumpTarget(inst.Op()) {
					oldTarget := uint32(inst.C())
					var absTarget uint32
					if oldTarget == oldStart {
						absTarget = newStart
					} else if oldTarget >= oldBodyEnd && oldTarget < oldEnd {
						absTarget = newBodyEnd + (oldTarget - oldBodyEnd)
					} else {
						reportSSAInternalError(prog, fnIdx, fmt.Sprintf("trampoline jump target %d outside [%d,%d) and StartPC %d", oldTarget, oldBodyEnd, oldEnd, oldStart))
						return false, anyBudgetSkipped
					}
					if absTarget > math.MaxUint16 {
						return false, true
					}
					inst = inst.SetC(uint16(absTarget))
				}
				appendPosSpan(&newPosTable, uint32(len(newCode)), curPos.at(oldPC))
				newCode = append(newCode, inst)
			}
			if len(fn.DefaultEntryPCs) > 0 {
				newEntries := make([]uint32, len(fn.DefaultEntryPCs))
				for j, oldEntry := range fn.DefaultEntryPCs {
					newEntries[j] = newBodyEnd + (oldEntry - oldBodyEnd)
				}
				fn.DefaultEntryPCs = newEntries
			}
		}

		fn.StartPC = newStart
		remapSingleFnMetadata(fn, oldStart, fnPCMap)
	}

	// Commit staged Consts, CallSites, SliceSpecs, Passes, Functions, Code, and Positions atomically.
	if len(allExtraConsts) > 0 {
		prog.Consts = append(prog.Consts, allExtraConsts...)
	}
	if len(allExtraSites) > 0 {
		prog.CallSites = append(prog.CallSites, allExtraSites...)
	}
	for _, u := range allSiteUpdates {
		if int(u.siteID) < len(prog.CallSites) {
			prog.CallSites[u.siteID].RetBase = u.retBase
		}
	}
	if len(allExtraSlices) > 0 {
		prog.SliceSpecs = append(prog.SliceSpecs, allExtraSlices...)
	}
	prog.ssaPasses = stagedPasses
	prog.Functions = newFuncs
	prog.Code = newCode
	prog.Positions = nil
	prog.PosTable = newPosTable
	prog.posCheckpoints = nil
	prog.posData = nil

	// Write ssaOut ONLY AFTER transactional commit succeeds so callers never see
	// uncommitted SSA IR if lowering or program reassembly rolled back.
	if ssaOut != nil {
		var sb strings.Builder
		_, _ = fmt.Fprintf(&sb, "SSA Program: %s\n", prog.Name)
		_, _ = fmt.Fprintf(&sb, "  Profile: %s  Functions: %d\n", prog.Profile.String(), len(prog.Functions))
		for fnIdx := range prog.Functions {
			if ssaFuncs[fnIdx] != nil {
				sb.WriteString(ssaFuncs[fnIdx].FormatSSA())
			} else {
				reason := fnReason[fnIdx]
				if reason == "" {
					reason = fnStatus[fnIdx].String()
				}
				_, _ = fmt.Fprintf(&sb, "ssa fn #%d %q  (skipped: %s)\n", fnIdx, prog.Functions[fnIdx].Name, reason)
			}
		}
		*ssaOut = sb.String()
	}

	return true, anyBudgetSkipped
}

func remapSingleFnMetadata(fn *FunctionProto, oldStart uint32, fnPCMap []uint32) {
	maxRel := uint32(len(fnPCMap) - 1)
	mapOld := func(oldPC uint32) uint32 {
		if oldPC <= oldStart {
			return fnPCMap[0]
		}
		rel := oldPC - oldStart
		if rel > maxRel {
			rel = maxRel
		}
		return fnPCMap[rel]
	}

	if len(fn.Locals) > 0 {
		remapped := make([]LocalVarDesc, 0, len(fn.Locals))
		for i := range fn.Locals {
			d := fn.Locals[i]
			d.StartPC = mapOld(d.StartPC)
			d.EndPC = mapOld(d.EndPC)
			if d.StartPC < d.EndPC {
				remapped = append(remapped, d)
			}
		}
		fn.Locals = remapped
	}

	if len(fn.Scopes) > 0 {
		remapped := make([]ScopeRange, 0, len(fn.Scopes))
		for i := range fn.Scopes {
			sc := fn.Scopes[i]
			sc.StartPC = mapOld(sc.StartPC)
			sc.EndPC = mapOld(sc.EndPC)
			if sc.StartPC < sc.EndPC {
				remapped = append(remapped, sc)
			}
		}
		fn.Scopes = remapped
	}
}
