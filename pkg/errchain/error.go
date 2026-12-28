// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package errchain

import (
	"fmt"
	"strings"

	"github.com/GuanceCloud/platypus/pkg/token"
)

type Position struct {
	File string `json:"file"` // filename or filepath
	Ln   int    `json:"ln"`
	Col  int    `json:"col"`
	Pos  int    `json:"pos"`
}

type PlError struct {
	PosChain []Position `json:"pos_chain"`
	Err      string     `json:"error"`
	Cause    error      `json:"-"`
}

type PlErrors []PlError

func (e PlErrors) Error() string {
	errs := make([]string, 0, len(e))
	for _, v := range e {
		errs = append(errs, v.Error())
	}
	return strings.Join(errs, "\n")
}

func (e *PlError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func (e *PlError) Error() string {
	if e == nil {
		return ""
	}
	msg := e.Err
	if msg == "" && e.Cause != nil {
		msg = e.Cause.Error()
	}
	if len(e.PosChain) == 0 {
		return msg
	}
	var b strings.Builder
	for i, pos := range e.PosChain {
		if i > 0 {
			b.WriteByte('\n')
		}
		_, _ = fmt.Fprintf(&b, "%s:%d:%d:", pos.File, pos.Ln, pos.Col)
		if i == 0 {
			b.WriteByte(' ')
			b.WriteString(msg)
		}
	}
	return b.String()
}

func (e *PlError) ChainAppend(file string, pos token.LnColPos) *PlError {
	e.PosChain = append(e.PosChain, Position{
		File: file,
		Ln:   pos.Ln,
		Col:  pos.Col,
		Pos:  int(pos.Pos),
	})
	return e
}

func (e *PlError) Copy() *PlError {
	return &PlError{
		Err:      e.Err,
		PosChain: append([]Position{}, e.PosChain...),
		Cause:    e.Cause,
	}
}

func NewErr(file string, pos token.LnColPos, err string) *PlError {
	return &PlError{
		PosChain: []Position{
			{
				File: file,
				Ln:   pos.Ln,
				Col:  pos.Col,
				Pos:  int(pos.Pos),
			},
		},
		Err: err,
	}
}

func NewErrWithCause(file string, pos token.LnColPos, cause error) *PlError {
	msg := ""
	if cause != nil {
		msg = cause.Error()
	}
	return &PlError{
		PosChain: []Position{
			{
				File: file,
				Ln:   pos.Ln,
				Col:  pos.Col,
				Pos:  int(pos.Pos),
			},
		},
		Err:   msg,
		Cause: cause,
	}
}
