// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"errors"
	"fmt"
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

	for name, prog := range compiled {
		state := bundleLinkState{
			rootName:  name,
			rootPos:   token.InvalidLnColPos,
			compiled:  compiled,
			parseErrs: parseErrs,
			linked:    linked,
		}
		sPath := newBundleSearchPath()
		if err := linkBundleDFS(name, prog, sPath, &state); err != nil {
			retErrs[name] = err
		} else {
			linked[name] = prog
		}
	}

	return linked, retErrs
}

func linkBundleDFS(name string, prog *Program, sPath *bundleSearchPath, state *bundleLinkState) error {
	if _, ok := state.linked[name]; ok {
		return nil
	}

	if err := sPath.push(name); err != nil {
		return errchain.NewErr(state.rootName, state.rootPos, err.Error())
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
			if err, hasErr := state.parseErrs[site.Name]; hasErr {
				var plErr *errchain.PlError
				if errors.As(err, &plErr) {
					return plErr.Copy().ChainAppend(prog.Name, site.Pos)
				}
				return err
			}
			return errchain.NewErr(prog.Name, site.Pos, fmt.Sprintf("script %s not found", site.Name))
		}

		if err := linkBundleDFS(site.Name, childProg, sPath, state); err != nil {
			var plErr *errchain.PlError
			if errors.As(err, &plErr) {
				return plErr.Copy().ChainAppend(prog.Name, site.Pos)
			}
			return err
		}

		if refID, hasID := prog.RefIndex[site.Name]; hasID && int(refID) < len(prog.Refs) {
			prog.Refs[refID] = childProg
		}
		prog.Effects |= childProg.Effects
	}

	state.linked[name] = prog
	sPath.pop()
	return nil
}
