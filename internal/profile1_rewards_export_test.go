// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

// CheckProfile1Rewards exposes the B6 import check to the external test
// package, which can import the hotstuff engine's reward function
// (consensus/apos imports this package, so package internal cannot).
var CheckProfile1Rewards = checkProfile1Rewards
