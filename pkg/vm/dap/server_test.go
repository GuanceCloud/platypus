// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dap

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type dapTestClient struct {
	t   *testing.T
	w   io.Writer
	br  *bufio.Reader
	mu  sync.Mutex
	seq int
}

func newDAPTestClient(t *testing.T, r io.Reader, w io.Writer) *dapTestClient {
	return &dapTestClient{
		t:  t,
		w:  w,
		br: bufio.NewReader(r),
	}
}

func (c *dapTestClient) sendRequest(command string, args any) int {
	c.t.Helper()
	c.seq++
	reqSeq := c.seq
	var rawArgs json.RawMessage
	if args != nil {
		b, err := json.Marshal(args)
		require.NoError(c.t, err)
		rawArgs = b
	}
	req := Request{
		ProtocolMessage: ProtocolMessage{Seq: reqSeq, Type: "request"},
		Command:         command,
		Arguments:       rawArgs,
	}
	require.NoError(c.t, WriteMessage(c.w, &c.mu, req))
	return reqSeq
}

func (c *dapTestClient) readRaw() map[string]any {
	c.t.Helper()
	b, err := ReadMessage(c.br)
	require.NoError(c.t, err)
	var m map[string]any
	require.NoError(c.t, json.Unmarshal(b, &m))
	return m
}

func (c *dapTestClient) waitResponse(reqSeq int) map[string]any {
	c.t.Helper()
	for {
		msg := c.readRaw()
		if msg["type"] == "response" && int(msg["request_seq"].(float64)) == reqSeq {
			return msg
		}
	}
}

func (c *dapTestClient) waitEvent(eventName string) map[string]any {
	c.t.Helper()
	for {
		msg := c.readRaw()
		if msg["type"] == "event" && msg["event"] == eventName {
			return msg
		}
	}
}

func buildDAPTestRegistry() *vm.FunctionRegistry {
	return vm.NewRegistryBuilder().
		MustRegister(&vm.FunctionSpec{
			Name:    "len",
			MinArgs: 1,
			MaxArgs: 1,
			Effects: vm.EffectPure,
			Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
				var n int64
				switch args[0].Kind {
				case vm.KindString:
					n = int64(len(args[0].Str))
				case vm.KindList:
					l, _ := v.Objects.ListSlice(args[0])
					n = int64(len(l))
				case vm.KindMap:
					m, _ := v.Objects.GetMap(args[0].Ref)
					n = int64(len(m))
				}
				if len(dst) > 0 {
					dst[0].SetInt(n)
				}
				return 1, nil
			},
		}).
		Build()
}

func TestDAPEndToEndBreakpointsConditionStepVarsEvalAndDisconnect(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	defer func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	srv := NewServer(c2sR, s2cW, ServerConfig{
		Registry:       buildDAPTestRegistry(),
		DefaultProfile: vm.ProfilePipelineV1,
		LanguageABI:    parser.LanguageABIWave1,
	})
	srvDone := make(chan error, 1)
	go func() {
		defer func() { _ = s2cW.Close() }()
		srvDone <- srv.Serve(ctx)
	}()

	client := newDAPTestClient(t, s2cR, c2sW)

	// 1. initialize -> response + initialized event
	initSeq := client.sendRequest("initialize", map[string]any{"adapterID": "platypus"})
	initResp := client.waitResponse(initSeq)
	require.Equal(t, true, initResp["success"])
	caps := initResp["body"].(map[string]any)
	assert.Equal(t, true, caps["supportsConfigurationDoneRequest"])
	assert.Equal(t, true, caps["supportsConditionalBreakpoints"])
	client.waitEvent("initialized")

	// 2. launch multi-script bundle (Wave 1 fn + use() child script + nested containers)
	launchSeq := client.sendRequest("launch", LaunchArguments{
		Program: "main.p",
		Scripts: map[string]string{
			"main.p": `fn compute(v int) -> int {
    doubled = v * 2
    return doubled
}
meta = {"nested": [10, 20]}
acc = 0
for i = 1; i <= 4; i += 1 {
    cur = compute(i)
    acc += cur
}
use("child.p")
final_val = acc
`,
			"child.p": `tag_len = len(env)
child_done = true
`,
		},
		Input:       json.RawMessage(`{"env":"production"}`),
		StopOnEntry: false,
	})
	launchResp := client.waitResponse(launchSeq)
	require.Equal(t, true, launchResp["success"])

	// 3. setBreakpoints: conditional breakpoint on line 8 (i == 3) + invalid syntax condition line 9
	bpSeq := client.sendRequest("setBreakpoints", SetBreakpointsArguments{
		Source: Source{Name: "main.p", Path: "main.p"},
		Breakpoints: []SourceBreakpoint{
			{Line: 8, Condition: "i == 3"},
			{Line: 9, Condition: "i ==="},
			{Line: 11},
		},
	})
	bpResp := client.waitResponse(bpSeq)
	require.Equal(t, true, bpResp["success"])
	bpList := bpResp["body"].(map[string]any)["breakpoints"].([]any)
	require.Len(t, bpList, 3)
	assert.Equal(t, true, bpList[0].(map[string]any)["verified"])
	assert.Equal(t, false, bpList[1].(map[string]any)["verified"])
	assert.Equal(t, true, bpList[2].(map[string]any)["verified"])

	// 4. configurationDone -> starts VM and hits conditional breakpoint at line 8 (i == 3)
	cfgSeq := client.sendRequest("configurationDone", nil)
	cfgResp := client.waitResponse(cfgSeq)
	require.Equal(t, true, cfgResp["success"])

	stopped := client.waitEvent("stopped")
	stoppedBody := stopped["body"].(map[string]any)
	assert.Equal(t, "breakpoint", stoppedBody["reason"])

	// 5. threads
	thSeq := client.sendRequest("threads", nil)
	thResp := client.waitResponse(thSeq)
	require.Equal(t, true, thResp["success"])
	threads := thResp["body"].(map[string]any)["threads"].([]any)
	require.Len(t, threads, 1)

	// 6. stackTrace -> line 8 of main.p
	stSeq := client.sendRequest("stackTrace", StackTraceArguments{ThreadID: 1})
	stResp := client.waitResponse(stSeq)
	require.Equal(t, true, stResp["success"])
	frames := stResp["body"].(map[string]any)["stackFrames"].([]any)
	require.Len(t, frames, 1)
	assert.Equal(t, float64(8), frames[0].(map[string]any)["line"])

	// 7. scopes + variables (including nested map/list expansion + Input scope!)
	scSeq := client.sendRequest("scopes", ScopesArguments{FrameID: 0})
	scResp := client.waitResponse(scSeq)
	scopes := scResp["body"].(map[string]any)["scopes"].([]any)
	require.Len(t, scopes, 2)
	localsRef := int(scopes[0].(map[string]any)["variablesReference"].(float64))
	inputRef := int(scopes[1].(map[string]any)["variablesReference"].(float64))

	vSeq := client.sendRequest("variables", VariablesArguments{VariablesReference: localsRef})
	vResp := client.waitResponse(vSeq)
	vars := vResp["body"].(map[string]any)["variables"].([]any)
	varMap := make(map[string]map[string]any, len(vars))
	for _, item := range vars {
		vmItem := item.(map[string]any)
		varMap[vmItem["name"].(string)] = vmItem
	}
	assert.Equal(t, "3", varMap["i"]["value"])
	assert.Equal(t, "6", varMap["acc"]["value"])

	// Expand nested map "meta" -> "nested" -> [10, 20]
	metaRef := int(varMap["meta"]["variablesReference"].(float64))
	require.Greater(t, metaRef, 0)
	metaSeq := client.sendRequest("variables", VariablesArguments{VariablesReference: metaRef})
	metaResp := client.waitResponse(metaSeq)
	metaKids := metaResp["body"].(map[string]any)["variables"].([]any)
	require.Len(t, metaKids, 1)
	nestedRef := int(metaKids[0].(map[string]any)["variablesReference"].(float64))
	require.Greater(t, nestedRef, 0)
	listSeq := client.sendRequest("variables", VariablesArguments{VariablesReference: nestedRef})
	listResp := client.waitResponse(listSeq)
	listKids := listResp["body"].(map[string]any)["variables"].([]any)
	require.Len(t, listKids, 2)
	assert.Equal(t, "10", listKids[0].(map[string]any)["value"])
	assert.Equal(t, "20", listKids[1].(map[string]any)["value"])

	// Input scope shows env="production".
	inSeq := client.sendRequest("variables", VariablesArguments{VariablesReference: inputRef})
	inResp := client.waitResponse(inSeq)
	inVars := inResp["body"].(map[string]any)["variables"].([]any)
	require.Len(t, inVars, 1)
	assert.Equal(t, "env", inVars[0].(map[string]any)["name"])
	assert.Equal(t, `"production"`, inVars[0].(map[string]any)["value"])

	// 8. evaluate watch expression
	evSeq := client.sendRequest("evaluate", EvaluateArguments{Expression: "acc + i * 10", FrameID: 0})
	evResp := client.waitResponse(evSeq)
	require.Equal(t, true, evResp["success"])
	assert.Equal(t, "36", evResp["body"].(map[string]any)["result"])

	// 9. stepIn -> enters compute(3) on line 2
	inStepSeq := client.sendRequest("stepIn", map[string]any{"threadId": 1})
	require.Equal(t, true, client.waitResponse(inStepSeq)["success"])
	stopped = client.waitEvent("stopped")
	assert.Equal(t, "step", stopped["body"].(map[string]any)["reason"])

	stSeq = client.sendRequest("stackTrace", StackTraceArguments{ThreadID: 1})
	frames = client.waitResponse(stSeq)["body"].(map[string]any)["stackFrames"].([]any)
	require.Len(t, frames, 2)
	assert.Equal(t, "compute", frames[0].(map[string]any)["name"])
	assert.Equal(t, float64(2), frames[0].(map[string]any)["line"])

	// 10. stepOut -> returns to main.p line 9
	outSeq := client.sendRequest("stepOut", map[string]any{"threadId": 1})
	require.Equal(t, true, client.waitResponse(outSeq)["success"])
	stopped = client.waitEvent("stopped")
	assert.Equal(t, "step", stopped["body"].(map[string]any)["reason"])

	// 11. continue -> hits breakpoint on line 11 (use("child.p"))
	contSeq := client.sendRequest("continue", map[string]any{"threadId": 1})
	require.Equal(t, true, client.waitResponse(contSeq)["success"])
	stopped = client.waitEvent("stopped")
	assert.Equal(t, "breakpoint", stopped["body"].(map[string]any)["reason"])

	// 12. stepIn into use("child.p") -> line 1 of child.p
	stepChildSeq := client.sendRequest("stepIn", map[string]any{"threadId": 1})
	require.Equal(t, true, client.waitResponse(stepChildSeq)["success"])
	client.waitEvent("stopped")

	stSeq = client.sendRequest("stackTrace", StackTraceArguments{ThreadID: 1})
	frames = client.waitResponse(stSeq)["body"].(map[string]any)["stackFrames"].([]any)
	require.Len(t, frames, 2)
	assert.Equal(t, "child.p", frames[0].(map[string]any)["source"].(map[string]any)["name"])
	assert.Equal(t, float64(1), frames[0].(map[string]any)["line"])

	// 13. next inside child.p -> line 2 of child.p
	nextSeq := client.sendRequest("next", map[string]any{"threadId": 1})
	require.Equal(t, true, client.waitResponse(nextSeq)["success"])
	client.waitEvent("stopped")

	evSeq = client.sendRequest("evaluate", EvaluateArguments{Expression: "tag_len", FrameID: 0})
	evResp = client.waitResponse(evSeq)
	require.Equal(t, true, evResp["success"])
	assert.Equal(t, "10", evResp["body"].(map[string]any)["result"])

	// 14. continue -> finishes with exited(0) and terminated
	contSeq = client.sendRequest("continue", map[string]any{"threadId": 1})
	require.Equal(t, true, client.waitResponse(contSeq)["success"])
	exited := client.waitEvent("exited")
	assert.Equal(t, float64(0), exited["body"].(map[string]any)["exitCode"])
	client.waitEvent("terminated")

	// 15. disconnect -> clean exit
	discSeq := client.sendRequest("disconnect", nil)
	discResp := client.waitResponse(discSeq)
	require.Equal(t, true, discResp["success"])
	require.NoError(t, <-srvDone)
}

func TestDAPDisconnectWhilePausedAndWorkspaceLaunch(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.p")
	inPath := filepath.Join(dir, "input.json")
	require.NoError(t, os.WriteFile(mainPath, []byte("a = x + 1\nb = a + 2\n"), 0o600))
	require.NoError(t, os.WriteFile(inPath, []byte(`{"x": 41}`), 0o600))

	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	defer func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	srv := NewServer(c2sR, s2cW, ServerConfig{DefaultProfile: vm.ProfilePipelineV1})
	srvDone := make(chan error, 1)
	go func() {
		defer func() { _ = s2cW.Close() }()
		srvDone <- srv.Serve(ctx)
	}()

	client := newDAPTestClient(t, s2cR, c2sW)

	initSeq := client.sendRequest("initialize", nil)
	require.Equal(t, true, client.waitResponse(initSeq)["success"])
	client.waitEvent("initialized")

	launchSeq := client.sendRequest("launch", LaunchArguments{
		Program:     mainPath,
		Workspace:   dir,
		InputFile:   inPath,
		StopOnEntry: true,
	})
	require.Equal(t, true, client.waitResponse(launchSeq)["success"])

	cfgSeq := client.sendRequest("configurationDone", nil)
	require.Equal(t, true, client.waitResponse(cfgSeq)["success"])
	stopped := client.waitEvent("stopped")
	assert.Equal(t, "entry", stopped["body"].(map[string]any)["reason"])

	// Evaluate input variable while paused at entry.
	evSeq := client.sendRequest("evaluate", EvaluateArguments{Expression: "x + 1"})
	evResp := client.waitResponse(evSeq)
	require.Equal(t, true, evResp["success"])
	assert.Equal(t, "42", evResp["body"].(map[string]any)["result"])

	// Disconnect directly while paused -> MUST NOT hang on unbuffered io.Pipe!
	discSeq := client.sendRequest("disconnect", nil)
	require.Equal(t, true, client.waitResponse(discSeq)["success"])
	require.NoError(t, <-srvDone)
}

func TestDAPRuntimeErrorOutputAndExitCode(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	defer func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	srv := NewServer(c2sR, s2cW, ServerConfig{DefaultProfile: vm.ProfileArbiterV2})
	srvDone := make(chan error, 1)
	go func() {
		defer func() { _ = s2cW.Close() }()
		srvDone <- srv.Serve(ctx)
	}()

	client := newDAPTestClient(t, s2cR, c2sW)

	initSeq := client.sendRequest("initialize", nil)
	require.Equal(t, true, client.waitResponse(initSeq)["success"])
	client.waitEvent("initialized")

	launchSeq := client.sendRequest("launch", LaunchArguments{
		Program: "err.p",
		Source:  "a = 10\nz = 0\nb = a / z\n",
		Profile: "arbiter",
	})
	require.Equal(t, true, client.waitResponse(launchSeq)["success"])

	cfgSeq := client.sendRequest("configurationDone", nil)
	require.Equal(t, true, client.waitResponse(cfgSeq)["success"])

	outEv := client.waitEvent("output")
	outBody := outEv["body"].(map[string]any)
	assert.Equal(t, "stderr", outBody["category"])
	assert.Contains(t, outBody["output"].(string), "division by zero")

	exited := client.waitEvent("exited")
	assert.Equal(t, float64(1), exited["body"].(map[string]any)["exitCode"])
	client.waitEvent("terminated")

	discSeq := client.sendRequest("disconnect", nil)
	require.Equal(t, true, client.waitResponse(discSeq)["success"])
	require.NoError(t, <-srvDone)
}

func TestDAPReadMessageFramingEdgeCases(t *testing.T) {
	payload := `{"seq":1,"type":"request","command":"threads"}`
	raw := "content-type: application/vscode-jsonrpc; charset=utf8\r\ncontent-length: " +
		strconv.Itoa(len(payload)) + "\r\n\r\n" + payload
	got, err := ReadMessage(bufio.NewReader(strings.NewReader(raw)))
	require.NoError(t, err)
	assert.Equal(t, payload, string(got))

	// Clean EOF before any bytes.
	_, err = ReadMessage(bufio.NewReader(strings.NewReader("")))
	assert.ErrorIs(t, err, io.EOF)

	// Invalid negative Content-Length.
	_, err = ReadMessage(bufio.NewReader(strings.NewReader("Content-Length: -5\r\n\r\n")))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid Content-Length")

	// Missing Content-Length header must return error (NOT io.EOF!).
	_, err = ReadMessage(bufio.NewReader(strings.NewReader("Content-Type: application/json\r\n\r\n{}")))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing Content-Length")

	// Malformed header line without ':' must return error.
	_, err = ReadMessage(bufio.NewReader(strings.NewReader("not-a-header\r\n\r\n")))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "malformed DAP header")

	// Truncated headers + EOF must return io.ErrUnexpectedEOF (not clean io.EOF).
	_, err = ReadMessage(bufio.NewReader(strings.NewReader("Content-Length: 20\r\n")))
	assert.ErrorIs(t, err, io.ErrUnexpectedEOF)

	// Overlong header line without '\n' must be rejected without OOM.
	overlong := strings.Repeat("A", maxDAPHeaderLineBytes+128)
	_, err = ReadMessage(bufio.NewReader(strings.NewReader(overlong)))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds maximum length")

	// Server.Serve must propagate malformed header errors (not silently return nil).
	var out strings.Builder
	srv := NewServer(strings.NewReader("Content-Type: application/json\r\n\r\n{}"), &out, ServerConfig{})
	err = srv.Serve(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing Content-Length")
}

func TestDAPNestedSlashScriptPathBreakpoints(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	defer func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	srv := NewServer(c2sR, s2cW, ServerConfig{
		DefaultProfile: vm.ProfilePipelineV1,
		LanguageABI:    parser.LanguageABIWave1,
	})
	srvDone := make(chan error, 1)
	go func() {
		defer func() { _ = s2cW.Close() }()
		srvDone <- srv.Serve(ctx)
	}()

	client := newDAPTestClient(t, s2cR, c2sW)

	initSeq := client.sendRequest("initialize", nil)
	require.Equal(t, true, client.waitResponse(initSeq)["success"])
	client.waitEvent("initialized")

	// Set breakpoint on nested slash script path BEFORE launch, AND verify it resolves cleanly!
	launchSeq := client.sendRequest("launch", LaunchArguments{
		Program: "main.p",
		Scripts: map[string]string{
			"main.p":      "x = 1\nuse(\"sub/child.p\")\ny = 2\n",
			"sub/child.p": "a = 10\nb = a + 5\n",
		},
	})
	require.Equal(t, true, client.waitResponse(launchSeq)["success"])

	bpSeq := client.sendRequest("setBreakpoints", SetBreakpointsArguments{
		Source:      Source{Name: "child.p", Path: "sub/child.p"},
		Breakpoints: []SourceBreakpoint{{Line: 2}},
	})
	bpResp := client.waitResponse(bpSeq)
	require.Equal(t, true, bpResp["success"])
	bps := bpResp["body"].(map[string]any)["breakpoints"].([]any)
	require.Len(t, bps, 1)
	assert.Equal(t, true, bps[0].(map[string]any)["verified"])

	cfgSeq := client.sendRequest("configurationDone", nil)
	require.Equal(t, true, client.waitResponse(cfgSeq)["success"])

	stopped := client.waitEvent("stopped")
	assert.Equal(t, "breakpoint", stopped["body"].(map[string]any)["reason"])

	stSeq := client.sendRequest("stackTrace", StackTraceArguments{ThreadID: 1})
	frames := client.waitResponse(stSeq)["body"].(map[string]any)["stackFrames"].([]any)
	require.Len(t, frames, 2)
	assert.Equal(t, "sub/child.p", frames[0].(map[string]any)["source"].(map[string]any)["path"])
	assert.Equal(t, float64(2), frames[0].(map[string]any)["line"])

	contSeq := client.sendRequest("continue", map[string]any{"threadId": 1})
	require.Equal(t, true, client.waitResponse(contSeq)["success"])
	client.waitEvent("exited")
	client.waitEvent("terminated")

	discSeq := client.sendRequest("disconnect", nil)
	require.Equal(t, true, client.waitResponse(discSeq)["success"])
	require.NoError(t, <-srvDone)
}
