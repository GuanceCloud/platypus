// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package lsp

import (
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"
)

// textIndex maps between Platypus 1-based (line, byte-col) coordinates, raw
// byte offsets, and LSP 0-based (line, UTF-16 code unit) positions.
type textIndex struct {
	text       string
	lineStarts []int
	lines      []string // lines with trailing '\r' stripped for column math
}

func newTextIndex(text string) textIndex {
	count := 1 + strings.Count(text, "\n")
	starts := make([]int, 0, count)
	lines := make([]string, 0, count)

	lineStart := 0
	for i := 0; i < len(text); i++ {
		if text[i] == '\n' {
			raw := text[lineStart:i]
			raw = strings.TrimSuffix(raw, "\r")
			starts = append(starts, lineStart)
			lines = append(lines, raw)
			lineStart = i + 1
		}
	}
	tail := strings.TrimSuffix(text[lineStart:], "\r")
	starts = append(starts, lineStart)
	lines = append(lines, tail)

	return textIndex{
		text:       text,
		lineStarts: starts,
		lines:      lines,
	}
}

func utf16UnitsForRune(r rune) int {
	if r > 0xFFFF {
		return 2
	}
	return 1
}

// byteColToUTF16 converts a 0-based byte offset within line into UTF-16 code units.
func byteColToUTF16(line string, byteCol int) int {
	if byteCol <= 0 {
		return 0
	}
	if byteCol > len(line) {
		byteCol = len(line)
	}
	units := 0
	for i := 0; i < byteCol; {
		r, size := utf8.DecodeRuneInString(line[i:byteCol])
		if size <= 0 {
			break
		}
		if r == utf8.RuneError && size == 1 {
			units++
		} else {
			units += utf16UnitsForRune(r)
		}
		i += size
	}
	return units
}

// utf16ColToByte converts a 0-based UTF-16 character offset within line into a byte offset.
func utf16ColToByte(line string, utf16Col int) int {
	if utf16Col <= 0 {
		return 0
	}
	units := 0
	for i := 0; i < len(line); {
		if units >= utf16Col {
			return i
		}
		r, size := utf8.DecodeRuneInString(line[i:])
		if size <= 0 {
			break
		}
		step := 1
		if r != utf8.RuneError || size != 1 {
			step = utf16UnitsForRune(r)
		}
		if units+step > utf16Col {
			return i
		}
		units += step
		i += size
	}
	return len(line)
}

func (ti *textIndex) posToOffset(pos Position) int {
	if len(ti.lines) == 0 || pos.Line < 0 {
		return 0
	}
	if pos.Line >= len(ti.lines) {
		return len(ti.text)
	}
	colByte := utf16ColToByte(ti.lines[pos.Line], pos.Character)
	off := ti.lineStarts[pos.Line] + colByte
	if off > len(ti.text) {
		return len(ti.text)
	}
	return off
}

func (ti *textIndex) lnColToPos(ln1, col1 int) Position {
	if len(ti.lines) == 0 {
		return Position{}
	}
	lineIdx := ln1 - 1
	if lineIdx < 0 {
		lineIdx = 0
	}
	if lineIdx >= len(ti.lines) {
		lineIdx = len(ti.lines) - 1
	}
	byteCol := col1 - 1
	if byteCol < 0 {
		byteCol = 0
	}
	line := ti.lines[lineIdx]
	if byteCol > len(line) {
		byteCol = len(line)
	}
	return Position{
		Line:      lineIdx,
		Character: byteColToUTF16(line, byteCol),
	}
}

func (ti *textIndex) lnColSpanRange(ln1, col1, byteLen int) Range {
	start := ti.lnColToPos(ln1, col1)
	if len(ti.lines) == 0 {
		return Range{Start: start, End: start}
	}
	lineIdx := start.Line
	line := ti.lines[lineIdx]
	startByte := col1 - 1
	if startByte < 0 {
		startByte = 0
	}
	if startByte > len(line) {
		startByte = len(line)
	}
	endByte := startByte + byteLen
	if byteLen <= 0 {
		endByte = startByte
	}
	if endByte > len(line) {
		endByte = len(line)
	}
	return Range{
		Start: start,
		End: Position{
			Line:      lineIdx,
			Character: byteColToUTF16(line, endByte),
		},
	}
}

func (ti *textIndex) diagnosticRange(ln1, col1 int) Range {
	if len(ti.lines) == 0 {
		return Range{}
	}
	if ln1 <= 0 {
		endChar := 0
		if len(ti.lines[0]) > 0 {
			_, sz := utf8.DecodeRuneInString(ti.lines[0])
			endChar = byteColToUTF16(ti.lines[0], sz)
		}
		return Range{
			Start: Position{Line: 0, Character: 0},
			End:   Position{Line: 0, Character: endChar},
		}
	}
	start := ti.lnColToPos(ln1, col1)
	line := ti.lines[start.Line]
	startByte := col1 - 1
	if startByte < 0 {
		startByte = 0
	}
	if startByte >= len(line) {
		return Range{Start: start, End: start}
	}
	endByte := startByte
	if isIdentStartByte(line[startByte]) {
		for endByte < len(line) && isIdentByte(line[endByte]) {
			endByte++
		}
	} else {
		_, sz := utf8.DecodeRuneInString(line[startByte:])
		if sz <= 0 {
			sz = 1
		}
		endByte = startByte + sz
	}
	return Range{
		Start: start,
		End: Position{
			Line:      start.Line,
			Character: byteColToUTF16(line, endByte),
		},
	}
}

func (ti *textIndex) offsetToPos(off int) Position {
	if len(ti.lines) == 0 || off <= 0 {
		return Position{}
	}
	if off > len(ti.text) {
		off = len(ti.text)
	}
	lo, hi := 0, len(ti.lineStarts)-1
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		if ti.lineStarts[mid] <= off {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	byteCol := off - ti.lineStarts[lo]
	line := ti.lines[lo]
	if byteCol > len(line) {
		byteCol = len(line)
	}
	return Position{
		Line:      lo,
		Character: byteColToUTF16(line, byteCol),
	}
}

func isIdentStartByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isIdentByte(b byte) bool {
	return isIdentStartByte(b) || (b >= '0' && b <= '9')
}

// identifierAtOffset extracts the identifier overlapping or immediately adjacent
// to byte offset off, along with its [start, end) byte offsets.
func (ti *textIndex) identifierAtOffset(off int) (string, int, int, bool) {
	s := ti.text
	if len(s) == 0 {
		return "", 0, 0, false
	}
	if off < 0 {
		off = 0
	}
	if off > len(s) {
		off = len(s)
	}
	pos := off
	if pos == len(s) || !isIdentByte(s[pos]) {
		if pos > 0 && isIdentByte(s[pos-1]) {
			pos--
		} else {
			return "", 0, 0, false
		}
	}
	start := pos
	for start > 0 && isIdentByte(s[start-1]) {
		start--
	}
	end := pos + 1
	for end < len(s) && isIdentByte(s[end]) {
		end++
	}
	if start >= end || !isIdentStartByte(s[start]) {
		return "", 0, 0, false
	}
	return s[start:end], start, end, true
}

// identPrefixBeforeOffset returns any partial identifier immediately preceding off.
func (ti *textIndex) identPrefixBeforeOffset(off int) string {
	s := ti.text
	if off <= 0 || len(s) == 0 {
		return ""
	}
	if off > len(s) {
		off = len(s)
	}
	start := off
	for start > 0 && isIdentByte(s[start-1]) {
		start--
	}
	if start == off || !isIdentStartByte(s[start]) {
		return ""
	}
	return s[start:off]
}

type callContext struct {
	funcName    string
	activeParam int
}

type delimFrame struct {
	kind     byte // '(', '[', '{'
	funcName string
	commas   int
}

// findCallContext scans source up to cursorOff, skipping comments and string
// literals, to locate the innermost open function call and active argument index.
func findCallContext(src string, cursorOff int) (callContext, bool) {
	if cursorOff <= 0 || len(src) == 0 {
		return callContext{}, false
	}
	if cursorOff > len(src) {
		cursorOff = len(src)
	}

	var (
		stack     []delimFrame
		prevIdent string
		prevPrev  string
	)

	for i := 0; i < cursorOff; {
		ch := src[i]
		switch {
		case ch == '#':
			for i < cursorOff && src[i] != '\n' {
				i++
			}
		case ch == '"' || ch == '\'' || ch == '`':
			prevIdent = ""
			prevPrev = ""
			i = skipStringLiteral(src, i, cursorOff)
		case isIdentStartByte(ch):
			start := i
			i++
			for i < cursorOff && isIdentByte(src[i]) {
				i++
			}
			prevPrev = prevIdent
			prevIdent = src[start:i]
		case ch == ' ' || ch == '\t' || ch == '\r':
			i++
		case ch == '\n':
			prevIdent = ""
			prevPrev = ""
			i++
		case ch == '(':
			fnName := prevIdent
			if strings.EqualFold(prevPrev, "fn") {
				// Inside a `fn foo(...)` declaration header, not a call site.
				fnName = ""
			}
			stack = append(stack, delimFrame{kind: '(', funcName: fnName})
			prevIdent = ""
			prevPrev = ""
			i++
		case ch == '[' || ch == '{':
			stack = append(stack, delimFrame{kind: ch})
			prevIdent = ""
			prevPrev = ""
			i++
		case ch == ')' || ch == ']' || ch == '}':
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			prevIdent = ""
			prevPrev = ""
			i++
		case ch == ',':
			if len(stack) > 0 && stack[len(stack)-1].kind == '(' && stack[len(stack)-1].funcName != "" {
				stack[len(stack)-1].commas++
			}
			prevIdent = ""
			prevPrev = ""
			i++
		default:
			prevIdent = ""
			prevPrev = ""
			i++
		}
	}

	for j := len(stack) - 1; j >= 0; j-- {
		if stack[j].kind == '(' && stack[j].funcName != "" {
			return callContext{
				funcName:    stack[j].funcName,
				activeParam: stack[j].commas,
			}, true
		}
	}
	return callContext{}, false
}

func skipStringLiteral(src string, start, limit int) int {
	quote := src[start]
	if quote == '`' {
		i := start + 1
		for i < limit {
			if src[i] == '`' {
				return i + 1
			}
			i++
		}
		return limit
	}
	// Check triple-quoted multiline strings (""" or ''').
	if start+2 < limit && src[start+1] == quote && src[start+2] == quote {
		i := start + 3
		for i < limit {
			if src[i] == '\\' && i+1 < limit {
				i += 2
				continue
			}
			if i+2 < limit && src[i] == quote && src[i+1] == quote && src[i+2] == quote {
				return i + 3
			}
			i++
		}
		return limit
	}
	i := start + 1
	for i < limit {
		if src[i] == '\\' && i+1 < limit {
			i += 2
			continue
		}
		if src[i] == quote || src[i] == '\n' {
			return i + 1
		}
		i++
	}
	return limit
}

// fileURIToPath parses a local file:// URI into a cleaned OS filesystem path.
func fileURIToPath(rawURI string) (string, bool) {
	u, err := url.Parse(rawURI)
	if err != nil || u.Scheme != "file" {
		return "", false
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return "", false
	}
	p := u.Path
	if p == "" {
		return "", false
	}
	if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	return filepath.Clean(filepath.FromSlash(p)), true
}

// pathToFileURI converts an OS filesystem path into a canonical file:// URI.
func pathToFileURI(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	slashed := filepath.ToSlash(filepath.Clean(p))
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	return (&url.URL{Scheme: "file", Path: slashed}).String()
}

// resolveConfinedTarget resolves a relative use("...") target script safely
// within allowedRoots (or the document's own directory if no workspace roots
// are configured). Absolute paths, "..", backslashes, null bytes, and symlinks
// escaping the allowed root are unconditionally rejected.
func resolveConfinedTarget(target, docURI string, workspaceRoots []string) (string, bool) {
	if target == "" || strings.ContainsRune(target, 0) || strings.ContainsRune(target, '\\') {
		return "", false
	}
	if filepath.IsAbs(target) || strings.HasPrefix(target, "/") {
		return "", false
	}
	// Reject Windows drive prefixes.
	if len(target) >= 2 && target[1] == ':' {
		return "", false
	}
	cleanRel := filepath.Clean(filepath.FromSlash(target))
	if cleanRel == "." || filepath.IsAbs(cleanRel) {
		return "", false
	}

	docPath, hasDocPath := fileURIToPath(docURI)
	var docDir string
	if hasDocPath {
		docDir = filepath.Dir(docPath)
	}

	roots := make([]string, 0, len(workspaceRoots)+1)
	for _, r := range workspaceRoots {
		if r != "" {
			roots = append(roots, filepath.Clean(r))
		}
	}
	if len(roots) == 0 && docDir != "" {
		roots = append(roots, filepath.Clean(docDir))
	}
	if len(roots) == 0 {
		return "", false
	}

	// Search candidates in docDir first (if inside an allowed root), then workspace roots.
	baseDirs := make([]string, 0, len(roots)+1)
	if docDir != "" {
		baseDirs = append(baseDirs, docDir)
	}
	baseDirs = append(baseDirs, roots...)

	for _, base := range baseDirs {
		candidate := filepath.Join(base, cleanRel)
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			continue
		}
		if pathWithinAnyRoot(candidate, roots) {
			return pathToFileURI(candidate), true
		}
	}
	return "", false
}

func pathWithinAnyRoot(candidate string, roots []string) bool {
	realTarget, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return false
	}
	realTarget = filepath.Clean(realTarget)
	for _, root := range roots {
		realRoot, rErr := filepath.EvalSymlinks(root)
		if rErr != nil {
			continue
		}
		realRoot = filepath.Clean(realRoot)
		rel, relErr := filepath.Rel(realRoot, realTarget)
		if relErr != nil {
			continue
		}
		if rel == "" || rel == "." || rel == ".." ||
			filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		return true
	}
	return false
}
