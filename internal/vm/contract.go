// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.
//
// EVM call frame representation. Contract holds the caller/self
// ContractRef pair, the executing bytecode and CodeHash, calldata Input,
// remaining Gas, transferred value, and cached JUMPDEST analysis
// (jumpdests map plus per-frame analysis bitvec). AccountRef is a
// lightweight ContractRef backed by a raw Address, used when spinning up
// frames during EVM initialisation.

package vm

import (
	"github.com/holiman/uint256"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
)

// ContractRef is a reference to the contract's backing object
type ContractRef interface {
	Address() types.Address
}

// AccountRef implements ContractRef.
//
// Account references are used during EVM initialisation and
// its primary use is to fetch addresses. Removing this object
// proves difficult because of the cached jump destinations which
// are fetched from the parent contract (i.e. the caller), which
// is a ContractRef.
type AccountRef types.Address

// Address casts AccountRef to an Address
func (ar AccountRef) Address() types.Address { return (types.Address)(ar) }

// Contract represents an ethereum contract in the state database. It contains
// the contract code, calling arguments. Contract implements ContractRef
type Contract struct {
	// CallerAddress is the result of the caller which initialised this
	// contract. However when the "call method" is delegated this value
	// needs to be initialised to that of the caller's caller.
	CallerAddress types.Address
	caller        ContractRef
	self          ContractRef
	// addr caches self.Address(): SLOAD/SSTORE/BALANCE-style opcodes ask for
	// the contract address on every execution, and going through the
	// ContractRef interface for a 20-byte copy each time was ~1% of replay CPU.
	addr         types.Address
	jumpdests    map[types.Hash][]uint64 // Aggregated result of JUMPDEST analysis.
	analysis     []uint64                // Locally cached result of JUMPDEST analysis
	skipAnalysis bool

	Code     []byte
	CodeHash types.Hash
	CodeAddr *types.Address
	Input    []byte

	Gas   uint64
	value *uint256.Int
	// State is the frame's EIP-8037 state-gas budget (Glamsterdam only;
	// zero everywhere else). See state_gas.go.
	State StateGasBudget

	// EOF fields
	EOFContainer *EOFContainer // Parsed EOF container (nil for legacy code)
	CodeSection  int           // Current code section index (for EOF)

	// Scratch for the SSTORE gas function. It passes a slot key and two values
	// by pointer into IntraBlockState methods, and Go's escape analysis moves
	// any local whose address crosses an interface call to the heap — three
	// allocations per SSTORE, the largest allocation site by object count on
	// the dense-replay profile (1.2 billion objects per 200k blocks). A frame
	// runs one opcode at a time, so frame-owned scratch is race-free.
	gasSlot types.Hash
	gasCur  uint256.Int
	gasOrig uint256.Int
}

// NewContract returns a new contract environment for the execution of EVM.
func NewContract(caller ContractRef, object ContractRef, value *uint256.Int, gas uint64, skipAnalysis bool) *Contract {
	c := &Contract{CallerAddress: caller.Address(), caller: caller, self: object, addr: object.Address()}

	if parent, ok := caller.(*Contract); ok {
		// Reuse JUMPDEST analysis from parent context if available.
		c.jumpdests = parent.jumpdests
	} else {
		c.jumpdests = make(map[types.Hash][]uint64)
	}

	c.Gas = gas
	c.value = value
	c.skipAnalysis = skipAnalysis

	return c
}

// newContract returns an EVM-owned scratch frame for the current call depth.
// The interpreter is strictly depth-first: once a child run returns, no live
// reference to that depth's frame remains. Public NewContract intentionally
// keeps allocation semantics for tests and external users that may retain it.
func (evm *EVM) newContract(caller ContractRef, object ContractRef, value *uint256.Int, gas uint64, skipAnalysis bool) *Contract {
	depth := evm.interpreter.Depth()
	for len(evm.contractFrames) <= depth {
		evm.contractFrames = append(evm.contractFrames, new(Contract))
	}
	if evm.jumpdests == nil {
		evm.jumpdests = make(map[types.Hash][]uint64)
	} else if depth == 0 {
		clear(evm.jumpdests)
	}

	c := evm.contractFrames[depth]
	*c = Contract{
		CallerAddress: caller.Address(),
		caller:        caller,
		addr:          object.Address(),
		self:          object,
		jumpdests:     evm.jumpdests,
		skipAnalysis:  skipAnalysis,
		Gas:           gas,
		value:         value,
	}
	return c
}

// validJumpdest checks whether dest is a valid JUMPDEST position.
// Returns (valid, usedBitmap) where usedBitmap indicates whether
// code bitmap analysis was performed.
func (c *Contract) validJumpdest(dest *uint256.Int) (bool, bool) {
	udest, overflow := dest.Uint64WithOverflow()
	// PC cannot go beyond len(code) and certainly can't be bigger than 64bits.
	// Don't bother checking for JUMPDEST in that case.
	if overflow || udest >= uint64(len(c.Code)) {
		return false, false
	}
	// Only JUMPDESTs allowed for destinations
	if OpCode(c.Code[udest]) != JUMPDEST {
		return false, false
	}
	if c.skipAnalysis {
		return true, false
	}
	return c.isCode(udest), true
}

func isCodeFromAnalysis(analysis []uint64, udest uint64) bool {
	// Security: bounds check for analysis array access
	idx := udest / 64
	if idx >= uint64(len(analysis)) {
		return false // Out of bounds, treat as data (not code)
	}
	return analysis[idx]&(uint64(1)<<(udest&63)) == 0
}

// isCode returns true if the provided PC location is an actual opcode, as
// opposed to a data-segment following a PUSHN operation.
func (c *Contract) isCode(udest uint64) bool {
	// The first jump in this execution frame resolves (or builds) the bitmap
	// below and stores it in c.analysis. Every later jump can use that immutable
	// slice directly. Falling through to jumpdests[c.CodeHash] on every opcode
	// used to put a map lookup on the JUMP/JUMPI hot path even though the answer
	// was already attached to the contract frame.
	if c.analysis != nil {
		return isCodeFromAnalysis(c.analysis, udest)
	}
	// Do we have a contract hash already?
	// If we do have a hash, that means it's a 'regular' contract. For regular
	// contracts ( not temporary initcode), we store the analysis in a map
	if c.CodeHash != (types.Hash{}) {
		if GlobalCodeAnalysisCache != nil {
			c.analysis = cachedAnalysis(c)
			return isCodeFromAnalysis(c.analysis, udest)
		}
		// Does parent context have the analysis?
		analysis, exist := c.jumpdests[c.CodeHash]
		if !exist {
			// Do the analysis and save in parent context
			analysis = codeBitmap(c.Code)
			c.jumpdests[c.CodeHash] = analysis
		}
		// Also stash it in current contract for faster access
		c.analysis = analysis
		return isCodeFromAnalysis(analysis, udest)
	}

	// We don't have the code hash, most likely a piece of initcode not already
	// in state trie. In that case, we do an analysis, and save it locally, so
	// we don't have to recalculate it for every JUMP instruction in the execution
	// However, we don't save it within the parent context
	if c.analysis == nil {
		c.analysis = codeBitmap(c.Code)
	}

	return isCodeFromAnalysis(c.analysis, udest)
}

// cachedAnalysis resolves the JUMPDEST bitmap through the process-wide cache
// (Aptos AIP-107 inspired) with the same guards as execView: a hit must match
// the contract's code length and edge bytes, and a new entry is stored only
// after keccak256(Code) == CodeHash (once per hash). On a mismatch the bitmap
// is computed frame-local and nothing is cached; the cached entry stays.
//
// The per-transaction jumpdests map is bypassed here: it is keyed by hash
// alone and would hand one frame's bitmap to another frame claiming the
// same hash with different code.
func cachedAnalysis(c *Contract) []uint64 {
	if entry := GlobalCodeAnalysisCache.entry(c.CodeHash); entry != nil && entry.hasFP {
		if entry.matches(c.Code) {
			return entry.analysis
		}
		codeHashMismatch(c, "cached code differs")
		return codeBitmap(c.Code)
	}
	analysis := codeBitmap(c.Code)
	if computed := crypto.Keccak256Hash(c.Code); computed != c.CodeHash {
		codeHashMismatch(c, "hash mismatch", "computed", computed)
		return analysis
	}
	GlobalCodeAnalysisCache.putVerified(c.CodeHash, c.Code, analysis, nil)
	return analysis
}

// AsDelegate sets the contract to be a delegate call and returns the current
// contract (for chaining calls)
func (c *Contract) AsDelegate() *Contract {
	// NOTE: caller must, at all times be a contract. It should never happen
	// that caller is something other than a Contract.
	parent := c.caller.(*Contract)
	c.CallerAddress = parent.CallerAddress
	c.value = parent.value

	return c
}

// GetOp returns the n'th element in the contract's byte array
func (c *Contract) GetOp(n uint64) OpCode {
	if n < uint64(len(c.Code)) {
		return OpCode(c.Code[n])
	}

	return STOP
}

// Caller returns the caller of the contract.
//
// Caller will recursively call caller when the contract is a delegate
// call, including that of caller's caller.
func (c *Contract) Caller() types.Address {
	return c.CallerAddress
}

// UseGas attempts the use gas and subtracts it and returns true on success
func (c *Contract) UseGas(gas uint64) (ok bool) {
	if c.Gas < gas {
		return false
	}
	c.Gas -= gas
	return true
}

// Address returns the contracts address
func (c *Contract) Address() types.Address {
	return c.addr
}

// Value returns the contract's value (sent to it from its caller)
func (c *Contract) Value() *uint256.Int {
	return c.value
}

// SetCallCode sets the code of the contract and address of the backing data
// object. For EOF containers, it parses the EOF structure.
func (c *Contract) SetCallCode(addr *types.Address, hash types.Hash, code []byte) {
	c.Code = code
	c.CodeHash = hash
	c.CodeAddr = addr

	// Parse EOF container if code starts with EOF magic
	if IsEOF(code) {
		if container, err := ParseEOF(code); err == nil {
			c.EOFContainer = container
		}
	}
}

// SetCodeOptionalHash can be used to provide code, but it's optional to provide hash.
// In case hash is not provided, the jumpdest analysis will not be saved to the parent context
func (c *Contract) SetCodeOptionalHash(addr *types.Address, codeAndHash *codeAndHash) {
	c.Code = codeAndHash.code
	c.CodeHash = codeAndHash.hash
	c.CodeAddr = addr

	// Parse EOF container if code starts with EOF magic
	if IsEOF(codeAndHash.code) {
		if container, err := ParseEOF(codeAndHash.code); err == nil {
			c.EOFContainer = container
		}
	}
}
