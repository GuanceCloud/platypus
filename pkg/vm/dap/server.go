// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dap

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"

	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

const mainThreadID = 1

// ServerConfig configures a Platypus DAP server instance.
type ServerConfig struct {
	Registry           *vm.FunctionRegistry
	RegistryForProfile func(vm.EvalProfile) *vm.FunctionRegistry
	DefaultProfile     vm.EvalProfile
	LanguageABI        parser.LanguageABI // 0 defaults to parser.LanguageABIWave1
	Scripts            map[string]string  // optional preloaded scripts
	ExecOptions        vm.ExecOptions     // optional base execution options
}

type varRefEntry struct {
	kind    string // "locals", "input", "container"
	frameID int
	data    any
}

type pendingBPGroup struct {
	source Source
	bps    []SourceBreakpoint
}

type queuedEvent struct {
	name string
	body any
}

type dapEventQueue struct {
	mu     sync.Mutex
	items  []queuedEvent
	closed bool
	wakeCh chan struct{}
}

func newDAPEventQueue() *dapEventQueue {
	return &dapEventQueue{wakeCh: make(chan struct{}, 1)}
}

func (q *dapEventQueue) push(name string, body any) {
	if q == nil {
		return
	}
	q.mu.Lock()
	if !q.closed {
		q.items = append(q.items, queuedEvent{name: name, body: body})
	}
	q.mu.Unlock()
	select {
	case q.wakeCh <- struct{}{}:
	default:
	}
}

func (q *dapEventQueue) close() {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	select {
	case q.wakeCh <- struct{}{}:
	default:
	}
}

func (q *dapEventQueue) pop(stopCh <-chan struct{}) (queuedEvent, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			ev := q.items[0]
			q.items[0] = queuedEvent{}
			q.items = q.items[1:]
			q.mu.Unlock()
			return ev, true
		}
		closed := q.closed
		q.mu.Unlock()
		if closed {
			return queuedEvent{}, false
		}
		select {
		case <-q.wakeCh:
		case <-stopCh:
			return queuedEvent{}, false
		}
	}
}

type readMsgResult struct {
	raw []byte
	err error
}

// Server serves the Debug Adapter Protocol over an arbitrary io.Reader / io.Writer pair.
type Server struct {
	r   io.Reader
	w   io.Writer
	cfg ServerConfig

	sendMu  sync.Mutex
	nextSeq int

	// resumeGateMu orders resume/configurationDone response writes ahead of
	// subsequent asynchronous stopped/terminated events without holding a lock
	// across dbg.Resume.
	resumeGateMu sync.Mutex
	resumeGate   chan struct{}

	stateMu       sync.Mutex
	dbg           *vm.DebugController
	prog          *vm.Program
	execOpts      vm.ExecOptions
	evQ           *dapEventQueue
	sessionStopCh chan struct{}
	scriptPaths   map[string]string // scriptName -> filesystem path
	pathToScript  map[string]string // cleaned path -> scriptName
	pendingBPs    map[string]pendingBPGroup
	launched      bool
	configured    bool
	disconnecting bool
	sessionCancel context.CancelFunc
	wg            sync.WaitGroup

	varMu      sync.Mutex
	nextVarRef int
	varRefs    map[int]varRefEntry
}

// NewServer constructs a DAP server bound to r and w.
func NewServer(r io.Reader, w io.Writer, cfg ServerConfig) *Server {
	if cfg.LanguageABI == 0 {
		cfg.LanguageABI = parser.LanguageABIWave1
	}
	return &Server{
		r:            r,
		w:            w,
		cfg:          cfg,
		scriptPaths:  make(map[string]string),
		pathToScript: make(map[string]string),
		pendingBPs:   make(map[string]pendingBPGroup),
		varRefs:      make(map[int]varRefEntry),
	}
}

// Serve processes incoming DAP requests until disconnect, EOF, or context cancellation.
func (s *Server) Serve(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	defer s.shutdownSession(true)

	if err := ctx.Err(); err != nil {
		return err
	}

	msgCh := make(chan readMsgResult)
	readStop := make(chan struct{})
	defer close(readStop)

	go func() {
		br := bufio.NewReader(s.r)
		for {
			raw, err := ReadMessage(br)
			select {
			case msgCh <- readMsgResult{raw: raw, err: err}:
				if err != nil {
					return
				}
			case <-readStop:
				return
			}
		}
	}()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		var res readMsgResult
		select {
		case <-ctx.Done():
			return ctx.Err()
		case res = <-msgCh:
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		raw, err := res.raw, res.err
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
				return nil
			}
			return err
		}

		var req Request
		if err := json.Unmarshal(raw, &req); err != nil {
			continue
		}
		if req.Type != "request" {
			continue
		}

		done, err := s.dispatchRequest(ctx, &req)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
}

func (s *Server) nextMessageSeq() int {
	s.nextSeq++
	return s.nextSeq
}

func (s *Server) sendResponse(req *Request, body any) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	resp := Response{
		ProtocolMessage: ProtocolMessage{
			Seq:  s.nextMessageSeq(),
			Type: "response",
		},
		RequestSeq: req.Seq,
		Success:    true,
		Command:    req.Command,
		Body:       body,
	}
	return WriteMessage(s.w, nil, resp)
}

func (s *Server) sendErrorResponse(req *Request, msg string) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	resp := Response{
		ProtocolMessage: ProtocolMessage{
			Seq:  s.nextMessageSeq(),
			Type: "response",
		},
		RequestSeq: req.Seq,
		Success:    false,
		Command:    req.Command,
		Message:    msg,
	}
	return WriteMessage(s.w, nil, resp)
}

func (s *Server) sendEvent(eventName string, body any) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	ev := Event{
		ProtocolMessage: ProtocolMessage{
			Seq:  s.nextMessageSeq(),
			Type: "event",
		},
		Event: eventName,
		Body:  body,
	}
	return WriteMessage(s.w, nil, ev)
}

func (s *Server) dispatchRequest(ctx context.Context, req *Request) (bool, error) {
	switch req.Command {
	case "initialize":
		return false, s.handleInitialize(req)
	case "launch":
		return false, s.handleLaunch(ctx, req)
	case "setBreakpoints":
		return false, s.handleSetBreakpoints(req)
	case "configurationDone":
		return false, s.handleConfigurationDone(req)
	case "threads":
		return false, s.handleThreads(req)
	case "stackTrace":
		return false, s.handleStackTrace(req)
	case "scopes":
		return false, s.handleScopes(req)
	case "variables":
		return false, s.handleVariables(req)
	case "evaluate":
		return false, s.handleEvaluate(req)
	case "continue":
		return false, s.handleResume(req, vm.StepContinue)
	case "next":
		return false, s.handleResume(req, vm.StepOver)
	case "stepIn":
		return false, s.handleResume(req, vm.StepInto)
	case "stepOut":
		return false, s.handleResume(req, vm.StepOut)
	case "disconnect":
		return true, s.handleDisconnect(req)
	default:
		return false, s.sendErrorResponse(req, fmt.Sprintf("unsupported command: %s", req.Command))
	}
}

func (s *Server) handleInitialize(req *Request) error {
	caps := Capabilities{
		SupportsConfigurationDoneRequest: true,
		SupportsConditionalBreakpoints:   true,
		SupportsEvaluateForHovers:        true,
	}
	if err := s.sendResponse(req, caps); err != nil {
		return err
	}
	return s.sendEvent("initialized", nil)
}

func (s *Server) loadScriptsForLaunch(args *LaunchArguments) (string, map[string]string, error) {
	scripts := make(map[string]string)
	for k, v := range s.cfg.Scripts {
		scripts[k] = v
		s.registerScriptPath(k, k)
	}
	for k, v := range args.Scripts {
		scripts[k] = v
		s.registerScriptPath(k, k)
	}

	entryName := args.Program

	if args.Workspace != "" {
		wsClean := filepath.Clean(args.Workspace)
		entries, err := os.ReadDir(wsClean)
		if err != nil {
			return "", nil, fmt.Errorf("read workspace %q: %w", args.Workspace, err)
		}
		for _, ent := range entries {
			if ent.IsDir() || filepath.Ext(ent.Name()) != ".p" {
				continue
			}
			full := filepath.Join(wsClean, ent.Name())
			data, readErr := os.ReadFile(filepath.Clean(full)) //nolint:gosec // user-specified workspace script
			if readErr != nil {
				return "", nil, fmt.Errorf("read script %q: %w", full, readErr)
			}
			name := ent.Name()
			scripts[name] = string(data)
			s.registerScriptPath(name, full)
		}
	}

	if args.Source != "" {
		if entryName == "" {
			entryName = "main.p"
		}
		scripts[entryName] = args.Source
		s.registerScriptPath(entryName, entryName)
	} else if entryName != "" {
		if _, exists := scripts[entryName]; !exists {
			base := filepath.Base(entryName)
			if _, baseExists := scripts[base]; baseExists {
				s.registerScriptPath(base, entryName)
				entryName = base
			} else {
				cleanPath := filepath.Clean(entryName)
				data, err := os.ReadFile(cleanPath) //nolint:gosec // user-specified launch program path
				if err != nil {
					return "", nil, fmt.Errorf("read program %q: %w", entryName, err)
				}
				name := filepath.Base(cleanPath)
				scripts[name] = string(data)
				s.registerScriptPath(name, cleanPath)
				entryName = name
			}
		}
	}

	if entryName == "" {
		if len(scripts) == 1 {
			for name := range scripts {
				entryName = name
			}
		} else {
			return "", nil, errors.New("launch requires program or source")
		}
	}

	if _, ok := scripts[entryName]; !ok {
		return "", nil, fmt.Errorf("entry script %q not found", entryName)
	}
	return entryName, scripts, nil
}

func (s *Server) registerScriptPath(scriptName, fullPath string) {
	if fullPath == "" {
		return
	}
	cleaned := filepath.Clean(fullPath)
	s.scriptPaths[scriptName] = cleaned
	s.pathToScript[cleaned] = scriptName
	if abs, err := filepath.Abs(cleaned); err == nil {
		s.pathToScript[abs] = scriptName
	}
}

func (s *Server) resolveSourceScript(src Source) string {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if src.Path != "" {
		cleaned := filepath.Clean(src.Path)
		if name, ok := s.pathToScript[cleaned]; ok {
			return name
		}
		if abs, err := filepath.Abs(cleaned); err == nil {
			if name, ok := s.pathToScript[abs]; ok {
				return name
			}
		}
		if _, ok := s.scriptPaths[src.Path]; ok {
			return src.Path
		}
		return filepath.Base(cleaned)
	}
	return src.Name
}

func (s *Server) hasLoadedScript(script string) bool {
	if script == "" {
		return true
	}
	s.stateMu.Lock()
	_, ok := s.scriptPaths[script]
	s.stateMu.Unlock()
	return ok
}

func (s *Server) setResumeGate() chan struct{} {
	gate := make(chan struct{})
	s.resumeGateMu.Lock()
	s.resumeGate = gate
	s.resumeGateMu.Unlock()
	return gate
}

func (s *Server) clearResumeGate(gate chan struct{}) {
	s.resumeGateMu.Lock()
	if s.resumeGate == gate {
		s.resumeGate = nil
	}
	s.resumeGateMu.Unlock()
	close(gate)
}

func (s *Server) waitResumeGate(stopCh <-chan struct{}) bool {
	for {
		s.resumeGateMu.Lock()
		gate := s.resumeGate
		s.resumeGateMu.Unlock()
		if gate == nil {
			return true
		}
		select {
		case <-gate:
		case <-stopCh:
			return false
		}
	}
}

func (s *Server) sourceForScript(script string) *Source {
	s.stateMu.Lock()
	path := s.scriptPaths[script]
	s.stateMu.Unlock()
	if path == "" {
		path = script
	}
	return &Source{
		Name: filepath.Base(script),
		Path: path,
	}
}

func loadLaunchInput(args *LaunchArguments, baseOpts vm.ExecOptions) (vm.ExecOptions, error) {
	opts := baseOpts
	if args.Fuel > 0 {
		opts.Fuel = args.Fuel
	}
	if len(args.Input) > 0 && string(args.Input) != "null" {
		obj, err := vm.DecodeJSONMap(args.Input)
		if err != nil {
			return opts, fmt.Errorf("invalid launch input: %w", err)
		}
		opts.Input = &vm.MapInput{Data: obj}
		return opts, nil
	}
	if args.InputFile != "" {
		cleanPath := filepath.Clean(args.InputFile)
		data, err := os.ReadFile(cleanPath) //nolint:gosec // user-specified input file path
		if err != nil {
			return opts, fmt.Errorf("read inputFile %q: %w", args.InputFile, err)
		}
		if obj, decErr := vm.DecodeJSONMap(data); decErr == nil {
			opts.Input = &vm.MapInput{Data: obj}
		} else {
			opts.Input = &vm.MapInput{Data: map[string]any{"message": string(data)}}
		}
	}
	return opts, nil
}

func (s *Server) handleLaunch(ctx context.Context, req *Request) error {
	var args LaunchArguments
	if len(req.Arguments) > 0 {
		if err := json.Unmarshal(req.Arguments, &args); err != nil {
			return s.sendErrorResponse(req, fmt.Sprintf("invalid launch arguments: %v", err))
		}
	}

	profile, err := vm.ParseEvalProfile(args.Profile, s.cfg.DefaultProfile)
	if err != nil {
		return s.sendErrorResponse(req, err.Error())
	}

	s.shutdownSession(true)

	s.stateMu.Lock()
	s.scriptPaths = make(map[string]string)
	s.pathToScript = make(map[string]string)
	entryName, scripts, loadErr := s.loadScriptsForLaunch(&args)
	s.stateMu.Unlock()
	if loadErr != nil {
		return s.sendErrorResponse(req, loadErr.Error())
	}

	reg := s.cfg.Registry
	if s.cfg.RegistryForProfile != nil {
		reg = s.cfg.RegistryForProfile(profile)
	}
	compileOpts := vm.CompileOptions{
		Profile:     profile,
		Registry:    reg,
		LanguageABI: s.cfg.LanguageABI,
		Debug:       true,
	}

	var prog *vm.Program
	if len(scripts) > 1 {
		progs, errs := vm.CompileBundle(scripts, compileOpts)
		if cErr, hasErr := errs[entryName]; hasErr {
			return s.sendErrorResponse(req, cErr.Error())
		}
		var ok bool
		prog, ok = progs[entryName]
		if !ok || prog == nil {
			return s.sendErrorResponse(req, fmt.Sprintf("failed to compile entry script %q", entryName))
		}
	} else {
		var cErr error
		prog, cErr = vm.CompileSource(entryName, scripts[entryName], compileOpts)
		if cErr != nil {
			return s.sendErrorResponse(req, cErr.Error())
		}
	}

	execOpts, inErr := loadLaunchInput(&args, s.cfg.ExecOptions)
	if inErr != nil {
		return s.sendErrorResponse(req, inErr.Error())
	}

	sessCtx, cancel := context.WithCancel(ctx)
	evQ := newDAPEventQueue()
	stopCh := make(chan struct{})
	dbg := vm.NewDebugController(vm.DebugOptions{
		Context:      sessCtx,
		StopOnEntry:  args.StopOnEntry,
		StopOnError:  args.StopOnError,
		EvalRegistry: reg,
		OnConditionError: func(ce vm.BreakpointConditionError) {
			evQ.push("output", OutputEventBody{
				Category: "stderr",
				Output:   fmt.Sprintf("breakpoint %d (%s:%d) condition %q error: %s\n", ce.BreakpointID, ce.Script, ce.Line, ce.Condition, ce.Error),
			})
		},
	})

	s.stateMu.Lock()
	s.dbg = dbg
	s.prog = prog
	s.execOpts = execOpts
	s.evQ = evQ
	s.sessionStopCh = stopCh
	s.launched = true
	s.configured = false
	s.disconnecting = false
	s.sessionCancel = cancel
	pendingKeys := make([]string, 0, len(s.pendingBPs))
	for k := range s.pendingBPs {
		pendingKeys = append(pendingKeys, k)
	}
	sort.Strings(pendingKeys)
	pendingCopy := make([]pendingBPGroup, 0, len(pendingKeys))
	for _, k := range pendingKeys {
		pendingCopy = append(pendingCopy, s.pendingBPs[k])
	}
	s.stateMu.Unlock()

	var resolvedBPs []Breakpoint
	var applyErrors []string
	for _, grp := range pendingCopy {
		scriptName := s.resolveSourceScript(grp.source)
		src := s.sourceForScript(scriptName)
		loaded := s.hasLoadedScript(scriptName)
		applied, applyErr := applyBreakpointsToController(dbg, scriptName, grp.bps, src, loaded)
		if applyErr != nil {
			applyErrors = append(applyErrors, fmt.Sprintf("apply breakpoints for %q: %v", scriptName, applyErr))
			for _, sbp := range grp.bps {
				resolvedBPs = append(resolvedBPs, Breakpoint{
					Verified: false,
					Message:  applyErr.Error(),
					Source:   src,
					Line:     sbp.Line,
				})
			}
			continue
		}
		resolvedBPs = append(resolvedBPs, applied...)
	}

	if err := s.sendResponse(req, nil); err != nil {
		return err
	}
	for _, msg := range applyErrors {
		if err := s.sendEvent("output", OutputEventBody{
			Category: "stderr",
			Output:   msg + "\n",
		}); err != nil {
			return err
		}
	}
	for _, bp := range resolvedBPs {
		if err := s.sendEvent("breakpoint", BreakpointEventBody{
			Reason:     "changed",
			Breakpoint: bp,
		}); err != nil {
			return err
		}
	}
	return nil
}

func applyBreakpointsToController(
	dbg *vm.DebugController,
	scriptName string,
	rawBPs []SourceBreakpoint,
	src *Source,
	scriptLoaded bool,
) ([]Breakpoint, error) {
	valid := make([]vm.Breakpoint, 0, len(rawBPs))
	results := make([]Breakpoint, len(rawBPs))
	validIdx := make([]int, 0, len(rawBPs))

	// Validate each breakpoint independently so one bad condition doesn't reject valid lines.
	probe := vm.NewDebugController(vm.DebugOptions{})
	for i, sbp := range rawBPs {
		vbp := vm.Breakpoint{
			Script:    scriptName,
			Line:      sbp.Line,
			Condition: sbp.Condition,
		}
		if _, err := probe.AddBreakpoint(vbp); err != nil {
			results[i] = Breakpoint{
				Verified: false,
				Message:  err.Error(),
				Source:   src,
				Line:     sbp.Line,
			}
			continue
		}
		valid = append(valid, vbp)
		validIdx = append(validIdx, i)
	}
	_ = probe.Close()

	if dbg == nil {
		for _, origIdx := range validIdx {
			results[origIdx] = Breakpoint{
				Verified: false,
				Message:  "pending launch",
				Source:   src,
				Line:     rawBPs[origIdx].Line,
			}
		}
		return results, nil
	}

	if !scriptLoaded {
		_, _ = dbg.SetBreakpoints(scriptName, nil)
		for _, origIdx := range validIdx {
			results[origIdx] = Breakpoint{
				Verified: false,
				Message:  fmt.Sprintf("script %q not loaded", scriptName),
				Source:   src,
				Line:     rawBPs[origIdx].Line,
			}
		}
		return results, nil
	}

	assigned, err := dbg.SetBreakpoints(scriptName, valid)
	if err != nil {
		return nil, err
	}
	for k, origIdx := range validIdx {
		results[origIdx] = Breakpoint{
			ID:       assigned[k].ID,
			Verified: true,
			Source:   src,
			Line:     assigned[k].Line,
		}
	}
	return results, nil
}

func (s *Server) handleSetBreakpoints(req *Request) error {
	var args SetBreakpointsArguments
	if len(req.Arguments) > 0 {
		if err := json.Unmarshal(req.Arguments, &args); err != nil {
			return s.sendErrorResponse(req, fmt.Sprintf("invalid setBreakpoints arguments: %v", err))
		}
	}

	rawBPs := args.Breakpoints
	if len(rawBPs) == 0 && len(args.Lines) > 0 {
		rawBPs = make([]SourceBreakpoint, len(args.Lines))
		for i, ln := range args.Lines {
			rawBPs[i] = SourceBreakpoint{Line: ln}
		}
	}

	scriptName := s.resolveSourceScript(args.Source)
	src := &Source{Name: args.Source.Name, Path: args.Source.Path}
	if src.Name == "" {
		src.Name = filepath.Base(scriptName)
	}
	if src.Path == "" {
		src.Path = scriptName
	}

	pendingKey := args.Source.Path
	if pendingKey != "" {
		pendingKey = filepath.Clean(pendingKey)
	} else {
		pendingKey = scriptName
	}

	s.stateMu.Lock()
	s.pendingBPs[pendingKey] = pendingBPGroup{source: args.Source, bps: rawBPs}
	dbg := s.dbg
	launched := s.launched
	s.stateMu.Unlock()

	scriptLoaded := !launched || s.hasLoadedScript(scriptName)
	results, err := applyBreakpointsToController(dbg, scriptName, rawBPs, src, scriptLoaded)
	if err != nil {
		return s.sendErrorResponse(req, err.Error())
	}
	return s.sendResponse(req, SetBreakpointsResponseBody{Breakpoints: results})
}

func (s *Server) handleConfigurationDone(req *Request) error {
	gate := s.setResumeGate()
	defer s.clearResumeGate(gate)

	s.stateMu.Lock()
	if !s.launched || s.dbg == nil || s.prog == nil {
		s.stateMu.Unlock()
		return s.sendResponse(req, nil)
	}
	if s.configured {
		s.stateMu.Unlock()
		return s.sendResponse(req, nil)
	}
	s.configured = true
	dbg := s.dbg
	prog := s.prog
	execOpts := s.execOpts
	evQ := s.evQ
	stopCh := s.sessionStopCh
	s.wg.Add(3)
	s.stateMu.Unlock()

	errCh := make(chan error, 1)

	go func() {
		defer s.wg.Done()
		v := vm.Acquire()
		defer vm.Release(v)
		errCh <- v.ExecuteDebug(prog, execOpts, dbg)
	}()

	go func() {
		defer s.wg.Done()
		s.forwardEvents(dbg, errCh, evQ)
	}()

	go func() {
		defer s.wg.Done()
		s.emitQueuedEvents(evQ, stopCh)
	}()

	return s.sendResponse(req, nil)
}

func (s *Server) isDisconnecting() bool {
	s.stateMu.Lock()
	disc := s.disconnecting
	s.stateMu.Unlock()
	return disc
}

func (s *Server) forwardEvents(dbg *vm.DebugController, errCh <-chan error, evQ *dapEventQueue) {
	defer evQ.close()
	for {
		ev, ok, err := dbg.WaitStop(context.Background())
		if err != nil || !ok {
			break
		}
		if s.isDisconnecting() {
			return
		}
		reason := mapStopReasonToDAP(ev.Reason)
		body := StoppedEventBody{
			Reason:            reason,
			ThreadID:          mainThreadID,
			AllThreadsStopped: true,
			Text:              ev.Error,
		}
		if ev.BreakpointID > 0 {
			body.HitBreakpointIDs = []int{ev.BreakpointID}
		}
		evQ.push("stopped", body)
	}

	execErr := <-errCh
	if s.isDisconnecting() {
		return
	}

	exitCode := 0
	if execErr != nil && !errors.Is(execErr, vm.ErrDebugStopped) {
		exitCode = 1
		evQ.push("output", OutputEventBody{
			Category: "stderr",
			Output:   execErr.Error() + "\n",
		})
	}
	evQ.push("exited", ExitedEventBody{ExitCode: exitCode})
	evQ.push("terminated", nil)
}

func (s *Server) emitQueuedEvents(evQ *dapEventQueue, stopCh <-chan struct{}) {
	for {
		ev, ok := evQ.pop(stopCh)
		if !ok {
			return
		}
		if !s.waitResumeGate(stopCh) || s.isDisconnecting() {
			return
		}
		_ = s.sendEvent(ev.name, ev.body)
	}
}

func mapStopReasonToDAP(reason vm.StopReason) string {
	switch reason {
	case vm.StopReasonEntry:
		return "entry"
	case vm.StopReasonBreakpoint:
		return "breakpoint"
	case vm.StopReasonStep:
		return "step"
	case vm.StopReasonError:
		return "exception"
	default:
		return "pause"
	}
}

func (s *Server) currentDebugger() *vm.DebugController {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.dbg
}

func (s *Server) clearVarRefs() {
	s.varMu.Lock()
	s.nextVarRef = 0
	s.varRefs = make(map[int]varRefEntry)
	s.varMu.Unlock()
}

func (s *Server) allocVarRef(entry varRefEntry) int {
	s.varMu.Lock()
	defer s.varMu.Unlock()
	s.nextVarRef++
	ref := s.nextVarRef
	s.varRefs[ref] = entry
	return ref
}

func (s *Server) getVarRef(ref int) (varRefEntry, bool) {
	s.varMu.Lock()
	defer s.varMu.Unlock()
	ent, ok := s.varRefs[ref]
	return ent, ok
}

func (s *Server) allocContainerRefIfExpandable(raw any) int {
	switch x := raw.(type) {
	case map[string]any:
		if len(x) > 0 {
			return s.allocVarRef(varRefEntry{kind: "container", data: x})
		}
	case []any:
		if len(x) > 0 {
			return s.allocVarRef(varRefEntry{kind: "container", data: x})
		}
	}
	return 0
}

func (s *Server) handleThreads(req *Request) error {
	return s.sendResponse(req, ThreadsResponseBody{
		Threads: []Thread{{ID: mainThreadID, Name: "main"}},
	})
}

func (s *Server) handleStackTrace(req *Request) error {
	dbg := s.currentDebugger()
	if dbg == nil {
		return s.sendErrorResponse(req, "no active debug session")
	}
	var args StackTraceArguments
	if len(req.Arguments) > 0 {
		if err := json.Unmarshal(req.Arguments, &args); err != nil {
			return s.sendErrorResponse(req, fmt.Sprintf("invalid stackTrace arguments: %v", err))
		}
	}

	frames, err := dbg.StackFrames()
	if err != nil {
		return s.sendErrorResponse(req, err.Error())
	}

	total := len(frames)
	start, end := clampSliceRange(total, args.StartFrame, args.Levels)

	dapFrames := make([]StackFrame, 0, end-start)
	for _, fr := range frames[start:end] {
		dapFrames = append(dapFrames, StackFrame{
			ID:     fr.Index,
			Name:   fr.Fn,
			Source: s.sourceForScript(fr.Script),
			Line:   fr.Line,
			Column: fr.Col,
		})
	}
	return s.sendResponse(req, StackTraceResponseBody{
		StackFrames: dapFrames,
		TotalFrames: total,
	})
}

func (s *Server) handleScopes(req *Request) error {
	dbg := s.currentDebugger()
	if dbg == nil {
		return s.sendErrorResponse(req, "no active debug session")
	}
	var args ScopesArguments
	if len(req.Arguments) > 0 {
		if err := json.Unmarshal(req.Arguments, &args); err != nil {
			return s.sendErrorResponse(req, fmt.Sprintf("invalid scopes arguments: %v", err))
		}
	}

	localsRef := s.allocVarRef(varRefEntry{kind: "locals", frameID: args.FrameID})
	inputRef := s.allocVarRef(varRefEntry{kind: "input", frameID: args.FrameID})
	return s.sendResponse(req, ScopesResponseBody{
		Scopes: []Scope{
			{Name: "Locals", VariablesReference: localsRef, Expensive: false},
			{Name: "Input", VariablesReference: inputRef, Expensive: false},
		},
	})
}

func (s *Server) handleVariables(req *Request) error {
	dbg := s.currentDebugger()
	if dbg == nil {
		return s.sendErrorResponse(req, "no active debug session")
	}
	var args VariablesArguments
	if len(req.Arguments) > 0 {
		if err := json.Unmarshal(req.Arguments, &args); err != nil {
			return s.sendErrorResponse(req, fmt.Sprintf("invalid variables arguments: %v", err))
		}
	}

	entry, ok := s.getVarRef(args.VariablesReference)
	if !ok {
		return s.sendResponse(req, VariablesResponseBody{Variables: []Variable{}})
	}

	var vars []Variable
	switch entry.kind {
	case "locals":
		dvars, err := dbg.Locals(entry.frameID)
		if err != nil {
			return s.sendErrorResponse(req, err.Error())
		}
		vars = s.debugVarsToDAP(dvars)
	case "input":
		dvars, err := dbg.InputKeys()
		if err != nil {
			return s.sendErrorResponse(req, err.Error())
		}
		vars = s.debugVarsToDAP(dvars)
	case "container":
		vars = s.expandContainerVars(entry.data)
	}

	vars = sliceVariables(vars, args.Start, args.Count)
	return s.sendResponse(req, VariablesResponseBody{Variables: vars})
}

func (s *Server) debugVarsToDAP(dvars []vm.DebugVar) []Variable {
	out := make([]Variable, 0, len(dvars))
	for _, dv := range dvars {
		out = append(out, Variable{
			Name:               dv.Name,
			Value:              dv.Value,
			Type:               dv.Type,
			VariablesReference: s.allocContainerRefIfExpandable(dv.Raw),
		})
	}
	return out
}

func (s *Server) expandContainerVars(data any) []Variable {
	switch x := data.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make([]Variable, 0, len(keys))
		for _, k := range keys {
			val := x[k]
			out = append(out, Variable{
				Name:               k,
				Value:              formatDAPRawValue(val),
				Type:               dapRawType(val),
				VariablesReference: s.allocContainerRefIfExpandable(val),
			})
		}
		return out
	case []any:
		out := make([]Variable, 0, len(x))
		for i, elem := range x {
			out = append(out, Variable{
				Name:               strconv.Itoa(i),
				Value:              formatDAPRawValue(elem),
				Type:               dapRawType(elem),
				VariablesReference: s.allocContainerRefIfExpandable(elem),
			})
		}
		return out
	default:
		return []Variable{}
	}
}

func clampSliceRange(total, start, count int) (int, int) {
	if start < 0 {
		start = 0
	}
	if start > total {
		start = total
	}
	end := total
	if count > 0 && count < end-start {
		end = start + count
	}
	return start, end
}

func sliceVariables(vars []Variable, start, count int) []Variable {
	if vars == nil {
		return []Variable{}
	}
	s, e := clampSliceRange(len(vars), start, count)
	return vars[s:e]
}

func formatDAPRawValue(v any) string {
	if v == nil {
		return "nil"
	}
	switch x := v.(type) {
	case string:
		return fmt.Sprintf("%q", x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprintf("%v", v)
		}
		return string(b)
	}
}

func dapRawType(v any) string {
	if v == nil {
		return "nil"
	}
	switch v.(type) {
	case string:
		return "str"
	case int64, int:
		return "int"
	case float64:
		return "float"
	case bool:
		return "bool"
	case []any:
		return "list"
	case map[string]any:
		return "map"
	default:
		return fmt.Sprintf("%T", v)
	}
}

func (s *Server) handleEvaluate(req *Request) error {
	dbg := s.currentDebugger()
	if dbg == nil {
		return s.sendErrorResponse(req, "no active debug session")
	}
	var args EvaluateArguments
	if len(req.Arguments) > 0 {
		if err := json.Unmarshal(req.Arguments, &args); err != nil {
			return s.sendErrorResponse(req, fmt.Sprintf("invalid evaluate arguments: %v", err))
		}
	}
	val, err := dbg.EvalWatchInFrame(args.FrameID, args.Expression)
	if err != nil {
		return s.sendErrorResponse(req, err.Error())
	}
	return s.sendResponse(req, EvaluateResponseBody{
		Result:             val.Value,
		Type:               val.Type,
		VariablesReference: s.allocContainerRefIfExpandable(val.Raw),
	})
}

func (s *Server) handleResume(req *Request, action vm.StepAction) error {
	dbg := s.currentDebugger()
	if dbg == nil {
		return s.sendErrorResponse(req, "no active debug session")
	}

	gate := s.setResumeGate()
	defer s.clearResumeGate(gate)

	if err := dbg.Resume(action); err != nil {
		return s.sendErrorResponse(req, err.Error())
	}
	s.clearVarRefs()

	if action == vm.StepContinue {
		return s.sendResponse(req, ContinueResponseBody{AllThreadsContinued: true})
	}
	return s.sendResponse(req, nil)
}

func (s *Server) handleDisconnect(req *Request) error {
	s.shutdownSession(true)
	return s.sendResponse(req, nil)
}

func (s *Server) shutdownSession(markDisconnecting bool) {
	s.stateMu.Lock()
	if markDisconnecting {
		s.disconnecting = true
	}
	dbg := s.dbg
	cancel := s.sessionCancel
	evQ := s.evQ
	stopCh := s.sessionStopCh
	s.dbg = nil
	s.prog = nil
	s.evQ = nil
	s.sessionStopCh = nil
	s.launched = false
	s.configured = false
	s.sessionCancel = nil
	s.stateMu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	if evQ != nil {
		evQ.close()
	}
	if cancel != nil {
		cancel()
	}
	if dbg != nil {
		_ = dbg.Close()
	}
	s.wg.Wait()
	s.clearVarRefs()
}
