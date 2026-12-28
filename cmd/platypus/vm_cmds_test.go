// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GuanceCloud/platypus/internal/cmd/platypus"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/GuanceCloud/platypus/pkg/vm/dap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func buildTestRootCmd() *bytes.Buffer {
	return &bytes.Buffer{}
}

func TestCLIBackwardsCompatibilityAndHelp(t *testing.T) {
	rootCmd := platypus.NewRootCmd()
	rootCmd.AddCommand(newVersionCmd())
	addVMCommands(rootCmd)

	buf := buildTestRootCmd()
	rootCmd.SetOut(buf)
	rootCmd.SetArgs([]string{"--help"})
	require.NoError(t, rootCmd.Execute())
	out := buf.String()
	assert.Contains(t, out, "run")
	assert.Contains(t, out, "version")
	assert.Contains(t, out, "disasm")
	assert.Contains(t, out, "trace")
	assert.Contains(t, out, "dap")
}

func TestCLIDisasmAndTraceSubcommands(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.p")
	childPath := filepath.Join(dir, "child.p")
	inputPath := filepath.Join(dir, "in.json")

	require.NoError(t, os.WriteFile(mainPath, []byte(`fn add(a int, b int) -> int {
    return a + b
}
res = add(x, 5)
use("child.p")
`), 0o600))
	require.NoError(t, os.WriteFile(childPath, []byte("c = 99\n"), 0o600))
	require.NoError(t, os.WriteFile(inputPath, []byte(`{"x": 10}`), 0o600))

	// 1. disasm with workspace bundle and --debug
	disCmd := newDisasmCmd()
	var disOut bytes.Buffer
	disCmd.SetOut(&disOut)
	disCmd.SetArgs([]string{"-w", dir, "-s", "main.p", "--debug"})
	require.NoError(t, disCmd.Execute())
	assert.Contains(t, disOut.String(), "Program: main.p")
	assert.Contains(t, disOut.String(), `"child.p" (linked)`)
	assert.Contains(t, disOut.String(), "DEBUG_HOOK")

	// 2. disasm single arbiter script via positional arg
	arbPath := filepath.Join(dir, "arb.p")
	require.NoError(t, os.WriteFile(arbPath, []byte("s = len(\"hello\")\n"), 0o600))
	disCmd2 := newDisasmCmd()
	var disOut2 bytes.Buffer
	disCmd2.SetOut(&disOut2)
	disCmd2.SetArgs([]string{"--profile", "arbiter", arbPath})
	require.NoError(t, disCmd2.Execute())
	assert.Contains(t, disOut2.String(), "Profile: ArbiterV2")
	assert.Contains(t, disOut2.String(), "CALL_BUILTIN")

	// 2b. disasm --ssa on single arbiter script and workspace bundle
	ssaPath := filepath.Join(dir, "ssa_demo.p")
	require.NoError(t, os.WriteFile(ssaPath, []byte(`fn sum_n(n int) -> int {
    s = 0
    i = 0
    while i < n {
        s = s + i
        i += 1
    }
    return s
}
out = sum_n(10)
`), 0o600))
	disSSACmd := newDisasmCmd()
	var disSSAOut bytes.Buffer
	disSSACmd.SetOut(&disSSAOut)
	disSSACmd.SetArgs([]string{"--profile", "arbiter", "--ssa", ssaPath})
	require.NoError(t, disSSACmd.Execute())
	assert.Contains(t, disSSAOut.String(), "SSA Program: ssa_demo.p")
	assert.Contains(t, disSSAOut.String(), "PHI(")
	assert.Contains(t, disSSAOut.String(), ":int")
	assert.Contains(t, disSSAOut.String(), "SCCP+TypeProp")
	assert.Contains(t, disSSAOut.String(), "ADD_INT")

	disSSAWsCmd := newDisasmCmd()
	var disSSAWsOut bytes.Buffer
	disSSAWsCmd.SetOut(&disSSAWsOut)
	disSSAWsCmd.SetArgs([]string{"-w", dir, "-s", "main.p", "--ssa"})
	require.NoError(t, disSSAWsCmd.Execute())
	assert.Contains(t, disSSAWsOut.String(), "SSA Program: main.p")

	// 3. trace with JSON input and workspace bundle
	trCmd := newTraceCmd()
	var trOut bytes.Buffer
	trCmd.SetOut(&trOut)
	trCmd.SetArgs([]string{"-w", dir, "-s", "main.p", "-i", inputPath, "-t", "json"})
	require.NoError(t, trCmd.Execute())

	var trace vm.ExecutionTrace
	require.NoError(t, json.Unmarshal(trOut.Bytes(), &trace))
	assert.Equal(t, "main.p", trace.Script)
	assert.Empty(t, trace.Error)
	assert.Greater(t, len(trace.Steps), 4)

	sawChild := false
	sawRes := false
	for _, st := range trace.Steps {
		if st.Script == "child.p" {
			sawChild = true
		}
		if v, ok := st.LocalsDiff["res"]; ok && v == float64(15) {
			sawRes = true
		}
	}
	assert.True(t, sawChild)
	assert.True(t, sawRes)
}

func TestCLIDAPSubcommandStdio(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	defer func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cmd := newDAPCmd()
	cmd.SetIn(c2sR)
	cmd.SetOut(s2cW)
	cmd.SetArgs([]string{"--profile", "arbiter"})

	done := make(chan error, 1)
	go func() {
		defer func() { _ = s2cW.Close() }()
		done <- cmd.ExecuteContext(ctx)
	}()

	br := bufio.NewReader(s2cR)
	require.NoError(t, dap.WriteMessage(c2sW, nil, dap.Request{
		ProtocolMessage: dap.ProtocolMessage{Seq: 1, Type: "request"},
		Command:         "initialize",
	}))
	raw, err := dap.ReadMessage(br)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"command":"initialize"`)

	// Read initialized event.
	evRaw, err := dap.ReadMessage(br)
	require.NoError(t, err)
	assert.Contains(t, string(evRaw), `"event":"initialized"`)

	// Send disconnect.
	require.NoError(t, dap.WriteMessage(c2sW, nil, dap.Request{
		ProtocolMessage: dap.ProtocolMessage{Seq: 2, Type: "request"},
		Command:         "disconnect",
	}))
	discRaw, err := dap.ReadMessage(br)
	require.NoError(t, err)
	assert.Contains(t, string(discRaw), `"command":"disconnect"`)
	require.NoError(t, <-done)
}
