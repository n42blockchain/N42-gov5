// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

// The final-rule experiment: the header/body fuzz runs the body binding that
// CheckDeferredBlock applies on P1.
func init() { fzVoteBinding = checkDeferredBodyBinding }
