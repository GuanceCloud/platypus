// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/GuanceCloud/platypus/pkg/inimpl/guancecloud/funcs"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/GuanceCloud/platypus/pkg/vm/dap"
	"github.com/spf13/cobra"
)

func addVMCommands(root *cobra.Command) {
	root.AddCommand(newDisasmCmd())
	root.AddCommand(newTraceCmd())
	root.AddCommand(newDAPCmd())
}

func buildCLIRegistry(profile vm.EvalProfile) *vm.FunctionRegistry {
	b := vm.NewRegistryBuilder()
	if profile == vm.ProfilePipelineV1 {
		names := make([]string, 0, len(funcs.FuncsMap))
		for name := range funcs.FuncsMap {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			callFn := funcs.FuncsMap[name]
			checkFn := funcs.FuncsCheckMap[name]
			spec := vm.NewLegacyV1FunctionSpec(name, checkFn, callFn, vm.EffectReadPoint|vm.EffectWritePoint)
			b.MustRegister(&spec)
		}
		return b.Build()
	}

	b.MustRegister(vm.PureLenBuiltinSpec())
	return b.Build()
}

func loadAndCompileCLIProgram(
	scriptArg string,
	workspace string,
	profile vm.EvalProfile,
	debugHooks bool,
	legacyABI bool,
) (*vm.Program, error) {
	if strings.TrimSpace(scriptArg) == "" {
		return nil, errors.New("script path or name is required")
	}

	abi := parser.LanguageABIWave1
	if legacyABI {
		abi = parser.LanguageABILegacy
	}
	compileOpts := vm.CompileOptions{
		Profile:     profile,
		Registry:    buildCLIRegistry(profile),
		LanguageABI: abi,
		Debug:       debugHooks,
	}

	if workspace != "" {
		wsClean := filepath.Clean(workspace)
		entries, err := os.ReadDir(wsClean)
		if err != nil {
			return nil, fmt.Errorf("read workspace %q: %w", workspace, err)
		}
		scripts := make(map[string]string, len(entries))
		for _, ent := range entries {
			if ent.IsDir() || filepath.Ext(ent.Name()) != ".p" {
				continue
			}
			full := filepath.Join(wsClean, ent.Name())
			data, readErr := os.ReadFile(filepath.Clean(full)) //nolint:gosec // user-specified workspace script
			if readErr != nil {
				return nil, fmt.Errorf("read script %q: %w", full, readErr)
			}
			scripts[ent.Name()] = string(data)
		}
		entryName := scriptArg
		if _, ok := scripts[entryName]; !ok {
			base := filepath.Base(scriptArg)
			if _, okBase := scripts[base]; okBase {
				entryName = base
			}
		}
		progs, errs := vm.CompileBundle(scripts, compileOpts)
		if cErr, hasErr := errs[entryName]; hasErr {
			return nil, cErr
		}
		prog, ok := progs[entryName]
		if !ok || prog == nil {
			return nil, fmt.Errorf("script %q not found in workspace %q", scriptArg, workspace)
		}
		return prog, nil
	}

	cleanPath := filepath.Clean(scriptArg)
	data, err := os.ReadFile(cleanPath) //nolint:gosec // user-specified script file path
	if err != nil {
		return nil, fmt.Errorf("read script %q: %w", scriptArg, err)
	}
	return vm.CompileSource(filepath.Base(cleanPath), string(data), compileOpts)
}

func loadCLIInput(inputPath, inputType string) (*vm.MapInput, error) {
	if strings.TrimSpace(inputPath) == "" {
		return nil, nil
	}
	data, err := os.ReadFile(filepath.Clean(inputPath)) //nolint:gosec // user-specified input file path
	if err != nil {
		return nil, fmt.Errorf("read input file %q: %w", inputPath, err)
	}
	switch strings.ToLower(strings.TrimSpace(inputType)) {
	case "", "text":
		return &vm.MapInput{Data: map[string]any{"message": string(data)}}, nil
	case "json":
		obj, err := vm.DecodeJSONMap(data)
		if err != nil {
			return nil, fmt.Errorf("parse JSON input %q: %w", inputPath, err)
		}
		return &vm.MapInput{Data: obj}, nil
	default:
		return nil, fmt.Errorf("unsupported input type %q (expected text or json)", inputType)
	}
}

func newDisasmCmd() *cobra.Command {
	var (
		script    string
		workspace string
		profile   string
		debugMode bool
		legacyABI bool
		ssaMode   bool
	)

	cmd := &cobra.Command{
		Use:   "disasm [script]",
		Short: "Disassemble a Platypus script into VM register bytecode or SSA IR",
		RunE: func(cmd *cobra.Command, args []string) error {
			if script == "" && len(args) > 0 {
				script = args[0]
			}
			prof, err := vm.ParseEvalProfile(profile, vm.ProfilePipelineV1)
			if err != nil {
				return err
			}
			if ssaMode && workspace == "" {
				if strings.TrimSpace(script) == "" {
					return errors.New("script path or name is required")
				}
				abi := parser.LanguageABIWave1
				if legacyABI {
					abi = parser.LanguageABILegacy
				}
				cleanPath := filepath.Clean(script)
				data, readErr := os.ReadFile(cleanPath) //nolint:gosec // user-specified script file path
				if readErr != nil {
					return fmt.Errorf("read script %q: %w", script, readErr)
				}
				_, ssaText, compErr := vm.CompileSSA(filepath.Base(cleanPath), string(data), vm.CompileOptions{
					Profile:     prof,
					Registry:    buildCLIRegistry(prof),
					LanguageABI: abi,
					Debug:       debugMode,
				})
				if compErr != nil {
					return compErr
				}
				_, err = io.WriteString(cmd.OutOrStdout(), ssaText)
				return err
			}
			prog, err := loadAndCompileCLIProgram(script, workspace, prof, debugMode, legacyABI)
			if err != nil {
				return err
			}
			if ssaMode {
				_, err = io.WriteString(cmd.OutOrStdout(), prog.DisassembleSSA())
				return err
			}
			_, err = io.WriteString(cmd.OutOrStdout(), prog.Disassemble())
			return err
		},
	}

	cmd.Flags().StringVarP(&script, "script", "s", "", "script file path (or script name inside --workspace)")
	cmd.Flags().StringVarP(&workspace, "workspace", "w", "", "optional workspace directory for multi-script use() bundles")
	cmd.Flags().StringVarP(&profile, "profile", "p", "pipeline", "VM evaluation profile: pipeline, arbiter")
	cmd.Flags().BoolVar(&debugMode, "debug", false, "compile with debug hook instrumentation enabled")
	cmd.Flags().BoolVar(&legacyABI, "legacy-abi", false, "parse using legacy ABI instead of Wave 1")
	cmd.Flags().BoolVar(&ssaMode, "ssa", false, "print conservative CFG + SSA middle-end IR instead of bytecode")
	return cmd
}

func newTraceCmd() *cobra.Command {
	var (
		script        string
		workspace     string
		inputPath     string
		inputType     string
		profile       string
		maxSteps      int
		maxValueBytes int
		captureLocals bool
		snapshotMode  bool
		captureCalls  bool
		captureTiming bool
		fuel          int64
		pretty        bool
		legacyABI     bool
	)

	cmd := &cobra.Command{
		Use:   "trace [script]",
		Short: "Execute a Platypus script and output a structured JSON execution trace",
		RunE: func(cmd *cobra.Command, args []string) error {
			if script == "" && len(args) > 0 {
				script = args[0]
			}
			prof, err := vm.ParseEvalProfile(profile, vm.ProfilePipelineV1)
			if err != nil {
				return err
			}
			prog, err := loadAndCompileCLIProgram(script, workspace, prof, true, legacyABI)
			if err != nil {
				return err
			}
			in, err := loadCLIInput(inputPath, inputType)
			if err != nil {
				return err
			}

			execOpts := vm.ExecOptions{Fuel: fuel}
			if in != nil {
				execOpts.Input = in
			}

			traceOpts := vm.TraceOptions{
				MaxSteps:              maxSteps,
				CaptureLocals:         captureLocals,
				CaptureLocalsSnapshot: snapshotMode,
				CaptureBuiltins:       captureCalls,
				CaptureTiming:         captureTiming,
				MaxValueBytes:         maxValueBytes,
			}

			v := vm.Acquire()
			defer vm.Release(v)
			trace, execErr := v.ExecuteTrace(prog, execOpts, traceOpts)

			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetEscapeHTML(false)
			if pretty {
				enc.SetIndent("", "  ")
			}
			if encErr := enc.Encode(trace); encErr != nil {
				return encErr
			}
			return execErr
		},
	}

	cmd.Flags().StringVarP(&script, "script", "s", "", "script file path (or script name inside --workspace)")
	cmd.Flags().StringVarP(&workspace, "workspace", "w", "", "optional workspace directory for multi-script use() bundles")
	cmd.Flags().StringVarP(&inputPath, "input", "i", "", "optional input data file path")
	cmd.Flags().StringVarP(&inputType, "type", "t", "text", "input data type: text, json")
	cmd.Flags().StringVarP(&profile, "profile", "p", "pipeline", "VM evaluation profile: pipeline, arbiter")
	cmd.Flags().IntVar(&maxSteps, "max-steps", vm.DefaultTraceMaxSteps, "maximum trace steps to record")
	cmd.Flags().IntVar(&maxValueBytes, "max-value-bytes", vm.DefaultTraceMaxValueBytes, "maximum serialized bytes per value")
	cmd.Flags().BoolVar(&captureLocals, "locals", true, "capture local variable diffs/snapshots")
	cmd.Flags().BoolVar(&snapshotMode, "snapshot", false, "capture full local variable snapshots on every step")
	cmd.Flags().BoolVar(&captureCalls, "builtins", true, "capture builtin call events")
	cmd.Flags().BoolVar(&captureTiming, "timing", true, "capture duration_ns timing metrics")
	cmd.Flags().Int64Var(&fuel, "fuel", 0, "optional VM fuel limit (0 = unlimited)")
	cmd.Flags().BoolVar(&pretty, "pretty", true, "pretty-print JSON output")
	cmd.Flags().BoolVar(&legacyABI, "legacy-abi", false, "parse using legacy ABI instead of Wave 1")
	return cmd
}

func newDAPCmd() *cobra.Command {
	var (
		profile   string
		legacyABI bool
	)

	cmd := &cobra.Command{
		Use:   "dap",
		Short: "Start a Debug Adapter Protocol (DAP) server over stdio",
		RunE: func(cmd *cobra.Command, args []string) error {
			prof, err := vm.ParseEvalProfile(profile, vm.ProfilePipelineV1)
			if err != nil {
				return err
			}
			abi := parser.LanguageABIWave1
			if legacyABI {
				abi = parser.LanguageABILegacy
			}
			srv := dap.NewServer(cmd.InOrStdin(), cmd.OutOrStdout(), dap.ServerConfig{
				RegistryForProfile: buildCLIRegistry,
				DefaultProfile:     prof,
				LanguageABI:        abi,
			})
			return srv.Serve(cmd.Context())
		},
	}

	cmd.Flags().StringVarP(&profile, "profile", "p", "pipeline", "default VM evaluation profile: pipeline, arbiter")
	cmd.Flags().BoolVar(&legacyABI, "legacy-abi", false, "parse using legacy ABI instead of Wave 1")
	return cmd
}
