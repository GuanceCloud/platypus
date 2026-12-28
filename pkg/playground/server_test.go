// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package playground

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GuanceCloud/platypus/pkg/inspect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateAddrLoopbackSecurity(t *testing.T) {
	addr, err := ValidateAddr("", false)
	require.NoError(t, err)
	assert.Equal(t, DefaultAddr, addr)

	for _, allowed := range []string{"127.0.0.1:8787", "127.0.0.1:0", "localhost:9000", "[::1]:8787"} {
		got, vErr := ValidateAddr(allowed, false)
		require.NoError(t, vErr, "addr=%s", allowed)
		assert.Equal(t, allowed, got)
	}

	for _, rejected := range []string{"0.0.0.0:8787", ":8787", "[::]:8787", "192.168.1.5:8787", "example.com:8787"} {
		_, vErr := ValidateAddr(rejected, false)
		assert.Error(t, vErr, "expected non-loopback addr %q to be rejected", rejected)

		got, allowErr := ValidateAddr(rejected, true)
		require.NoError(t, allowErr, "expected explicit AllowNonLoopback to accept %q", rejected)
		assert.Equal(t, rejected, got)
	}

	_, err = ValidateAddr("not-a-host-port", true)
	assert.Error(t, err)
}

func TestEmbeddedAssetsZeroCDNAndXSSSafe(t *testing.T) {
	srv, err := NewServer(Options{})
	require.NoError(t, err)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	assets := []struct {
		path        string
		contentType string
	}{
		{"/", "text/html"},
		{"/style.css", "text/css"},
		{"/app.js", "application/javascript"},
	}

	forbiddenURLs := []string{"http://", "https://", "cdn.", "unpkg.com", "jsdelivr.net", "fonts.googleapis.com"}

	for _, a := range assets {
		resp, reqErr := http.Get(ts.URL + a.path)
		require.NoError(t, reqErr)
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, readErr)

		assert.Equal(t, http.StatusOK, resp.StatusCode, "path=%s", a.path)
		assert.Contains(t, resp.Header.Get("Content-Type"), a.contentType)
		assert.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"))
		assert.Equal(t, "DENY", resp.Header.Get("X-Frame-Options"))
		assert.Contains(t, resp.Header.Get("Content-Security-Policy"), "default-src 'self'")

		text := string(body)
		for _, bad := range forbiddenURLs {
			assert.NotContains(t, strings.ToLower(text), bad, "external asset reference %q found in %s", bad, a.path)
		}
		if a.path == "/" {
			assert.Contains(t, text, `id="bc-view-ssa"`)
			assert.Contains(t, text, `id="bytecode-ssa"`)
		}
		if a.path == "/app.js" {
			assert.NotContains(t, text, "innerHTML", "app.js must never use innerHTML")
			assert.NotContains(t, text, "outerHTML", "app.js must never use outerHTML")
			assert.NotContains(t, text, "insertAdjacentHTML", "app.js must never use insertAdjacentHTML")
			assert.NotContains(t, text, "eval(", "app.js must never call eval")
		}
	}

	// 404 and 405 checks
	resp404, err := http.Get(ts.URL + "/does-not-exist")
	require.NoError(t, err)
	_ = resp404.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp404.StatusCode)

	resp405, err := http.Post(ts.URL+"/api/presets", "application/json", nil)
	require.NoError(t, err)
	_ = resp405.Body.Close()
	assert.Equal(t, http.StatusMethodNotAllowed, resp405.StatusCode)
}

func TestPresetsEndToEndCheckAndRun(t *testing.T) {
	srv, err := NewServer(Options{})
	require.NoError(t, err)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/presets")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var presetPayload struct {
		Presets []Preset `json:"presets"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&presetPayload))
	_ = resp.Body.Close()
	require.Len(t, presetPayload.Presets, 5)

	for _, p := range presetPayload.Presets {
		p := p
		t.Run(p.ID, func(t *testing.T) {
			wave1 := p.Wave1
			chkBody, err := json.Marshal(inspect.CheckRequest{
				Script:  p.Script,
				Profile: p.Profile,
				Wave1:   &wave1,
			})
			require.NoError(t, err)

			cResp, err := http.Post(ts.URL+"/api/check", "application/json", bytes.NewReader(chkBody))
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, cResp.StatusCode)
			var chk inspect.CheckResult
			require.NoError(t, json.NewDecoder(cResp.Body).Decode(&chk))
			_ = cResp.Body.Close()

			if p.ExpectError {
				assert.False(t, chk.OK)
				assert.GreaterOrEqual(t, len(chk.Diagnostics), 2, "error diagnostics demo should produce multiple diagnostics")
				for _, d := range chk.Diagnostics {
					assert.Greater(t, d.Line, 0)
					assert.NotEmpty(t, d.Message)
				}
				return
			}

			require.True(t, chk.OK, "preset %s failed check: %+v", p.ID, chk.Diagnostics)

			inBytes, err := json.Marshal(p.Input)
			require.NoError(t, err)
			runBody, err := json.Marshal(inspect.RunTraceRequest{
				Script:  p.Script,
				Input:   inBytes,
				Profile: p.Profile,
				Wave1:   &wave1,
			})
			require.NoError(t, err)

			rResp, err := http.Post(ts.URL+"/api/run", "application/json", bytes.NewReader(runBody))
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, rResp.StatusCode)
			var run inspect.RunTraceResult
			require.NoError(t, json.NewDecoder(rResp.Body).Decode(&run))
			_ = rResp.Body.Close()

			require.True(t, run.OK, "preset %s failed run: %s", p.ID, run.Error)
			assert.NotEmpty(t, run.Output)
			require.NotNil(t, run.Diff)
			assert.False(t, run.Diff.IsEmpty(), "preset %s should produce non-empty field diff", p.ID)
			require.NotNil(t, run.Trace)
			assert.Greater(t, len(run.Trace.Steps), 0)
			require.NotNil(t, run.Disasm)
			assert.True(t, run.Disasm.OK)
			assert.NotEmpty(t, run.Disasm.NoOpt)
			assert.NotEmpty(t, run.Disasm.Opt)
			assert.Contains(t, run.SSAIR, "SSA Program:")
			assert.Equal(t, run.SSAIR, run.Disasm.SSAIR)

			if p.ID == "access-log-pipeline" || p.ID == "grok-map-list" {
				require.NotEmpty(t, chk.GrokAnalyses, "preset %s should report Grok NFA analysis", p.ID)
				assert.Greater(t, chk.GrokAnalyses[0].Analysis.NumInst, 0)
			}
			if p.ID == "access-log-pipeline" {
				assert.Equal(t, 0, chk.GrokAnalyses[0].Analysis.WildcardCount)
				assert.Equal(t, "low", chk.GrokAnalyses[0].Analysis.Risk)
			}
			if p.ID == "arbiter-risk-scoring" {
				assert.NotEmpty(t, run.Triggers)
			}
		})
	}
}

func TestPlaygroundBodyLimitAndDoSBounds(t *testing.T) {
	srv, err := NewServer(Options{})
	require.NoError(t, err)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Oversized body (> 1 MiB) -> 413 Request Entity Too Large
	oversized := `{"script":"` + strings.Repeat("a", int(DefaultMaxBodyBytes)+64) + `"}`
	for _, ep := range []string{"/api/check", "/api/run"} {
		resp, reqErr := http.Post(ts.URL+ep, "application/json", strings.NewReader(oversized))
		require.NoError(t, reqErr)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode, "endpoint=%s", ep)
	}

	// 2. Invalid JSON -> 400 Bad Request
	respBad, err := http.Post(ts.URL+"/api/run", "application/json", strings.NewReader("{bad json"))
	require.NoError(t, err)
	_ = respBad.Body.Close()
	assert.Equal(t, http.StatusBadRequest, respBad.StatusCode)

	// 3. Infinite loop script -> bounded by Fuel & MaxSteps
	infBody := `{"script":"while true {}","input":{},"profile":"pipeline","wave1":true}`
	respInf, err := http.Post(ts.URL+"/api/run", "application/json", strings.NewReader(infBody))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, respInf.StatusCode)
	var infRes inspect.RunTraceResult
	require.NoError(t, json.NewDecoder(respInf.Body).Decode(&infRes))
	_ = respInf.Body.Close()
	assert.False(t, infRes.OK)
	assert.Contains(t, infRes.Error, "fuel exhausted")
	assert.Equal(t, inspect.DefaultFuel, infRes.FuelLimit)
	assert.Equal(t, inspect.DefaultFuel, infRes.FuelUsed)
	require.NotNil(t, infRes.Trace)
	assert.LessOrEqual(t, len(infRes.Trace.Steps), inspect.DefaultMaxSteps)

	// 4. Cyclic container script over HTTP returns valid JSON
	cycBody := `{"script":"m = {}; m[\"self\"] = m; emit(\"c\", m)","input":{},"profile":"arbiter","wave1":true}`
	respCyc, err := http.Post(ts.URL+"/api/run", "application/json", strings.NewReader(cycBody))
	require.NoError(t, err)
	defer func() { _ = respCyc.Body.Close() }()
	require.Equal(t, http.StatusOK, respCyc.StatusCode)
	var cycRes inspect.RunTraceResult
	require.NoError(t, json.NewDecoder(respCyc.Body).Decode(&cycRes))
	assert.True(t, cycRes.OK)
	assert.Equal(t, "<cycle>", cycRes.Output["c"].(map[string]any)["self"])

	// 5. XSS payload in script output returns safely HTML-escaped application/json
	xssPayload := `{"script":"add_key(xss, \"<script>alert(1)</script>\")","input":{},"profile":"pipeline","wave1":true}`
	respXSS, err := http.Post(ts.URL+"/api/run", "application/json", strings.NewReader(xssPayload))
	require.NoError(t, err)
	defer func() { _ = respXSS.Body.Close() }()
	require.Equal(t, http.StatusOK, respXSS.StatusCode)
	assert.Contains(t, respXSS.Header.Get("Content-Type"), "application/json")
	xssRaw, err := io.ReadAll(respXSS.Body)
	require.NoError(t, err)
	assert.NotContains(t, string(xssRaw), "<script>")
	var xssRes inspect.RunTraceResult
	require.NoError(t, json.Unmarshal(xssRaw, &xssRes))
	assert.Equal(t, "<script>alert(1)</script>", xssRes.Output["xss"])
}

func TestListenAndServeAndConcurrency(t *testing.T) {
	srv, err := NewServer(Options{Addr: "127.0.0.1:0"})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	readyCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.ListenAndServe(ctx, func(boundAddr string) {
			readyCh <- boundAddr
		})
	}()

	var boundAddr string
	select {
	case boundAddr = <-readyCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for playground server")
	}

	baseURL := "http://" + boundAddr
	client := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			payload := `{"script":"v = (x ?? 0) + 1\nadd_key(out, v)","input":{"x":9},"profile":"pipeline","wave1":true}`
			resp, reqErr := client.Post(baseURL+"/api/run", "application/json", strings.NewReader(payload))
			if !assert.NoError(t, reqErr) {
				return
			}
			raw, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if !assert.NoError(t, readErr) {
				return
			}
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			var out inspect.RunTraceResult
			if assert.NoError(t, json.Unmarshal(raw, &out)) {
				assert.True(t, out.OK)
				assert.Equal(t, float64(10), out.Output["out"])
			}
		}()
	}
	wg.Wait()

	cancel()
	select {
	case srvErr := <-errCh:
		require.NoError(t, srvErr)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for graceful shutdown")
	}
}
