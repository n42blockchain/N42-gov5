// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package api

import (
	"errors"
	"fmt"

	internalcore "github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/state"
)

// payloadFault marks an execution error whose reason lies in the payload. Any
// other error is this node's own (no transaction, a full database, a failed
// read or write, a header it lacks): it says nothing about the payload, which
// then gets neither INVALID nor a lasting mark.
type payloadFault struct{ err error }

func (f payloadFault) Error() string { return f.err.Error() }
func (f payloadFault) Unwrap() error { return f.err }

// executionError classifies what executing a payload on ibs returned. A state
// read that failed is served as an empty value, so once ibs recorded one
// neither a failure nor a success of the execution counts.
func executionError(ibs *state.IntraBlockState, err error) error {
	if ibs != nil {
		if serr := ibs.Error(); serr != nil {
			return fmt.Errorf("%w: state access: %w", consensus.ErrInternal, serr)
		}
	}
	if err == nil || consensus.IsInternalError(err) || errors.Is(err, internalcore.ErrAncestorHashUnknown) {
		return err
	}
	return payloadFault{err}
}

// noPayloadVerdict reports, and tells the operator, that err is not the
// payload's fault: the caller returns err and leaves the payload unmarked.
func noPayloadVerdict(err error) bool {
	var fault payloadFault
	if err == nil || errors.As(err, &fault) {
		return false
	}
	if errors.Is(err, internalcore.ErrAncestorHashUnknown) {
		internalcore.ReportAncestorHashUnknown("newPayload", err)
	} else {
		log.Error("Engine payload not judged: local error", "err", err)
	}
	return true
}
