// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package lsp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GuanceCloud/platypus/pkg/inspect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testClient struct {
	t      *testing.T
	c2sW   *io.PipeWriter
	s2cR   *io.PipeReader
	codec  *Codec
	exited chan struct{}
	srvErr error
	cancel context.CancelFunc
	nextID int
}

type rawRPCEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

func startTestServer(t *testing.T, opts Options) *testClient {
	t.Helper()
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	srv := NewServer(opts)
	exited := make(chan struct{})
	tc := &testClient{
		t:      t,
		c2sW:   c2sW,
		s2cR:   s2cR,
		codec:  NewCodec(s2cR, c2sW),
		exited: exited,
		cancel: cancel,
	}
	go func() {
		defer close(exited)
		defer func() { _ = s2cW.Close() }()
		tc.srvErr = srv.Serve(ctx, c2sR, s2cW)
	}()

	t.Cleanup(func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
		cancel()
		select {
		case <-exited:
		case <-time.After(3 * time.Second):
		}
	})
	return tc
}

func (tc *testClient) sendRequest(method string, params any) int {
	tc.t.Helper()
	tc.nextID++
	id := tc.nextID
	rawID := json.RawMessage(fmt.Sprintf("%d", id))
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		require.NoError(tc.t, err)
		rawParams = b
	}
	require.NoError(tc.t, tc.codec.WriteMessage(RPCMessage{
		JSONRPC: JSONRPCVersion,
		ID:      &rawID,
		Method:  method,
		Params:  rawParams,
	}))
	return id
}

func (tc *testClient) sendNotification(method string, params any) {
	tc.t.Helper()
	require.NoError(tc.t, tc.codec.WriteMessage(RPCNotification{
		JSONRPC: JSONRPCVersion,
		Method:  method,
		Params:  params,
	}))
}

func (tc *testClient) readEnvelope() (rawRPCEnvelope, []byte) {
	tc.t.Helper()
	raw, err := tc.codec.ReadFrame()
	require.NoError(tc.t, err)
	var env rawRPCEnvelope
	require.NoError(tc.t, json.Unmarshal(raw, &env))
	return env, raw
}

func (tc *testClient) initialize(rootURI string) InitializeResult {
	tc.t.Helper()
	tc.sendRequest("initialize", InitializeParams{RootURI: rootURI})
	env, _ := tc.readEnvelope()
	require.Nil(tc.t, env.Error)
	var res InitializeResult
	require.NoError(tc.t, json.Unmarshal(env.Result, &res))
	tc.sendNotification("initialized", map[string]any{})
	return res
}

func (tc *testClient) openDoc(uri string, version int, text string) PublishDiagnosticsParams {
	tc.t.Helper()
	tc.sendNotification("textDocument/didOpen", DidOpenTextDocumentParams{
		TextDocument: TextDocumentItem{
			URI:        uri,
			LanguageID: "platypus",
			Version:    version,
			Text:       text,
		},
	})
	return tc.expectDiagnostics()
}

func (tc *testClient) changeDoc(uri string, version int, text string) PublishDiagnosticsParams {
	tc.t.Helper()
	tc.sendNotification("textDocument/didChange", DidChangeTextDocumentParams{
		TextDocument: VersionedTextDocumentIdentifier{URI: uri, Version: version},
		ContentChanges: []TextDocumentContentChangeEvent{
			{Text: text},
		},
	})
	return tc.expectDiagnostics()
}

func (tc *testClient) expectDiagnostics() PublishDiagnosticsParams {
	tc.t.Helper()
	env, _ := tc.readEnvelope()
	require.Equal(tc.t, "textDocument/publishDiagnostics", env.Method)
	var p PublishDiagnosticsParams
	require.NoError(tc.t, json.Unmarshal(env.Params, &p))
	return p
}

func TestLSPLifecycleAndProtocolConformance(t *testing.T) {
	tc := startTestServer(t, Options{Profile: "pipeline"})

	// Request before initialize must return -32002 ServerNotInitialized.
	tc.sendRequest("textDocument/hover", TextDocumentPositionParams{
		TextDocument: TextDocumentIdentifier{URI: "file:///tmp/a.p"},
	})
	env, _ := tc.readEnvelope()
	require.NotNil(t, env.Error)
	assert.Equal(t, ErrCodeServerNotInitialized, env.Error.Code)

	// Notification before initialize is silently ignored.
	tc.sendNotification("custom/beforeInit", map[string]any{"x": 1})

	// Initialize handshake.
	initRes := tc.initialize("")
	assert.Equal(t, TextDocumentSyncFull, initRes.Capabilities.TextDocumentSync)
	assert.True(t, initRes.Capabilities.HoverProvider)
	assert.True(t, initRes.Capabilities.DefinitionProvider)
	assert.True(t, initRes.Capabilities.DocumentSymbolProvider)
	require.NotNil(t, initRes.Capabilities.CompletionProvider)
	require.NotNil(t, initRes.Capabilities.SignatureHelpProvider)
	assert.Equal(t, []string{"(", ","}, initRes.Capabilities.SignatureHelpProvider.TriggerCharacters)

	// Unknown notifications must be silently ignored.
	tc.sendNotification("$/setTrace", map[string]any{"value": "verbose"})
	tc.sendNotification("unknown/notification", map[string]any{"ignored": true})

	// Unknown request must return -32601 MethodNotFound.
	tc.sendRequest("workspace/unknownMethod", map[string]any{})
	env, _ = tc.readEnvelope()
	require.NotNil(t, env.Error)
	assert.Equal(t, ErrCodeMethodNotFound, env.Error.Code)

	// Invalid JSON body must return -32700 ParseError.
	badJSON := "{not valid json"
	_, err := fmt.Fprintf(tc.c2sW, "Content-Length: %d\r\n\r\n%s", len(badJSON), badJSON)
	require.NoError(t, err)
	env, _ = tc.readEnvelope()
	require.NotNil(t, env.Error)
	assert.Equal(t, ErrCodeParseError, env.Error.Code)

	// Invalid params must return -32602 InvalidParams.
	badID := json.RawMessage(`"bad-params"`)
	require.NoError(t, tc.codec.WriteMessage(RPCMessage{
		JSONRPC: JSONRPCVersion,
		ID:      &badID,
		Method:  "textDocument/hover",
		Params:  json.RawMessage(`"not-an-object"`),
	}))
	env, _ = tc.readEnvelope()
	require.NotNil(t, env.Error)
	assert.Equal(t, ErrCodeInvalidParams, env.Error.Code)

	// Shutdown must succeed with explicit `"result":null` and no error.
	tc.sendRequest("shutdown", nil)
	env, raw := tc.readEnvelope()
	require.Nil(t, env.Error)
	assert.Equal(t, "null", string(env.Result))
	assert.Contains(t, string(raw), `"result":null`)

	// Any request after shutdown must return -32600 InvalidRequest.
	tc.sendRequest("textDocument/documentSymbol", map[string]any{
		"textDocument": map[string]any{"uri": "file:///tmp/a.p"},
	})
	env, _ = tc.readEnvelope()
	require.NotNil(t, env.Error)
	assert.Equal(t, ErrCodeInvalidRequest, env.Error.Code)

	// Clean exit terminates Serve with nil error.
	tc.sendNotification("exit", nil)
	select {
	case <-tc.exited:
		require.NoError(t, tc.srvErr)
	case <-time.After(3 * time.Second):
		t.Fatal("server did not exit cleanly after exit notification")
	}
}

func TestLSPFramingSecurityBounds(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantErr error
		errSub  string
	}{
		{
			name:    "clean_eof",
			raw:     "",
			wantErr: io.EOF,
		},
		{
			name:   "missing_content_length",
			raw:    "Content-Type: application/vscode-jsonrpc; charset=utf-8\r\n\r\n{}",
			errSub: "missing Content-Length",
		},
		{
			name:   "negative_content_length",
			raw:    "Content-Length: -10\r\n\r\n",
			errSub: "invalid Content-Length",
		},
		{
			name:   "non_numeric_content_length",
			raw:    "Content-Length: +42\r\n\r\n",
			errSub: "invalid Content-Length",
		},
		{
			name:   "oversized_content_length_over_4mib",
			raw:    fmt.Sprintf("Content-Length: %d\r\n\r\n", MaxMessageBytes+1),
			errSub: "out of range",
		},
		{
			name:   "malformed_header_no_colon",
			raw:    "InvalidHeaderWithoutColon\r\n\r\n",
			errSub: "malformed lsp header",
		},
		{
			name:   "conflicting_content_length",
			raw:    "Content-Length: 2\r\nContent-Length: 4\r\n\r\n{}",
			errSub: "conflicting Content-Length",
		},
		{
			name:    "header_line_over_64kib_without_newline",
			raw:     "X-Evil: " + strings.Repeat("A", MaxHeaderLineBytes+128),
			wantErr: errHeaderLineTooLong,
		},
		{
			name:    "too_many_headers",
			raw:     strings.Repeat("X-Header: v\r\n", MaxHeaderCount+1) + "Content-Length: 2\r\n\r\n{}",
			wantErr: errTooManyHeaders,
		},
		{
			name:    "truncated_header_eof",
			raw:     "Content-Length: 10",
			wantErr: io.ErrUnexpectedEOF,
		},
		{
			name:    "truncated_body_zero_bytes_eof",
			raw:     "Content-Length: 10\r\n\r\n",
			wantErr: io.ErrUnexpectedEOF,
		},
		{
			name:    "truncated_body_partial_eof",
			raw:     "Content-Length: 10\r\n\r\n{\"a\":",
			wantErr: io.ErrUnexpectedEOF,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			codec := NewCodec(strings.NewReader(tc.raw), io.Discard)
			_, err := codec.ReadFrame()
			require.Error(t, err)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
			}
			if tc.errSub != "" {
				assert.Contains(t, err.Error(), tc.errSub)
			}
		})
	}

	t.Run("valid_with_content_type_header", func(t *testing.T) {
		body := `{"jsonrpc":"2.0","method":"exit"}`
		raw := fmt.Sprintf("Content-Type: application/vscode-jsonrpc; charset=utf-8\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
		codec := NewCodec(strings.NewReader(raw), io.Discard)
		got, err := codec.ReadFrame()
		require.NoError(t, err)
		assert.Equal(t, body, string(got))
	})

	t.Run("serve_rejects_oversized_header", func(t *testing.T) {
		srv := NewServer(Options{})
		var out bytes.Buffer
		err := srv.Serve(context.Background(), strings.NewReader("X-Pad: "+strings.Repeat("Z", MaxHeaderLineBytes+32)), &out)
		require.Error(t, err)
		assert.ErrorIs(t, err, errHeaderLineTooLong)
	})
}

func TestLSPDiagnosticsSyntaxCompileGrokAndClose(t *testing.T) {
	tc := startTestServer(t, Options{Profile: "pipeline"})
	tc.initialize("")
	uri := "file:///workspace/diag.p"

	// 1. Syntax error on line 2 (0-based line 1).
	diags := tc.openDoc(uri, 1, "x = 1\ny = 2 + )\n")
	assert.Equal(t, uri, diags.URI)
	require.NotEmpty(t, diags.Diagnostics)
	assert.Equal(t, SeverityError, diags.Diagnostics[0].Severity)
	assert.Equal(t, "parser", diags.Diagnostics[0].Code)
	assert.Equal(t, 1, diags.Diagnostics[0].Range.Start.Line)

	// 2. Compile error (unknown function).
	diags = tc.changeDoc(uri, 2, "no_such_builtin_fn(123)\n")
	require.Len(t, diags.Diagnostics, 1)
	assert.Equal(t, SeverityError, diags.Diagnostics[0].Severity)
	assert.Equal(t, "compiler", diags.Diagnostics[0].Code)

	// 3. High/Critical Grok NFA CPU risk -> LSP Warning (severity 2) with suggestion.
	heavyScript := "grok(_, \"%{IPV6:ip} %{DATA:a} %{DATA:b} %{GREEDYDATA:c}\")\n"
	diags = tc.changeDoc(uri, 3, heavyScript)
	require.Len(t, diags.Diagnostics, 1)
	assert.Equal(t, SeverityWarning, diags.Diagnostics[0].Severity)
	assert.Equal(t, "platypus-grok", diags.Diagnostics[0].Source)
	assert.Contains(t, diags.Diagnostics[0].Message, "Grok NFA risk")
	assert.Contains(t, diags.Diagnostics[0].Message, "Suggestion:")
	assert.Equal(t, 0, diags.Diagnostics[0].Range.Start.Line)
	assert.Equal(t, 0, diags.Diagnostics[0].Range.Start.Character)
	assert.Equal(t, 4, diags.Diagnostics[0].Range.End.Character)

	// 4. Medium Grok NFA risk (anchored pattern with 3 wildcards) -> LSP Information (severity 3) with suggestion.
	medPattern := "^%{DATA:a} %{DATA:b} %{DATA:c}$"
	diags = tc.changeDoc(uri, 4, fmt.Sprintf("grok(_, %q)\n", medPattern))
	require.Len(t, diags.Diagnostics, 1)
	assert.Equal(t, SeverityInformation, diags.Diagnostics[0].Severity)
	assert.Equal(t, "grok-nfa-medium", diags.Diagnostics[0].Code)
	assert.Contains(t, diags.Diagnostics[0].Message, "Grok NFA risk (medium)")
	assert.Contains(t, diags.Diagnostics[0].Message, "Suggestion:")

	// 5. Clean anchored Grok pattern -> zero diagnostics.
	diags = tc.changeDoc(uri, 5, "grok(_, \"^%{IPV4:ip} %{INT:code:int}$\")\n")
	assert.Empty(t, diags.Diagnostics)

	// 6. didSave re-checks cleanly.
	tc.sendNotification("textDocument/didSave", DidSaveTextDocumentParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
	})
	diags = tc.expectDiagnostics()
	assert.Empty(t, diags.Diagnostics)

	// 7. Re-introduce error then didClose -> must publish empty diagnostics array [].
	diags = tc.changeDoc(uri, 6, "bad = (\n")
	require.NotEmpty(t, diags.Diagnostics)

	tc.sendNotification("textDocument/didClose", DidCloseTextDocumentParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
	})
	env, raw := tc.readEnvelope()
	assert.Equal(t, "textDocument/publishDiagnostics", env.Method)
	assert.Contains(t, string(raw), `"diagnostics":[]`)
}

func TestLSPFeaturesCompletionHoverSignatureDefinitionSymbols(t *testing.T) {
	ws := t.TempDir()
	outsideDir := t.TempDir()

	childPath := filepath.Join(ws, "child.p")
	require.NoError(t, os.WriteFile(childPath, []byte("child_flag = true\n"), 0o600))

	secretPath := filepath.Join(outsideDir, "secret.p")
	require.NoError(t, os.WriteFile(secretPath, []byte("secret = 1\n"), 0o600))

	// Create a symlink inside workspace pointing outside workspace.
	symlinkPath := filepath.Join(ws, "escape_link.p")
	_ = os.Symlink(secretPath, symlinkPath)

	mainPath := filepath.Join(ws, "main.p")
	mainURI := pathToFileURI(mainPath)
	wsURI := pathToFileURI(ws)

	script := strings.Join([]string{
		`fn scale_score(base int, bonus int = 10) -> (int, bool) {`, // line 0
		`    inner_tmp = base + bonus`,                              // line 1
		`    return inner_tmp, true`,                                // line 2
		`}`,                                                         // line 3
		`raw_val = 42`,                                              // line 4
		`total = scale_score(raw_val, 5)`,                           // line 5
		`if grok(_, "%{IPV6:ip} %{DATA:a} %{DATA:b} %{GREEDYDATA:c}") { add_key(total, total) }`, // line 6
		`use("child.p")`,                  // line 7
		`use("../../../etc/passwd")`,      // line 8
		`use("/etc/passwd")`,              // line 9
		`use("escape_link.p")`,            // line 10
		`printf("%s %d", "a,b(c", total)`, // line 11
	}, "\n") + "\n"

	// Inject custom host builtin doc alongside defaults to verify EngineOptions pluggability.
	customDocs := append([]inspect.BuiltinDoc(nil), inspect.DefaultBuiltinDocs()...)
	customDocs = append(customDocs, inspect.BuiltinDoc{
		Name:        "custom_geoip",
		Profile:     "pipeline",
		Signature:   "custom_geoip(ip: str, lang?: str) -> map",
		Description: "Host-injected GeoIP enrichment builtin.",
		Effects:     "read_point|write_point",
		Category:    "enrich",
	})

	tc := startTestServer(t, Options{
		Profile: "pipeline",
		EngineOptions: inspect.EngineOptions{
			BuiltinDocs: customDocs,
		},
	})
	tc.initialize(wsURI)
	diags := tc.openDoc(mainURI, 1, script)
	// Script is valid and emits 1 Grok NFA warning.
	require.Len(t, diags.Diagnostics, 1)
	assert.Equal(t, SeverityWarning, diags.Diagnostics[0].Severity)

	// --- 1. Completion ---
	t.Run("completion_full_and_scoped", func(t *testing.T) {
		// Inside fn body on line 1 (after leading spaces): should see params, locals, fns, builtins, types, keywords.
		tc.sendRequest("textDocument/completion", TextDocumentPositionParams{
			TextDocument: TextDocumentIdentifier{URI: mainURI},
			Position:     Position{Line: 1, Character: 4},
		})
		env, _ := tc.readEnvelope()
		require.Nil(t, env.Error)
		var list CompletionList
		require.NoError(t, json.Unmarshal(env.Result, &list))

		labels := make(map[string]CompletionItem, len(list.Items))
		for _, it := range list.Items {
			labels[it.Label] = it
		}
		assert.Contains(t, labels, "scale_score")
		assert.Contains(t, labels, "base")
		assert.Contains(t, labels, "bonus")
		assert.Contains(t, labels, "inner_tmp")
		assert.Contains(t, labels, "raw_val")
		assert.Contains(t, labels, "total")
		assert.Contains(t, labels, "grok")
		assert.Contains(t, labels, "custom_geoip")
		assert.Contains(t, labels, "int")
		assert.Contains(t, labels, "str")
		assert.Contains(t, labels, "while")
		assert.Contains(t, labels, "fn")
		assert.Equal(t, CompletionKindKeyword, labels["while"].Kind)
		assert.Equal(t, CompletionKindTypeParameter, labels["int"].Kind)
		assert.Equal(t, CompletionKindFunction, labels["custom_geoip"].Kind)

		// Prefix completion on "scale" at line 5 col 13 (`total = scale`).
		tc.sendRequest("textDocument/completion", TextDocumentPositionParams{
			TextDocument: TextDocumentIdentifier{URI: mainURI},
			Position:     Position{Line: 5, Character: 13},
		})
		env, _ = tc.readEnvelope()
		require.Nil(t, env.Error)
		var filtered CompletionList
		require.NoError(t, json.Unmarshal(env.Result, &filtered))
		require.Len(t, filtered.Items, 1)
		assert.Equal(t, "scale_score", filtered.Items[0].Label)
	})

	// --- 2. Hover ---
	t.Run("hover_builtin_fn_and_grok_nfa", func(t *testing.T) {
		// Hover on Wave 1 fn call `scale_score` (line 5, col 10).
		tc.sendRequest("textDocument/hover", TextDocumentPositionParams{
			TextDocument: TextDocumentIdentifier{URI: mainURI},
			Position:     Position{Line: 5, Character: 10},
		})
		env, _ := tc.readEnvelope()
		require.Nil(t, env.Error)
		var h Hover
		require.NoError(t, json.Unmarshal(env.Result, &h))
		assert.Contains(t, h.Contents.Value, "fn scale_score(base int, bonus int = 10) -> (int, bool)")

		// Hover on `grok` name (line 6, col 4).
		tc.sendRequest("textDocument/hover", TextDocumentPositionParams{
			TextDocument: TextDocumentIdentifier{URI: mainURI},
			Position:     Position{Line: 6, Character: 4},
		})
		env, _ = tc.readEnvelope()
		require.Nil(t, env.Error)
		h = Hover{}
		require.NoError(t, json.Unmarshal(env.Result, &h))
		assert.Contains(t, h.Contents.Value, "Grok NFA Complexity Summary")
		assert.Contains(t, h.Contents.Value, "NumInst")
		assert.Contains(t, h.Contents.Value, "Anchoring")
		assert.Contains(t, h.Contents.Value, "MaxBitStateInputBytes")
		assert.Contains(t, h.Contents.Value, "Suggestions")

		// Hover inside grok pattern string (line 6, col 20).
		tc.sendRequest("textDocument/hover", TextDocumentPositionParams{
			TextDocument: TextDocumentIdentifier{URI: mainURI},
			Position:     Position{Line: 6, Character: 20},
		})
		env, _ = tc.readEnvelope()
		require.Nil(t, env.Error)
		h = Hover{}
		require.NoError(t, json.Unmarshal(env.Result, &h))
		assert.Contains(t, h.Contents.Value, "Grok NFA Complexity Summary")

		// Hover on `add_key` after grok(...) on the same line (line 6, col 66).
		addKeyCol := strings.Index(strings.Split(script, "\n")[6], "add_key")
		tc.sendRequest("textDocument/hover", TextDocumentPositionParams{
			TextDocument: TextDocumentIdentifier{URI: mainURI},
			Position:     Position{Line: 6, Character: addKeyCol + 2},
		})
		env, _ = tc.readEnvelope()
		require.Nil(t, env.Error)
		h = Hover{}
		require.NoError(t, json.Unmarshal(env.Result, &h))
		assert.Contains(t, h.Contents.Value, "add_key(key, value?)")
		assert.NotContains(t, h.Contents.Value, "Grok NFA Complexity Summary")
	})

	// --- 3. SignatureHelp ---
	t.Run("signature_help_fn_builtin_and_strings", func(t *testing.T) {
		// Inside `scale_score(raw_val, 5)` on second argument (line 5, col 29).
		tc.sendRequest("textDocument/signatureHelp", TextDocumentPositionParams{
			TextDocument: TextDocumentIdentifier{URI: mainURI},
			Position:     Position{Line: 5, Character: 29},
		})
		env, _ := tc.readEnvelope()
		require.Nil(t, env.Error)
		var sh SignatureHelp
		require.NoError(t, json.Unmarshal(env.Result, &sh))
		require.Len(t, sh.Signatures, 1)
		assert.Contains(t, sh.Signatures[0].Label, "fn scale_score")
		assert.Equal(t, 1, sh.ActiveParameter)
		require.Len(t, sh.Signatures[0].Parameters, 2)
		assert.Equal(t, "bonus int = 10", sh.Signatures[0].Parameters[1].Label)

		// Inside `grok(_, "...")` on second argument (line 6, col 15).
		tc.sendRequest("textDocument/signatureHelp", TextDocumentPositionParams{
			TextDocument: TextDocumentIdentifier{URI: mainURI},
			Position:     Position{Line: 6, Character: 15},
		})
		env, _ = tc.readEnvelope()
		require.Nil(t, env.Error)
		sh = SignatureHelp{}
		require.NoError(t, json.Unmarshal(env.Result, &sh))
		require.Len(t, sh.Signatures, 1)
		assert.Contains(t, sh.Signatures[0].Label, "grok(")
		assert.Equal(t, 1, sh.ActiveParameter)

		// Inside `printf("%s %d", "a,b(c", total)` at `total`: comma & '(' inside string must be ignored!
		totalCol := strings.Index(strings.Split(script, "\n")[11], "total")
		tc.sendRequest("textDocument/signatureHelp", TextDocumentPositionParams{
			TextDocument: TextDocumentIdentifier{URI: mainURI},
			Position:     Position{Line: 11, Character: totalCol + 1},
		})
		env, _ = tc.readEnvelope()
		require.Nil(t, env.Error)
		sh = SignatureHelp{}
		require.NoError(t, json.Unmarshal(env.Result, &sh))
		require.Len(t, sh.Signatures, 1)
		assert.Contains(t, sh.Signatures[0].Label, "printf(")
		assert.Equal(t, 1, sh.ActiveParameter) // variadic args...
	})

	// --- 4. Go-to-Definition ---
	t.Run("definition_fn_local_use_and_traversal_blocked", func(t *testing.T) {
		// Jump from `scale_score` call (line 5) -> line 0.
		tc.sendRequest("textDocument/definition", TextDocumentPositionParams{
			TextDocument: TextDocumentIdentifier{URI: mainURI},
			Position:     Position{Line: 5, Character: 10},
		})
		env, _ := tc.readEnvelope()
		require.Nil(t, env.Error)
		var loc Location
		require.NoError(t, json.Unmarshal(env.Result, &loc))
		assert.Equal(t, mainURI, loc.URI)
		assert.Equal(t, 0, loc.Range.Start.Line)
		assert.Equal(t, 3, loc.Range.Start.Character)

		// Jump from `raw_val` usage (line 5) -> first def on line 4.
		tc.sendRequest("textDocument/definition", TextDocumentPositionParams{
			TextDocument: TextDocumentIdentifier{URI: mainURI},
			Position:     Position{Line: 5, Character: 22},
		})
		env, _ = tc.readEnvelope()
		require.Nil(t, env.Error)
		loc = Location{}
		require.NoError(t, json.Unmarshal(env.Result, &loc))
		assert.Equal(t, mainURI, loc.URI)
		assert.Equal(t, 4, loc.Range.Start.Line)
		assert.Equal(t, 0, loc.Range.Start.Character)

		// Jump from `bonus` usage inside fn (line 1) -> param on line 0.
		bonusCol := strings.Index(strings.Split(script, "\n")[1], "bonus")
		tc.sendRequest("textDocument/definition", TextDocumentPositionParams{
			TextDocument: TextDocumentIdentifier{URI: mainURI},
			Position:     Position{Line: 1, Character: bonusCol + 1},
		})
		env, _ = tc.readEnvelope()
		require.Nil(t, env.Error)
		loc = Location{}
		require.NoError(t, json.Unmarshal(env.Result, &loc))
		assert.Equal(t, 0, loc.Range.Start.Line)

		// Jump from `use("child.p")` (line 7) -> child.p URI.
		tc.sendRequest("textDocument/definition", TextDocumentPositionParams{
			TextDocument: TextDocumentIdentifier{URI: mainURI},
			Position:     Position{Line: 7, Character: 6},
		})
		env, _ = tc.readEnvelope()
		require.Nil(t, env.Error)
		loc = Location{}
		require.NoError(t, json.Unmarshal(env.Result, &loc))
		assert.Equal(t, pathToFileURI(childPath), loc.URI)

		// Path traversal `use("../../../etc/passwd")` (line 8) MUST be blocked (null).
		for _, blockedLine := range []int{8, 9, 10} {
			tc.sendRequest("textDocument/definition", TextDocumentPositionParams{
				TextDocument: TextDocumentIdentifier{URI: mainURI},
				Position:     Position{Line: blockedLine, Character: 6},
			})
			env, _ = tc.readEnvelope()
			require.Nil(t, env.Error)
			assert.Equal(t, "null", string(env.Result), "line %d traversal must be blocked", blockedLine)
		}
	})

	// --- 5. Document Symbols ---
	t.Run("document_symbols_top_level_outline", func(t *testing.T) {
		tc.sendRequest("textDocument/documentSymbol", map[string]any{
			"textDocument": map[string]any{"uri": mainURI},
		})
		env, _ := tc.readEnvelope()
		require.Nil(t, env.Error)
		var syms []DocumentSymbol
		require.NoError(t, json.Unmarshal(env.Result, &syms))
		require.Len(t, syms, 3)

		assert.Equal(t, "scale_score", syms[0].Name)
		assert.Equal(t, SymbolKindFunction, syms[0].Kind)
		assert.Equal(t, 0, syms[0].Range.Start.Line)
		assert.Equal(t, 3, syms[0].Range.End.Line)
		assert.True(t, rangeContains(syms[0].Range, syms[0].SelectionRange))

		assert.Equal(t, "raw_val", syms[1].Name)
		assert.Equal(t, SymbolKindVariable, syms[1].Kind)
		assert.Equal(t, "total", syms[2].Name)
		assert.Equal(t, SymbolKindVariable, syms[2].Kind)
	})
}

func TestLSPNonASCIIUTF16AndBrokenScriptsNeverPanic(t *testing.T) {
	tc := startTestServer(t, Options{Profile: "arbiter"})
	tc.initialize("")
	uri := "file:///workspace/utf16.p"

	// Line 0 has CJK (3 UTF-8 bytes = 1 UTF-16 unit each) + emoji 🚀 (4 UTF-8 bytes = 2 UTF-16 units).
	// `label = "中文🚀"; out = len(label)`
	// UTF-16 offsets on line 0:
	// `label = "` = 9
	// `中` = +1 (10)
	// `文` = +1 (11)
	// `🚀` = +2 (13)
	// `"; ` = +3 (16) -> `out` starts at UTF-16 char 16!
	// `out = ` = +6 (22) -> `len` starts at UTF-16 char 22!
	utf16Script := "label = \"中文🚀\"; out = len(label)\n"
	diags := tc.openDoc(uri, 1, utf16Script)
	assert.Empty(t, diags.Diagnostics)

	// DocumentSymbol must report `out` at exact UTF-16 character 16 (not byte offset 22!).
	tc.sendRequest("textDocument/documentSymbol", map[string]any{
		"textDocument": map[string]any{"uri": uri},
	})
	env, _ := tc.readEnvelope()
	require.Nil(t, env.Error)
	var syms []DocumentSymbol
	require.NoError(t, json.Unmarshal(env.Result, &syms))
	require.Len(t, syms, 2)
	assert.Equal(t, "out", syms[1].Name)
	assert.Equal(t, 16, syms[1].SelectionRange.Start.Character)
	assert.Equal(t, 19, syms[1].SelectionRange.End.Character)

	// Hover on `len` at UTF-16 character 22 must resolve `len` builtin!
	tc.sendRequest("textDocument/hover", TextDocumentPositionParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
		Position:     Position{Line: 0, Character: 22},
	})
	env, _ = tc.readEnvelope()
	require.Nil(t, env.Error)
	var h Hover
	require.NoError(t, json.Unmarshal(env.Result, &h))
	assert.Contains(t, h.Contents.Value, "len(")

	// Surrogate-pair midpoint (char 12 inside 🚀) and out-of-bounds positions must never panic.
	brokenScripts := []string{
		"",
		"   \r\n\t  ",
		"fn (",
		"grok(_, \"unterminated",
		"if true { a = 1 +",
		"🚀 = ???",
		"fn broken(a int, ",
	}
	positions := []Position{
		{Line: -1, Character: -1},
		{Line: 0, Character: 0},
		{Line: 0, Character: 12},
		{Line: 99, Character: 999},
	}

	ver := 2
	for _, src := range brokenScripts {
		tc.changeDoc(uri, ver, src)
		ver++
		for _, pos := range positions {
			for _, method := range []string{
				"textDocument/completion",
				"textDocument/hover",
				"textDocument/signatureHelp",
				"textDocument/definition",
			} {
				tc.sendRequest(method, TextDocumentPositionParams{
					TextDocument: TextDocumentIdentifier{URI: uri},
					Position:     pos,
				})
				env, _ = tc.readEnvelope()
				require.Nil(t, env.Error, "method=%s src=%q pos=%+v", method, src, pos)
			}
		}
		tc.sendRequest("textDocument/documentSymbol", map[string]any{
			"textDocument": map[string]any{"uri": uri},
		})
		env, _ = tc.readEnvelope()
		require.Nil(t, env.Error)
	}
}

func TestLSPConcurrencyRace(t *testing.T) {
	const workers = 6
	var wg sync.WaitGroup
	wg.Add(workers)

	for i := 0; i < workers; i++ {
		workerID := i
		go func() {
			defer wg.Done()
			c2sR, c2sW := io.Pipe()
			s2cR, s2cW := io.Pipe()
			defer func() {
				_ = c2sW.Close()
				_ = s2cR.Close()
			}()

			srv := NewServer(Options{Profile: "pipeline"})
			done := make(chan error, 1)
			go func() {
				defer func() { _ = s2cW.Close() }()
				done <- srv.Serve(context.Background(), c2sR, s2cW)
			}()

			codec := NewCodec(s2cR, c2sW)
			sendReq := func(id int, method string, params any) {
				rawID := json.RawMessage(fmt.Sprintf("%d", id))
				var rawParams json.RawMessage
				if params != nil {
					b, err := json.Marshal(params)
					require.NoError(t, err)
					rawParams = b
				}
				require.NoError(t, codec.WriteMessage(RPCMessage{
					JSONRPC: JSONRPCVersion,
					ID:      &rawID,
					Method:  method,
					Params:  rawParams,
				}))
			}

			sendReq(1, "initialize", InitializeParams{})
			_, err := codec.ReadFrame()
			require.NoError(t, err)

			uri := fmt.Sprintf("file:///workspace/w%d.p", workerID)
			src := fmt.Sprintf("fn f%d(x int) -> int { return x + 1 }\nv = f%d(1)\ngrok(_, \"^%%{INT:n:int}$\")\n", workerID, workerID)
			require.NoError(t, codec.WriteMessage(RPCNotification{
				JSONRPC: JSONRPCVersion,
				Method:  "textDocument/didOpen",
				Params: DidOpenTextDocumentParams{
					TextDocument: TextDocumentItem{URI: uri, LanguageID: "platypus", Version: 1, Text: src},
				},
			}))
			_, err = codec.ReadFrame() // publishDiagnostics
			require.NoError(t, err)

			for iter := 0; iter < 5; iter++ {
				sendReq(10+iter*3, "textDocument/completion", TextDocumentPositionParams{
					TextDocument: TextDocumentIdentifier{URI: uri},
					Position:     Position{Line: 1, Character: 4},
				})
				_, err = codec.ReadFrame()
				require.NoError(t, err)

				sendReq(11+iter*3, "textDocument/hover", TextDocumentPositionParams{
					TextDocument: TextDocumentIdentifier{URI: uri},
					Position:     Position{Line: 2, Character: 2},
				})
				_, err = codec.ReadFrame()
				require.NoError(t, err)

				sendReq(12+iter*3, "textDocument/documentSymbol", map[string]any{
					"textDocument": map[string]any{"uri": uri},
				})
				_, err = codec.ReadFrame()
				require.NoError(t, err)
			}

			sendReq(99, "shutdown", nil)
			_, err = codec.ReadFrame()
			require.NoError(t, err)

			require.NoError(t, codec.WriteMessage(RPCNotification{
				JSONRPC: JSONRPCVersion,
				Method:  "exit",
			}))
			require.NoError(t, <-done)
		}()
	}

	wg.Wait()
}
