from hashlib import sha256
from pathlib import Path
import json
import re
import subprocess

ROOT = Path(__file__).resolve().parents[1]
N42_ROOT = ROOT.parents[1]
BUILD = ROOT / ".build"
SOLC = Path.home() / ".local/share/svm/0.8.28/solc-0.8.28"
VERIFIER = "RiscZeroGroth16Verifier"
APP = "OffchainComputeDemo"


def sha(data):
    return sha256(data).digest()


def checksum(p):
    from hashlib import file_digest
    with open(p, 'rb') as f:
        return file_digest(f, 'sha256').hexdigest()


def word(x):
    return x.to_bytes(32, "big")


def parameters():
    src = BUILD / "risc0-ethereum/contracts/src/groth16"
    vk = (src / "Groth16Verifier.sol").read_text()
    c = {k: word(int(v)) for k, v in re.findall(r"uint256\s+constant\s+(\w+)\s*=\s*(\d+);", vk)}
    root, bn = [bytes.fromhex(x) for x in re.findall(r'hex"(\w{64})"', (src/"ControlID.sol").read_text())]

    def tagged(tag, *children):
        return sha(sha(tag.encode()) + b''.join(children) + len(children).to_bytes(2, 'little'))

    def pair(name, suffixes):
        return sha(b''.join(c[name + s] for s in suffixes))

    ic = bytes(32)
    for i in reversed(range(6)):
        ic = tagged("risc0_groth16.VerifyingKey.IC", pair(f"IC{i}", "xy"), ic)
    g2 = [pair(g, ["x1", "x2", "y1", "y2"]) for g in ["beta", "gamma", "delta"]]
    vk_digest = tagged("risc0_groth16.VerifyingKey", pair("alpha", "xy"), *g2, ic)
    digest = tagged("risc0.Groth16ReceiptVerifierParameters", root, bn[::-1], vk_digest)
    assert digest[:4].hex() == "e71e6620", digest.hex()
    return dict(vk=vk_digest.hex(), control_root=root.hex(), bn254_rust=bn[::-1].hex(),
                parameters=digest.hex(), version="3.1.0")


def compile_contracts():
    src = BUILD / "risc0-ethereum/contracts/src"
    files = {"risc0/"+f+".sol":src/(f+".sol") for f in [
        "groth16/ControlID", "groth16/Groth16Verifier", "groth16/RiscZeroGroth16Verifier",
        "Util", "StructHash", "IRiscZeroVerifier", "IRiscZeroSelectable"]}
    files["openzeppelin/contracts/utils/math/SafeCast.sol"] = BUILD/"oz/contracts/utils/math/SafeCast.sol"
    files["OffchainComputeDemo.sol"] = ROOT/"contracts/OffchainComputeDemo.sol"
    spec = dict(language="Solidity", sources={k:dict(content=p.read_text()) for k,p in files.items()},
                settings=dict(optimizer=dict(enabled=True, runs=200), evmVersion="paris",
                              outputSelection={"*":{"":["ast"],"*":["abi","evm.bytecode.object",
                                               "evm.deployedBytecode.object","evm.deployedBytecode.immutableReferences"]}}))
    raw = subprocess.check_output([SOLC,"--standard-json"], input=json.dumps(spec).encode())
    out = json.loads(raw)
    errors = [x["formattedMessage"] for x in out.get("errors",[]) if x["severity"]=="error"]
    if errors:
        raise ValueError(errors)
    ids = {str(d["id"]):d["name"] for s in out["sources"].values() for n in s["ast"]["nodes"]
           for d in n.get("nodes",[]) if d.get("mutability")=="immutable"}
    contracts = {}
    for f,items in out["contracts"].items():
        for name,obj in items.items():
            if name not in (VERIFIER,APP):
                continue
            runtime = obj["evm"]["deployedBytecode"]
            contracts[name] = dict(init=obj["evm"]["bytecode"]["object"], runtime=runtime["object"],
                                   immutable={ids[k]:v for k,v in runtime["immutableReferences"].items()})
    return contracts, {k:checksum(p) for k,p in files.items()}


def match_runtime(obj, values, live):
    expected = bytearray.fromhex(obj["runtime"])
    assert set(values) == set(obj["immutable"]), obj["immutable"]
    for k,refs in obj["immutable"].items():
        for ref in refs:
            i = ref["start"]
            assert len(values[k]) == ref["length"] == 32
            expected[i:i+32] = values[k]
    assert bytes(expected) == live and len(live) > 0, "runtime mismatch"


if __name__ == "__main__":
    print(parameters())
    for k,v in compile_contracts()[0].items():
        print(k, len(v["init"])//2, len(v["runtime"])//2, list(v["immutable"]))
