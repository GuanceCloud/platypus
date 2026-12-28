// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package lsp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"

	"github.com/GuanceCloud/platypus/pkg/inspect"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

// Options configures a Platypus Language Server instance.
// Downstream hosts (such as GuanceCloud/pipeline-go) can inject full
// Pipeline/Arbiter registries and BuiltinDocs via EngineOptions.
type Options struct {
	EngineOptions inspect.EngineOptions
	Profile       string             // "pipeline" (default) or "arbiter"
	LanguageABI   parser.LanguageABI // 0 defaults to parser.LanguageABIWave1
	RootDir       string             // optional fallback workspace root for use() navigation
}

type document struct {
	uri     string
	version int
	idx     textIndex
	parsed  docIndex
}

func (d *document) displayName() string {
	if p, ok := fileURIToPath(d.uri); ok {
		if base := filepath.Base(p); base != "" && base != "." && base != string(filepath.Separator) {
			return base
		}
	}
	if d.uri != "" {
		return d.uri
	}
	return "main.p"
}

// Server serves the Language Server Protocol over an io.Reader/io.Writer stream.
type Server struct {
	engine  *inspect.Engine
	profile string
	abi     parser.LanguageABI

	mu             sync.RWMutex
	docs           map[string]*document
	workspaceRoots []string
	initialized    bool
	shutdown       bool
}

// NewServer constructs a Platypus LSP Server using opts.
func NewServer(opts Options) *Server {
	prof, err := vm.ParseEvalProfile(opts.Profile, vm.ProfilePipelineV1)
	if err != nil {
		prof = vm.ProfilePipelineV1
	}
	abi := opts.LanguageABI
	if abi == 0 {
		abi = parser.LanguageABIWave1
	}
	var roots []string
	if clean := strings.TrimSpace(opts.RootDir); clean != "" {
		roots = append(roots, filepath.Clean(clean))
	}
	return &Server{
		engine:         inspect.NewEngine(opts.EngineOptions),
		profile:        prof.String(),
		abi:            abi,
		docs:           make(map[string]*document),
		workspaceRoots: roots,
	}
}

// Serve runs the JSON-RPC 2.0 LSP message loop on r and w until exit, EOF, or ctx cancellation.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	codec := NewCodec(r, w)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, err := codec.ReadFrame()
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
				return nil
			}
			return err
		}
		stop, err := s.handleRawFrame(codec, raw)
		if err != nil {
			return err
		}
		if stop {
			return nil
		}
	}
}

func (s *Server) handleRawFrame(codec *Codec, raw []byte) (bool, error) {
	var msg RPCMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		nullID := json.RawMessage("null")
		return false, sendRPCError(codec, &nullID, ErrCodeParseError, fmt.Sprintf("invalid JSON: %v", err))
	}
	if msg.Method == "" {
		if msg.ID != nil {
			return false, sendRPCError(codec, msg.ID, ErrCodeInvalidRequest, "missing method")
		}
		return false, nil
	}

	isRequest := hasRequestID(msg.ID)

	if msg.Method == "exit" {
		return true, nil
	}

	s.mu.RLock()
	inited := s.initialized
	shuttingDown := s.shutdown
	s.mu.RUnlock()

	if shuttingDown {
		if isRequest {
			return false, sendRPCError(codec, msg.ID, ErrCodeInvalidRequest, "server is shutting down")
		}
		return false, nil
	}

	if !inited && msg.Method != "initialize" {
		if isRequest {
			return false, sendRPCError(codec, msg.ID, ErrCodeServerNotInitialized, "server not initialized")
		}
		return false, nil
	}

	switch msg.Method {
	case "initialize":
		return false, s.onInitialize(codec, msg)
	case "initialized":
		return false, nil
	case "shutdown":
		s.mu.Lock()
		s.shutdown = true
		s.mu.Unlock()
		if isRequest {
			return false, sendRPCResult(codec, msg.ID, nil)
		}
		return false, nil
	case "textDocument/didOpen":
		return false, s.onDidOpen(codec, msg.Params)
	case "textDocument/didChange":
		return false, s.onDidChange(codec, msg.Params)
	case "textDocument/didSave":
		return false, s.onDidSave(codec, msg.Params)
	case "textDocument/didClose":
		return false, s.onDidClose(codec, msg.Params)
	case "textDocument/completion":
		return false, s.dispatchPosRequest(codec, msg, func(p TextDocumentPositionParams) any {
			return s.handleCompletion(p)
		})
	case "textDocument/hover":
		return false, s.dispatchPosRequest(codec, msg, func(p TextDocumentPositionParams) any {
			return s.handleHover(p)
		})
	case "textDocument/signatureHelp":
		return false, s.dispatchPosRequest(codec, msg, func(p TextDocumentPositionParams) any {
			return s.handleSignatureHelp(p)
		})
	case "textDocument/definition":
		return false, s.dispatchPosRequest(codec, msg, func(p TextDocumentPositionParams) any {
			return s.handleDefinition(p)
		})
	case "textDocument/documentSymbol":
		if !isRequest {
			return false, nil
		}
		var p struct {
			TextDocument TextDocumentIdentifier `json:"textDocument"`
		}
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			return false, sendRPCError(codec, msg.ID, ErrCodeInvalidParams, err.Error())
		}
		return false, sendRPCResult(codec, msg.ID, s.handleDocumentSymbol(p.TextDocument.URI))
	default:
		if isRequest {
			return false, sendRPCError(codec, msg.ID, ErrCodeMethodNotFound, fmt.Sprintf("method not found: %s", msg.Method))
		}
		// Unknown notifications are silently ignored per JSON-RPC 2.0 / LSP.
		return false, nil
	}
}

func hasRequestID(id *json.RawMessage) bool {
	return id != nil && strings.TrimSpace(string(*id)) != "null"
}

func (s *Server) dispatchPosRequest(
	codec *Codec,
	msg RPCMessage,
	fn func(TextDocumentPositionParams) any,
) error {
	if !hasRequestID(msg.ID) {
		return nil
	}
	var p TextDocumentPositionParams
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		return sendRPCError(codec, msg.ID, ErrCodeInvalidParams, err.Error())
	}
	return sendRPCResult(codec, msg.ID, fn(p))
}

func (s *Server) onInitialize(codec *Codec, msg RPCMessage) error {
	var params InitializeParams
	if len(msg.Params) > 0 {
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			if hasRequestID(msg.ID) {
				return sendRPCError(codec, msg.ID, ErrCodeInvalidParams, err.Error())
			}
			return nil
		}
	}

	roots := make([]string, 0, len(params.WorkspaceFolders)+2)
	seen := make(map[string]struct{})
	addRoot := func(dir string) {
		if dir == "" {
			return
		}
		clean := filepath.Clean(dir)
		if _, exists := seen[clean]; !exists {
			seen[clean] = struct{}{}
			roots = append(roots, clean)
		}
	}
	for _, wf := range params.WorkspaceFolders {
		if p, ok := fileURIToPath(wf.URI); ok {
			addRoot(p)
		}
	}
	if params.RootURI != "" {
		if p, ok := fileURIToPath(params.RootURI); ok {
			addRoot(p)
		}
	}
	if params.RootPath != "" {
		addRoot(params.RootPath)
	}

	s.mu.Lock()
	for _, r := range s.workspaceRoots {
		addRoot(r)
	}
	s.workspaceRoots = roots
	s.initialized = true
	s.mu.Unlock()

	if !hasRequestID(msg.ID) {
		return nil
	}
	result := InitializeResult{
		Capabilities: ServerCapabilities{
			TextDocumentSync: TextDocumentSyncFull,
			CompletionProvider: &CompletionOptions{
				TriggerCharacters: []string{"."},
			},
			HoverProvider: true,
			SignatureHelpProvider: &SignatureHelpOptions{
				TriggerCharacters: []string{"(", ","},
			},
			DefinitionProvider:     true,
			DocumentSymbolProvider: true,
		},
		ServerInfo: &ServerInfo{
			Name:    "platypus-lsp",
			Version: "0.1.0",
		},
	}
	return sendRPCResult(codec, msg.ID, result)
}

func (s *Server) onDidOpen(codec *Codec, raw json.RawMessage) error {
	var p DidOpenTextDocumentParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil
	}
	doc, diags := s.updateDocument(p.TextDocument.URI, p.TextDocument.Version, p.TextDocument.Text)
	return s.publishDiagnostics(codec, doc.uri, &doc.version, diags)
}

func (s *Server) onDidChange(codec *Codec, raw json.RawMessage) error {
	var p DidChangeTextDocumentParams
	if err := json.Unmarshal(raw, &p); err != nil || len(p.ContentChanges) == 0 {
		return nil
	}
	latest := p.ContentChanges[len(p.ContentChanges)-1].Text
	doc, diags := s.updateDocument(p.TextDocument.URI, p.TextDocument.Version, latest)
	return s.publishDiagnostics(codec, doc.uri, &doc.version, diags)
}

func (s *Server) onDidSave(codec *Codec, raw json.RawMessage) error {
	var p DidSaveTextDocumentParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil
	}
	if p.Text != nil {
		s.mu.RLock()
		prev := s.docs[p.TextDocument.URI]
		ver := 0
		if prev != nil {
			ver = prev.version
		}
		s.mu.RUnlock()
		doc, diags := s.updateDocument(p.TextDocument.URI, ver, *p.Text)
		return s.publishDiagnostics(codec, doc.uri, &doc.version, diags)
	}
	doc := s.getDocument(p.TextDocument.URI)
	if doc == nil {
		return nil
	}
	_, diags := s.analyzeDocument(doc.uri, doc.version, doc.idx.text)
	ver := doc.version
	return s.publishDiagnostics(codec, doc.uri, &ver, diags)
}

func (s *Server) onDidClose(codec *Codec, raw json.RawMessage) error {
	var p DidCloseTextDocumentParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil
	}
	s.mu.Lock()
	delete(s.docs, p.TextDocument.URI)
	s.mu.Unlock()
	return s.publishDiagnostics(codec, p.TextDocument.URI, nil, []Diagnostic{})
}

func (s *Server) updateDocument(uri string, version int, text string) (*document, []Diagnostic) {
	doc, diags := s.analyzeDocument(uri, version, text)
	s.mu.Lock()
	s.docs[uri] = doc
	s.mu.Unlock()
	return doc, diags
}

func (s *Server) analyzeDocument(uri string, version int, text string) (*document, []Diagnostic) {
	doc := &document{
		uri:     uri,
		version: version,
		idx:     newTextIndex(text),
	}
	wave1 := s.abi >= parser.LanguageABIWave1
	checkRes := s.engine.Check(inspect.CheckRequest{
		Script:  text,
		Profile: s.profile,
		Wave1:   &wave1,
		Name:    doc.displayName(),
	})

	parsed := parser.ParsePipelineWithOptions(doc.displayName(), text, parser.ParseOptions{
		LanguageABI: s.abi,
	})
	doc.parsed = buildDocIndex(parsed.Stmts, checkRes.GrokAnalyses)

	diags := buildDiagnostics(&doc.idx, checkRes)
	return doc, diags
}

func (s *Server) getDocument(uri string) *document {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.docs[uri]
}

func (s *Server) snapshotWorkspaceRoots() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.workspaceRoots) == 0 {
		return nil
	}
	cp := make([]string, len(s.workspaceRoots))
	copy(cp, s.workspaceRoots)
	return cp
}

func (s *Server) publishDiagnostics(codec *Codec, uri string, version *int, diags []Diagnostic) error {
	if diags == nil {
		diags = []Diagnostic{}
	}
	return codec.WriteMessage(RPCNotification{
		JSONRPC: JSONRPCVersion,
		Method:  "textDocument/publishDiagnostics",
		Params: PublishDiagnosticsParams{
			URI:         uri,
			Version:     version,
			Diagnostics: diags,
		},
	})
}

func sendRPCResult(codec *Codec, id *json.RawMessage, result any) error {
	return codec.WriteMessage(rpcResultResponse{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Result:  result,
	})
}

func sendRPCError(codec *Codec, id *json.RawMessage, code int, message string) error {
	return codec.WriteMessage(rpcErrorResponse{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Error:   &RPCError{Code: code, Message: message},
	})
}
