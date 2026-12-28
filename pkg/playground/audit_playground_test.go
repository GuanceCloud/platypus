// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package playground

import (
	"context"
	"encoding/json"
	"io"
	"math"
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

func TestAuditPresetsDeepCopyPreventsDataRace(t *testing.T) {
	callerPresets := []Preset{
		{
			ID:      "custom",
			Name:    "Custom",
			Profile: "pipeline",
			Script:  "add_key(x, 1)",
			Input:   map[string]any{"x": 1, "nested": map[string]any{"k": "v"}},
		},
	}

	srv, err := NewServer(Options{Presets: callerPresets})
	require.NoError(t, err)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			callerPresets[0].Name = "mutated"
			callerPresets[0].Input["x"] = i
			callerPresets[0].Input["nested"].(map[string]any)["k"] = "mutated"
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			resp, reqErr := http.Get(ts.URL + "/api/presets")
			if !assert.NoError(t, reqErr) {
				return
			}
			var payload struct {
				Presets []Preset `json:"presets"`
			}
			decErr := json.NewDecoder(resp.Body).Decode(&payload)
			_ = resp.Body.Close()
			if assert.NoError(t, decErr) && len(payload.Presets) == 1 {
				assert.Equal(t, "Custom", payload.Presets[0].Name)
				assert.Equal(t, float64(1), payload.Presets[0].Input["x"])
				assert.Equal(t, "v", payload.Presets[0].Input["nested"].(map[string]any)["k"])
			}
		}
	}()
	wg.Wait()
}

func TestAuditHTTPEdgeBugsH3ToH6(t *testing.T) {
	srv, err := NewServer(Options{})
	require.NoError(t, err)

	t.Run("H3_reject_json_null_and_non_objects", func(t *testing.T) {
		for _, ep := range []string{"/api/check", "/api/run"} {
			for _, body := range []string{"null", "  null  ", "[]", `"str"`, "123", "{}{}"} {
				req := httptest.NewRequest(http.MethodPost, ep, strings.NewReader(body))
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, req)
				assert.Equal(t, http.StatusBadRequest, rec.Code, "endpoint=%s body=%s", ep, body)
			}
		}
	})

	t.Run("H4_canceled_request_context_stops_burning_fuel", func(t *testing.T) {
		// 1. Pre-canceled request burns 0 fuel.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		body := `{"script":"while true {}","input":{},"profile":"arbiter","wave1":true}`
		req := httptest.NewRequest(http.MethodPost, "/api/run", strings.NewReader(body)).WithContext(ctx)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		var res inspect.RunTraceResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		assert.False(t, res.OK)
		assert.Equal(t, int64(0), res.FuelUsed, "pre-canceled request must not burn fuel")
		assert.Contains(t, res.Error, "canceled")

		// 2. Mid-flight cancellation stops infinite loop well before exhausting max fuel.
		ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel2()
		body2 := `{"script":"while true {}","input":{},"profile":"arbiter","wave1":true,"fuel":1000000}`
		req2 := httptest.NewRequest(http.MethodPost, "/api/run", strings.NewReader(body2)).WithContext(ctx2)
		rec2 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec2, req2)

		var res2 inspect.RunTraceResult
		require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &res2))
		assert.False(t, res2.OK)
		assert.Less(t, res2.FuelUsed, int64(1000000), "mid-flight canceled request must stop before burning full fuel")
	})

	t.Run("H5_panic_after_partial_write_returns_clean_500_json", func(t *testing.T) {
		panicking := srv.withSafetyMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"partial":`))
			panic("boom after partial write")
		}))

		req := httptest.NewRequest(http.MethodGet, "/boom", nil)
		rec := httptest.NewRecorder()
		panicking.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		resp := rec.Result()
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(raw, &decoded), "response must be valid JSON, got %q", string(raw))
		assert.Equal(t, false, decoded["ok"])
		assert.Contains(t, decoded["error"], "boom after partial write")
	})

	t.Run("H6_readBoundedBody_max_int64_no_overflow", func(t *testing.T) {
		payload := `{"script":"a = 1"}`
		req := httptest.NewRequest(http.MethodPost, "/api/check", strings.NewReader(payload))
		data, status, err := readBoundedBody(req, math.MaxInt64)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, payload, string(data))
	})

	t.Run("C16_buffered_header_snapshot_and_panic_nil_500", func(t *testing.T) {
		// Mutating headers AFTER WriteHeader must not affect committed headers.
		h := srv.withSafetyMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Snapshot", "before")
			w.WriteHeader(http.StatusCreated)
			w.Header().Set("X-Snapshot", "after")
			w.Header().Set("X-Late", "should-not-leak")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		req := httptest.NewRequest(http.MethodGet, "/snap", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusCreated, rec.Code)
		assert.Equal(t, "before", rec.Header().Get("X-Snapshot"))
		assert.Empty(t, rec.Header().Get("X-Late"))

		// panic(nil) (Go 1.19 behavior where recover() returns nil) must yield HTTP 500 JSON, never empty 200.
		panicNil := srv.withSafetyMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			panic(nil)
		}))
		req2 := httptest.NewRequest(http.MethodGet, "/pnil", nil)
		rec2 := httptest.NewRecorder()
		panicNil.ServeHTTP(rec2, req2)
		assert.Equal(t, http.StatusInternalServerError, rec2.Code)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &decoded))
		assert.Equal(t, false, decoded["ok"])
	})
}
