// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

// Package inspect provides bounded, deterministic static analysis, tracing,
// disassembly, Grok NFA auditing, and differential oracle execution for
// Platypus Pipeline v1 and Arbiter v2 scripts.
package inspect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/inimpl/guancecloud/input"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

const (
	// DefaultFuel is the default deterministic VM instruction/loop budget.
	DefaultFuel int64 = 100000
	// MaxAllowedFuel is the hard upper bound on caller-requested fuel.
	MaxAllowedFuel int64 = 1000000
	// DefaultMaxStringBytes bounds VM string allocations in sandboxed runs.
	DefaultMaxStringBytes = 1 << 20 // 1 MiB
	// DefaultMaxSteps bounds recorded trace steps in sandboxed runs.
	DefaultMaxSteps = 2000
	// MaxAllowedSteps is the hard upper bound on caller-requested max_steps.
	MaxAllowedSteps = 5000
	// DefaultMaxCallDepth bounds VM recursion depth.
	DefaultMaxCallDepth = 64

	maxOracleInputs      = 64
	defaultScriptName    = "main.p"
	defaultTraceValueCap = 4096
)

var (
	legacyOracleTimeout = 500 * time.Millisecond
	errLegacyTimeout    = errors.New("legacy execution timed out")
)

// Diagnostic represents a syntax or compile-time error with source coordinates.
type Diagnostic struct {
	Line    int    `json:"line"`
	Col     int    `json:"col"`
	Message string `json:"message"`
	Source  string `json:"source"` // "parser" or "compiler"
}

// CheckRequest configures Engine.Check.
type CheckRequest struct {
	Script  string `json:"script"`
	Profile string `json:"profile,omitempty"`
	Wave1   *bool  `json:"wave1,omitempty"`
	Name    string `json:"name,omitempty"`
}

// CheckResult is returned by Engine.Check and Playground POST /api/check.
type CheckResult struct {
	OK               bool                 `json:"ok"`
	Profile          string               `json:"profile"`
	LanguageABI      int                  `json:"language_abi"`
	MinLanguageABI   int                  `json:"min_language_abi"`
	InputKeys        []string             `json:"input_keys,omitempty"`
	OutputKeys       []string             `json:"output_keys,omitempty"`
	Effects          string               `json:"effects"`
	InstructionCount int                  `json:"instruction_count,omitempty"`
	Diagnostics      []Diagnostic         `json:"diagnostics,omitempty"`
	GrokAnalyses     []ScriptGrokAnalysis `json:"grok_analyses,omitempty"`
}

// DisasmRequest configures Engine.Disasm.
type DisasmRequest struct {
	Script     string `json:"script"`
	Profile    string `json:"profile,omitempty"`
	Wave1      *bool  `json:"wave1,omitempty"`
	Debug      bool   `json:"debug,omitempty"`
	IncludeSSA bool   `json:"include_ssa,omitempty"`
	Name       string `json:"name,omitempty"`
}

// DisasmResult compares unoptimized vs optimized bytecode disassembly.
type DisasmResult struct {
	OK                bool         `json:"ok"`
	Profile           string       `json:"profile"`
	LanguageABI       int          `json:"language_abi"`
	MinLanguageABI    int          `json:"min_language_abi"`
	NoOpt             string       `json:"no_opt,omitempty"`
	Opt               string       `json:"opt,omitempty"`
	SSAIR             string       `json:"ssa_ir,omitempty"`
	NoOptInstructions int          `json:"no_opt_instructions"`
	OptInstructions   int          `json:"opt_instructions"`
	SavedInstructions int          `json:"saved_instructions"`
	SavedPct          float64      `json:"saved_pct"`
	Diagnostics       []Diagnostic `json:"diagnostics,omitempty"`
}

// RunTraceRequest configures Engine.RunTrace.
type RunTraceRequest struct {
	Script         string          `json:"script"`
	Input          json.RawMessage `json:"input,omitempty"`
	Profile        string          `json:"profile,omitempty"`
	Wave1          *bool           `json:"wave1,omitempty"`
	Fuel           int64           `json:"fuel,omitempty"`
	MaxSteps       int             `json:"max_steps,omitempty"`
	SnapshotLocals bool            `json:"snapshot_locals,omitempty"`
	IncludeDisasm  bool            `json:"include_disasm,omitempty"`
	IncludeSSA     bool            `json:"include_ssa,omitempty"`
	Name           string          `json:"name,omitempty"`
}

// RunTraceResult contains sandboxed execution output, diff, trace, and optional disassembly.
type RunTraceResult struct {
	OK                bool                 `json:"ok"`
	Profile           string               `json:"profile"`
	LanguageABI       int                  `json:"language_abi"`
	MinLanguageABI    int                  `json:"min_language_abi"`
	InputKeys         []string             `json:"input_keys,omitempty"`
	OutputKeys        []string             `json:"output_keys,omitempty"`
	Effects           string               `json:"effects,omitempty"`
	Output            map[string]any       `json:"output,omitempty"`
	Diff              *FieldDiff           `json:"diff,omitempty"`
	Tags              map[string]string    `json:"tags,omitempty"`
	Measurement       string               `json:"measurement,omitempty"`
	Dropped           bool                 `json:"dropped,omitempty"`
	Stdout            []string             `json:"stdout,omitempty"`
	StdoutTruncated   bool                 `json:"stdout_truncated,omitempty"`
	Triggers          []map[string]any     `json:"triggers,omitempty"`
	TriggersTruncated bool                 `json:"triggers_truncated,omitempty"`
	DurationNS        int64                `json:"duration_ns"`
	FuelLimit         int64                `json:"fuel_limit"`
	FuelUsed          int64                `json:"fuel_used"`
	Trace             *vm.ExecutionTrace   `json:"trace,omitempty"`
	Disasm            *DisasmResult        `json:"disasm,omitempty"`
	SSAIR             string               `json:"ssa_ir,omitempty"`
	GrokAnalyses      []ScriptGrokAnalysis `json:"grok_analyses,omitempty"`
	Diagnostics       []Diagnostic         `json:"diagnostics,omitempty"`
	Error             string               `json:"error,omitempty"`
}

// ListBuiltinsRequest configures Engine.ListBuiltins.
type ListBuiltinsRequest struct {
	Profile string `json:"profile,omitempty"`
	Filter  string `json:"filter,omitempty"`
}

// ListBuiltinsResult holds filtered builtin docs.
type ListBuiltinsResult struct {
	Count    int          `json:"count"`
	Builtins []BuiltinDoc `json:"builtins"`
}

// OracleDiffRequest configures Engine.OracleDiff.
// When NewScript is empty, Engine.OracleDiff compares Legacy AST vs Register VM
// on Script (or OldScript). When NewScript is non-empty, it compares Script/OldScript
// vs NewScript on the Register VM (rule regression diff mode).
type OracleDiffRequest struct {
	Script    string            `json:"script,omitempty"`
	OldScript string            `json:"old_script,omitempty"`
	NewScript string            `json:"new_script,omitempty"`
	Inputs    []json.RawMessage `json:"inputs"`
	Profile   string            `json:"profile,omitempty"`
	Wave1     *bool             `json:"wave1,omitempty"`
	Fuel      int64             `json:"fuel,omitempty"`
}

// OracleCaseResult summarizes one input case in OracleDiffResult.
type OracleCaseResult struct {
	Index            int            `json:"index"`
	Matched          bool           `json:"matched"`
	LeftOutput       map[string]any `json:"left_output,omitempty"`
	RightOutput      map[string]any `json:"right_output,omitempty"`
	LeftError        string         `json:"left_error,omitempty"`
	RightError       string         `json:"right_error,omitempty"`
	Diff             *FieldDiff     `json:"diff,omitempty"`
	MismatchReasons  []string       `json:"mismatch_reasons,omitempty"`
	LeftDurationNS   int64          `json:"left_duration_ns"`
	RightDurationNS  int64          `json:"right_duration_ns"`
	LegacySkipReason string         `json:"legacy_skip_reason,omitempty"`
}

// OracleDiffResult summarizes batch differential execution.
type OracleDiffResult struct {
	OK         bool               `json:"ok"`
	Mode       string             `json:"mode"` // "legacy_vs_vm" or "script_diff"
	Profile    string             `json:"profile"`
	TotalCases int                `json:"total_cases"`
	Matches    int                `json:"matches"`
	Mismatches int                `json:"mismatches"`
	Cases      []OracleCaseResult `json:"cases,omitempty"`
	Error      string             `json:"error,omitempty"`
}

// Engine executes bounded, deterministic Platypus analysis, tracing, disassembly,
// Grok NFA auditing, and differential oracle checks.
type Engine struct {
	opts EngineOptions
}

// NewEngine creates an Engine with defaults populated and bounded from opts.
func NewEngine(opts EngineOptions) *Engine {
	if opts.DefaultFuel <= 0 {
		opts.DefaultFuel = DefaultFuel
	} else if opts.DefaultFuel > MaxAllowedFuel {
		opts.DefaultFuel = MaxAllowedFuel
	}
	if opts.MaxStringBytes <= 0 {
		opts.MaxStringBytes = DefaultMaxStringBytes
	}
	if opts.DefaultMaxSteps <= 0 {
		opts.DefaultMaxSteps = DefaultMaxSteps
	} else if opts.DefaultMaxSteps > MaxAllowedSteps {
		opts.DefaultMaxSteps = MaxAllowedSteps
	}
	return &Engine{opts: opts}
}

func (e *Engine) registryFor(profile vm.EvalProfile) *vm.FunctionRegistry {
	if e.opts.RegistryForProfile != nil {
		return e.opts.RegistryForProfile(profile)
	}
	if e.opts.Registry != nil {
		return e.opts.Registry
	}
	return DefaultRegistryForProfile(profile)
}

func (e *Engine) legacyV1Maps() (map[string]runtime.FuncCall, map[string]runtime.FuncCheck) {
	if e.opts.LegacyV1Call != nil && e.opts.LegacyV1Check != nil {
		return e.opts.LegacyV1Call, e.opts.LegacyV1Check
	}
	return DefaultPipelineV1LegacyMaps()
}

func (e *Engine) legacyV2Funcs() map[string]*runtimev2.Fn {
	if e.opts.LegacyV2Funcs != nil {
		return e.opts.LegacyV2Funcs
	}
	return DefaultArbiterV2LegacyFuncs()
}

func (e *Engine) clampFuel(requested int64) int64 {
	if requested <= 0 {
		requested = e.opts.DefaultFuel
	}
	if requested > MaxAllowedFuel {
		return MaxAllowedFuel
	}
	return requested
}

func (e *Engine) clampMaxSteps(requested int) int {
	if requested <= 0 {
		requested = e.opts.DefaultMaxSteps
	}
	if requested > MaxAllowedSteps {
		return MaxAllowedSteps
	}
	return requested
}

func resolveABI(wave1 *bool, defaultWave1 bool) parser.LanguageABI {
	useWave1 := defaultWave1
	if wave1 != nil {
		useWave1 = *wave1
	}
	if useWave1 {
		return parser.LanguageABIWave1
	}
	return parser.LanguageABILegacy
}

func scriptNameOrDefault(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return defaultScriptName
	}
	return name
}

func diagnosticsFromPlErrors(errs []*errchain.PlError, source string) []Diagnostic {
	if len(errs) == 0 {
		return nil
	}
	out := make([]Diagnostic, 0, len(errs))
	for _, pe := range errs {
		if pe == nil {
			continue
		}
		d := Diagnostic{
			Message: pe.Err,
			Source:  source,
		}
		if len(pe.PosChain) > 0 {
			d.Line = pe.PosChain[0].Ln
			d.Col = pe.PosChain[0].Col
		}
		if d.Message == "" {
			d.Message = pe.Error()
		}
		out = append(out, d)
	}
	return out
}

func diagnosticFromError(err error, source string) Diagnostic {
	var plErr *errchain.PlError
	if errors.As(err, &plErr) && plErr != nil {
		d := Diagnostic{
			Message: plErr.Err,
			Source:  source,
		}
		if len(plErr.PosChain) > 0 {
			d.Line = plErr.PosChain[0].Ln
			d.Col = plErr.PosChain[0].Col
		}
		if d.Message == "" {
			d.Message = plErr.Error()
		}
		return d
	}
	return Diagnostic{
		Message: err.Error(),
		Source:  source,
	}
}

func parseWithDiagnostics(name, src string, abi parser.LanguageABI) (ast.Stmts, parser.LanguageABI, []*errchain.PlError) {
	if abi <= parser.LanguageABILegacy {
		stmts, errs := parser.ParsePipelineRDDiagnostics(name, src)
		return stmts, parser.LanguageABILegacy, errs
	}
	res := parser.ParsePipelineWithOptions(name, src, parser.ParseOptions{LanguageABI: abi})
	return res.Stmts, res.MinLanguageABI, res.Errors
}

// Check parses and compiles a Platypus script, returning diagnostics, ABI
// requirements, input/output keys, effect flags, and static Grok NFA analyses.
func (e *Engine) Check(req CheckRequest) CheckResult {
	prof, err := vm.ParseEvalProfile(req.Profile, vm.ProfilePipelineV1)
	if err != nil {
		return CheckResult{
			OK:          false,
			Diagnostics: []Diagnostic{{Message: err.Error(), Source: "compiler"}},
		}
	}
	abi := resolveABI(req.Wave1, true)
	name := scriptNameOrDefault(req.Name)

	res := CheckResult{
		Profile:        prof.String(),
		LanguageABI:    int(abi),
		MinLanguageABI: int(parser.LanguageABILegacy),
		Effects:        vm.EffectPure.String(),
	}

	stmts, parseMinABI, parseErrs := parseWithDiagnostics(name, req.Script, abi)
	res.MinLanguageABI = int(parseMinABI)
	if len(stmts) > 0 {
		res.GrokAnalyses = ExtractScriptGrokPatterns(stmts)
	}
	if len(parseErrs) > 0 {
		res.Diagnostics = diagnosticsFromPlErrors(parseErrs, "parser")
		return res
	}

	prog, compErr := vm.CompileSource(name, req.Script, vm.CompileOptions{
		Profile:     prof,
		Registry:    e.registryFor(prof),
		LanguageABI: abi,
	})
	if compErr != nil {
		res.Diagnostics = []Diagnostic{diagnosticFromError(compErr, "compiler")}
		return res
	}

	res.OK = true
	res.MinLanguageABI = prog.MinLanguageABI
	res.InputKeys = copyStrings(prog.InputKeys)
	res.OutputKeys = copyStrings(prog.OutputKeys)
	res.Effects = prog.Effects.String()
	res.InstructionCount = len(prog.Code)
	return res
}

// Disasm compiles a script with optimizations disabled and enabled, returning
// both disassembly listings and instruction savings metrics.
func (e *Engine) Disasm(req DisasmRequest) DisasmResult {
	prof, err := vm.ParseEvalProfile(req.Profile, vm.ProfilePipelineV1)
	if err != nil {
		return DisasmResult{
			OK:          false,
			Diagnostics: []Diagnostic{{Message: err.Error(), Source: "compiler"}},
		}
	}
	abi := resolveABI(req.Wave1, true)
	name := scriptNameOrDefault(req.Name)

	res := DisasmResult{
		Profile:     prof.String(),
		LanguageABI: int(abi),
	}

	_, _, parseErrs := parseWithDiagnostics(name, req.Script, abi)
	if len(parseErrs) > 0 {
		res.Diagnostics = diagnosticsFromPlErrors(parseErrs, "parser")
		return res
	}

	reg := e.registryFor(prof)
	noOptProg, err := vm.CompileSource(name, req.Script, vm.CompileOptions{
		Profile:              prof,
		Registry:             reg,
		LanguageABI:          abi,
		DisableOptimizations: true,
		Debug:                req.Debug,
	})
	if err != nil {
		res.Diagnostics = []Diagnostic{diagnosticFromError(err, "compiler")}
		return res
	}
	optOpts := vm.CompileOptions{
		Profile:              prof,
		Registry:             reg,
		LanguageABI:          abi,
		DisableOptimizations: false,
		Debug:                req.Debug,
	}
	var optProg *vm.Program
	var ssaIR string
	if req.IncludeSSA {
		optProg, ssaIR, err = vm.CompileSSA(name, req.Script, optOpts)
	} else {
		optProg, err = vm.CompileSource(name, req.Script, optOpts)
	}
	if err != nil {
		res.Diagnostics = []Diagnostic{diagnosticFromError(err, "compiler")}
		return res
	}

	noOptCount := len(noOptProg.Code)
	optCount := len(optProg.Code)
	saved := noOptCount - optCount
	var pct float64
	if noOptCount > 0 {
		pct = math.Round((float64(saved)/float64(noOptCount))*1000) / 10
	}

	res.OK = true
	res.MinLanguageABI = optProg.MinLanguageABI
	res.NoOpt = noOptProg.Disassemble()
	res.Opt = optProg.Disassemble()
	if req.IncludeSSA {
		res.SSAIR = ssaIR
	}
	res.NoOptInstructions = noOptCount
	res.OptInstructions = optCount
	res.SavedInstructions = saved
	res.SavedPct = pct
	return res
}

// RunTrace executes a script under strict sandbox limits with structured tracing,
// output capture, field diffing, and optional side-by-side disassembly.
func (e *Engine) RunTrace(req RunTraceRequest) RunTraceResult {
	return e.RunTraceContext(context.Background(), req)
}

// RunTraceContext executes a script under strict sandbox limits while respecting
// ctx cancellation (propagated to VM execution signal so canceled requests stop
// burning fuel immediately).
func (e *Engine) RunTraceContext(ctx context.Context, req RunTraceRequest) RunTraceResult {
	if ctx == nil {
		ctx = context.Background()
	}
	prof, err := vm.ParseEvalProfile(req.Profile, vm.ProfilePipelineV1)
	if err != nil {
		return RunTraceResult{
			OK:    false,
			Error: err.Error(),
		}
	}
	abi := resolveABI(req.Wave1, true)
	name := scriptNameOrDefault(req.Name)
	fuelLimit := e.clampFuel(req.Fuel)
	maxSteps := e.clampMaxSteps(req.MaxSteps)

	res := RunTraceResult{
		Profile:     prof.String(),
		LanguageABI: int(abi),
		FuelLimit:   fuelLimit,
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		res.Error = ctxErr.Error()
		return res
	}

	inputMap, inErr := decodeInputJSON(req.Input)
	if inErr != nil {
		res.Error = fmt.Sprintf("invalid input JSON: %v", inErr)
		return res
	}

	stmts, parseMinABI, parseErrs := parseWithDiagnostics(name, req.Script, abi)
	res.MinLanguageABI = int(parseMinABI)
	if len(stmts) > 0 {
		res.GrokAnalyses = ExtractScriptGrokPatterns(stmts)
	}
	if len(parseErrs) > 0 {
		res.Diagnostics = diagnosticsFromPlErrors(parseErrs, "parser")
		res.Error = res.Diagnostics[0].Message
		return res
	}

	reg := e.registryFor(prof)
	prog, compErr := vm.CompileSource(name, req.Script, vm.CompileOptions{
		Profile:     prof,
		Registry:    reg,
		LanguageABI: abi,
		Debug:       true,
	})
	if compErr != nil {
		diag := diagnosticFromError(compErr, "compiler")
		res.Diagnostics = []Diagnostic{diag}
		res.Error = diag.Message
		return res
	}

	res.MinLanguageABI = prog.MinLanguageABI
	res.InputKeys = copyStrings(prog.InputKeys)
	res.OutputKeys = copyStrings(prog.OutputKeys)
	res.Effects = prog.Effects.String()

	if req.IncludeDisasm || req.IncludeSSA {
		dis := e.Disasm(DisasmRequest{
			Script:     req.Script,
			Profile:    req.Profile,
			Wave1:      req.Wave1,
			IncludeSSA: req.IncludeSSA,
			Name:       name,
		})
		if req.IncludeDisasm {
			res.Disasm = &dis
		}
		if req.IncludeSSA {
			res.SSAIR = dis.SSAIR
			if !req.IncludeDisasm && !dis.OK {
				res.Diagnostics = append(res.Diagnostics, dis.Diagnostics...)
			}
		}
	}

	origSnapshot := DeepCopyMap(inputMap)
	trace, runOut, execErr := e.executeVMSandboxed(ctx, prog, prof, inputMap, fuelLimit, maxSteps, req.SnapshotLocals, true)

	res.DurationNS = runOut.durationNS
	res.Output = SanitizeJSONMap(runOut.rawOutput)
	res.Tags = runOut.tags
	res.Measurement = runOut.measurement
	res.Dropped = runOut.dropped
	res.Stdout = runOut.stdout
	res.StdoutTruncated = runOut.stdoutTruncated
	res.Triggers = runOut.triggers
	res.TriggersTruncated = runOut.triggersTruncated
	res.Diff = ComputeFieldDiff(origSnapshot, runOut.rawOutput)
	res.Trace = trace
	res.FuelUsed = computeFuelUsed(fuelLimit, trace, execErr)

	if execErr != nil {
		res.OK = false
		res.Error = execErr.Error()
		return res
	}
	res.OK = true
	return res
}

type contextSignal struct {
	ctx       context.Context
	triggered atomic.Bool
}

func (c *contextSignal) ExitSignal() bool {
	if c == nil || c.ctx == nil {
		return false
	}
	if c.triggered.Load() {
		return true
	}
	if c.ctx.Err() != nil {
		c.triggered.Store(true)
		return true
	}
	return false
}

type runOutput struct {
	rawOutput         map[string]any
	rawFields         map[string]any // fields excluding tags (PipelineV1) or triggers overlay (ArbiterV2)
	tags              map[string]string
	measurement       string
	dropped           bool
	stdout            []string
	stdoutTruncated   bool
	triggers          []map[string]any
	rawTriggers       []map[string]any
	triggersTruncated bool
	durationNS        int64
}

func (e *Engine) executeVMSandboxed(
	ctx context.Context,
	prog *vm.Program,
	prof vm.EvalProfile,
	inputMap map[string]any,
	fuelLimit int64,
	maxSteps int,
	snapshotLocals bool,
	withTrace bool,
) (trace *vm.ExecutionTrace, out runOutput, execErr error) {
	defer func() {
		if r := recover(); r != nil {
			execErr = fmt.Errorf("sandbox panic recovered: %v", r)
		}
	}()

	if ctx != nil && ctx.Err() != nil {
		out.rawOutput = DeepCopyMap(inputMap)
		return nil, out, ctx.Err()
	}

	stdoutRec := &StdoutRecorder{}
	execOpts := vm.ExecOptions{
		Fuel:           fuelLimit,
		MaxCallDepth:   DefaultMaxCallDepth,
		MaxStringBytes: e.opts.MaxStringBytes,
	}
	var ctxSig *contextSignal
	if ctx != nil && ctx.Done() != nil {
		ctxSig = &contextSignal{ctx: ctx}
		execOpts.Signal = ctxSig
		execOpts.SignalV2 = ctxSig
	}

	var pt *input.Point
	var arbiterOut map[string]any
	var trigRec *TriggerRecorder

	if prof == vm.ProfilePipelineV1 {
		pt = newPointFromMap(inputMap)
		execOpts.Input = pt
		execOpts.Private = map[string]any{
			PrivateStdoutKey: stdoutRec,
		}
	} else {
		inCopy := DeepCopyMap(inputMap)
		arbiterOut = DeepCopyMap(inputMap)
		trigRec = &TriggerRecorder{}
		execOpts.Input = &vm.MapInput{Data: inCopy}
		execOpts.PrivateV2 = map[runtimev2.TaskP]any{
			PrivateV2InputKey:    inCopy,
			PrivateV2OutputKey:   arbiterOut,
			PrivateV2TriggersKey: trigRec,
			PrivateV2StdoutKey:   stdoutRec,
		}
	}

	v := vm.Acquire()
	defer vm.Release(v)

	start := time.Now()
	if withTrace {
		traceOpts := vm.TraceOptions{
			MaxSteps:              maxSteps,
			CaptureLocals:         true,
			CaptureLocalsSnapshot: snapshotLocals,
			CaptureBuiltins:       true,
			CaptureTiming:         true,
			MaxValueBytes:         defaultTraceValueCap,
		}
		trace, execErr = v.ExecuteTrace(prog, execOpts, traceOpts)
	} else {
		execErr = v.Execute(prog, execOpts)
	}
	out.durationNS = time.Since(start).Nanoseconds()
	if trace != nil && trace.DurationNS > 0 {
		out.durationNS = trace.DurationNS
	}

	if execErr == nil && ctxSig != nil && (ctxSig.triggered.Load() || ctx.Err() != nil) {
		if ctx.Err() != nil {
			execErr = ctx.Err()
		} else {
			execErr = context.Canceled
		}
	}

	out.stdout = stdoutRec.Lines()
	out.stdoutTruncated = stdoutRec.Truncated()
	if prof == vm.ProfilePipelineV1 {
		out.rawOutput, out.rawFields, out.tags, out.measurement, out.dropped = materializePointRaw(pt)
	} else {
		finalizeArbiterRunOutput(&out, arbiterOut, trigRec)
	}
	return trace, out, execErr
}

func finalizeArbiterRunOutput(out *runOutput, arbiterOut map[string]any, trigRec *TriggerRecorder) {
	out.triggers = trigRec.Entries()
	out.triggersTruncated = trigRec.Truncated()
	out.rawFields = DeepCopyMap(arbiterOut)
	rawTrigs := trigRec.RawEntries()
	out.rawTriggers = rawTrigs
	if len(rawTrigs) > 0 {
		trigAny := make([]any, len(rawTrigs))
		for i, tr := range rawTrigs {
			trigAny[i] = tr
		}
		arbiterOut["triggers"] = trigAny
	}
	out.rawOutput = arbiterOut
}

func computeFuelUsed(fuelLimit int64, trace *vm.ExecutionTrace, execErr error) int64 {
	if fuelLimit <= 0 {
		return 0
	}
	if errors.Is(execErr, vm.ErrFuelExhausted) {
		return fuelLimit
	}
	if trace == nil {
		return 0
	}
	if trace.FuelRemaining != nil {
		used := fuelLimit - *trace.FuelRemaining
		if used < 0 {
			return 0
		}
		if used > fuelLimit {
			return fuelLimit
		}
		return used
	}
	for i := len(trace.Steps) - 1; i >= 0; i-- {
		if trace.Steps[i].FuelRemaining != nil {
			used := fuelLimit - *trace.Steps[i].FuelRemaining
			if used < 0 {
				return 0
			}
			return used
		}
	}
	return 0
}

// ListBuiltins filters and returns available builtin documentation.
func (e *Engine) ListBuiltins(req ListBuiltinsRequest) ListBuiltinsResult {
	docs := e.opts.BuiltinDocs
	if docs == nil {
		docs = DefaultBuiltinDocs()
	}

	profFilter := strings.ToLower(strings.TrimSpace(req.Profile))
	switch profFilter {
	case "pipelinev1", "v1":
		profFilter = "pipeline"
	case "arbiterv2", "v2":
		profFilter = "arbiter"
	}
	textFilter := strings.ToLower(strings.TrimSpace(req.Filter))

	out := make([]BuiltinDoc, 0, len(docs))
	for _, d := range docs {
		if profFilter != "" && d.Profile != "both" && strings.ToLower(d.Profile) != profFilter {
			continue
		}
		if textFilter != "" {
			haystack := strings.ToLower(d.Name + " " + d.Signature + " " + d.Description + " " + d.Category)
			if !strings.Contains(haystack, textFilter) {
				continue
			}
		}
		out = append(out, d)
	}
	return ListBuiltinsResult{
		Count:    len(out),
		Builtins: out,
	}
}

// GrokCheck delegates directly to AnalyzeGrok.
func (e *Engine) GrokCheck(req GrokCheckRequest) GrokAnalysis {
	return AnalyzeGrok(req)
}

// OracleDiff runs a batch of JSON inputs comparing either Legacy AST vs Register VM
// (when NewScript is empty) or old_script vs new_script on the Register VM.
func (e *Engine) OracleDiff(req OracleDiffRequest) OracleDiffResult {
	prof, err := vm.ParseEvalProfile(req.Profile, vm.ProfilePipelineV1)
	if err != nil {
		return OracleDiffResult{OK: false, Error: err.Error()}
	}

	baseScript := req.Script
	if strings.TrimSpace(baseScript) == "" {
		baseScript = req.OldScript
	}
	if strings.TrimSpace(baseScript) == "" {
		return OracleDiffResult{OK: false, Profile: prof.String(), Error: "script (or old_script) is required"}
	}
	if len(req.Inputs) == 0 {
		return OracleDiffResult{OK: false, Profile: prof.String(), Error: "inputs array must contain at least one JSON object"}
	}
	if len(req.Inputs) > maxOracleInputs {
		return OracleDiffResult{
			OK:      false,
			Profile: prof.String(),
			Error:   fmt.Sprintf("too many inputs: %d exceeds limit %d", len(req.Inputs), maxOracleInputs),
		}
	}

	fuelLimit := e.clampFuel(req.Fuel)

	if strings.TrimSpace(req.NewScript) != "" {
		return e.runRuleDiff(prof, baseScript, req.NewScript, req.Inputs, resolveABI(req.Wave1, true), fuelLimit)
	}
	return e.runLegacyVsVMOracle(prof, baseScript, req.Inputs, resolveABI(req.Wave1, false), fuelLimit)
}

func (e *Engine) runRuleDiff(
	prof vm.EvalProfile,
	oldSrc, newSrc string,
	rawInputs []json.RawMessage,
	abi parser.LanguageABI,
	fuelLimit int64,
) OracleDiffResult {
	res := OracleDiffResult{
		Mode:       "script_diff",
		Profile:    prof.String(),
		TotalCases: len(rawInputs),
		Cases:      make([]OracleCaseResult, 0, len(rawInputs)),
	}

	reg := e.registryFor(prof)
	oldProg, err := vm.CompileSource("old.p", oldSrc, vm.CompileOptions{
		Profile:     prof,
		Registry:    reg,
		LanguageABI: abi,
	})
	if err != nil {
		res.Error = fmt.Sprintf("compile old_script: %v", err)
		return res
	}
	newProg, err := vm.CompileSource("new.p", newSrc, vm.CompileOptions{
		Profile:     prof,
		Registry:    reg,
		LanguageABI: abi,
	})
	if err != nil {
		res.Error = fmt.Sprintf("compile new_script: %v", err)
		return res
	}

	for i, rawIn := range rawInputs {
		inMap, decErr := decodeInputJSON(rawIn)
		if decErr != nil {
			res.Error = fmt.Sprintf("inputs[%d]: %v", i, decErr)
			return res
		}
		_, leftOut, leftErr := e.executeVMSandboxed(context.Background(), oldProg, prof, DeepCopyMap(inMap), fuelLimit, 0, false, false)
		_, rightOut, rightErr := e.executeVMSandboxed(context.Background(), newProg, prof, DeepCopyMap(inMap), fuelLimit, 0, false, false)

		c := buildOracleCaseResult(i, leftOut, rightOut, leftErr, rightErr, true)
		if c.Matched {
			res.Matches++
		} else {
			res.Mismatches++
		}
		res.Cases = append(res.Cases, c)
	}
	res.OK = true
	return res
}

func (e *Engine) runLegacyVsVMOracle(
	prof vm.EvalProfile,
	src string,
	rawInputs []json.RawMessage,
	abi parser.LanguageABI,
	fuelLimit int64,
) OracleDiffResult {
	res := OracleDiffResult{
		Mode:       "legacy_vs_vm",
		Profile:    prof.String(),
		TotalCases: len(rawInputs),
		Cases:      make([]OracleCaseResult, 0, len(rawInputs)),
	}

	reg := e.registryFor(prof)
	vmProg, err := vm.CompileSource(defaultScriptName, src, vm.CompileOptions{
		Profile:     prof,
		Registry:    reg,
		LanguageABI: abi,
	})
	if err != nil {
		res.Error = fmt.Sprintf("vm compile error: %v", err)
		return res
	}
	if vmProg.MinLanguageABI > int(parser.LanguageABILegacy) {
		res.Error = "script uses Wave 1 syntax (min_language_abi=2), which is not supported by the Legacy AST interpreter; pass new_script for VM-vs-VM rule diff"
		return res
	}

	var legacyV1 *runtime.Script
	var legacyV2 *runtimev2.Script
	if prof == vm.ProfilePipelineV1 {
		callMap, checkMap := e.legacyV1Maps()
		scripts, errs := engine.ParseScript(map[string]string{defaultScriptName: src}, callMap, checkMap)
		if lErr, has := errs[defaultScriptName]; has && lErr != nil {
			res.Error = fmt.Sprintf("legacy v1 compile error: %v", lErr)
			return res
		}
		legacyV1 = scripts[defaultScriptName]
	} else {
		var lErr error
		legacyV2, lErr = engine.ParseV2(defaultScriptName, src, e.legacyV2Funcs())
		if lErr != nil {
			res.Error = fmt.Sprintf("legacy v2 compile error: %v", lErr)
			return res
		}
	}

	for i, rawIn := range rawInputs {
		inMap, decErr := decodeInputJSON(rawIn)
		if decErr != nil {
			res.Error = fmt.Sprintf("inputs[%d]: %v", i, decErr)
			return res
		}

		// Execute bounded Register VM first so infinite loops are caught safely before invoking Legacy AST.
		_, vmOut, vmErr := e.executeVMSandboxed(context.Background(), vmProg, prof, DeepCopyMap(inMap), fuelLimit, 0, false, false)

		if isSandboxLimitError(vmErr) {
			c := OracleCaseResult{
				Index:            i,
				Matched:          false,
				RightOutput:      SanitizeJSONMap(vmOut.rawOutput),
				RightError:       vmErr.Error(),
				RightDurationNS:  vmOut.durationNS,
				LegacySkipReason: "skipped legacy AST execution because VM hit sandbox resource limit",
			}
			res.Mismatches++
			res.Cases = append(res.Cases, c)
			continue
		}

		legOut, legErr := executeLegacySandboxed(prof, legacyV1, legacyV2, DeepCopyMap(inMap))
		c := buildOracleCaseResult(i, legOut, vmOut, legErr, vmErr, false)
		if c.Matched {
			res.Matches++
		} else {
			res.Mismatches++
		}
		res.Cases = append(res.Cases, c)
	}
	res.OK = true
	return res
}

type deadlineSignal struct {
	deadline  time.Time
	triggered atomic.Bool
}

func (d *deadlineSignal) ExitSignal() bool {
	if time.Now().After(d.deadline) {
		d.triggered.Store(true)
		return true
	}
	return false
}

func isSandboxLimitError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, vm.ErrFuelExhausted) ||
		errors.Is(err, vm.ErrMemoryLimitExceeded) ||
		errors.Is(err, vm.ErrCallDepthExceeded)
}

func executeLegacySandboxed(
	prof vm.EvalProfile,
	v1 *runtime.Script,
	v2 *runtimev2.Script,
	inputMap map[string]any,
) (out runOutput, runErr error) {
	defer func() {
		if r := recover(); r != nil {
			runErr = fmt.Errorf("legacy panic recovered: %v", r)
		}
	}()

	timeout := legacyOracleTimeout
	sig := &deadlineSignal{deadline: time.Now().Add(timeout)}
	stdoutRec := &StdoutRecorder{}
	start := time.Now()

	if prof == vm.ProfilePipelineV1 {
		pt := newPointFromMap(inputMap)
		if plErr := v1.Run(pt, sig, runtime.WithPrivate(map[string]any{
			PrivateStdoutKey: stdoutRec,
		})); plErr != nil {
			runErr = plErr
		}
		out.durationNS = time.Since(start).Nanoseconds()
		if runErr == nil && (sig.triggered.Load() || sig.ExitSignal()) {
			runErr = fmt.Errorf("%w after %s", errLegacyTimeout, timeout)
		}
		out.stdout = stdoutRec.Lines()
		out.stdoutTruncated = stdoutRec.Truncated()
		out.rawOutput, out.rawFields, out.tags, out.measurement, out.dropped = materializePointRaw(pt)
		return out, runErr
	}

	inCopy := DeepCopyMap(inputMap)
	arbiterOut := DeepCopyMap(inputMap)
	trigRec := &TriggerRecorder{}
	if plErr := v2.Run(sig, runtimev2.WithPrivate(map[runtimev2.TaskP]any{
		PrivateV2InputKey:    inCopy,
		PrivateV2OutputKey:   arbiterOut,
		PrivateV2TriggersKey: trigRec,
		PrivateV2StdoutKey:   stdoutRec,
	})); plErr != nil {
		runErr = plErr
	}
	out.durationNS = time.Since(start).Nanoseconds()
	if runErr == nil && (sig.triggered.Load() || sig.ExitSignal()) {
		runErr = fmt.Errorf("%w after %s", errLegacyTimeout, timeout)
	}
	out.stdout = stdoutRec.Lines()
	out.stdoutTruncated = stdoutRec.Truncated()
	finalizeArbiterRunOutput(&out, arbiterOut, trigRec)
	return out, runErr
}

func stringMapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func rawTriggersEqual(a, b []map[string]any) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return rawValuesEqual(a, b)
}

func normalizeRuntimeErrMsg(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	var plErr *errchain.PlError
	if errors.As(err, &plErr) && plErr != nil && strings.TrimSpace(plErr.Err) != "" {
		msg = plErr.Err
	}
	msg = strings.ToLower(strings.TrimSpace(msg))
	msg = strings.ReplaceAll(msg, "unsuppored ", "unsupported ")
	return msg
}

func classifyRuntimeError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, vm.ErrFuelExhausted) {
		return "fuel_exhausted"
	}
	if errors.Is(err, vm.ErrMemoryLimitExceeded) {
		return "memory_limit"
	}
	if errors.Is(err, vm.ErrCallDepthExceeded) {
		return "call_depth"
	}
	if errors.Is(err, errLegacyTimeout) {
		return "timeout"
	}
	msg := normalizeRuntimeErrMsg(err)
	switch {
	case strings.Contains(msg, "fuel exhausted"):
		return "fuel_exhausted"
	case strings.Contains(msg, "memory limit exceeded"):
		return "memory_limit"
	case strings.Contains(msg, "call depth exceeded"):
		return "call_depth"
	case strings.Contains(msg, "timed out"):
		return "timeout"
	case strings.Contains(msg, "division by zero") || strings.Contains(msg, "divided by zero") || strings.Contains(msg, "modulo by zero"):
		return "division_by_zero"
	case strings.Contains(msg, "index out of range"):
		return "index_out_of_range"
	case strings.Contains(msg, "unsupported operand"):
		return "unsupported_operand"
	case strings.Contains(msg, "key not found"):
		return "key_not_found"
	case strings.Contains(msg, "undefined variable") || strings.Contains(msg, "varb not found"):
		return "undefined_variable"
	case strings.Contains(msg, "panic"):
		return "panic"
	default:
		return ""
	}
}

func oracleErrorsMatch(leftErr, rightErr error, strictMsg bool) bool {
	if leftErr == nil && rightErr == nil {
		return true
	}
	if leftErr == nil || rightErr == nil {
		return false
	}
	lMsg := normalizeRuntimeErrMsg(leftErr)
	rMsg := normalizeRuntimeErrMsg(rightErr)
	if lMsg == rMsg {
		return true
	}
	if strictMsg {
		return false
	}
	lCat := classifyRuntimeError(leftErr)
	rCat := classifyRuntimeError(rightErr)
	return lCat != "" && lCat == rCat
}

func buildOracleCaseResult(
	idx int,
	left, right runOutput,
	leftErr, rightErr error,
	strictErrMsg bool,
) OracleCaseResult {
	diff := ComputeFieldDiff(left.rawOutput, right.rawOutput)

	c := OracleCaseResult{
		Index:           idx,
		LeftOutput:      SanitizeJSONMap(left.rawOutput),
		RightOutput:     SanitizeJSONMap(right.rawOutput),
		LeftDurationNS:  left.durationNS,
		RightDurationNS: right.durationNS,
	}
	if leftErr != nil {
		c.LeftError = leftErr.Error()
	}
	if rightErr != nil {
		c.RightError = rightErr.Error()
	}
	if !diff.IsEmpty() {
		c.Diff = diff
	}

	var reasons []string
	if !diff.IsEmpty() {
		reasons = append(reasons, "output diff")
	}
	if left.rawFields != nil || right.rawFields != nil {
		if !ComputeFieldDiff(left.rawFields, right.rawFields).IsEmpty() {
			reasons = append(reasons, "fields mismatch")
		}
	}
	if !stringMapsEqual(left.tags, right.tags) {
		reasons = append(reasons, "tags mismatch")
	}
	if left.measurement != right.measurement {
		reasons = append(reasons, fmt.Sprintf("measurement mismatch: %q vs %q", left.measurement, right.measurement))
	}
	if left.dropped != right.dropped {
		reasons = append(reasons, fmt.Sprintf("drop mismatch: %v vs %v", left.dropped, right.dropped))
	}
	if !stringSlicesEqual(left.stdout, right.stdout) {
		reasons = append(reasons, "stdout mismatch")
	} else if left.stdoutTruncated || right.stdoutTruncated {
		if left.stdoutTruncated != right.stdoutTruncated {
			reasons = append(reasons, fmt.Sprintf("stdout truncation mismatch: %v vs %v", left.stdoutTruncated, right.stdoutTruncated))
		} else {
			reasons = append(reasons, "stdout truncated on both sides (equivalence unproven)")
		}
	}
	if !rawTriggersEqual(left.rawTriggers, right.rawTriggers) {
		reasons = append(reasons, "triggers mismatch")
	} else if left.triggersTruncated || right.triggersTruncated {
		if left.triggersTruncated != right.triggersTruncated {
			reasons = append(reasons, fmt.Sprintf("triggers truncation mismatch: %v vs %v", left.triggersTruncated, right.triggersTruncated))
		} else {
			reasons = append(reasons, "triggers truncated on both sides (equivalence unproven)")
		}
	}
	if !oracleErrorsMatch(leftErr, rightErr, strictErrMsg) {
		reasons = append(reasons, "error mismatch")
	}

	c.Matched = len(reasons) == 0
	if len(reasons) > 0 {
		c.MismatchReasons = reasons
	}
	return c
}

func decodeInputJSON(raw json.RawMessage) (map[string]any, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return map[string]any{}, nil
	}
	// Support string-encoded JSON payloads for ergonomic CLI and API calls.
	if strings.HasPrefix(trimmed, "\"") {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		if strings.TrimSpace(s) == "" {
			return map[string]any{}, nil
		}
		return vm.DecodeJSONMap([]byte(s))
	}
	return vm.DecodeJSONMap(raw)
}

func newPointFromMap(m map[string]any) *input.Point {
	fields := DeepCopyMap(m)
	pt := input.InitPt(&input.Point{}, "", nil, fields, time.Now())
	for k, v := range fields {
		if _, exists := pt.Meta[k]; !exists {
			val, dt := ast.DectDataType(v)
			fields[k] = val
			pt.Meta[k] = input.GetMeta(dt, input.PtField)
		}
	}
	return pt
}

func materializePointRaw(pt *input.Point) (map[string]any, map[string]any, map[string]string, string, bool) {
	if pt == nil {
		return map[string]any{}, map[string]any{}, nil, "", false
	}
	fields := make(map[string]any, len(pt.Fields))
	out := make(map[string]any, len(pt.Fields)+len(pt.Tags))
	for k, v := range pt.Fields {
		fields[k] = v
		out[k] = v
	}
	var tags map[string]string
	if len(pt.Tags) > 0 {
		tags = make(map[string]string, len(pt.Tags))
		for k, v := range pt.Tags {
			tags[k] = v
			out[k] = v
		}
	}
	return out, fields, tags, pt.Measurement, pt.Drop
}

func copyStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	cp := make([]string, len(in))
	copy(cp, in)
	sort.Strings(cp)
	return cp
}
