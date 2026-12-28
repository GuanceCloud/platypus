// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/token"
)

type bundleSearchPath struct {
	inPath map[string]struct{}
	path   []string
}

func newBundleSearchPath() *bundleSearchPath {
	return &bundleSearchPath{
		inPath: make(map[string]struct{}),
	}
}

func (p *bundleSearchPath) push(name string) error {
	p.path = append(p.path, name)
	if _, exists := p.inPath[name]; exists {
		err := fmt.Errorf("circular dependency: %s", strings.Join(p.path, " -> "))
		p.path = p.path[:len(p.path)-1]
		return err
	}
	p.inPath[name] = struct{}{}
	return nil
}

func (p *bundleSearchPath) pop() {
	if len(p.path) == 0 {
		return
	}
	last := p.path[len(p.path)-1]
	p.path = p.path[:len(p.path)-1]
	delete(p.inPath, last)
}

type bundleLinkState struct {
	rootName  string
	rootPos   token.LnColPos
	compiled  map[string]*Program
	parseErrs map[string]error
	linked    map[string]*Program
	failed    map[string]error
}

// CompileBundle parses all scripts using the RD+Pratt parser (respecting
// opts.LanguageABI), compiles each script to bytecode, validates use() script
// dependencies with DFS circular-dependency detection, and links child
// *Program instances into Program.Refs / Program.RefIndex.
func CompileBundle(scripts map[string]string, opts CompileOptions) (map[string]*Program, map[string]error) {
	compiled := make(map[string]*Program, len(scripts))
	parseErrs := make(map[string]error)

	for name, src := range scripts {
		res := parser.ParsePipelineWithOptions(name, src, parser.ParseOptions{
			LanguageABI: opts.LanguageABI,
		})
		if len(res.Errors) > 0 {
			parseErrs[name] = res.Errors[0]
			continue
		}
		prog, err := CompileAST(name, res.Stmts, opts)
		if err != nil {
			parseErrs[name] = err
			continue
		}
		if int(res.MinLanguageABI) > prog.MinLanguageABI {
			prog.MinLanguageABI = int(res.MinLanguageABI)
		}
		compiled[name] = prog
	}

	linked := make(map[string]*Program, len(compiled))
	retErrs := make(map[string]error, len(parseErrs))
	for name, err := range parseErrs {
		retErrs[name] = err
	}

	compiledNames := make([]string, 0, len(compiled))
	for name := range compiled {
		compiledNames = append(compiledNames, name)
	}
	sort.Strings(compiledNames)

	failed := make(map[string]error)
	for _, name := range compiledNames {
		prog := compiled[name]
		state := bundleLinkState{
			rootName:  name,
			rootPos:   token.InvalidLnColPos,
			compiled:  compiled,
			parseErrs: parseErrs,
			linked:    linked,
			failed:    failed,
		}
		sPath := newBundleSearchPath()
		if err, _ := linkBundleDFS(name, prog, sPath, &state); err != nil {
			retErrs[name] = err
		} else {
			linked[name] = prog
		}
	}

	return linked, retErrs
}

func linkBundleDFS(name string, prog *Program, sPath *bundleSearchPath, state *bundleLinkState) (error, bool) {
	if _, ok := state.linked[name]; ok {
		return nil, false
	}
	if err, ok := state.failed[name]; ok {
		return err, false
	}

	if err := sPath.push(name); err != nil {
		return errchain.NewErr(state.rootName, state.rootPos, err.Error()), true
	}
	if len(sPath.path) > maxCompileDepth {
		sPath.pop()
		return errchain.NewErr(state.rootName, state.rootPos, fmt.Sprintf("bundle dependency nesting depth exceeds maximum (%d)", maxCompileDepth)), true
	}

	if len(prog.Refs) < len(prog.RefNames) {
		refs := make([]*Program, len(prog.RefNames))
		copy(refs, prog.Refs)
		prog.Refs = refs
	}

	for _, site := range prog.RefSites {
		if name == state.rootName {
			state.rootPos = site.Pos
		}

		childProg, ok := state.compiled[site.Name]
		if !ok {
			var err error
			if perr, hasErr := state.parseErrs[site.Name]; hasErr {
				var plErr *errchain.PlError
				if errors.As(perr, &plErr) {
					err = plErr.Copy().ChainAppend(prog.Name, site.Pos)
				} else {
					err = perr
				}
			} else {
				err = errchain.NewErr(prog.Name, site.Pos, fmt.Sprintf("script %s not found", site.Name))
			}
			state.failed[name] = err
			sPath.pop()
			return err, false
		}

		if err, pathDep := linkBundleDFS(site.Name, childProg, sPath, state); err != nil {
			chained := err
			var plErr *errchain.PlError
			if errors.As(err, &plErr) {
				chained = plErr.Copy().ChainAppend(prog.Name, site.Pos)
			}
			if !pathDep {
				state.failed[name] = chained
			}
			sPath.pop()
			return chained, pathDep
		}

		refID, hasID := prog.RefIndex[site.Name]
		if !hasID || int(refID) >= len(prog.Refs) {
			linkErr := errchain.NewErr(prog.Name, site.Pos, fmt.Sprintf("internal error: missing ref index for script %q", site.Name))
			state.failed[name] = linkErr
			sPath.pop()
			return linkErr, false
		}
		prog.Refs[refID] = childProg
		prog.Effects |= childProg.Effects
		if childProg.HasHostCalls {
			prog.HasHostCalls = true
		}
		if err := mergeChildKeys(prog, childProg); err != nil {
			linkErr := errchain.NewErr(prog.Name, site.Pos, err.Error())
			state.failed[name] = linkErr
			sPath.pop()
			return linkErr, false
		}
	}

	state.linked[name] = prog
	sPath.pop()
	return nil, false
}

// mergeChildKeys propagates child script Keys/InputKeys/OutputKeys into prog
// without shifting prog's existing key indices so SlotInput resolves child-only
// keys through the root Program's key table.
func mergeChildKeys(prog, child *Program) error {
	if prog == nil || child == nil {
		return nil
	}
	if len(child.Keys) > 0 {
		existing := make(map[string]struct{}, len(prog.Keys))
		for _, k := range prog.Keys {
			existing[k] = struct{}{}
		}
		toAdd := make([]string, 0, len(child.Keys))
		for _, k := range child.Keys {
			if _, ok := existing[k]; ok {
				continue
			}
			existing[k] = struct{}{}
			toAdd = append(toAdd, k)
		}
		if len(prog.Keys)+len(toAdd) > math.MaxUint16+1 {
			return fmt.Errorf("key table overflow linking %q into %q: exceeds %d keys", child.Name, prog.Name, math.MaxUint16+1)
		}
		if len(toAdd) > 0 {
			baseIdx := len(prog.Keys)
			prog.Keys = append(prog.Keys, toAdd...)
			if prog.keyIndex == nil {
				prog.keyIndex = make(map[string]uint16, len(prog.Keys))
				for i, k := range prog.Keys {
					prog.keyIndex[k] = uint16(i)
				}
			} else {
				for i, k := range toAdd {
					prog.keyIndex[k] = uint16(baseIdx + i)
				}
			}
		}
	}
	prog.InputKeys = mergeSortedUnique(prog.InputKeys, child.InputKeys)
	prog.OutputKeys = mergeSortedUnique(prog.OutputKeys, child.OutputKeys)
	return nil
}

func mergeSortedUnique(dst, src []string) []string {
	if len(src) == 0 {
		return dst
	}
	seen := make(map[string]struct{}, len(dst)+len(src))
	for _, k := range dst {
		seen[k] = struct{}{}
	}
	added := false
	for _, k := range src {
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			dst = append(dst, k)
			added = true
		}
	}
	if added {
		sort.Strings(dst)
	}
	return dst
}
