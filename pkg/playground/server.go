// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

// Package playground provides a local, zero-CDN, sandboxed HTTP Web Playground
// server for authoring, tracing, disassembling, and auditing Platypus scripts.
package playground

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/GuanceCloud/platypus/pkg/inspect"
)

const (
	// DefaultAddr binds strictly to loopback by default.
	DefaultAddr = "127.0.0.1:8787"
	// DefaultMaxBodyBytes caps incoming API JSON request payloads at 1 MiB.
	DefaultMaxBodyBytes int64 = 1 << 20
)

//go:embed web/index.html web/style.css web/app.js
var embeddedWebFS embed.FS

// Options configures a Playground HTTP Server.
type Options struct {
	Addr             string
	AllowNonLoopback bool
	MaxBodyBytes     int64
	EngineOptions    inspect.EngineOptions
	Presets          []Preset
}

// ValidateAddr normalizes and validates an HTTP listen address. Unless
// allowNonLoopback is true, only loopback hosts (127.0.0.1, ::1, localhost)
// are permitted.
func ValidateAddr(addr string, allowNonLoopback bool) (string, error) {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		trimmed = DefaultAddr
	}
	host, port, err := net.SplitHostPort(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	if port == "" {
		return "", fmt.Errorf("invalid listen address %q: missing port", addr)
	}
	if !allowNonLoopback && !isLoopbackHost(host) {
		return "", fmt.Errorf("refusing non-loopback bind address %q by default (use explicit --addr or AllowNonLoopback to override)", addr)
	}
	return trimmed, nil
}

func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Server serves the embedded Web Playground UI and bounded JSON API endpoints.
type Server struct {
	opts    Options
	engine  *inspect.Engine
	presets []Preset
	webFS   fs.FS
	handler http.Handler
}

// NewServer constructs a Playground Server after validating opts.Addr.
func NewServer(opts Options) (*Server, error) {
	addr, err := ValidateAddr(opts.Addr, opts.AllowNonLoopback)
	if err != nil {
		return nil, err
	}
	opts.Addr = addr
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = DefaultMaxBodyBytes
	}

	subFS, err := fs.Sub(embeddedWebFS, "web")
	if err != nil {
		return nil, fmt.Errorf("load embedded web assets: %w", err)
	}

	presets := clonePresets(opts.Presets)
	opts.Presets = nil

	s := &Server{
		opts:    opts,
		engine:  inspect.NewEngine(opts.EngineOptions),
		presets: presets,
		webFS:   subFS,
	}
	s.handler = s.buildHandler()
	return s, nil
}

func clonePresets(src []Preset) []Preset {
	if src == nil {
		return DefaultPresets()
	}
	out := make([]Preset, len(src))
	for i, p := range src {
		if p.Input != nil {
			p.Input = inspect.DeepCopyMap(p.Input)
		}
		out[i] = p
	}
	return out
}

// Addr returns the validated listen address configured on the server.
func (s *Server) Addr() string {
	return s.opts.Addr
}

// Handler returns the HTTP handler (suitable for httptest.NewServer).
func (s *Server) Handler() http.Handler {
	return s.handler
}

// ListenAndServe starts the HTTP server on s.opts.Addr, invokes onReady with
// the bound address once listening, and shuts down cleanly when ctx is canceled.
func (s *Server) ListenAndServe(ctx context.Context, onReady func(boundAddr string)) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ln, err := net.Listen("tcp", s.opts.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", s.opts.Addr, err)
	}

	httpSrv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- httpSrv.Serve(ln)
	}()

	if onReady != nil {
		onReady(ln.Addr().String())
	}

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		err = <-errCh
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case err = <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleRoot)
	mux.HandleFunc("/style.css", s.handleStaticAsset("style.css", "text/css; charset=utf-8"))
	mux.HandleFunc("/app.js", s.handleStaticAsset("app.js", "application/javascript; charset=utf-8"))
	mux.HandleFunc("/api/presets", s.handlePresets)
	mux.HandleFunc("/api/check", s.handleCheck)
	mux.HandleFunc("/api/run", s.handleRun)

	return s.withSafetyMiddleware(mux)
}

type bufferedResponseWriter struct {
	header       http.Header
	committedHdr http.Header
	buf          bytes.Buffer
	statusCode   int
	wroteHdr     bool
}

func newBufferedResponseWriter() *bufferedResponseWriter {
	return &bufferedResponseWriter{header: make(http.Header)}
}

func (bw *bufferedResponseWriter) Header() http.Header {
	return bw.header
}

func (bw *bufferedResponseWriter) WriteHeader(code int) {
	if bw.wroteHdr {
		return
	}
	bw.statusCode = code
	bw.wroteHdr = true
	bw.committedHdr = bw.header.Clone()
}

func (bw *bufferedResponseWriter) Write(p []byte) (int, error) {
	if !bw.wroteHdr {
		bw.WriteHeader(http.StatusOK)
	}
	return bw.buf.Write(p)
}

func (bw *bufferedResponseWriter) flushTo(w http.ResponseWriter) {
	srcHdr := bw.committedHdr
	if !bw.wroteHdr {
		srcHdr = bw.header
	}
	dst := w.Header()
	for k, vals := range srcHdr {
		cp := make([]string, len(vals))
		copy(cp, vals)
		dst[k] = cp
	}
	status := bw.statusCode
	if !bw.wroteHdr {
		status = http.StatusOK
	}
	if bw.buf.Len() > 0 && dst.Get("Content-Length") == "" {
		dst.Set("Content-Length", strconv.Itoa(bw.buf.Len()))
	}
	w.WriteHeader(status)
	if bw.buf.Len() > 0 {
		_, _ = w.Write(bw.buf.Bytes())
	}
}

func (s *Server) withSafetyMiddleware(next http.Handler) http.Handler {
	const csp = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'"

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", csp)

		bw := newBufferedResponseWriter()
		panicked := true
		defer func() {
			if rec := recover(); rec != nil || panicked {
				writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("internal playground error: %v", rec))
				return
			}
			bw.flushTo(w)
		}()

		next.ServeHTTP(bw, r)
		panicked = false
	})
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/index.html" {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.serveAsset(w, r, "index.html", "text/html; charset=utf-8")
}

func (s *Server) handleStaticAsset(filename, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.serveAsset(w, r, filename, contentType)
	}
}

func (s *Server) serveAsset(w http.ResponseWriter, r *http.Request, filename, contentType string) {
	data, err := fs.ReadFile(s.webFS, filename)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "asset not found")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func (s *Server) handlePresets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"presets": s.presets,
	})
}

func decodeJSONObjectRequest(body []byte, dst any) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("expected JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON data")
		}
		return fmt.Errorf("unexpected trailing JSON data: %w", err)
	}
	return nil
}

func (s *Server) handleCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	body, status, err := readBoundedBody(r, s.opts.MaxBodyBytes)
	if err != nil {
		writeJSONError(w, status, err.Error())
		return
	}
	var req inspect.CheckRequest
	if err := decodeJSONObjectRequest(body, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON request: %v", err))
		return
	}
	res := s.engine.Check(req)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	body, status, err := readBoundedBody(r, s.opts.MaxBodyBytes)
	if err != nil {
		writeJSONError(w, status, err.Error())
		return
	}
	var req inspect.RunTraceRequest
	if err := decodeJSONObjectRequest(body, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON request: %v", err))
		return
	}
	req.IncludeDisasm = true
	req.IncludeSSA = true
	res := s.engine.RunTraceContext(r.Context(), req)
	writeJSON(w, http.StatusOK, res)
}

func readBoundedBody(r *http.Request, maxBytes int64) ([]byte, int, error) {
	if r.Body == nil {
		return nil, http.StatusBadRequest, errors.New("empty request body")
	}
	if maxBytes < 0 {
		maxBytes = 0
	}
	if r.ContentLength > maxBytes {
		return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("request body exceeds maximum allowed size of %d bytes", maxBytes)
	}
	limit := maxBytes
	if limit < math.MaxInt64 {
		limit++
	}
	lr := io.LimitReader(r.Body, limit)
	data, err := io.ReadAll(lr)
	if err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("read request body: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("request body exceeds maximum allowed size of %d bytes", maxBytes)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, http.StatusBadRequest, errors.New("empty JSON body")
	}
	return data, http.StatusOK, nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"failed to encode JSON response"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{
		"ok":    false,
		"error": msg,
	})
}
