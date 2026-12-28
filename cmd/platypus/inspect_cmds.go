// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/GuanceCloud/platypus/pkg/inspect"
	"github.com/GuanceCloud/platypus/pkg/playground"
	"github.com/spf13/cobra"
)

const maxCLIScriptBytes int64 = 4 << 20 // 4 MiB hard cap

var openBrowserFn = openBrowserURL

func addInspectCommands(root *cobra.Command) {
	root.AddCommand(newUICmd())
	root.AddCommand(newCheckCmd())
	root.AddCommand(newGrokCheckCmd())
}

func newUICmd() *cobra.Command {
	var (
		addr        string
		openBrowser bool
	)

	cmd := &cobra.Command{
		Use:   "ui",
		Short: "Start the local Platypus Web Playground server",
		RunE: func(cmd *cobra.Command, args []string) error {
			allowNonLoopback := cmd.Flags().Changed("addr")
			srv, err := playground.NewServer(playground.Options{
				Addr:             addr,
				AllowNonLoopback: allowNonLoopback,
			})
			if err != nil {
				return err
			}

			baseCtx := cmd.Context()
			if baseCtx == nil {
				baseCtx = context.Background()
			}
			ctx, stop := signal.NotifyContext(baseCtx, os.Interrupt, syscall.SIGTERM)
			defer stop()

			return srv.ListenAndServe(ctx, func(boundAddr string) {
				urlStr := (&url.URL{Scheme: "http", Host: boundAddr}).String()
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Platypus Playground listening on %s\n", urlStr)
				if openBrowser {
					if openErr := openBrowserFn(urlStr); openErr != nil {
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: failed to open browser: %v\n", openErr)
					}
				}
			})
		},
	}

	cmd.Flags().StringVar(&addr, "addr", playground.DefaultAddr, "HTTP listen address (defaults strictly to 127.0.0.1:8787)")
	cmd.Flags().BoolVar(&openBrowser, "open", false, "open the playground URL in the default browser")
	return cmd
}

func newCheckCmd() *cobra.Command {
	var (
		script     string
		profile    string
		nameFlag   string
		legacyABI  bool
		pretty     bool
		failOnRisk string
	)

	cmd := &cobra.Command{
		Use:          "check [script]",
		Short:        "Statically check a Platypus script (syntax, ABI, keys, effects, and Grok NFA)",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if script == "" && len(args) > 0 {
				script = args[0]
			}
			minRisk, err := parseFailOnRisk(failOnRisk)
			if err != nil {
				return err
			}

			src, logicalName, err := readCLIScript(script, nameFlag, cmd.InOrStdin())
			if err != nil {
				return err
			}

			wave1 := !legacyABI
			eng := inspect.NewEngine(inspect.EngineOptions{})
			res := eng.Check(inspect.CheckRequest{
				Script:  src,
				Profile: profile,
				Wave1:   &wave1,
				Name:    logicalName,
			})

			if encErr := writeCLIJSON(cmd.OutOrStdout(), res, pretty); encErr != nil {
				return encErr
			}
			if !res.OK {
				return errors.New("script check failed")
			}
			if minRisk >= 0 {
				for _, g := range res.GrokAnalyses {
					if rank, ok := parseRiskRank(g.Analysis.Risk); ok && rank >= minRisk {
						return fmt.Errorf("grok pattern at %d:%d reached risk level %q (threshold %q)", g.Line, g.Col, g.Analysis.Risk, failOnRisk)
					}
				}
			}
			return nil
		},
	}

	cmd.Flags().StringVarP(&script, "script", "s", "", "script file path (or '-' to read from stdin)")
	cmd.Flags().StringVarP(&profile, "profile", "p", "pipeline", "VM evaluation profile: pipeline, arbiter")
	cmd.Flags().StringVar(&nameFlag, "name", "", "logical script filename for diagnostics")
	cmd.Flags().BoolVar(&legacyABI, "legacy-abi", false, "parse using legacy ABI 1 instead of Wave 1")
	cmd.Flags().BoolVar(&pretty, "pretty", true, "pretty-print JSON output")
	cmd.Flags().StringVar(&failOnRisk, "fail-on-risk", "", "exit non-zero if any Grok pattern reaches this risk level (low|medium|high|critical)")
	return cmd
}

func newGrokCheckCmd() *cobra.Command {
	var (
		pattern        string
		customPatterns []string
		samples        []string
		sampleFile     string
		trimSpace      bool
		pretty         bool
		failOnRisk     string
	)

	cmd := &cobra.Command{
		Use:          "grok-check [pattern]",
		Short:        "Audit a Grok pattern for NFA complexity, BitState limits, and sample matching",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if pattern == "" && len(args) > 0 {
				pattern = args[0]
			}
			minRisk, err := parseFailOnRisk(failOnRisk)
			if err != nil {
				return err
			}

			customMap, err := parseCustomPatterns(customPatterns)
			if err != nil {
				return err
			}

			allSamples := make([]string, 0, len(samples))
			allSamples = append(allSamples, samples...)
			if strings.TrimSpace(sampleFile) != "" {
				fileSamples, fErr := readSampleLines(sampleFile)
				if fErr != nil {
					return fErr
				}
				allSamples = append(allSamples, fileSamples...)
			}

			res := inspect.AnalyzeGrok(inspect.GrokCheckRequest{
				Pattern:        pattern,
				CustomPatterns: customMap,
				Samples:        allSamples,
				TrimSpace:      &trimSpace,
			})

			if encErr := writeCLIJSON(cmd.OutOrStdout(), res, pretty); encErr != nil {
				return encErr
			}
			if !res.Valid {
				return fmt.Errorf("invalid grok pattern: %s", res.CompileError)
			}
			if minRisk >= 0 {
				if rank, ok := parseRiskRank(res.Risk); ok && rank >= minRisk {
					return fmt.Errorf("grok pattern reached risk level %q (threshold %q)", res.Risk, failOnRisk)
				}
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&pattern, "pattern", "", "Grok pattern string to analyze")
	cmd.Flags().StringArrayVar(&customPatterns, "custom-pattern", nil, "custom pattern definition in NAME=PATTERN format (repeatable)")
	cmd.Flags().StringArrayVar(&samples, "sample", nil, "sample log line to test against the pattern (repeatable)")
	cmd.Flags().StringVar(&sampleFile, "sample-file", "", "optional file containing one sample log line per line")
	cmd.Flags().BoolVar(&trimSpace, "trim-space", true, "trim leading/trailing whitespace on extracted values")
	cmd.Flags().BoolVar(&pretty, "pretty", true, "pretty-print JSON output")
	cmd.Flags().StringVar(&failOnRisk, "fail-on-risk", "", "exit non-zero if pattern reaches this risk level (low|medium|high|critical)")
	return cmd
}

func readCLIScript(scriptArg, nameFlag string, stdin io.Reader) (string, string, error) {
	path := strings.TrimSpace(scriptArg)
	name := strings.TrimSpace(nameFlag)
	if path == "" || path == "-" {
		data, err := readBoundedBytes(stdin, maxCLIScriptBytes)
		if err != nil {
			return "", "", fmt.Errorf("read stdin: %w", err)
		}
		if name == "" {
			name = "stdin.p"
		}
		return string(data), name, nil
	}

	cleanPath := filepath.Clean(path)
	f, err := os.Open(cleanPath) //nolint:gosec // user-specified script file path
	if err != nil {
		return "", "", fmt.Errorf("read script %q: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	if fi, statErr := f.Stat(); statErr == nil && fi.Size() > maxCLIScriptBytes {
		return "", "", fmt.Errorf("read script %q: script size %d bytes exceeds limit %d bytes", path, fi.Size(), maxCLIScriptBytes)
	}
	data, err := readBoundedBytes(f, maxCLIScriptBytes)
	if err != nil {
		return "", "", fmt.Errorf("read script %q: %w", path, err)
	}
	if name == "" {
		name = filepath.Base(cleanPath)
	}
	return string(data), name, nil
}

func readBoundedBytes(r io.Reader, maxBytes int64) ([]byte, error) {
	if r == nil {
		return nil, errors.New("nil reader")
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("input exceeds maximum allowed size of %d bytes", maxBytes)
	}
	return data, nil
}

func parseCustomPatterns(entries []string) (map[string]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(entries))
	for _, entry := range entries {
		k, v, ok := strings.Cut(entry, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("invalid --custom-pattern %q (expected NAME=PATTERN)", entry)
		}
		out[k] = v
	}
	return out, nil
}

func readSampleLines(path string) ([]string, error) {
	cleanPath := filepath.Clean(path)
	f, err := os.Open(cleanPath) //nolint:gosec // user-specified sample file path
	if err != nil {
		return nil, fmt.Errorf("read sample file %q: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 512*1024)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan sample file %q: %w", path, err)
	}
	return lines, nil
}

func parseFailOnRisk(raw string) (int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return -1, nil
	}
	rank, ok := parseRiskRank(trimmed)
	if !ok {
		return -1, fmt.Errorf("invalid --fail-on-risk %q (expected low, medium, high, or critical)", raw)
	}
	return rank, nil
}

func parseRiskRank(risk string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(risk)) {
	case "low":
		return 0, true
	case "medium":
		return 1, true
	case "high":
		return 2, true
	case "critical":
		return 3, true
	default:
		return -1, false
	}
}

func openBrowserURL(rawURL string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("refusing to open non-http URL: %q", rawURL)
	}
	var c *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		c = exec.Command("open", rawURL) //nolint:gosec // validated local http URL
	case "windows":
		c = exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL) //nolint:gosec // validated local http URL
	default:
		c = exec.Command("xdg-open", rawURL) //nolint:gosec // validated local http URL
	}
	return c.Start()
}
