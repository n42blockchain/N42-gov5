// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package params

// N42Profile1 is the config.n42Profile value of Standard Profile 1.
const N42Profile1 = 1

// IsProfile1 reports whether the chain runs Standard Profile 1. The field is
// read here only so that perf-only switches can refuse such a genesis.
func (c *ChainConfig) IsProfile1() bool {
	return c != nil && c.N42Profile == N42Profile1
}
