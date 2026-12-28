// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

// Package dap implements a zero-dependency Debug Adapter Protocol (DAP) server
// over Content-Length framed JSON-RPC streams for the Platypus Register VM.
package dap

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
)

const (
	maxDAPMessageBytes    = 16 << 20 // 16 MiB safety bound for incoming DAP frames
	maxDAPHeaderLineBytes = 64 << 10 // 64 KiB safety bound per header line
	maxDAPHeaderCount     = 64       // safety bound on header lines per message
)

// ProtocolMessage is the base header of every DAP message.
type ProtocolMessage struct {
	Seq  int    `json:"seq"`
	Type string `json:"type"`
}

// Request is a DAP client-to-adapter request message.
type Request struct {
	ProtocolMessage
	Command   string          `json:"command"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// Response is a DAP adapter-to-client response message.
type Response struct {
	ProtocolMessage
	RequestSeq int    `json:"request_seq"`
	Success    bool   `json:"success"`
	Command    string `json:"command"`
	Message    string `json:"message,omitempty"`
	Body       any    `json:"body,omitempty"`
}

// Event is a DAP adapter-to-client asynchronous event message.
type Event struct {
	ProtocolMessage
	Event string `json:"event"`
	Body  any    `json:"body,omitempty"`
}

// Capabilities describes the DAP features supported by this adapter.
type Capabilities struct {
	SupportsConfigurationDoneRequest bool `json:"supportsConfigurationDoneRequest,omitempty"`
	SupportsConditionalBreakpoints   bool `json:"supportsConditionalBreakpoints,omitempty"`
	SupportsEvaluateForHovers        bool `json:"supportsEvaluateForHovers,omitempty"`
}

// Source identifies a Platypus script in DAP messages.
type Source struct {
	Name string `json:"name,omitempty"`
	Path string `json:"path,omitempty"`
}

// SourceBreakpoint represents a requested breakpoint in setBreakpoints.
type SourceBreakpoint struct {
	Line      int    `json:"line"`
	Condition string `json:"condition,omitempty"`
}

// SetBreakpointsArguments is the payload for the "setBreakpoints" request.
type SetBreakpointsArguments struct {
	Source      Source             `json:"source"`
	Breakpoints []SourceBreakpoint `json:"breakpoints,omitempty"`
	Lines       []int              `json:"lines,omitempty"`
}

// Breakpoint represents a verified or unverified breakpoint in DAP responses.
type Breakpoint struct {
	ID       int     `json:"id,omitempty"`
	Verified bool    `json:"verified"`
	Message  string  `json:"message,omitempty"`
	Source   *Source `json:"source,omitempty"`
	Line     int     `json:"line,omitempty"`
}

// SetBreakpointsResponseBody is the body of a setBreakpoints response.
type SetBreakpointsResponseBody struct {
	Breakpoints []Breakpoint `json:"breakpoints"`
}

// LaunchArguments configures how a Platypus script or bundle is launched under DAP.
type LaunchArguments struct {
	Program     string            `json:"program,omitempty"`
	Workspace   string            `json:"workspace,omitempty"`
	Scripts     map[string]string `json:"scripts,omitempty"`
	Source      string            `json:"source,omitempty"`
	Profile     string            `json:"profile,omitempty"` // "pipeline" (v1) or "arbiter" (v2)
	Input       json.RawMessage   `json:"input,omitempty"`
	InputFile   string            `json:"inputFile,omitempty"`
	StopOnEntry bool              `json:"stopOnEntry,omitempty"`
	StopOnError bool              `json:"stopOnError,omitempty"`
	Fuel        int64             `json:"fuel,omitempty"`
}

// Thread represents a DAP thread (Platypus scripts run single-threaded on ID 1).
type Thread struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// ThreadsResponseBody is the body of a threads response.
type ThreadsResponseBody struct {
	Threads []Thread `json:"threads"`
}

// StackTraceArguments is the payload for the "stackTrace" request.
type StackTraceArguments struct {
	ThreadID   int `json:"threadId"`
	StartFrame int `json:"startFrame,omitempty"`
	Levels     int `json:"levels,omitempty"`
}

// StackFrame represents one frame in a DAP stackTrace response.
type StackFrame struct {
	ID     int     `json:"id"`
	Name   string  `json:"name"`
	Source *Source `json:"source,omitempty"`
	Line   int     `json:"line"`
	Column int     `json:"column"`
}

// StackTraceResponseBody is the body of a stackTrace response.
type StackTraceResponseBody struct {
	StackFrames []StackFrame `json:"stackFrames"`
	TotalFrames int          `json:"totalFrames"`
}

// ScopesArguments is the payload for the "scopes" request.
type ScopesArguments struct {
	FrameID int `json:"frameId"`
}

// Scope describes a named variable container for a stack frame.
type Scope struct {
	Name               string `json:"name"`
	VariablesReference int    `json:"variablesReference"`
	Expensive          bool   `json:"expensive"`
}

// ScopesResponseBody is the body of a scopes response.
type ScopesResponseBody struct {
	Scopes []Scope `json:"scopes"`
}

// VariablesArguments is the payload for the "variables" request.
type VariablesArguments struct {
	VariablesReference int `json:"variablesReference"`
	Start              int `json:"start,omitempty"`
	Count              int `json:"count,omitempty"`
}

// Variable represents one variable entry in a DAP variables response.
type Variable struct {
	Name               string `json:"name"`
	Value              string `json:"value"`
	Type               string `json:"type,omitempty"`
	VariablesReference int    `json:"variablesReference"`
}

// VariablesResponseBody is the body of a variables response.
type VariablesResponseBody struct {
	Variables []Variable `json:"variables"`
}

// EvaluateArguments is the payload for the "evaluate" request.
type EvaluateArguments struct {
	Expression string `json:"expression"`
	FrameID    int    `json:"frameId,omitempty"`
	Context    string `json:"context,omitempty"`
}

// EvaluateResponseBody is the body of an evaluate response.
type EvaluateResponseBody struct {
	Result             string `json:"result"`
	Type               string `json:"type,omitempty"`
	VariablesReference int    `json:"variablesReference"`
}

// ContinueResponseBody is the body of a continue response.
type ContinueResponseBody struct {
	AllThreadsContinued bool `json:"allThreadsContinued"`
}

// StoppedEventBody is the body of a "stopped" event.
type StoppedEventBody struct {
	Reason            string `json:"reason"`
	ThreadID          int    `json:"threadId"`
	AllThreadsStopped bool   `json:"allThreadsStopped"`
	Text              string `json:"text,omitempty"`
	HitBreakpointIDs  []int  `json:"hitBreakpointIds,omitempty"`
}

// ExitedEventBody is the body of an "exited" event.
type ExitedEventBody struct {
	ExitCode int `json:"exitCode"`
}

// OutputEventBody is the body of an "output" event.
type OutputEventBody struct {
	Category string `json:"category,omitempty"`
	Output   string `json:"output"`
}

// BreakpointEventBody is the body of a "breakpoint" event.
type BreakpointEventBody struct {
	Reason     string     `json:"reason"`
	Breakpoint Breakpoint `json:"breakpoint"`
}

func readBoundedLine(br *bufio.Reader, maxLen int) (string, error) {
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(buf)+len(frag) > maxLen {
			return "", errors.New("DAP header line exceeds maximum length")
		}
		buf = append(buf, frag...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return string(buf), err
	}
}

// ReadMessage reads a single Content-Length framed JSON message from br.
func ReadMessage(br *bufio.Reader) ([]byte, error) {
	contentLen := -1
	sawAnyBytes := false
	headerCount := 0
	for {
		line, err := readBoundedLine(br, maxDAPHeaderLineBytes)
		if err != nil {
			if errors.Is(err, io.EOF) {
				if !sawAnyBytes && len(line) == 0 {
					return nil, io.EOF
				}
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
		sawAnyBytes = true
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			break
		}
		headerCount++
		if headerCount > maxDAPHeaderCount {
			return nil, errors.New("too many DAP headers")
		}
		colon := strings.IndexByte(trimmed, ':')
		if colon <= 0 {
			return nil, fmt.Errorf("malformed DAP header line: %q", trimmed)
		}
		key := strings.TrimSpace(trimmed[:colon])
		val := strings.TrimSpace(trimmed[colon+1:])
		if strings.EqualFold(key, "Content-Length") {
			n, convErr := strconv.Atoi(val)
			if convErr != nil || n < 0 || n > maxDAPMessageBytes {
				return nil, fmt.Errorf("invalid Content-Length header: %q", val)
			}
			if contentLen >= 0 {
				if contentLen != n {
					return nil, fmt.Errorf("conflicting duplicate Content-Length headers: %d vs %d", contentLen, n)
				}
				return nil, fmt.Errorf("duplicate Content-Length header: %d", n)
			}
			contentLen = n
		}
	}
	if contentLen < 0 {
		return nil, errors.New("missing Content-Length header")
	}
	body := make([]byte, contentLen)
	if contentLen > 0 {
		if _, err := io.ReadFull(br, body); err != nil {
			if errors.Is(err, io.EOF) {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
	}
	return body, nil
}

// WriteMessage frames payload with Content-Length and writes it atomically to w.
func WriteMessage(w io.Writer, mu *sync.Mutex, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(body))
	frame := make([]byte, 0, len(header)+len(body))
	frame = append(frame, header...)
	frame = append(frame, body...)

	if mu != nil {
		mu.Lock()
		defer mu.Unlock()
	}
	_, err = w.Write(frame)
	return err
}
