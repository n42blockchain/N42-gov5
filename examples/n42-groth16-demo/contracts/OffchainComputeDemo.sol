// SPDX-License-Identifier: Apache-2.0
pragma solidity 0.8.28;

import {IRiscZeroVerifier, ReceiptClaimLib} from "risc0/IRiscZeroVerifier.sol";

interface IVerifierMetadata {
    function VERSION() external view returns (string memory);
    function SELECTOR() external view returns (bytes4);
}

contract OffchainComputeDemo {
    error BadVerifier();
    error BadConfig();
    error BadRounds();
    error BadJournal();
    error BadSeal();
    error WrongChain();
    error WrongApplication();
    error WrongDeployment();
    error MissingTask();
    error AlreadyDone();
    error InputMismatch();

    event TaskCreated(uint256 indexed id, address indexed creator, bytes32 seed, uint32 rounds);
    event TaskCompleted(uint256 indexed id, address indexed creator, bytes32 result);

    struct Task {
        address creator;
        uint32 rounds;
        bool done;
        bytes32 seed;
        bytes32 result;
    }

    struct Output {
        uint256 chain;
        address app;
        bytes32 deployment;
        uint256 id;
        bytes32 seed;
        uint32 rounds;
        bytes32 result;
    }

    IRiscZeroVerifier public immutable VERIFIER;
    bytes32 public immutable IMAGE_ID;
    bytes32 public immutable deploymentId;
    uint256 public taskCount;
    uint256 public completedCount;
    mapping(uint256 => Task) public tasks;

    constructor(address verifier, bytes32 codeHash, bytes32 image, bytes32 deployment) {
        if (verifier == address(0) || verifier.code.length == 0 || verifier.codehash != codeHash)
            revert BadVerifier();
        IVerifierMetadata meta = IVerifierMetadata(verifier);
        if (meta.SELECTOR() != 0xe71e6620 || keccak256(bytes(meta.VERSION())) != keccak256("3.1.0"))
            revert BadVerifier();
        if (image == 0 || deployment == 0) revert BadConfig();
        VERIFIER = IRiscZeroVerifier(verifier);
        IMAGE_ID = image;
        deploymentId = deployment;
    }

    function createTask(bytes32 seed, uint32 rounds) external returns (uint256 id) {
        _checkRounds(rounds);
        id = ++taskCount;
        tasks[id] = Task(msg.sender, rounds, false, seed, 0);
        emit TaskCreated(id, msg.sender, seed, rounds);
    }

    function submitProof(bytes calldata journal, bytes calldata seal) external {
        if (journal.length != 224) revert BadJournal();
        if (seal.length != 260) revert BadSeal();
        if (uint256(bytes32(journal[32:64])) >> 160 != 0 ||
            uint256(bytes32(journal[160:192])) >> 32 != 0) revert BadJournal();
        Output memory o = abi.decode(journal, (Output));
        _checkRounds(o.rounds);
        VERIFIER.verify(seal, IMAGE_ID, sha256(journal));
        if (o.chain != block.chainid) revert WrongChain();
        if (o.app != address(this)) revert WrongApplication();
        if (o.deployment != deploymentId) revert WrongDeployment();
        Task storage t = tasks[o.id];
        if (t.creator == address(0)) revert MissingTask();
        if (t.done) revert AlreadyDone();
        if (t.seed != o.seed || t.rounds != o.rounds) revert InputMismatch();
        t.done = true;
        t.result = o.result;
        ++completedCount;
        emit TaskCompleted(o.id, t.creator, o.result);
    }

    // Diagnostic view for comparing the exact ABI and claim with the prover.
    function inspect(uint256 id, bytes32 result) external view returns (bytes memory journal, bytes32 claim) {
        Task storage t = tasks[id];
        if (t.creator == address(0)) revert MissingTask();
        journal = abi.encode(block.chainid, address(this), deploymentId, id, t.seed, t.rounds, result);
        claim = ReceiptClaimLib.digest(ReceiptClaimLib.ok(IMAGE_ID, sha256(journal)));
    }

    function computeDirect(bytes32 seed, uint32 rounds) external pure returns (bytes32) {
        _checkRounds(rounds);
        for (uint256 i; i < rounds; ++i) seed = sha256(abi.encode(seed));
        return seed;
    }

    function _checkRounds(uint32 rounds) private pure {
        if (rounds == 0 || rounds > 10000) revert BadRounds();
    }
}
