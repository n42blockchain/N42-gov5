// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

// Package rpcjsoncheck holds only tests: they guard the JSON wire form of
// every registered RPC service result against uint256 quantities leaking as
// decimal strings (holiman/uint256 v1.3 marshals uint256.Int as decimal; the
// Ethereum RPC form is 0x hex).
package rpcjsoncheck
