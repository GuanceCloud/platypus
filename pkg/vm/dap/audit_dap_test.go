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
	"math"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuditDAPSliceVariablesAndStackTraceOverflowSafe(t *testing.T) {
	// Direct unit test on sliceVariables with math.MaxInt count.
	vars := []Variable{{Name: "a", Value: "1"}, {Name: "b", Value: "2"}}
	got := sliceVariables(vars, 1, math.MaxInt)
	require.Len(t, got, 1)
	assert.Equal(t, "b", got[0].Name)

	gotEmpty := sliceVariables(vars, math.MaxInt, math.MaxInt)
	assert.Empty(t, gotEmpty)

	// End-to-end DAP stackTrace with startFrame=1, levels=math.MaxInt must not panic.
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	defer func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	srv := NewServer(c2sR, s2cW, ServerConfig{
		DefaultProfile: vm.ProfileArbiterV2,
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

	launchSeq := client.sendRequest("launch", LaunchArguments{
		Program:     "overflow.p",
		Source:      "a = 1\nb = 2\n",
		Profile:     "arbiter",
		StopOnEntry: true,
	})
	require.Equal(t, true, client.waitResponse(launchSeq)["success"])
	cfgSeq := client.sendRequest("configurationDone", nil)
	require.Equal(t, true, client.waitResponse(cfgSeq)["success"])
	client.waitEvent("stopped")

	stSeq := client.sendRequest("stackTrace", StackTraceArguments{
		ThreadID:   1,
		StartFrame: 1,
		Levels:     math.MaxInt,
	})
	stResp := client.waitResponse(stSeq)
	require.Equal(t, true, stResp["success"])
	body := stResp["body"].(map[string]any)
	assert.Equal(t, float64(1), body["totalFrames"])
	assert.Empty(t, body["stackFrames"])

	discSeq := client.sendRequest("disconnect", nil)
	require.Equal(t, true, client.waitResponse(discSeq)["success"])
	require.NoError(t, <-srvDone)
}

func TestAuditDAPPipelinedNextNoDeadlock(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	defer func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	srv := NewServer(c2sR, s2cW, ServerConfig{
		DefaultProfile: vm.ProfileArbiterV2,
		LanguageABI:    parser.LanguageABIWave1,
	})
	srvDone := make(chan error, 1)
	go func() {
		defer func() { _ = s2cW.Close() }()
		srvDone <- srv.Serve(ctx)
	}()

	var src strings.Builder
	src.WriteString("x = 0\n")
	for i := 0; i < 20; i++ {
		src.WriteString("x = x + 1\n")
	}

	client := newDAPTestClient(t, s2cR, c2sW)
	initSeq := client.sendRequest("initialize", nil)
	require.Equal(t, true, client.waitResponse(initSeq)["success"])
	client.waitEvent("initialized")

	launchSeq := client.sendRequest("launch", LaunchArguments{
		Program:     "pipe.p",
		Source:      src.String(),
		Profile:     "arbiter",
		StopOnEntry: true,
	})
	require.Equal(t, true, client.waitResponse(launchSeq)["success"])

	cfgSeq := client.sendRequest("configurationDone", nil)
	require.Equal(t, true, client.waitResponse(cfgSeq)["success"])
	client.waitEvent("stopped")

	// Pipeline bursts of `next` requests concurrently while reading responses/events.
	const burst = 12
	readDone := make(chan struct{})
	respCh := make(chan map[string]any, 64)
	go func() {
		defer close(readDone)
		for {
			b, err := ReadMessage(client.br)
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(b, &m) == nil {
				if m["type"] == "response" {
					respCh <- m
				}
			}
		}
	}()

	seqs := make([]int, 0, burst)
	for i := 0; i < burst; i++ {
		seqs = append(seqs, client.sendRequest("next", map[string]any{"threadId": 1}))
	}

	gotResps := 0
	timeout := time.After(4 * time.Second)
	for gotResps < len(seqs) {
		select {
		case <-respCh:
			gotResps++
		case <-timeout:
			t.Fatalf("pipelined next deadlocked after %d/%d responses", gotResps, len(seqs))
		}
	}

	discSeq := client.sendRequest("disconnect", nil)
	deadline := time.After(3 * time.Second)
	for {
		select {
		case resp := <-respCh:
			if int(resp["request_seq"].(float64)) == discSeq {
				require.Equal(t, true, resp["success"])
				require.NoError(t, <-srvDone)
				_ = s2cR.Close()
				<-readDone
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for disconnect after pipelined next")
		}
	}
}

func TestAuditDAPServeRespectsContextCancellationDuringRead(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	defer func() {
		_ = c2sW.Close()
		_ = c2sR.Close()
	}()

	var out strings.Builder
	srv := NewServer(c2sR, &out, ServerConfig{})

	ctx, cancel := context.WithCancel(context.Background())
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- srv.Serve(ctx)
	}()

	// Give Serve a moment to block inside ReadMessage on c2sR.
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-srvDone:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("Serve(ctx) ignored context cancellation while blocked in ReadMessage")
	}
}

func TestAuditDAPReadMessageTruncatedBodyAndDuplicateContentLength(t *testing.T) {
	// 0-byte truncated body after headers MUST return io.ErrUnexpectedEOF (not clean io.EOF).
	_, err := ReadMessage(bufio.NewReader(strings.NewReader("Content-Length: 50\r\n\r\n")))
	assert.ErrorIs(t, err, io.ErrUnexpectedEOF)

	// Server.Serve must propagate io.ErrUnexpectedEOF on truncated body (not return nil!).
	var out strings.Builder
	srv := NewServer(strings.NewReader("Content-Length: 50\r\n\r\n"), &out, ServerConfig{})
	err = srv.Serve(context.Background())
	assert.ErrorIs(t, err, io.ErrUnexpectedEOF)

	// Conflicting duplicate Content-Length headers must be rejected.
	_, err = ReadMessage(bufio.NewReader(strings.NewReader("Content-Length: 5\r\nContent-Length: 2\r\n\r\n{}xxx")))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Content-Length")

	// Duplicate identical Content-Length headers must also be rejected.
	_, err = ReadMessage(bufio.NewReader(strings.NewReader("Content-Length: 2\r\nContent-Length: 2\r\n\r\n{}")))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Content-Length")
}

func TestAuditDAPPreLaunchBreakpointsTruthfulAndChangedEvents(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	defer func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	srv := NewServer(c2sR, s2cW, ServerConfig{
		DefaultProfile: vm.ProfileArbiterV2,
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

	// 1. Set breakpoints BEFORE launch on both a real script and an unloaded script.
	bpSeq1 := client.sendRequest("setBreakpoints", SetBreakpointsArguments{
		Source: Source{Name: "main.p", Path: "main.p"},
		Breakpoints: []SourceBreakpoint{
			{Line: 2},
			{Line: 3, Condition: "z === 0"}, // syntax error
		},
	})
	bpResp1 := client.waitResponse(bpSeq1)
	require.Equal(t, true, bpResp1["success"])
	preBPs := bpResp1["body"].(map[string]any)["breakpoints"].([]any)
	require.Len(t, preBPs, 2)
	// Pre-launch must NOT claim Verified: true or hand out fake IDs!
	assert.Equal(t, false, preBPs[0].(map[string]any)["verified"])
	assert.Nil(t, preBPs[0].(map[string]any)["id"])
	assert.Contains(t, preBPs[0].(map[string]any)["message"], "pending launch")
	assert.Equal(t, false, preBPs[1].(map[string]any)["verified"])

	bpSeq2 := client.sendRequest("setBreakpoints", SetBreakpointsArguments{
		Source:      Source{Name: "missing.p", Path: "missing.p"},
		Breakpoints: []SourceBreakpoint{{Line: 1}},
	})
	bpResp2 := client.waitResponse(bpSeq2)
	require.Equal(t, true, bpResp2["success"])

	// 2. Launch -> must send `breakpoint` changed events with real IDs and truthful status.
	launchSeq := client.sendRequest("launch", LaunchArguments{
		Program: "main.p",
		Source:  "x = 1\ny = x + 1\nz = y + 1\n",
		Profile: "arbiter",
	})
	require.Equal(t, true, client.waitResponse(launchSeq)["success"])

	// Expect 3 breakpoint changed events (2 for main.p + 1 for missing.p).
	var verifiedMainID int
	sawUnloaded := false
	for i := 0; i < 3; i++ {
		ev := client.waitEvent("breakpoint")
		body := ev["body"].(map[string]any)
		assert.Equal(t, "changed", body["reason"])
		bp := body["breakpoint"].(map[string]any)
		src := bp["source"].(map[string]any)
		if src["name"] == "main.p" && bp["line"] == float64(2) {
			assert.Equal(t, true, bp["verified"])
			verifiedMainID = int(bp["id"].(float64))
			assert.Greater(t, verifiedMainID, 0)
		}
		if src["name"] == "missing.p" {
			assert.Equal(t, false, bp["verified"])
			assert.Contains(t, bp["message"], "not loaded")
			sawUnloaded = true
		}
	}
	require.Greater(t, verifiedMainID, 0)
	assert.True(t, sawUnloaded)

	// 3. configurationDone -> hits breakpoint on line 2 with the exact real ID reported above!
	cfgSeq := client.sendRequest("configurationDone", nil)
	require.Equal(t, true, client.waitResponse(cfgSeq)["success"])

	stopped := client.waitEvent("stopped")
	sBody := stopped["body"].(map[string]any)
	assert.Equal(t, "breakpoint", sBody["reason"])
	hitIDs := sBody["hitBreakpointIds"].([]any)
	require.Len(t, hitIDs, 1)
	assert.Equal(t, float64(verifiedMainID), hitIDs[0])

	discSeq := client.sendRequest("disconnect", nil)
	require.Equal(t, true, client.waitResponse(discSeq)["success"])
	require.NoError(t, <-srvDone)
}

func TestAuditDAPConditionRuntimeErrorEmitsOutputEvent(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	defer func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	srv := NewServer(c2sR, s2cW, ServerConfig{
		DefaultProfile: vm.ProfileArbiterV2,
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

	launchSeq := client.sendRequest("launch", LaunchArguments{
		Program: "cond_out.p",
		Source:  "z = 0\nx = 1\ny = 2\n",
		Profile: "arbiter",
	})
	require.Equal(t, true, client.waitResponse(launchSeq)["success"])

	bpSeq := client.sendRequest("setBreakpoints", SetBreakpointsArguments{
		Source: Source{Name: "cond_out.p", Path: "cond_out.p"},
		Breakpoints: []SourceBreakpoint{
			{Line: 2, Condition: "10 / z > 1"},
		},
	})
	require.Equal(t, true, client.waitResponse(bpSeq)["success"])

	cfgSeq := client.sendRequest("configurationDone", nil)
	require.Equal(t, true, client.waitResponse(cfgSeq)["success"])

	outEv := client.waitEvent("output")
	outBody := outEv["body"].(map[string]any)
	assert.Equal(t, "stderr", outBody["category"])
	assert.Contains(t, outBody["output"], "division by zero")

	client.waitEvent("exited")
	client.waitEvent("terminated")

	discSeq := client.sendRequest("disconnect", nil)
	require.Equal(t, true, client.waitResponse(discSeq)["success"])
	require.NoError(t, <-srvDone)
}
