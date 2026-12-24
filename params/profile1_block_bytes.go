// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package params

const (
	// profile1GasPerByte is the least gas that stands behind a byte of a valid
	// Profile 1 block, beside its fixed part, with room to spare.
	profile1GasPerByte = 10
	// profile1FixedBytes is above the parts of a block that cost no gas.
	profile1FixedBytes = 128 << 10
)

// Profile1LongestBlock is a length in bytes that no valid block of a Profile 1 chain
// exceeds, in its RLP encoding: gasLimit is the chain's, which every header of it has
// (A23), maxBlockBytes the cap of all encodings.
//
// Every fork up to Amsterdam holds from the genesis (validateProfile1), and the
// declared gas of the transactions adds up to gasLimit at most. The gas of one is at
// least its EIP-7976/7981 floor, B + 64 d + 1280 a + 2048 k, and at least its intrinsic
// gas, B + 7816 n and more, with B >= 12000, d bytes of data whatever they are, a
// addresses and k keys in the access list and n authorizations. It takes at most
//
//	240 bytes for its other fields, all of full width, and the lengths,
//	d + 30 a + 33 k   for the data and the access list,
//	133 n             for the authorizations.
//
// The first two lines are at most 30/1280 bytes for each gas of the floor, the last is
// 133/7816 for each of the intrinsic gas. The same gas may pay for both, so there are
// at most 0.0405 bytes a gas, one for 24.7 gas. Refunds don't lower what the block
// counts. Blob transactions, verifiers and a fifth slot of the body are not valid.
//
// No gas is paid for the header, with 4096 bytes of extra data at most, the two
// rewards and the lengths of the lists: less than 8 KiB.
//
// It is a bound on resources and not a rule: a longer block is not judged by it.
func Profile1LongestBlock(gasLimit, maxBlockBytes uint64) uint64 {
	return min(gasLimit/profile1GasPerByte+profile1FixedBytes, maxBlockBytes)
}
