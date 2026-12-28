// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

// Package lsp implements a zero-external-dependency Language Server Protocol
// (LSP) server over Content-Length framed JSON-RPC 2.0 streams for Platypus
// Pipeline v1 and Arbiter v2 scripts.
package lsp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
)

const (
	// JSONRPCVersion is the wire protocol version used by LSP.
	JSONRPCVersion = "2.0"

	// MaxHeaderLineBytes bounds any single LSP header line (including without '\n').
	MaxHeaderLineBytes = 64 << 10 // 64 KiB
	// MaxHeaderCount bounds the number of header lines per LSP frame.
	MaxHeaderCount = 64
	// MaxMessageBytes bounds the JSON-RPC body size per LSP frame.
	MaxMessageBytes = 4 << 20 // 4 MiB

	// Standard JSON-RPC 2.0 and LSP error codes.
	ErrCodeParseError           = -32700
	ErrCodeInvalidRequest       = -32600
	ErrCodeMethodNotFound       = -32601
	ErrCodeInvalidParams        = -32602
	ErrCodeInternalError        = -32603
	ErrCodeServerNotInitialized = -32002

	// TextDocumentSyncKind values.
	TextDocumentSyncFull = 1

	// LSP DiagnosticSeverity values.
	SeverityError       = 1
	SeverityWarning     = 2
	SeverityInformation = 3
	SeverityHint        = 4

	// LSP CompletionItemKind values.
	CompletionKindFunction      = 3
	CompletionKindVariable      = 6
	CompletionKindKeyword       = 14
	CompletionKindTypeParameter = 25

	// LSP SymbolKind values.
	SymbolKindFunction = 12
	SymbolKindVariable = 13
)

var (
	errHeaderLineTooLong = errors.New("lsp header line exceeds 64 KiB limit")
	errTooManyHeaders    = errors.New("lsp frame exceeds 64 header limit")
	errMissingContentLen = errors.New("lsp frame missing Content-Length header")
)

// RPCMessage represents an incoming JSON-RPC 2.0 request or notification.
type RPCMessage struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id,omitempty"`
	Method  string           `json:"method,omitempty"`
	Params  json.RawMessage  `json:"params,omitempty"`
}

// RPCError is the JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// RPCNotification represents an outgoing JSON-RPC 2.0 notification.
type RPCNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResultResponse struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id"`
	Result  any              `json:"result"`
}

type rpcErrorResponse struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id"`
	Error   *RPCError        `json:"error"`
}

// Position identifies a zero-based line and UTF-16 character offset in a document.
type Position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

// Range spans from Start (inclusive) to End (exclusive) in a document.
type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

// Location identifies a specific Range inside a document URI.
type Location struct {
	URI   string `json:"uri"`
	Range Range  `json:"range"`
}

// TextDocumentIdentifier identifies a text document by URI.
type TextDocumentIdentifier struct {
	URI string `json:"uri"`
}

// VersionedTextDocumentIdentifier identifies a versioned text document.
type VersionedTextDocumentIdentifier struct {
	URI     string `json:"uri"`
	Version int    `json:"version"`
}

// TextDocumentItem carries full text when a document is opened.
type TextDocumentItem struct {
	URI        string `json:"uri"`
	LanguageID string `json:"languageId"`
	Version    int    `json:"version"`
	Text       string `json:"text"`
}

// TextDocumentPositionParams locates a cursor position inside a document.
type TextDocumentPositionParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Position     Position               `json:"position"`
}

// TextDocumentContentChangeEvent carries updated document text (Full sync).
type TextDocumentContentChangeEvent struct {
	Text string `json:"text"`
}

// DidOpenTextDocumentParams is the payload for textDocument/didOpen.
type DidOpenTextDocumentParams struct {
	TextDocument TextDocumentItem `json:"textDocument"`
}

// DidChangeTextDocumentParams is the payload for textDocument/didChange.
type DidChangeTextDocumentParams struct {
	TextDocument   VersionedTextDocumentIdentifier  `json:"textDocument"`
	ContentChanges []TextDocumentContentChangeEvent `json:"contentChanges"`
}

// DidSaveTextDocumentParams is the payload for textDocument/didSave.
type DidSaveTextDocumentParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Text         *string                `json:"text,omitempty"`
}

// DidCloseTextDocumentParams is the payload for textDocument/didClose.
type DidCloseTextDocumentParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
}

// WorkspaceFolder describes one root folder provided during initialize.
type WorkspaceFolder struct {
	URI  string `json:"uri"`
	Name string `json:"name"`
}

// InitializeParams is the payload for the LSP initialize request.
type InitializeParams struct {
	ProcessID        *int              `json:"processId,omitempty"`
	RootURI          string            `json:"rootUri,omitempty"`
	RootPath         string            `json:"rootPath,omitempty"`
	WorkspaceFolders []WorkspaceFolder `json:"workspaceFolders,omitempty"`
}

// ServerInfo identifies this LSP server in InitializeResult.
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// CompletionOptions advertises completion trigger configuration.
type CompletionOptions struct {
	TriggerCharacters []string `json:"triggerCharacters,omitempty"`
}

// SignatureHelpOptions advertises signature help trigger characters.
type SignatureHelpOptions struct {
	TriggerCharacters []string `json:"triggerCharacters,omitempty"`
}

// ServerCapabilities declares the LSP features supported by this server.
type ServerCapabilities struct {
	TextDocumentSync       int                   `json:"textDocumentSync"`
	CompletionProvider     *CompletionOptions    `json:"completionProvider,omitempty"`
	HoverProvider          bool                  `json:"hoverProvider,omitempty"`
	SignatureHelpProvider  *SignatureHelpOptions `json:"signatureHelpProvider,omitempty"`
	DefinitionProvider     bool                  `json:"definitionProvider,omitempty"`
	DocumentSymbolProvider bool                  `json:"documentSymbolProvider,omitempty"`
}

// InitializeResult is returned in response to the LSP initialize request.
type InitializeResult struct {
	Capabilities ServerCapabilities `json:"capabilities"`
	ServerInfo   *ServerInfo        `json:"serverInfo,omitempty"`
}

// Diagnostic represents a compiler, syntax, or Grok NFA diagnostic.
type Diagnostic struct {
	Range    Range  `json:"range"`
	Severity int    `json:"severity,omitempty"`
	Code     string `json:"code,omitempty"`
	Source   string `json:"source,omitempty"`
	Message  string `json:"message"`
}

// PublishDiagnosticsParams is sent via textDocument/publishDiagnostics.
type PublishDiagnosticsParams struct {
	URI         string       `json:"uri"`
	Version     *int         `json:"version,omitempty"`
	Diagnostics []Diagnostic `json:"diagnostics"`
}

// MarkupContent holds formatted documentation content.
type MarkupContent struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

// CompletionItem describes a single auto-completion suggestion.
type CompletionItem struct {
	Label         string         `json:"label"`
	Kind          int            `json:"kind,omitempty"`
	Detail        string         `json:"detail,omitempty"`
	Documentation *MarkupContent `json:"documentation,omitempty"`
	SortText      string         `json:"sortText,omitempty"`
}

// CompletionList is returned by textDocument/completion.
type CompletionList struct {
	IsIncomplete bool             `json:"isIncomplete"`
	Items        []CompletionItem `json:"items"`
}

// Hover is returned by textDocument/hover.
type Hover struct {
	Contents MarkupContent `json:"contents"`
	Range    *Range        `json:"range,omitempty"`
}

// ParameterInformation describes a single parameter in SignatureInformation.
type ParameterInformation struct {
	Label string `json:"label"`
}

// SignatureInformation describes one callable signature in SignatureHelp.
type SignatureInformation struct {
	Label         string                 `json:"label"`
	Documentation *MarkupContent         `json:"documentation,omitempty"`
	Parameters    []ParameterInformation `json:"parameters,omitempty"`
}

// SignatureHelp is returned by textDocument/signatureHelp.
type SignatureHelp struct {
	Signatures      []SignatureInformation `json:"signatures"`
	ActiveSignature int                    `json:"activeSignature"`
	ActiveParameter int                    `json:"activeParameter"`
}

// DocumentSymbol describes an outline entry returned by textDocument/documentSymbol.
type DocumentSymbol struct {
	Name           string           `json:"name"`
	Detail         string           `json:"detail,omitempty"`
	Kind           int              `json:"kind"`
	Range          Range            `json:"range"`
	SelectionRange Range            `json:"selectionRange"`
	Children       []DocumentSymbol `json:"children,omitempty"`
}

// Codec reads and writes Content-Length framed JSON-RPC 2.0 messages with strict bounds.
type Codec struct {
	rd      *bufio.Reader
	wr      io.Writer
	writeMu sync.Mutex
}

// NewCodec wraps r and w in a bounded LSP Content-Length framing codec.
func NewCodec(r io.Reader, w io.Writer) *Codec {
	return &Codec{
		rd: bufio.NewReader(r),
		wr: w,
	}
}

// ReadFrame reads one Content-Length framed JSON payload.
// It returns io.EOF only on a clean stream boundary before any header bytes;
// mid-header or mid-body truncation returns io.ErrUnexpectedEOF.
func (c *Codec) ReadFrame() ([]byte, error) {
	bodyLen, err := c.readHeaderBlock()
	if err != nil {
		return nil, err
	}
	payload := make([]byte, bodyLen)
	if _, err := io.ReadFull(c.rd, payload); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return payload, nil
}

func (c *Codec) readHeaderBlock() (int, error) {
	contentLen := -1
	seen := 0
	for {
		line, gotBytes, err := c.scanHeaderLine()
		if err != nil {
			if errors.Is(err, io.EOF) {
				if seen == 0 && !gotBytes {
					return 0, io.EOF
				}
				return 0, io.ErrUnexpectedEOF
			}
			return 0, err
		}
		if len(line) == 0 {
			break
		}
		seen++
		if seen > MaxHeaderCount {
			return 0, errTooManyHeaders
		}
		name, val, ok := parseHeaderField(line)
		if !ok {
			return 0, fmt.Errorf("malformed lsp header: %q", string(line))
		}
		if strings.EqualFold(name, "Content-Length") {
			parsedLen, lenErr := parseContentLength(val)
			if lenErr != nil {
				return 0, lenErr
			}
			if contentLen >= 0 && contentLen != parsedLen {
				return 0, fmt.Errorf("conflicting Content-Length headers: %d vs %d", contentLen, parsedLen)
			}
			contentLen = parsedLen
		}
	}
	if contentLen < 0 {
		return 0, errMissingContentLen
	}
	return contentLen, nil
}

func (c *Codec) scanHeaderLine() ([]byte, bool, error) {
	var buf []byte
	total := 0
	for {
		b, err := c.rd.ReadByte()
		if err != nil {
			return buf, total > 0, err
		}
		total++
		if b == '\n' {
			if n := len(buf); n > 0 && buf[n-1] == '\r' {
				buf = buf[:n-1]
			}
			return buf, true, nil
		}
		if total > MaxHeaderLineBytes {
			return nil, true, errHeaderLineTooLong
		}
		buf = append(buf, b)
	}
}

func parseHeaderField(raw []byte) (string, string, bool) {
	sep := bytes.IndexByte(raw, ':')
	if sep <= 0 {
		return "", "", false
	}
	name := strings.TrimSpace(string(raw[:sep]))
	val := strings.TrimSpace(string(raw[sep+1:]))
	if name == "" {
		return "", "", false
	}
	return name, val, true
}

func parseContentLength(val string) (int, error) {
	if val == "" {
		return 0, errors.New("empty Content-Length header")
	}
	for i := 0; i < len(val); i++ {
		if val[i] < '0' || val[i] > '9' {
			return 0, fmt.Errorf("invalid Content-Length header: %q", val)
		}
	}
	n, err := strconv.Atoi(val)
	if err != nil || n < 0 || n > MaxMessageBytes {
		return 0, fmt.Errorf("invalid Content-Length (out of range): %q", val)
	}
	return n, nil
}

// WriteMessage marshals msg as JSON and writes it as a single framed LSP message.
func (c *Codec) WriteMessage(msg any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	var out bytes.Buffer
	out.Grow(32 + len(data))
	_, _ = fmt.Fprintf(&out, "Content-Length: %d\r\n\r\n", len(data))
	_, _ = out.Write(data)

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.wr.Write(out.Bytes())
	return err
}
