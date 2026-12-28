// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package errchain

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type auditCustomErr struct {
	code int
}

func (e *auditCustomErr) Error() string { return "custom error" }

func TestPlErrorCauseUnwrapCopyAndJSON(t *testing.T) {
	sentinel := errors.New("sentinel failure")
	pos := token.LnColPos{Ln: 2, Col: 5, Pos: 12}

	e := NewErrWithCause("main.p", pos, sentinel)
	require.True(t, errors.Is(e, sentinel), "PlError.Unwrap must preserve sentinel via errors.Is")
	assert.Equal(t, "main.p:2:5: sentinel failure", e.Error())

	copied := e.Copy().ChainAppend("caller.p", token.LnColPos{Ln: 1, Col: 1, Pos: 0})
	require.True(t, errors.Is(copied, sentinel), "PlError.Copy().ChainAppend() must preserve Cause")
	assert.Equal(t, "main.p:2:5: sentinel failure\ncaller.p:1:1:", copied.Error())

	// Cause must not appear in JSON serialization.
	raw, err := json.Marshal(e)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "Cause")
	assert.JSONEq(t, `{"pos_chain":[{"file":"main.p","ln":2,"col":5,"pos":12}],"error":"sentinel failure"}`, string(raw))

	custom := &auditCustomErr{code: 404}
	eCustom := NewErrWithCause("a.p", pos, custom)
	var gotCustom *auditCustomErr
	require.True(t, errors.As(eCustom, &gotCustom))
	assert.Equal(t, 404, gotCustom.code)

	var nilErr *PlError
	assert.Nil(t, nilErr.Unwrap())
	assert.Equal(t, "", nilErr.Error())
}

func TestPlErrorEmptyPosChainNotBlank(t *testing.T) {
	errOnly := &PlError{Err: "bare message"}
	assert.Equal(t, "bare message", errOnly.Error())

	sentinel := errors.New("cause only message")
	causeOnly := &PlError{Cause: sentinel}
	assert.Equal(t, "cause only message", causeOnly.Error())
	assert.True(t, errors.Is(causeOnly, sentinel))

	posWithCauseOnly := &PlError{
		PosChain: []Position{{File: "x.p", Ln: 1, Col: 1}},
		Cause:    sentinel,
	}
	assert.Equal(t, "x.p:1:1: cause only message", posWithCauseOnly.Error())

	var zero PlError
	assert.Equal(t, "", zero.Error())
}
