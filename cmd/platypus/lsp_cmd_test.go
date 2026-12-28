// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/GuanceCloud/platypus/internal/cmd/platypus"
	"github.com/GuanceCloud/platypus/pkg/lsp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCLILSPHelpAndFlagValidation(t *testing.T) {
	rootCmd := platypus.NewRootCmd()
	rootCmd.AddCommand(newVersionCmd())
	addVMCommands(rootCmd)
	addInspectCommands(rootCmd)
	rootCmd.AddCommand(newLSPCmd())

	var rootHelp bytes.Buffer
	rootCmd.SetOut(&rootHelp)
	rootCmd.SetArgs([]string{"--help"})
	require.NoError(t, rootCmd.Execute())
	assert.Contains(t, rootHelp.String(), "lsp")

	var lspHelp bytes.Buffer
	helpCmd := newLSPCmd()
	helpCmd.SetOut(&lspHelp)
	helpCmd.SetArgs([]string{"--help"})
	require.NoError(t, helpCmd.Execute())
	assert.Contains(t, lspHelp.String(), "--profile")
	assert.Contains(t, lspHelp.String(), "--legacy-abi")

	badCmd := newLSPCmd()
	badCmd.SetErr(io.Discard)
	badCmd.SetArgs([]string{"--profile", "unknown_profile"})
	require.Error(t, badCmd.Execute())
}

func TestCLILSPSubcommandStdio(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	defer func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cmd := newLSPCmd()
	cmd.SetIn(c2sR)
	cmd.SetOut(s2cW)
	cmd.SetArgs([]string{"--profile", "arbiter"})

	done := make(chan error, 1)
	go func() {
		defer func() { _ = s2cW.Close() }()
		done <- cmd.ExecuteContext(ctx)
	}()

	codec := lsp.NewCodec(s2cR, c2sW)

	// 1. initialize
	id1 := json.RawMessage(`1`)
	require.NoError(t, codec.WriteMessage(lsp.RPCMessage{
		JSONRPC: lsp.JSONRPCVersion,
		ID:      &id1,
		Method:  "initialize",
		Params:  json.RawMessage(`{}`),
	}))
	raw, err := codec.ReadFrame()
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"platypus-lsp"`)
	assert.Contains(t, string(raw), `"hoverProvider":true`)

	// 2. didOpen -> publishDiagnostics
	require.NoError(t, codec.WriteMessage(lsp.RPCNotification{
		JSONRPC: lsp.JSONRPCVersion,
		Method:  "textDocument/didOpen",
		Params: lsp.DidOpenTextDocumentParams{
			TextDocument: lsp.TextDocumentItem{
				URI:        "file:///workspace/rule.p",
				LanguageID: "platypus",
				Version:    1,
				Text:       "s = lowercase(\"HI\")\nemit(\"out\", s)\n",
			},
		},
	}))
	diagRaw, err := codec.ReadFrame()
	require.NoError(t, err)
	assert.Contains(t, string(diagRaw), `"textDocument/publishDiagnostics"`)
	assert.Contains(t, string(diagRaw), `"diagnostics":[]`)

	// 3. shutdown + exit
	id2 := json.RawMessage(`2`)
	require.NoError(t, codec.WriteMessage(lsp.RPCMessage{
		JSONRPC: lsp.JSONRPCVersion,
		ID:      &id2,
		Method:  "shutdown",
	}))
	shutRaw, err := codec.ReadFrame()
	require.NoError(t, err)
	assert.Contains(t, string(shutRaw), `"result":null`)

	require.NoError(t, codec.WriteMessage(lsp.RPCNotification{
		JSONRPC: lsp.JSONRPCVersion,
		Method:  "exit",
	}))
	require.NoError(t, <-done)
}
