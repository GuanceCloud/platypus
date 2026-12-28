// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package inspect

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/inimpl/guancecloud/funcs"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/spf13/cast"
)

const (
	// PrivateStdoutKey stores *StdoutRecorder in Pipeline v1 ExecOptions.Private.
	PrivateStdoutKey = "platypus_inspect_stdout"

	// PrivateV2InputKey stores the JSON input map in Arbiter v2 ExecOptions.PrivateV2.
	PrivateV2InputKey runtimev2.TaskP = "platypus_inspect_v2_input"
	// PrivateV2OutputKey stores the output map in Arbiter v2 ExecOptions.PrivateV2.
	PrivateV2OutputKey runtimev2.TaskP = "platypus_inspect_v2_output"
	// PrivateV2TriggersKey stores *TriggerRecorder in Arbiter v2 ExecOptions.PrivateV2.
	PrivateV2TriggersKey runtimev2.TaskP = "platypus_inspect_v2_triggers"
	// PrivateV2StdoutKey stores *StdoutRecorder in Arbiter v2 ExecOptions.PrivateV2.
	PrivateV2StdoutKey runtimev2.TaskP = "platypus_inspect_v2_stdout"

	maxCapturedStdoutLines = 64
	maxCapturedStdoutBytes = 16 << 10
	maxCapturedTriggers    = 64
)

// BuiltinDoc describes a Platypus builtin function for CLI, Playground, and tool discovery.
type BuiltinDoc struct {
	Name        string `json:"name"`
	Profile     string `json:"profile"`
	Signature   string `json:"signature"`
	Description string `json:"description"`
	Effects     string `json:"effects,omitempty"`
	Category    string `json:"category,omitempty"`
}

// EngineOptions configures a sandboxed inspection Engine.
// Downstream hosts (such as GuanceCloud/pipeline-go) can inject full Pipeline/Arbiter
// registries and BuiltinDocs without modifying pkg/inspect.
type EngineOptions struct {
	// Registry overrides the VM registry for all profiles when RegistryForProfile is nil.
	Registry *vm.FunctionRegistry
	// RegistryForProfile resolves a VM FunctionRegistry for a given EvalProfile.
	// When nil and Registry is nil, DefaultRegistryForProfile is used.
	RegistryForProfile func(vm.EvalProfile) *vm.FunctionRegistry
	// BuiltinDocs provides documentation metadata for Engine.ListBuiltins.
	// When nil, DefaultBuiltinDocs() is used.
	BuiltinDocs []BuiltinDoc
	// LegacyV1Call / LegacyV1Check optionally override Pipeline v1 legacy oracle maps.
	LegacyV1Call  map[string]runtime.FuncCall
	LegacyV1Check map[string]runtime.FuncCheck
	// LegacyV2Funcs optionally override Arbiter v2 legacy oracle functions.
	LegacyV2Funcs map[string]*runtimev2.Fn
	// DefaultFuel bounds VM execution fuel (<=0 defaults to DefaultFuel).
	DefaultFuel int64
	// MaxStringBytes bounds VM string allocations (<=0 defaults to DefaultMaxStringBytes).
	MaxStringBytes int
	// DefaultMaxSteps bounds ExecutionTrace steps (<=0 defaults to DefaultMaxSteps).
	DefaultMaxSteps int
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// StdoutRecorder captures bounded sandboxed printf output without touching os.Stdout.
type StdoutRecorder struct {
	mu         sync.Mutex
	lines      []string
	totalBytes int
	truncated  bool
}

// WriteLine appends one line if within safety bounds, truncating safely on UTF-8
// rune boundaries and marking Truncated() when any output is dropped or clipped.
func (s *StdoutRecorder) WriteLine(line string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.lines) >= maxCapturedStdoutLines || s.totalBytes >= maxCapturedStdoutBytes {
		s.truncated = true
		return
	}
	rem := maxCapturedStdoutBytes - s.totalBytes
	if len(line) > rem {
		s.truncated = true
		line = truncateUTF8(line, rem)
		if line == "" {
			return
		}
	}
	s.lines = append(s.lines, line)
	s.totalBytes += len(line)
}

// Truncated reports whether any captured stdout line was dropped or truncated.
func (s *StdoutRecorder) Truncated() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.truncated
}

// Lines returns a copy of captured lines.
func (s *StdoutRecorder) Lines() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.lines) == 0 {
		return nil
	}
	cp := make([]string, len(s.lines))
	copy(cp, s.lines)
	return cp
}

// TriggerRecorder captures Arbiter trigger() calls safely during sandboxed runs.
type TriggerRecorder struct {
	mu        sync.Mutex
	entries   []map[string]any
	truncated bool
}

// Add appends one deep-copied trigger entry up to maxCapturedTriggers.
func (t *TriggerRecorder) Add(entry map[string]any) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.entries) >= maxCapturedTriggers {
		t.truncated = true
		return
	}
	t.entries = append(t.entries, DeepCopyMap(entry))
}

// Truncated reports whether any trigger entry was dropped due to the capture cap.
func (t *TriggerRecorder) Truncated() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.truncated
}

// Entries returns JSON-safe sanitized copies of captured triggers.
func (t *TriggerRecorder) Entries() []map[string]any {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.entries) == 0 {
		return nil
	}
	cp := make([]map[string]any, len(t.entries))
	for i, e := range t.entries {
		cp[i] = SanitizeJSONMap(e)
	}
	return cp
}

// RawEntries returns deep copies of captured triggers preserving raw values
// (NaN/Inf, >2,048 items, >16 nesting) for lossless diffing.
func (t *TriggerRecorder) RawEntries() []map[string]any {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.entries) == 0 {
		return nil
	}
	cp := make([]map[string]any, len(t.entries))
	for i, e := range t.entries {
		cp[i] = DeepCopyMap(e)
	}
	return cp
}

var (
	defaultV1RegistryOnce sync.Once
	defaultV1Registry     *vm.FunctionRegistry

	defaultV2RegistryOnce sync.Once
	defaultV2Registry     *vm.FunctionRegistry
)

// DefaultRegistryForProfile returns a concurrency-safe, sandboxed VM FunctionRegistry
// for Pipeline v1 (GuanceCloud funcs with sandboxed printf) or Arbiter v2.
func DefaultRegistryForProfile(profile vm.EvalProfile) *vm.FunctionRegistry {
	if profile == vm.ProfileArbiterV2 {
		defaultV2RegistryOnce.Do(func() {
			defaultV2Registry = buildDefaultArbiterV2Registry()
		})
		return defaultV2Registry
	}
	defaultV1RegistryOnce.Do(func() {
		defaultV1Registry = buildDefaultPipelineV1Registry()
	})
	return defaultV1Registry
}

// DefaultPipelineV1LegacyMaps returns Pipeline v1 FuncCall and FuncCheck maps
// with printf sandboxed so it never writes to process stdout.
func DefaultPipelineV1LegacyMaps() (map[string]runtime.FuncCall, map[string]runtime.FuncCheck) {
	callMap := make(map[string]runtime.FuncCall, len(funcs.FuncsMap))
	checkMap := make(map[string]runtime.FuncCheck, len(funcs.FuncsCheckMap))
	for k, v := range funcs.FuncsMap {
		callMap[k] = v
	}
	for k, v := range funcs.FuncsCheckMap {
		checkMap[k] = v
	}
	callMap["printf"] = sandboxedPrintfV1
	return callMap, checkMap
}

func pipelineV1Effects(name string) vm.EffectFlags {
	switch name {
	case "len", "load_json", "sql_cover", "add_pattern", "exit":
		return vm.EffectPure
	case "get_key", "printf":
		return vm.EffectReadPoint
	default:
		return vm.EffectReadPoint | vm.EffectWritePoint
	}
}

func staticKeyNameFromNode(node *ast.Node) (string, bool) {
	if node == nil {
		return "", false
	}
	switch node.NodeType {
	case ast.TypeIdentifier:
		return node.Identifier().Name, true
	case ast.TypeAttrExpr:
		return node.AttrExpr().String(), true
	case ast.TypeStringLiteral:
		return node.StringLiteral().Val, true
	default:
		return "", false
	}
}

func recordPipelineV1OutputKeys(ctx *vm.CompileContext, name string, expr *ast.CallExpr) {
	if ctx == nil || expr == nil {
		return
	}
	recordArg := func(idx int) {
		if idx < 0 || idx >= len(expr.Param) {
			return
		}
		if k, ok := staticKeyNameFromNode(expr.Param[idx]); ok {
			ctx.RecordOutputKey(k)
		}
	}
	switch name {
	case "add_key", "set_tag", "strfmt", "rename", "cast", "replace",
		"trim", "uppercase", "lowercase", "url_decode", "datetime",
		"cover", "nullif", "group_between", "group_in", "parse_duration",
		"parse_int", "geoip", "user_agent", "cidr", "kv_split", "json_all":
		recordArg(0)
	case "json":
		if len(expr.Param) >= 3 {
			recordArg(2)
		} else if len(expr.Param) >= 2 {
			recordArg(1)
		}
	case "xml":
		recordArg(2)
	case "grok":
		if expr.Grok != nil {
			for _, capture := range expr.Grok.MatchNames() {
				if capture != "" {
					ctx.RecordOutputKey(capture)
				}
			}
		}
	}
}

func buildDefaultPipelineV1Registry() *vm.FunctionRegistry {
	callMap, checkMap := DefaultPipelineV1LegacyMaps()
	names := make([]string, 0, len(callMap))
	for name := range callMap {
		names = append(names, name)
	}
	sort.Strings(names)

	b := vm.NewRegistryBuilder()
	for _, name := range names {
		fnName := name
		spec := vm.NewLegacyV1FunctionSpec(fnName, checkMap[fnName], callMap[fnName], pipelineV1Effects(fnName))
		origCheck := spec.Check
		spec.Check = func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			constData, err := origCheck(ctx, expr)
			if err != nil {
				return nil, err
			}
			recordPipelineV1OutputKeys(ctx, fnName, expr)
			return constData, nil
		}
		b.MustRegister(&spec)
	}
	return b.Build()
}

func sandboxedPrintfV1(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if funcExpr == nil {
		return runtime.NewRunError(ctx, "function `printf' requires at least one argument", token.InvalidLnColPos)
	}
	if len(funcExpr.Param) < 1 {
		return runtime.NewRunError(ctx, "function `printf' requires at least one argument", funcExpr.NamePos)
	}
	fmtVal, fmtType, err := runtime.RunStmt(ctx, funcExpr.Param[0])
	if err != nil {
		return err
	}
	if fmtType != ast.String {
		return nil
	}
	fmtStr := cast.ToString(fmtVal)
	if fmtStr == "" {
		return nil
	}
	args := make([]any, 0, len(funcExpr.Param)-1)
	for i := 1; i < len(funcExpr.Param); i++ {
		v, _, runErr := runtime.RunStmt(ctx, funcExpr.Param[i])
		if runErr != nil {
			return runErr
		}
		args = append(args, v)
	}
	if rec, ok := ctx.PValue(PrivateStdoutKey); ok {
		if sr, okSR := rec.(*StdoutRecorder); okSR {
			sr.WriteLine(fmt.Sprintf(fmtStr, args...))
		}
	}
	return nil
}

// DefaultArbiterV2LegacyFuncs builds the standalone sandboxed Arbiter v2 builtin set.
// These same *runtimev2.Fn entries power both the Register VM and Legacy AST oracle.
func DefaultArbiterV2LegacyFuncs() map[string]*runtimev2.Fn {
	out := make(map[string]*runtimev2.Fn, 16)
	for _, fn := range defaultArbiterV2FnList() {
		out[fn.Desc.Name] = fn
	}
	return out
}

func arbiterV2Effects(name string) vm.EffectFlags {
	switch name {
	case "exec_context", "input":
		return vm.EffectReadPoint
	case "emit":
		return vm.EffectWritePoint
	case "trigger":
		return vm.EffectTrigger
	default:
		return vm.EffectPure
	}
}

func buildDefaultArbiterV2Registry() *vm.FunctionRegistry {
	fns := DefaultArbiterV2LegacyFuncs()
	names := make([]string, 0, len(fns))
	for name := range fns {
		names = append(names, name)
	}
	sort.Strings(names)

	b := vm.NewRegistryBuilder()
	for _, name := range names {
		if name == "len" {
			b.MustRegister(vm.PureLenBuiltinSpec())
			continue
		}
		fnName := name
		spec := vm.NewLegacyV2FnSpec(fnName, fns[fnName], arbiterV2Effects(fnName))
		if fnName == "emit" && spec.Check != nil {
			origCheck := spec.Check
			spec.Check = func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
				constData, err := origCheck(ctx, expr)
				if err != nil {
					return nil, err
				}
				var keyNode *ast.Node
				if expr != nil {
					if len(expr.ParamNormalized) >= 1 && expr.ParamNormalized[0] != nil {
						keyNode = expr.ParamNormalized[0]
					} else if len(expr.Param) >= 1 {
						keyNode = expr.Param[0]
					}
				}
				if keyNode != nil && keyNode.NodeType == ast.TypeStringLiteral {
					ctx.RecordOutputKey(keyNode.StringLiteral().Val)
				}
				return constData, nil
			}
		}
		b.MustRegister(&spec)
	}
	return b.Build()
}

func makeV2Fn(
	desc runtimev2.FnDesc,
	call func(ctx *runtimev2.Task, expr *ast.CallExpr, params []*runtimev2.Param) *errchain.PlError,
) *runtimev2.Fn {
	params := desc.Params
	return &runtimev2.Fn{
		Desc: desc,
		CallCheck: func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
			return runtimev2.CheckPassParam(ctx, expr, params)
		},
		Call: func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
			return call(ctx, expr, params)
		},
	}
}

func defaultArbiterV2FnList() []*runtimev2.Fn {
	return []*runtimev2.Fn{
		makeV2Fn(runtimev2.FnDesc{
			Name: "len",
			Desc: "Return length of a string, list, or map.",
			Params: []*runtimev2.Param{
				{Name: "val", Desc: "String, list, or map value.", Typs: []ast.DType{ast.String, ast.List, ast.Map}},
			},
			Returns: []*runtimev2.Param{{Desc: "Length.", Typs: []ast.DType{ast.Int}}},
		}, func(ctx *runtimev2.Task, expr *ast.CallExpr, params []*runtimev2.Param) *errchain.PlError {
			v, err := runtimev2.GetParam(ctx, expr, params, 0)
			if err != nil {
				return err
			}
			var n int64
			switch x := v.(type) {
			case string:
				n = int64(len(x))
			case []any:
				n = int64(len(x))
			case map[string]any:
				n = int64(len(x))
			default:
				return runtimev2.NewRunError(ctx, fmt.Sprintf("len() unsupported type: %T", v), expr.NamePos)
			}
			ctx.Regs.ReturnAppend(runtimev2.V{V: n, T: ast.Int})
			return nil
		}),

		makeV2Fn(runtimev2.FnDesc{
			Name:    "exec_context",
			Desc:    "Return a copy of the JSON input payload map for the current Arbiter run.",
			Params:  []*runtimev2.Param{},
			Returns: []*runtimev2.Param{{Desc: "Input context map.", Typs: []ast.DType{ast.Map}}},
		}, func(ctx *runtimev2.Task, expr *ast.CallExpr, params []*runtimev2.Param) *errchain.PlError {
			inMap := map[string]any{}
			if raw, ok := ctx.PValue(PrivateV2InputKey); ok {
				if m, okM := raw.(map[string]any); okM {
					inMap = DeepCopyMap(m)
				}
			}
			ctx.Regs.ReturnAppend(runtimev2.V{V: inMap, T: ast.Map})
			return nil
		}),

		makeV2Fn(runtimev2.FnDesc{
			Name: "input",
			Desc: "Read a top-level field from the JSON input payload with an optional default.",
			Params: []*runtimev2.Param{
				{Name: "key", Desc: "Input key name.", Typs: []ast.DType{ast.String}},
				{Name: "default_val", Desc: "Fallback value when key is absent.", Val: func() any { return nil }},
			},
			Returns: []*runtimev2.Param{{Desc: "Field value or default."}},
		}, func(ctx *runtimev2.Task, expr *ast.CallExpr, params []*runtimev2.Param) *errchain.PlError {
			key, err := runtimev2.GetParamString(ctx, expr, params, 0)
			if err != nil {
				return err
			}
			defVal, err := runtimev2.GetParam(ctx, expr, params, 1)
			if err != nil {
				return err
			}
			if raw, ok := ctx.PValue(PrivateV2InputKey); ok {
				if m, okM := raw.(map[string]any); okM {
					if v, exists := m[key]; exists {
						nv, dt := ast.DectDataType(DeepCopyValue(v))
						ctx.Regs.ReturnAppend(runtimev2.V{V: nv, T: dt})
						return nil
					}
				}
			}
			nv, dt := ast.DectDataType(defVal)
			ctx.Regs.ReturnAppend(runtimev2.V{V: nv, T: dt})
			return nil
		}),

		makeV2Fn(runtimev2.FnDesc{
			Name: "emit",
			Desc: "Write a key-value field to the Arbiter output map.",
			Params: []*runtimev2.Param{
				{Name: "key", Desc: "Output field name.", Typs: []ast.DType{ast.String}},
				{Name: "val", Desc: "Output value."},
			},
		}, func(ctx *runtimev2.Task, expr *ast.CallExpr, params []*runtimev2.Param) *errchain.PlError {
			key, err := runtimev2.GetParamString(ctx, expr, params, 0)
			if err != nil {
				return err
			}
			val, err := runtimev2.GetParam(ctx, expr, params, 1)
			if err != nil {
				return err
			}
			if raw, ok := ctx.PValue(PrivateV2OutputKey); ok {
				if outMap, okM := raw.(map[string]any); okM {
					outMap[key] = DeepCopyValue(val)
				}
			}
			return nil
		}),

		makeV2Fn(runtimev2.FnDesc{
			Name: "trigger",
			Desc: "Record a security or alerting trigger event with severity status and metadata.",
			Params: []*runtimev2.Param{
				{Name: "result", Desc: "Detection result value.", Typs: []ast.DType{ast.Int, ast.Float, ast.Bool, ast.String}},
				{Name: "status", Desc: "Severity: critical, high, medium, low, info.", Typs: []ast.DType{ast.String}, Val: func() any { return "info" }},
				{Name: "dimension_tags", Desc: "Dimension tags map.", Typs: []ast.DType{ast.Map}, Val: func() any { return map[string]any{} }},
				{Name: "related_data", Desc: "Related metadata map.", Typs: []ast.DType{ast.Map}, Val: func() any { return map[string]any{} }},
				{Name: "check_workspace_uuid", Desc: "Optional workspace UUID.", Typs: []ast.DType{ast.String}, Val: func() any { return "" }},
			},
		}, func(ctx *runtimev2.Task, expr *ast.CallExpr, params []*runtimev2.Param) *errchain.PlError {
			result, err := runtimev2.GetParam(ctx, expr, params, 0)
			if err != nil {
				return err
			}
			status, err := runtimev2.GetParamString(ctx, expr, params, 1)
			if err != nil {
				return err
			}
			dimTags, err := runtimev2.GetParamMap(ctx, expr, params, 2)
			if err != nil {
				return err
			}
			relData, err := runtimev2.GetParamMap(ctx, expr, params, 3)
			if err != nil {
				return err
			}
			wsUUID, err := runtimev2.GetParamString(ctx, expr, params, 4)
			if err != nil {
				return err
			}
			entry := map[string]any{
				"result":         DeepCopyValue(result),
				"status":         status,
				"dimension_tags": DeepCopyMap(dimTags),
				"related_data":   DeepCopyMap(relData),
			}
			if wsUUID != "" {
				entry["check_workspace_uuid"] = wsUUID
			}
			if raw, ok := ctx.PValue(PrivateV2TriggersKey); ok {
				if rec, okR := raw.(*TriggerRecorder); okR {
					rec.Add(entry)
				}
			}
			return nil
		}),

		makeV2Fn(runtimev2.FnDesc{
			Name: "str_fmt",
			Desc: "Format a string using printf-style verbs.",
			Params: []*runtimev2.Param{
				{Name: "fmt", Desc: "Format template.", Typs: []ast.DType{ast.String}},
				{Name: "args", Desc: "Format arguments.", Variable: true},
			},
			Returns: []*runtimev2.Param{{Desc: "Formatted string.", Typs: []ast.DType{ast.String}}},
		}, func(ctx *runtimev2.Task, expr *ast.CallExpr, params []*runtimev2.Param) *errchain.PlError {
			fmtStr, err := runtimev2.GetParamString(ctx, expr, params, 0)
			if err != nil {
				return err
			}
			var args []any
			rawArgs, err := runtimev2.GetParam(ctx, expr, params, 1)
			if err != nil {
				return err
			}
			if list, ok := rawArgs.([]any); ok {
				args = list
			}
			ctx.Regs.ReturnAppend(runtimev2.V{V: fmt.Sprintf(fmtStr, args...), T: ast.String})
			return nil
		}),

		makeV2Fn(runtimev2.FnDesc{
			Name: "str_join",
			Desc: "Join a list of strings with a separator.",
			Params: []*runtimev2.Param{
				{Name: "li", Desc: "List of values.", Typs: []ast.DType{ast.List}},
				{Name: "sep", Desc: "Separator string.", Typs: []ast.DType{ast.String}},
			},
			Returns: []*runtimev2.Param{{Desc: "Joined string.", Typs: []ast.DType{ast.String}}},
		}, func(ctx *runtimev2.Task, expr *ast.CallExpr, params []*runtimev2.Param) *errchain.PlError {
			li, err := runtimev2.GetParamList(ctx, expr, params, 0)
			if err != nil {
				return err
			}
			sep, err := runtimev2.GetParamString(ctx, expr, params, 1)
			if err != nil {
				return err
			}
			parts := make([]string, len(li))
			for i, elem := range li {
				parts[i] = cast.ToString(elem)
			}
			ctx.Regs.ReturnAppend(runtimev2.V{V: strings.Join(parts, sep), T: ast.String})
			return nil
		}),

		makeV2Fn(runtimev2.FnDesc{
			Name: "str_split",
			Desc: "Split a string by separator into a list.",
			Params: []*runtimev2.Param{
				{Name: "s", Desc: "Input string.", Typs: []ast.DType{ast.String}},
				{Name: "sep", Desc: "Separator string.", Typs: []ast.DType{ast.String}},
			},
			Returns: []*runtimev2.Param{{Desc: "List of substrings.", Typs: []ast.DType{ast.List}}},
		}, func(ctx *runtimev2.Task, expr *ast.CallExpr, params []*runtimev2.Param) *errchain.PlError {
			s, err := runtimev2.GetParamString(ctx, expr, params, 0)
			if err != nil {
				return err
			}
			sep, err := runtimev2.GetParamString(ctx, expr, params, 1)
			if err != nil {
				return err
			}
			parts := strings.Split(s, sep)
			out := make([]any, len(parts))
			for i, p := range parts {
				out[i] = p
			}
			ctx.Regs.ReturnAppend(runtimev2.V{V: out, T: ast.List})
			return nil
		}),

		makeV2Fn(runtimev2.FnDesc{
			Name: "lowercase",
			Desc: "Convert a string to lowercase.",
			Params: []*runtimev2.Param{
				{Name: "val", Desc: "Input string.", Typs: []ast.DType{ast.String}},
			},
			Returns: []*runtimev2.Param{{Desc: "Lowercased string.", Typs: []ast.DType{ast.String}}},
		}, func(ctx *runtimev2.Task, expr *ast.CallExpr, params []*runtimev2.Param) *errchain.PlError {
			s, err := runtimev2.GetParamString(ctx, expr, params, 0)
			if err != nil {
				return err
			}
			ctx.Regs.ReturnAppend(runtimev2.V{V: strings.ToLower(s), T: ast.String})
			return nil
		}),

		makeV2Fn(runtimev2.FnDesc{
			Name: "uppercase",
			Desc: "Convert a string to uppercase.",
			Params: []*runtimev2.Param{
				{Name: "val", Desc: "Input string.", Typs: []ast.DType{ast.String}},
			},
			Returns: []*runtimev2.Param{{Desc: "Uppercased string.", Typs: []ast.DType{ast.String}}},
		}, func(ctx *runtimev2.Task, expr *ast.CallExpr, params []*runtimev2.Param) *errchain.PlError {
			s, err := runtimev2.GetParamString(ctx, expr, params, 0)
			if err != nil {
				return err
			}
			ctx.Regs.ReturnAppend(runtimev2.V{V: strings.ToUpper(s), T: ast.String})
			return nil
		}),

		makeV2Fn(runtimev2.FnDesc{
			Name: "trim",
			Desc: "Trim leading/trailing whitespace or cutset characters from a string.",
			Params: []*runtimev2.Param{
				{Name: "val", Desc: "Input string.", Typs: []ast.DType{ast.String}},
				{Name: "cutset", Desc: "Optional cutset characters.", Typs: []ast.DType{ast.String}, Val: func() any { return "" }},
			},
			Returns: []*runtimev2.Param{{Desc: "Trimmed string.", Typs: []ast.DType{ast.String}}},
		}, func(ctx *runtimev2.Task, expr *ast.CallExpr, params []*runtimev2.Param) *errchain.PlError {
			s, err := runtimev2.GetParamString(ctx, expr, params, 0)
			if err != nil {
				return err
			}
			cutset, err := runtimev2.GetParamString(ctx, expr, params, 1)
			if err != nil {
				return err
			}
			if cutset == "" {
				s = strings.TrimSpace(s)
			} else {
				s = strings.Trim(s, cutset)
			}
			ctx.Regs.ReturnAppend(runtimev2.V{V: s, T: ast.String})
			return nil
		}),

		makeV2Fn(runtimev2.FnDesc{
			Name: "append",
			Desc: "Append an element to a list and return the updated list.",
			Params: []*runtimev2.Param{
				{Name: "li", Desc: "Target list.", Typs: []ast.DType{ast.List}},
				{Name: "elem", Desc: "Element to append."},
			},
			Returns: []*runtimev2.Param{{Desc: "Updated list.", Typs: []ast.DType{ast.List}}},
		}, func(ctx *runtimev2.Task, expr *ast.CallExpr, params []*runtimev2.Param) *errchain.PlError {
			li, err := runtimev2.GetParamList(ctx, expr, params, 0)
			if err != nil {
				return err
			}
			elem, err := runtimev2.GetParam(ctx, expr, params, 1)
			if err != nil {
				return err
			}
			li = append(li, elem)
			ctx.Regs.ReturnAppend(runtimev2.V{V: li, T: ast.List})
			return nil
		}),

		makeV2Fn(runtimev2.FnDesc{
			Name: "load_json",
			Desc: "Parse a JSON string into a Platypus value.",
			Params: []*runtimev2.Param{
				{Name: "val", Desc: "JSON string.", Typs: []ast.DType{ast.String}},
			},
			Returns: []*runtimev2.Param{{Desc: "Decoded value or nil."}},
		}, func(ctx *runtimev2.Task, expr *ast.CallExpr, params []*runtimev2.Param) *errchain.PlError {
			s, err := runtimev2.GetParamString(ctx, expr, params, 0)
			if err != nil {
				return err
			}
			var decoded any
			dec := json.NewDecoder(strings.NewReader(s))
			dec.UseNumber()
			if decErr := dec.Decode(&decoded); decErr != nil {
				ctx.Regs.ReturnAppend(runtimev2.V{V: nil, T: ast.Nil})
				return nil
			}
			norm := normalizeDecodedNumber(decoded)
			nv, dt := ast.DectDataType(norm)
			ctx.Regs.ReturnAppend(runtimev2.V{V: nv, T: dt})
			return nil
		}),

		makeV2Fn(runtimev2.FnDesc{
			Name: "dump_json",
			Desc: "Serialize a Platypus value to a JSON string.",
			Params: []*runtimev2.Param{
				{Name: "val", Desc: "Value to serialize."},
			},
			Returns: []*runtimev2.Param{{Desc: "JSON string.", Typs: []ast.DType{ast.String}}},
		}, func(ctx *runtimev2.Task, expr *ast.CallExpr, params []*runtimev2.Param) *errchain.PlError {
			v, err := runtimev2.GetParam(ctx, expr, params, 0)
			if err != nil {
				return err
			}
			raw, mErr := json.Marshal(SanitizeValue(v))
			if mErr != nil {
				return runtimev2.NewRunError(ctx, mErr.Error(), expr.NamePos)
			}
			ctx.Regs.ReturnAppend(runtimev2.V{V: string(raw), T: ast.String})
			return nil
		}),

		makeV2Fn(runtimev2.FnDesc{
			Name: "value_type",
			Desc: "Return the Platypus runtime type name of a value.",
			Params: []*runtimev2.Param{
				{Name: "val", Desc: "Input value."},
			},
			Returns: []*runtimev2.Param{{Desc: "Type name string.", Typs: []ast.DType{ast.String}}},
		}, func(ctx *runtimev2.Task, expr *ast.CallExpr, params []*runtimev2.Param) *errchain.PlError {
			v, err := runtimev2.GetParam(ctx, expr, params, 0)
			if err != nil {
				return err
			}
			ctx.Regs.ReturnAppend(runtimev2.V{V: ValueTypeName(v), T: ast.String})
			return nil
		}),

		makeV2Fn(runtimev2.FnDesc{
			Name: "printf",
			Desc: "Format and capture a debug message without writing to process stdout.",
			Params: []*runtimev2.Param{
				{Name: "fmt", Desc: "Format string.", Typs: []ast.DType{ast.String}},
				{Name: "args", Desc: "Format arguments.", Variable: true},
			},
		}, func(ctx *runtimev2.Task, expr *ast.CallExpr, params []*runtimev2.Param) *errchain.PlError {
			fmtStr, err := runtimev2.GetParamString(ctx, expr, params, 0)
			if err != nil {
				return err
			}
			rawArgs, err := runtimev2.GetParam(ctx, expr, params, 1)
			if err != nil {
				return err
			}
			var args []any
			if list, ok := rawArgs.([]any); ok {
				args = list
			}
			if rec, ok := ctx.PValue(PrivateV2StdoutKey); ok {
				if sr, okSR := rec.(*StdoutRecorder); okSR {
					sr.WriteLine(fmt.Sprintf(fmtStr, args...))
				}
			}
			return nil
		}),

		makeV2Fn(runtimev2.FnDesc{
			Name:   "exit",
			Desc:   "Terminate script execution immediately.",
			Params: []*runtimev2.Param{},
		}, func(ctx *runtimev2.Task, expr *ast.CallExpr, params []*runtimev2.Param) *errchain.PlError {
			ctx.SetExit()
			return nil
		}),
	}
}

func normalizeDecodedNumber(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x.String()
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = normalizeDecodedNumber(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = normalizeDecodedNumber(val)
		}
		return out
	default:
		return v
	}
}

// DefaultBuiltinDocs returns curated metadata for standalone Pipeline v1 and
// Arbiter v2 builtins. Downstream hosts may supply their own slice via EngineOptions.
func DefaultBuiltinDocs() []BuiltinDoc {
	docs := []BuiltinDoc{
		{Name: "add_key", Profile: "pipeline", Signature: "add_key(key, value?)", Description: "Add or update a field on the output point.", Effects: "read_point|write_point", Category: "point"},
		{Name: "add_pattern", Profile: "pipeline", Signature: "add_pattern(name: str, pattern: str)", Description: "Define a lexically scoped custom Grok pattern.", Effects: "pure", Category: "grok"},
		{Name: "cast", Profile: "pipeline", Signature: "cast(key, dst_type: str)", Description: "Convert a point field to int, float, bool, or str.", Effects: "read_point|write_point", Category: "convert"},
		{Name: "datetime", Profile: "pipeline", Signature: "datetime(key, precision: str, fmt: str)", Description: "Format a Unix timestamp field into a date string.", Effects: "read_point|write_point", Category: "time"},
		{Name: "default_time", Profile: "pipeline", Signature: "default_time(key, timezone?: str)", Description: "Parse a timestamp field and set it as the point timestamp.", Effects: "read_point|write_point", Category: "time"},
		{Name: "drop_key", Profile: "pipeline", Signature: "drop_key(key)", Description: "Delete a field or tag from the output point.", Effects: "read_point|write_point", Category: "point"},
		{Name: "exit", Profile: "both", Signature: "exit()", Description: "Stop executing the current script while keeping already extracted fields.", Effects: "pure", Category: "control"},
		{Name: "get_key", Profile: "pipeline", Signature: "get_key(key) -> any", Description: "Read a field value directly from the point.", Effects: "read_point", Category: "point"},
		{Name: "grok", Profile: "pipeline", Signature: "grok(input, pattern: str, trim_space?: bool) -> bool", Description: "Extract typed or string fields from text using a Grok pattern.", Effects: "read_point|write_point", Category: "grok"},
		{Name: "len", Profile: "both", Signature: "len(val: str|list|map) -> int", Description: "Return byte length of a string or element count of a list/map.", Effects: "pure", Category: "core"},
		{Name: "load_json", Profile: "both", Signature: "load_json(val: str) -> any", Description: "Parse a JSON string into a map, list, scalar, or nil.", Effects: "pure", Category: "json"},
		{Name: "printf", Profile: "both", Signature: "printf(fmt: str, args...)", Description: "Format a debug string (captured safely in sandbox mode).", Effects: "read_point", Category: "debug"},
		{Name: "rename", Profile: "pipeline", Signature: "rename(new_key, old_key)", Description: "Rename an extracted point field or tag.", Effects: "read_point|write_point", Category: "point"},
		{Name: "replace", Profile: "pipeline", Signature: "replace(key, regex: str, replace_str: str)", Description: "Replace regex matches in a string field.", Effects: "read_point|write_point", Category: "string"},
		{Name: "set_measurement", Profile: "pipeline", Signature: "set_measurement(name: str, delete_key?: bool)", Description: "Set the output point measurement name.", Effects: "read_point|write_point", Category: "point"},
		{Name: "set_tag", Profile: "pipeline", Signature: "set_tag(key, value?: str)", Description: "Mark or write a key as an indexed point tag.", Effects: "read_point|write_point", Category: "point"},
		{Name: "sql_cover", Profile: "pipeline", Signature: "sql_cover(sql: str) -> str", Description: "Obfuscate literals inside an SQL query string.", Effects: "pure", Category: "security"},
		{Name: "strfmt", Profile: "pipeline", Signature: "strfmt(key, fmt: str, args...)", Description: "Format arguments into a string and store it on point field key.", Effects: "read_point|write_point", Category: "string"},
		{Name: "trim", Profile: "both", Signature: "trim(key_or_val, cutset?: str)", Description: "Trim whitespace or cutset characters from both ends.", Effects: "read_point|write_point", Category: "string"},
		{Name: "uppercase", Profile: "both", Signature: "uppercase(key_or_val)", Description: "Convert string characters to uppercase.", Effects: "read_point|write_point", Category: "string"},
		{Name: "url_decode", Profile: "pipeline", Signature: "url_decode(key)", Description: "URL-decode a point string field in place.", Effects: "read_point|write_point", Category: "string"},
		{Name: "use", Profile: "pipeline", Signature: "use(script_name: str)", Description: "Invoke another linked Platypus script in the bundle.", Effects: "read_point|write_point", Category: "control"},
		{Name: "xml", Profile: "pipeline", Signature: "xml(input, xpath: str, key_name)", Description: "Extract an XML node value via XPath into a point field.", Effects: "read_point|write_point", Category: "parse"},
		// Standalone Arbiter v2 builtins
		{Name: "append", Profile: "arbiter", Signature: "append(li: list, elem) -> list", Description: "Append an element to a list and return the updated list.", Effects: "pure", Category: "container"},
		{Name: "dump_json", Profile: "arbiter", Signature: "dump_json(val) -> str", Description: "Serialize a Platypus value to a JSON string.", Effects: "pure", Category: "json"},
		{Name: "emit", Profile: "arbiter", Signature: "emit(key: str, val)", Description: "Write a key-value field to the Arbiter output map.", Effects: "write_point", Category: "output"},
		{Name: "exec_context", Profile: "arbiter", Signature: "exec_context() -> map", Description: "Return a copy of the JSON input payload map for the current Arbiter run.", Effects: "read_point", Category: "context"},
		{Name: "input", Profile: "arbiter", Signature: "input(key: str, default_val?: any) -> any", Description: "Read a top-level field from the JSON input payload with an optional default.", Effects: "read_point", Category: "context"},
		{Name: "lowercase", Profile: "arbiter", Signature: "lowercase(val: str) -> str", Description: "Convert a string to lowercase.", Effects: "pure", Category: "string"},
		{Name: "str_fmt", Profile: "arbiter", Signature: "str_fmt(fmt: str, args...) -> str", Description: "Format a string using printf-style verbs.", Effects: "pure", Category: "string"},
		{Name: "str_join", Profile: "arbiter", Signature: "str_join(li: list, sep: str) -> str", Description: "Join list elements with a separator string.", Effects: "pure", Category: "string"},
		{Name: "str_split", Profile: "arbiter", Signature: "str_split(s: str, sep: str) -> list", Description: "Split a string by separator into a list.", Effects: "pure", Category: "string"},
		{Name: "trigger", Profile: "arbiter", Signature: "trigger(result, status?: str, dimension_tags?: map, related_data?: map, check_workspace_uuid?: str)", Description: "Record a security or alerting trigger event.", Effects: "trigger", Category: "alert"},
		{Name: "value_type", Profile: "arbiter", Signature: "value_type(val) -> str", Description: "Return the runtime type name of a value.", Effects: "pure", Category: "core"},
	}
	sort.Slice(docs, func(i, j int) bool {
		if docs[i].Name != docs[j].Name {
			return docs[i].Name < docs[j].Name
		}
		return docs[i].Profile < docs[j].Profile
	})
	return docs
}
