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
// EVM gas schedule and protocol-level constants.
// Defines GasLimitBoundDivisor, Min/Max/GenesisGasLimit, TxGas and
// TxGasContractCreation, Sstore* costs, call stipends and the
// EIP-4788 BeaconRootsAddress plus its canonical BeaconRootsCode.
// Acts as the single source of truth consumed by gas accounting,
// header validation and system-contract deployment.

package params

import (
	"math/big"

	"github.com/holiman/uint256"
	"github.com/n42blockchain/N42/common/types"
)

// GasLimitBoundDivisor is the bound divisor of the gas limit, used in update calculations.
// Declared as var because it can be overridden (e.g., by BSC-compatible chains).
var (
	GasLimitBoundDivisor uint64 = 1024

	// BeaconRootsAddress is the EIP-4788 system contract that stores parent beacon roots.
	BeaconRootsAddress = types.HexToAddress("0x000F3df6D732807Ef1319fB7B8bB8522d0Beac02")

	// BeaconRootsCode is the canonical deployed bytecode of the EIP-4788
	// beacon roots contract.
	BeaconRootsCode = types.Hex2Bytes("3373fffffffffffffffffffffffffffffffffffffffe14604d57602036146024575f5ffd5b5f35801560495762001fff810690815414603c575f5ffd5b62001fff01545f5260205ff35b5f5ffd5b62001fff42064281555f359062001fff015500")
)

const (
	MinGasLimit     uint64 = 5000               // Minimum the gas limit may ever be.
	MaxGasLimit     uint64 = 0x7fffffffffffffff // Maximum the gas limit may ever be.
	GenesisGasLimit uint64 = 4712388            // Gas limit of the Genesis block.

	// DevTestGasLimit is the block gas limit used by the dev/test profiles
	// (--dev / --ethdev, the "private" chain). It is intentionally large to match
	// the Rust reference test suite's high-throughput benchmark limit. Production
	// chains (mainnet/testnet) keep their own, much smaller limits.
	DevTestGasLimit uint64 = 1_000_000_000

	MaximumExtraDataSize  uint64 = 32    // Maximum size extra data may be after Genesis.
	CallValueTransferGas  uint64 = 9000  // Paid for CALL when the value transfer is non-zero.
	CallNewAccountGas     uint64 = 25000 // Paid for CALL when the destination address didn't exist prior.
	TxGas                 uint64 = 21000 // Per transaction not creating a contract. NOTE: Not payable on data of calls between transactions.
	TxGasContractCreation uint64 = 53000 // Per transaction that creates a contract. NOTE: Not payable on data of calls between transactions.
	TxDataZeroGas         uint64 = 4     // Per byte of data attached to a transaction that equals zero. NOTE: Not payable on data of calls between transactions.
	QuadCoeffDiv          uint64 = 512   // Divisor for the quadratic particle of the memory cost equation.
	LogDataGas            uint64 = 8     // Per byte in a LOG* operation's data.
	CallStipend           uint64 = 2300  // Free gas given at beginning of call.

	SstoreSetGas    uint64 = 20000 // Once per SLOAD operation.
	SstoreResetGas  uint64 = 5000  // Once per SSTORE operation if the zeroness changes from zero.
	SstoreClearGas  uint64 = 5000  // Once per SSTORE operation if the zeroness doesn't change.
	SstoreRefundGas uint64 = 15000 // Once per SSTORE operation if the zeroness changes to zero.

	NetSstoreNoopGas  uint64 = 200   // Once per SSTORE operation if the value doesn't change.
	NetSstoreInitGas  uint64 = 20000 // Once per SSTORE operation from clean zero.
	NetSstoreCleanGas uint64 = 5000  // Once per SSTORE operation from clean non-zero.
	NetSstoreDirtyGas uint64 = 200   // Once per SSTORE operation from dirty.

	NetSstoreClearRefund      uint64 = 15000 // Once per SSTORE operation for clearing an originally existing storage slot
	NetSstoreResetRefund      uint64 = 4800  // Once per SSTORE operation for resetting to the original non-zero value
	NetSstoreResetClearRefund uint64 = 19800 // Once per SSTORE operation for resetting to the original zero value

	Keccak256Gas     uint64 = 30 // Once per KECCAK256 operation.
	Keccak256WordGas uint64 = 6  // Once per word of the KECCAK256 operation's data.
	InitCodeWordGas  uint64 = 2  // Once per word of the init code when creating a contract.

	SstoreSentryGasEIP2200            uint64 = 2300  // Minimum gas required to be present for an SSTORE call, not consumed
	SstoreSetGasEIP2200               uint64 = 20000 // Once per SSTORE operation from clean zero to non-zero
	SstoreResetGasEIP2200             uint64 = 5000  // Once per SSTORE operation from clean non-zero to something else
	SstoreClearsScheduleRefundEIP2200 uint64 = 15000 // Once per SSTORE operation for clearing an originally existing storage slot

	ColdAccountAccessCostEIP2929 = uint64(2600) // COLD_ACCOUNT_ACCESS_COST
	ColdSloadCostEIP2929         = uint64(2100) // COLD_SLOAD_COST
	WarmStorageReadCostEIP2929   = uint64(100)  // WARM_STORAGE_READ_COST

	// In EIP-2200: SstoreResetGas was 5000.
	// In EIP-2929: SstoreResetGas was changed to '5000 - COLD_SLOAD_COST'.
	// In EIP-3529: SSTORE_CLEARS_SCHEDULE is defined as SSTORE_RESET_GAS + ACCESS_LIST_STORAGE_KEY_COST
	// Which becomes: 5000 - 2100 + 1900 = 4800
	SstoreClearsScheduleRefundEIP3529 = SstoreResetGasEIP2200 - ColdSloadCostEIP2929 + TxAccessListStorageKeyGas

	JumpdestGas   uint64 = 1     // Once per JUMPDEST operation.
	EpochDuration uint64 = 30000 // Duration between proof-of-work epochs.

	CreateDataGas         uint64 = 200   //
	CallCreateDepth       uint64 = 1024  // Maximum depth of call/create stack.
	ExpGas                uint64 = 10    // Once per EXP instruction
	LogGas                uint64 = 375   // Per LOG* operation.
	CopyGas               uint64 = 3     //
	StackLimit            uint64 = 1024  // Maximum size of VM stack allowed.
	TierStepGas           uint64 = 0     // Once per operation, for a selection of them.
	LogTopicGas           uint64 = 375   // Multiplied by the * of the LOG*, per LOG transaction. e.g. LOG0 incurs 0 * c_txLogTopicGas, LOG4 incurs 4 * c_txLogTopicGas.
	CreateGas             uint64 = 32000 // Once per CREATE operation & contract-creation transaction.
	Create2Gas            uint64 = 32000 // Once per CREATE2 operation
	SelfdestructRefundGas uint64 = 24000 // Refunded following a selfdestruct operation.
	MemoryGas             uint64 = 3     // Times the address of the (highest referenced byte in memory + 1). NOTE: referencing happens on read, write and in instructions such as RETURN and CALL.

	TxDataNonZeroGasFrontier  uint64 = 68   // Per byte of data attached to a transaction that is not equal to zero. NOTE: Not payable on data of calls between transactions.
	TxDataNonZeroGasEIP2028   uint64 = 16   // Per byte of non zero data attached to a transaction after EIP 2028 (part in Istanbul)
	TxAccessListAddressGas    uint64 = 2400 // Per address specified in EIP 2930 access list
	TxAccessListStorageKeyGas uint64 = 1900 // Per storage key specified in EIP 2930 access list

	// EIP-7904: legacy Glamsterdam gas-repricing constants. 7904 was demoted to
	// Informational when the Amsterdam scope was scheduled (the fork went the
	// EIP-2780/7976/7981/8037/8038 route instead). Retained ONLY for chains that
	// activated the old preset; the live Glamsterdam rule set now uses the
	// Amsterdam constants below.
	TxGasGlamsterdam                      uint64 = 4500
	TxGasContractCreationGlamsterdam      uint64 = 12500 // TxGasGlamsterdam + CreateGasGlamsterdam
	TxDataZeroGasGlamsterdam              uint64 = 1
	TxDataNonZeroGasGlamsterdam           uint64 = 4
	TxAccessListAddressGasGlamsterdam     uint64 = 600
	TxAccessListStorageKeyGasGlamsterdam  uint64 = 475
	CallNewAccountGasGlamsterdam          uint64 = 6250
	CreateGasGlamsterdam                  uint64 = 8000
	Create2GasGlamsterdam                 uint64 = 8000
	SstoreClearsScheduleRefundGlamsterdam uint64 = 3375 // SstoreResetGasEIP2200 - ColdSloadCostEIP2929 + TxAccessListStorageKeyGasGlamsterdam

	// Amsterdam (Glamsterdam EL) scheduled-EIP constants.
	//
	// EIP-2780: resource-based intrinsic gas. The flat 21000 decomposes into
	// explicit primitives; a plain transfer still totals 12000+3000+6000=21000,
	// but self-transfers drop the recipient components and creations swap the
	// value/access parts for CREATE_ACCESS.
	TxBaseCostEIP2780     uint64 = 12000 // ECDSA recovery + sender access/write + inclusion
	TxColdAccountEIP2780  uint64 = 3000  // recipient account touch (== ColdAccountAccessEIP8038)
	TxPQSignatureGas      uint64 = 62520 // type 0x05: 40 for each of the 897+666 bytes of key and signature, intrinsic and floor
	TxValueCostEIP2780    uint64 = 6000  // recipient balance write + transfer log
	TxAuthBaseCostEIP2780 uint64 = 7816  // per EIP-7702 authorization, intrinsic part
	CreateAccessEIP8038   uint64 = 12000 // ACCOUNT_WRITE + COLD_ACCOUNT_ACCESS, charged on creation
	// EIP-8038: state-access repricing.
	ColdAccountAccessEIP8038         uint64 = 3000  // up from 2600 (EIP-2929)
	AccountWriteEIP8038              uint64 = 9000  // explicit account-write surcharge
	StorageWriteEIP8038              uint64 = 10000 // explicit storage-write surcharge
	StorageClearRefundEIP8038        uint64 = 11616 // up from 4800
	TxAccessListAddressGasEIP8038    uint64 = 2900  // up from 2400
	TxAccessListStorageKeyGasEIP8038 uint64 = 2000  // up from 1900
	// EIP-7976: calldata floor cost increase (EIP-7623 floor 10 -> 16 per token).
	TotalCostFloorPerTokenEIP7976 uint64 = 16
	// EIP-7981: access-list data surcharge, 64 gas per byte of access-list data
	// (matches the 7976 floor rate; 20B address -> 1280, 32B key -> 2048).
	AccessListBytesSurchargeEIP7981 uint64 = 64
	AccessListAddressBytes          uint64 = 20
	AccessListStorageKeyBytes       uint64 = 32
	// EIP-8037: state-creation gas. Every byte of newly created state costs
	// CPSB gas, drawn first from the frame's state-gas reservoir and then from
	// its execution gas (internal/vm/state_gas.go).
	CostPerStateByteEIP8037 uint64 = 1530
	StateBytesPerNewAccount uint64 = 120 // -> 183600 gas per fresh account
	StateBytesPerStorageSet uint64 = 64  // -> 97920 gas per fresh slot
	StateBytesPerAuthBase   uint64 = 23  // EIP-7702 delegation designator bytes
	// EIP-8037: TX_MAX_TOTAL_GAS_LIMIT, the cap on a transaction's whole gas
	// limit (execution budget plus state-gas reservoir).
	MaxTxTotalGasEIP8037 uint64 = 1<<32 - 1
	// EIP-8037: SYSTEM_MAX_SSTORES_PER_CALL, the new storage slots a system
	// call's state-gas reservoir is sized for.
	SystemMaxSStoresPerCallEIP8037 uint64 = 16
	// EIP-7954: contract size limit increase.
	MaxCodeSizeEIP7954     = 65536  // 64 KiB deployed-code cap (was 24576)
	MaxInitCodeSizeEIP7954 = 131072 // 128 KiB initcode cap (was 49152)

	// These have been changed during the course of the chain
	CallGasFrontier              uint64 = 40  // Once per CALL operation & message call transaction.
	CallGasEIP150                uint64 = 700 // Static portion of gas for CALL-derivatives after EIP 150 (Tangerine)
	BalanceGasFrontier           uint64 = 20  // The cost of a BALANCE operation
	BalanceGasEIP150             uint64 = 400 // The cost of a BALANCE operation after Tangerine
	BalanceGasEIP1884            uint64 = 700 // The cost of a BALANCE operation after EIP 1884 (part of Istanbul)
	ExtcodeSizeGasFrontier       uint64 = 20  // Cost of EXTCODESIZE before EIP 150 (Tangerine)
	ExtcodeSizeGasEIP150         uint64 = 700 // Cost of EXTCODESIZE after EIP 150 (Tangerine)
	SloadGasFrontier             uint64 = 50
	SloadGasEIP150               uint64 = 200
	SloadGasEIP1884              uint64 = 800  // Cost of SLOAD after EIP 1884 (part of Istanbul)
	SloadGasEIP2200              uint64 = 800  // Cost of SLOAD after EIP 2200 (part of Istanbul)
	ExtcodeHashGasConstantinople uint64 = 400  // Cost of EXTCODEHASH (introduced in Constantinople)
	ExtcodeHashGasEIP1884        uint64 = 700  // Cost of EXTCODEHASH after EIP 1884 (part in Istanbul)
	SelfdestructGasEIP150        uint64 = 5000 // Cost of SELFDESTRUCT post EIP 150 (Tangerine)

	// EXP has a dynamic portion depending on the size of the exponent
	ExpByteFrontier uint64 = 10 // was set to 10 in Frontier
	ExpByteEIP160   uint64 = 50 // was raised to 50 during EIP 160 (Spurious Dragon)

	// Extcodecopy has a dynamic AND a static cost. This represents only the
	// static portion of the gas. It was changed during EIP 150 (Tangerine)
	ExtcodeCopyBaseFrontier uint64 = 20
	ExtcodeCopyBaseEIP150   uint64 = 700

	// CreateBySelfdestructGas is used when the refunded account is one that does
	// not exist. This logic is similar to call.
	// Introduced in Tangerine Whistle (Eip 150)
	CreateBySelfdestructGas uint64 = 25000

	BaseFeeChangeDenominator          = 8          // Bounds the amount the base fee can change between blocks.
	BaseFeeChangeDenominatorPostDelhi = 16         // Bounds the amount the base fee can change between blocks post delhi hard fork for polygon networks.
	ElasticityMultiplier              = 2          // Bounds the maximum gas limit an EIP-1559 block may have.
	InitialBaseFee                    = 1000000000 // Initial base fee for EIP-1559 blocks.

	MaxCodeSize     = 24576           // Maximum bytecode to permit for a contract
	MaxInitCodeSize = 2 * MaxCodeSize // Maximum initcode to permit in a creation transaction and create instructions

	// Precompiled contract gas prices

	TendermintHeaderValidateGas uint64 = 3000 // Gas for validate tendermiint consensus state
	IAVLMerkleProofValidateGas  uint64 = 3000 // Gas for validate merkle proof

	EcrecoverGas        uint64 = 3000 // Elliptic curve sender recovery gas price
	Sha256BaseGas       uint64 = 60   // Base price for a SHA256 operation
	Sha256PerWordGas    uint64 = 12   // Per-word price for a SHA256 operation
	Ripemd160BaseGas    uint64 = 600  // Base price for a RIPEMD160 operation
	Ripemd160PerWordGas uint64 = 120  // Per-word price for a RIPEMD160 operation
	IdentityBaseGas     uint64 = 15   // Base price for a data copy operation
	IdentityPerWordGas  uint64 = 3    // Per-work price for a data copy operation

	Bn256AddGasByzantium             uint64 = 500    // Byzantium gas needed for an elliptic curve addition
	Bn256AddGasIstanbul              uint64 = 150    // Gas needed for an elliptic curve addition
	Bn256ScalarMulGasByzantium       uint64 = 40000  // Byzantium gas needed for an elliptic curve scalar multiplication
	Bn256ScalarMulGasIstanbul        uint64 = 6000   // Gas needed for an elliptic curve scalar multiplication
	Bn256PairingBaseGasByzantium     uint64 = 100000 // Byzantium base price for an elliptic curve pairing check
	Bn256PairingBaseGasIstanbul      uint64 = 45000  // Base price for an elliptic curve pairing check
	Bn256PairingPerPointGasByzantium uint64 = 80000  // Byzantium per-point price for an elliptic curve pairing check
	Bn256PairingPerPointGasIstanbul  uint64 = 34000  // Per-point price for an elliptic curve pairing check

	// BLS12-381 gas costs (EIP-2537 Pectra)
	// These values are cross-checked against the local execution-spec-tests
	// reference at tests/prague/eip2537_bls_12_381_precompiles/spec.py.
	Bls12381G1AddGas          uint64 = 375   // BLS12_G1ADD: G1 point addition
	Bls12381G1MulGas          uint64 = 12000 // BLS12_G1MUL: G1 scalar multiplication
	Bls12381G2AddGas          uint64 = 600   // BLS12_G2ADD: G2 point addition
	Bls12381G2MulGas          uint64 = 22500 // BLS12_G2MUL: G2 scalar multiplication
	Bls12381PairingBaseGas    uint64 = 37700 // BLS12_PAIRING: base gas
	Bls12381PairingPerPairGas uint64 = 32600 // BLS12_PAIRING: per-pair gas
	Bls12381MapG1Gas          uint64 = 5500  // BLS12_MAP_FP_TO_G1: map field element to G1
	Bls12381MapG2Gas          uint64 = 23800 // BLS12_MAP_FP2_TO_G2: map field element to G2

	// The Refund Quotient is the cap on how much of the used gas can be refunded. Before EIP-3529,
	// up to half the consumed gas could be refunded. Redefined as 1/5th in EIP-3529
	RefundQuotient        uint64 = 2
	RefundQuotientEIP3529 uint64 = 5

	// EIP-7702: Set EOA account code (Pectra)
	// https://eips.ethereum.org/EIPS/eip-7702
	TxAuthTupleGas uint64 = 12500 // Per auth tuple in authorization list

	// P256 verify precompile (EIP-7951)
	P256VerifyGas uint64 = 6900 // Gas cost for P256 signature verification

	// EIP-4844: Shard Blob Transactions (Cancun)
	// https://eips.ethereum.org/EIPS/eip-4844
	BlobTxBlobGasPerBlob               uint64 = 1 << 17                  // 131072 - Gas consumed per blob
	BlobTxMinBlobGasprice              uint64 = 1                        // Minimum blob gas price
	BlobTxBlobGaspriceUpdateFraction   uint64 = 3338477                  // Update fraction for blob gas price
	BlobTxTargetBlobGasPerBlock        uint64 = 3 * BlobTxBlobGasPerBlob // 393216 - Target blob gas per block
	MaxBlobGasPerBlock                 uint64 = 6 * BlobTxBlobGasPerBlob // 786432 - Maximum blob gas per block
	MaxBlobsPerBlock                   uint64 = 6                        // Maximum number of blobs per block
	BlobTxPointEvaluationPrecompileGas uint64 = 50000                    // Gas for point evaluation precompile
)

// Pectra gas costs - mutable for testing
var (
	// PerAuthBaseCost is the base gas cost per authorization tuple in EIP-7702
	PerAuthBaseCost uint64 = 12500

	// PerEmptyAccountCost is the gas cost for each newly created account in EIP-7702
	PerEmptyAccountCost uint64 = 25000
)

// Gas discount tables for BLS12-381 multi exponentiation operations.
// Index 0 is unused; callers clamp k to the last entry for k > 128.
var Bls12381G1MultiExpDiscountTable = [129]uint64{0, 1000, 949, 848, 797, 764, 750, 738, 728, 719, 712, 705, 698, 692, 687, 682, 677, 673, 669, 665, 661, 658, 654, 651, 648, 645, 642, 640, 637, 635, 632, 630, 627, 625, 623, 621, 619, 617, 615, 613, 611, 609, 608, 606, 604, 603, 601, 599, 598, 596, 595, 593, 592, 591, 589, 588, 586, 585, 584, 582, 581, 580, 579, 577, 576, 575, 574, 573, 572, 570, 569, 568, 567, 566, 565, 564, 563, 562, 561, 560, 559, 558, 557, 556, 555, 554, 553, 552, 551, 550, 549, 548, 547, 547, 546, 545, 544, 543, 542, 541, 540, 540, 539, 538, 537, 536, 536, 535, 534, 533, 532, 532, 531, 530, 529, 528, 528, 527, 526, 525, 525, 524, 523, 522, 522, 521, 520, 520, 519}
var Bls12381G2MultiExpDiscountTable = [129]uint64{0, 1000, 1000, 923, 884, 855, 832, 812, 796, 782, 770, 759, 749, 740, 732, 724, 717, 711, 704, 699, 693, 688, 683, 679, 674, 670, 666, 663, 659, 655, 652, 649, 646, 643, 640, 637, 634, 632, 629, 627, 624, 622, 620, 618, 615, 613, 611, 609, 607, 606, 604, 602, 600, 598, 597, 595, 593, 592, 590, 589, 587, 586, 584, 583, 582, 580, 579, 578, 576, 575, 574, 573, 571, 570, 569, 568, 567, 566, 565, 563, 562, 561, 560, 559, 558, 557, 556, 555, 554, 553, 552, 552, 551, 550, 549, 548, 547, 546, 545, 545, 544, 543, 542, 541, 541, 540, 539, 538, 537, 537, 536, 535, 535, 534, 533, 532, 532, 531, 530, 530, 529, 528, 528, 527, 526, 526, 525, 524, 524}

var (
	DifficultyBoundDivisor = big.NewInt(2048)       // The bound divisor of the difficulty, used in the update calculations.
	GenesisDifficulty      = uint256.NewInt(131072) // Difficulty of the Genesis block.
	MinimumDifficulty      = big.NewInt(131072)     // The minimum that the difficulty may ever be.
	DurationLimit          = big.NewInt(13)         // The decision boundary on the blocktime duration used to determine whether difficulty should go up or not.
)

// Content-Addressed Storage (CAS) precompile gas costs.
const (
	ContentStoreBaseGas    uint64 = 20000 // base gas for store operation
	ContentStorePerByteGas uint64 = 200   // per-byte gas for store
	ContentLoadBaseGas     uint64 = 5000  // base gas for load operation
	ContentLoadPerByteGas  uint64 = 50    // per-byte gas for load
	ContentExistsGas       uint64 = 2600  // gas for exists check (same as ColdSloadCost)
	ContentSizeGas         uint64 = 2600  // gas for size query
	ContentStoreMaxSize    int    = 24576 // 24KB max per entry (same as MaxCodeSize)
)

// AI Inference precompile (0x0301) gas costs.
const (
	AIInferenceBaseGas       uint64 = 10000 // base gas for inference request
	AIInferencePerByteGas    uint64 = 100   // per-byte gas for input data
	AIInferenceGetResultGas  uint64 = 2600  // gas for result query (same as ColdSloadCost)
	AIInferenceGetModelGas   uint64 = 2600  // gas for model info query
	AIInferenceListModelsGas uint64 = 5000  // gas for listing models
)

func ApplyBinanceSmartChainParams() {
	GasLimitBoundDivisor = 256
}
