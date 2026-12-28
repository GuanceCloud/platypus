// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/platypus/internal/cmd/platypus"
	"github.com/GuanceCloud/platypus/pkg/inspect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCLIHelpIncludesInspectCommandsAndExcludesMCP(t *testing.T) {
	rootCmd := platypus.NewRootCmd()
	rootCmd.AddCommand(newVersionCmd())
	addVMCommands(rootCmd)
	addInspectCommands(rootCmd)

	var buf bytes.Buffer
	rootCmd.SetOut(&buf)
	rootCmd.SetArgs([]string{"--help"})
	require.NoError(t, rootCmd.Execute())
	out := buf.String()
	assert.Contains(t, out, "ui")
	assert.Contains(t, out, "check")
	assert.Contains(t, out, "grok-check")
	assert.Contains(t, out, "dap")
	assert.Contains(t, out, "disasm")
	assert.Contains(t, out, "trace")
	assert.NotContains(t, out, "\n  mcp ")
}

func TestCLIUISubcommandStartsAndOpensBrowser(t *testing.T) {
	origOpen := openBrowserFn
	openedCh := make(chan string, 1)
	openBrowserFn = func(rawURL string) error {
		openedCh <- rawURL
		return nil
	}
	defer func() { openBrowserFn = origOpen }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd := newUICmd()
	var outBuf bytes.Buffer
	cmd.SetOut(&outBuf)
	cmd.SetArgs([]string{"--addr", "127.0.0.1:0", "--open"})

	done := make(chan error, 1)
	go func() {
		done <- cmd.ExecuteContext(ctx)
	}()

	var openedURL string
	select {
	case openedURL = <-openedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ui command to open URL")
	}
	assert.True(t, strings.HasPrefix(openedURL, "http://127.0.0.1:"))

	resp, err := http.Get(openedURL + "/api/presets")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	cancel()
	select {
	case srvErr := <-done:
		require.NoError(t, srvErr)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ui command shutdown")
	}
	assert.Contains(t, outBuf.String(), "Platypus Playground listening on "+openedURL)
}

func TestCLICheckSubcommand(t *testing.T) {
	t.Run("valid_file_with_grok_nfa", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "rule.p")
		require.NoError(t, os.WriteFile(p, []byte(`if grok(_, "^%{IPV4:ip} %{INT:code:int}$") { add_key(ok, true) }`), 0o600))

		cmd := newCheckCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs([]string{p})
		require.NoError(t, cmd.Execute())

		var res inspect.CheckResult
		require.NoError(t, json.Unmarshal(out.Bytes(), &res))
		assert.True(t, res.OK)
		assert.Equal(t, "PipelineV1", res.Profile)
		require.Len(t, res.GrokAnalyses, 1)
		assert.True(t, res.GrokAnalyses[0].Analysis.AnchoredStart)
		assert.Equal(t, "low", res.GrokAnalyses[0].Analysis.Risk)
	})

	t.Run("stdin_syntax_error_returns_error_and_diagnostics", func(t *testing.T) {
		cmd := newCheckCmd()
		var out, errBuf bytes.Buffer
		cmd.SetIn(strings.NewReader("a = 10 +"))
		cmd.SetOut(&out)
		cmd.SetErr(&errBuf)
		cmd.SetArgs([]string{"-p", "arbiter", "-"})
		err := cmd.Execute()
		require.Error(t, err)

		var res inspect.CheckResult
		require.NoError(t, json.Unmarshal(out.Bytes(), &res))
		assert.False(t, res.OK)
		assert.NotEmpty(t, res.Diagnostics)
	})

	t.Run("fail_on_risk_gate", func(t *testing.T) {
		cmd := newCheckCmd()
		var out, errBuf bytes.Buffer
		cmd.SetIn(strings.NewReader(`grok(_, "%{IPV6:ip} %{DATA:a} %{DATA:b} %{DATA:c}")`))
		cmd.SetOut(&out)
		cmd.SetErr(&errBuf)
		cmd.SetArgs([]string{"--fail-on-risk", "high", "-"})
		err := cmd.Execute()
		require.Error(t, err)

		var res inspect.CheckResult
		require.NoError(t, json.Unmarshal(out.Bytes(), &res))
		assert.True(t, res.OK)
		require.Len(t, res.GrokAnalyses, 1)
		assert.Contains(t, []string{"high", "critical"}, res.GrokAnalyses[0].Analysis.Risk)
	})
}

func TestCLIGrokCheckSubcommand(t *testing.T) {
	t.Run("custom_pattern_with_comma_and_samples", func(t *testing.T) {
		samplePath := filepath.Join(t.TempDir(), "samples.txt")
		require.NoError(t, os.WriteFile(samplePath, []byte("bad-line\n"), 0o600))

		cmd := newGrokCheckCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs([]string{
			"--custom-pattern", `REQ=req-[0-9]{1,4}`,
			"--sample", "req-42 200",
			"--sample-file", samplePath,
			`^%{REQ:id} %{INT:code:int}$`,
		})
		require.NoError(t, cmd.Execute())

		var res inspect.GrokAnalysis
		require.NoError(t, json.Unmarshal(out.Bytes(), &res))
		assert.True(t, res.Valid)
		assert.True(t, res.AnchoredStart)
		assert.Equal(t, "low", res.Risk)
		require.Len(t, res.SampleResults, 2)
		assert.True(t, res.SampleResults[0].Matched)
		assert.Equal(t, "req-42", res.SampleResults[0].Fields["id"])
		assert.Equal(t, float64(200), res.SampleResults[0].Fields["code"])
		assert.False(t, res.SampleResults[1].Matched)
	})

	t.Run("fail_on_risk_and_invalid_pattern", func(t *testing.T) {
		cmdRisk := newGrokCheckCmd()
		var outRisk, errRisk bytes.Buffer
		cmdRisk.SetOut(&outRisk)
		cmdRisk.SetErr(&errRisk)
		cmdRisk.SetArgs([]string{"--fail-on-risk", "high", `%{IPV6:ip} %{DATA:a} %{DATA:b} %{DATA:c}`})
		require.Error(t, cmdRisk.Execute())

		cmdBad := newGrokCheckCmd()
		var outBad, errBad bytes.Buffer
		cmdBad.SetOut(&outBad)
		cmdBad.SetErr(&errBad)
		cmdBad.SetArgs([]string{`%{NO_SUCH_PATTERN:x}`})
		require.Error(t, cmdBad.Execute())

		var res inspect.GrokAnalysis
		require.NoError(t, json.Unmarshal(outBad.Bytes(), &res))
		assert.False(t, res.Valid)
		assert.NotEmpty(t, res.CompileError)
	})
}
