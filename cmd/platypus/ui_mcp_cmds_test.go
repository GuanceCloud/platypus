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
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/platypus/internal/cmd/platypus"
	"github.com/GuanceCloud/platypus/pkg/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCLIHelpIncludesUIAndMCP(t *testing.T) {
	rootCmd := platypus.NewRootCmd()
	rootCmd.AddCommand(newVersionCmd())
	addVMCommands(rootCmd)
	addUIMCPCommands(rootCmd)

	var buf bytes.Buffer
	rootCmd.SetOut(&buf)
	rootCmd.SetArgs([]string{"--help"})
	require.NoError(t, rootCmd.Execute())
	out := buf.String()
	assert.Contains(t, out, "ui")
	assert.Contains(t, out, "mcp")
	assert.Contains(t, out, "dap")
	assert.Contains(t, out, "disasm")
	assert.Contains(t, out, "trace")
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

func TestCLIMCPSubcommandStdio(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	defer func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cmd := newMCPCmd()
	cmd.SetIn(c2sR)
	cmd.SetOut(s2cW)

	done := make(chan error, 1)
	go func() {
		defer func() { _ = s2cW.Close() }()
		done <- cmd.ExecuteContext(ctx)
	}()

	br := bufio.NewReader(s2cR)

	// initialize
	_, err := io.WriteString(c2sW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`+"\n")
	require.NoError(t, err)
	line, err := br.ReadBytes('\n')
	require.NoError(t, err)
	var resp mcp.RPCResponse
	require.NoError(t, json.Unmarshal(line, &resp))
	require.Nil(t, resp.Error)
	assert.Equal(t, "1", string(resp.ID))

	// notifications/initialized (no reply)
	_, err = io.WriteString(c2sW, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")
	require.NoError(t, err)

	// tools/call grok_check
	_, err = io.WriteString(c2sW, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"grok_check","arguments":{"pattern":"^%{IPV4:ip}$","samples":["10.1.2.3"]}}}`+"\n")
	require.NoError(t, err)
	line2, err := br.ReadBytes('\n')
	require.NoError(t, err)
	var resp2 mcp.RPCResponse
	require.NoError(t, json.Unmarshal(line2, &resp2))
	require.Nil(t, resp2.Error)
	assert.Equal(t, "2", string(resp2.ID))
	raw2, _ := json.Marshal(resp2.Result)
	assert.Contains(t, string(raw2), "10.1.2.3")

	require.NoError(t, c2sW.Close())
	require.NoError(t, <-done)
}
