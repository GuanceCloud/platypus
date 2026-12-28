// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// Server implements a pure-Go stdio JSON-RPC 2.0 Model Context Protocol server
// exposing deterministic, sandboxed Platypus authoring and auditing tools.
type Server struct {
	engine *Engine
	tools  []Tool
	wMu    sync.Mutex
}

// NewServer constructs an MCP Server from opts.
func NewServer(opts ServerOptions) *Server {
	eng := NewEngine(opts)
	return &Server{
		engine: eng,
		tools:  buildToolDefinitions(),
	}
}

// Engine returns the underlying sandboxed Engine (useful for sharing with HTTP APIs).
func (s *Server) Engine() *Engine {
	return s.engine
}

// Serve runs the newline-delimited JSON-RPC 2.0 MCP loop reading from r and writing to w
// until EOF, closed pipe, or context cancellation.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	br := bufio.NewReader(r)

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		line, err := readBoundedLine(br, s.engine.opts.MaxLineBytes)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
				return nil
			}
			if errors.Is(err, ErrLineTooLong) {
				if wErr := s.writeResponse(w, RPCResponse{
					JSONRPC: "2.0",
					ID:      json.RawMessage("null"),
					Error: &RPCError{
						Code:    CodeInvalidRequest,
						Message: err.Error(),
					},
				}); wErr != nil {
					return wErr
				}
				continue
			}
			return err
		}

		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}

		resp, shouldRespond := s.handleRawMessage(trimmed)
		if !shouldRespond {
			continue
		}
		if wErr := s.writeResponse(w, resp); wErr != nil {
			return wErr
		}
	}
}

func (s *Server) writeResponse(w io.Writer, resp RPCResponse) error {
	data, err := json.Marshal(resp)
	if err != nil {
		fallback := RPCResponse{
			JSONRPC: "2.0",
			ID:      normalizeResponseID(resp.ID),
			Error: &RPCError{
				Code:    CodeInternalError,
				Message: fmt.Sprintf("marshal response failed: %v", err),
			},
		}
		data, err = json.Marshal(fallback)
		if err != nil {
			return err
		}
	}
	data = append(data, '\n')
	s.wMu.Lock()
	defer s.wMu.Unlock()
	_, err = w.Write(data)
	return err
}

func normalizeResponseID(id json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(id)) == 0 {
		return json.RawMessage("null")
	}
	return id
}

func (s *Server) handleRawMessage(raw []byte) (RPCResponse, bool) {
	var req RPCRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error: &RPCError{
				Code:    CodeParseError,
				Message: fmt.Sprintf("invalid JSON: %v", err),
			},
		}, true
	}

	if req.JSONRPC != "2.0" || req.Method == "" {
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      normalizeResponseID(req.ID),
			Error: &RPCError{
				Code:    CodeInvalidRequest,
				Message: "invalid JSON-RPC 2.0 request (requires jsonrpc:\"2.0\" and non-empty method)",
			},
		}, true
	}

	// Cleanly ignore all notifications (including notifications/initialized and unknown ones).
	if req.IsNotification() {
		return RPCResponse{}, false
	}

	return s.dispatchRequest(&req), true
}

func (s *Server) dispatchRequest(req *RPCRequest) RPCResponse {
	switch req.Method {
	case "initialize":
		var params InitializeParams
		if len(bytes.TrimSpace(req.Params)) > 0 {
			if err := json.Unmarshal(req.Params, &params); err != nil {
				return errorResponse(req.ID, CodeInvalidParams, fmt.Sprintf("invalid initialize params: %v", err))
			}
		}
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: InitializeResult{
				ProtocolVersion: ProtocolVersion,
				Capabilities: ServerCapabilities{
					Tools: &ToolsCapability{ListChanged: false},
				},
				ServerInfo: ServerInfo{
					Name:    s.engine.opts.ServerName,
					Version: s.engine.opts.ServerVersion,
				},
			},
		}

	case "ping":
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		}

	case "tools/list":
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  ToolsListResult{Tools: s.tools},
		}

	case "tools/call":
		return s.handleToolCall(req)

	default:
		return errorResponse(req.ID, CodeMethodNotFound, fmt.Sprintf("method not found: %s", req.Method))
	}
}

func (s *Server) handleToolCall(req *RPCRequest) RPCResponse {
	var params ToolCallParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return errorResponse(req.ID, CodeInvalidParams, fmt.Sprintf("invalid tools/call params: %v", err))
	}
	if params.Name == "" {
		return errorResponse(req.ID, CodeInvalidParams, "tools/call requires a non-empty tool name")
	}

	args := params.Arguments
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}

	var payload any
	var isToolErr bool

	switch params.Name {
	case "platypus_check":
		var in CheckRequest
		if err := json.Unmarshal(args, &in); err != nil {
			return errorResponse(req.ID, CodeInvalidParams, fmt.Sprintf("invalid platypus_check arguments: %v", err))
		}
		res := s.engine.Check(in)
		payload = res
		isToolErr = !res.OK

	case "platypus_run_trace":
		var in RunTraceRequest
		if err := json.Unmarshal(args, &in); err != nil {
			return errorResponse(req.ID, CodeInvalidParams, fmt.Sprintf("invalid platypus_run_trace arguments: %v", err))
		}
		res := s.engine.RunTrace(in)
		payload = res
		isToolErr = !res.OK

	case "platypus_disasm":
		var in DisasmRequest
		if err := json.Unmarshal(args, &in); err != nil {
			return errorResponse(req.ID, CodeInvalidParams, fmt.Sprintf("invalid platypus_disasm arguments: %v", err))
		}
		res := s.engine.Disasm(in)
		payload = res
		isToolErr = !res.OK

	case "platypus_list_builtins":
		var in ListBuiltinsRequest
		if err := json.Unmarshal(args, &in); err != nil {
			return errorResponse(req.ID, CodeInvalidParams, fmt.Sprintf("invalid platypus_list_builtins arguments: %v", err))
		}
		payload = s.engine.ListBuiltins(in)

	case "platypus_oracle_diff":
		var in OracleDiffRequest
		if err := json.Unmarshal(args, &in); err != nil {
			return errorResponse(req.ID, CodeInvalidParams, fmt.Sprintf("invalid platypus_oracle_diff arguments: %v", err))
		}
		res := s.engine.OracleDiff(in)
		payload = res
		isToolErr = !res.OK

	case "grok_check":
		var in GrokCheckRequest
		if err := json.Unmarshal(args, &in); err != nil {
			return errorResponse(req.ID, CodeInvalidParams, fmt.Sprintf("invalid grok_check arguments: %v", err))
		}
		res := s.engine.GrokCheck(in)
		payload = res
		isToolErr = !res.Valid

	default:
		return errorResponse(req.ID, CodeInvalidParams, fmt.Sprintf("unknown tool: %s", params.Name))
	}

	rawJSON, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return errorResponse(req.ID, CodeInternalError, fmt.Sprintf("encode tool output: %v", err))
	}
	return RPCResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
		Result: ToolCallResult{
			Content: []ContentBlock{
				{Type: "text", Text: string(rawJSON)},
			},
			IsError: isToolErr,
		},
	}
}

func errorResponse(id json.RawMessage, code int, msg string) RPCResponse {
	return RPCResponse{
		JSONRPC: "2.0",
		ID:      normalizeResponseID(id),
		Error: &RPCError{
			Code:    code,
			Message: msg,
		},
	}
}

func buildToolDefinitions() []Tool {
	profileProp := map[string]any{
		"type":        "string",
		"enum":        []string{"pipeline", "arbiter"},
		"description": "VM evaluation profile: pipeline (v1, default) or arbiter (v2).",
	}
	wave1Prop := map[string]any{
		"type":        "boolean",
		"description": "Enable Wave 1 syntax extensions (fn, while, for k,v, ??, not in). Defaults to true.",
	}

	return []Tool{
		{
			Name:        "platypus_check",
			Description: "Parse and compile a Platypus script, returning syntax/compile diagnostics, min_language_abi, input_keys, output_keys, effects, and static Grok NFA risk analyses.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"script"},
				"properties": map[string]any{
					"script":  map[string]any{"type": "string", "description": "Platypus source code to check."},
					"profile": profileProp,
					"wave1":   wave1Prop,
					"name":    map[string]any{"type": "string", "description": "Optional logical script filename."},
				},
			},
		},
		{
			Name:        "platypus_run_trace",
			Description: "Execute a Platypus script in a deterministic Fuel/memory/step-bounded sandbox against a JSON input object, returning final output, structured field diff, and ExecutionTrace.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"script"},
				"properties": map[string]any{
					"script":          map[string]any{"type": "string", "description": "Platypus source code to execute."},
					"input":           map[string]any{"type": "object", "description": "Input JSON object payload."},
					"profile":         profileProp,
					"wave1":           wave1Prop,
					"fuel":            map[string]any{"type": "integer", "description": "VM fuel limit (default 100000, max 1000000)."},
					"max_steps":       map[string]any{"type": "integer", "description": "Max recorded trace steps (default 2000, max 5000)."},
					"snapshot_locals": map[string]any{"type": "boolean", "description": "Capture full local snapshots on every step instead of diffs."},
					"include_disasm":  map[string]any{"type": "boolean", "description": "Include side-by-side unoptimized vs optimized bytecode disassembly."},
					"include_ssa":     map[string]any{"type": "boolean", "description": "Include readable CFG + SSA middle-end IR dump (ssa_ir)."},
				},
			},
		},
		{
			Name:        "platypus_disasm",
			Description: "Disassemble a Platypus script with compiler optimizations disabled vs enabled, reporting instruction savings and optional CFG + SSA IR.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"script"},
				"properties": map[string]any{
					"script":      map[string]any{"type": "string", "description": "Platypus source code to disassemble."},
					"profile":     profileProp,
					"wave1":       wave1Prop,
					"debug":       map[string]any{"type": "boolean", "description": "Include debug hook instrumentation."},
					"include_ssa": map[string]any{"type": "boolean", "description": "Include readable CFG + SSA middle-end IR dump (ssa_ir)."},
				},
			},
		},
		{
			Name:        "platypus_list_builtins",
			Description: "List available Platypus builtin functions with signatures, descriptions, profiles, and side-effect classes.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"profile": map[string]any{"type": "string", "enum": []string{"pipeline", "arbiter"}, "description": "Optional profile filter."},
					"filter":  map[string]any{"type": "string", "description": "Optional case-insensitive substring filter on name/signature/description/category."},
				},
			},
		},
		{
			Name:        "platypus_oracle_diff",
			Description: "Run a batch of JSON inputs comparing Legacy AST vs Register VM on one script, or comparing old_script vs new_script on the Register VM for regression diffing.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"inputs"},
				"properties": map[string]any{
					"script":     map[string]any{"type": "string", "description": "Script to evaluate (alias: old_script)."},
					"old_script": map[string]any{"type": "string", "description": "Baseline script when comparing against new_script."},
					"new_script": map[string]any{"type": "string", "description": "Optional candidate script for VM-vs-VM rule diffing."},
					"inputs":     map[string]any{"type": "array", "items": map[string]any{"type": "object"}, "description": "Batch of JSON input objects (up to 64)."},
					"profile":    profileProp,
					"wave1":      wave1Prop,
					"fuel":       map[string]any{"type": "integer", "description": "VM fuel limit per case (default 100000)."},
				},
			},
		},
		{
			Name:        "grok_check",
			Description: "Compile a Grok pattern (with optional custom patterns), analyze its Go regexp/syntax NFA (num_inst, anchored_start, wildcard_count, max_bitstate_input_bytes, risk, warnings, suggestions), and benchmark sample lines.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"pattern"},
				"properties": map[string]any{
					"pattern":         map[string]any{"type": "string", "description": "Grok pattern expression."},
					"custom_patterns": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "Optional map of custom Grok pattern definitions."},
					"samples":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional sample input lines to test match/mismatch and latency."},
					"trim_space":      map[string]any{"type": "boolean", "description": "Trim surrounding whitespace from captured values (default true)."},
				},
			},
		},
	}
}
