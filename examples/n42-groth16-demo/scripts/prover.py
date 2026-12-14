import json
import os
import re
import subprocess
import time

from eth_abi import encode, decode
from contracts import BUILD, ROOT, checksum, parameters, sha

HOST = ROOT/"target/release/compute-host"
SERVER = BUILD/"prover/release/r0vm"
RZ = BUILD/"rz"
PARAMS = RZ/"extensions/v0.2.0-risc0-groth16"
FIELDS = ["uint256","address","bytes32","uint256","bytes32","uint32"]
EXPECTED = parameters()


def check(info):
    for key,value in EXPECTED.items():
        if info[key] != value:
            raise ValueError("unexpected "+key)


def parts(result, prefix, image):
    check(result)
    assert result["image"] == image
    j = bytes.fromhex(result["journal"])
    s = bytes.fromhex(result["seal"])
    assert len(j)==224 and j[:192]==prefix and sha(j).hex()==result["journal_digest"]
    assert len(s)==260 and s[:4].hex()=="e71e6620"
    assert encode(FIELDS+["bytes32"], decode(FIELDS+["bytes32"],j))==j
    return j, s


def invoke(args, **kw):
    return json.loads(subprocess.check_output([HOST,*args],timeout=90,**kw))


def info(tmp):
    elf = tmp/"sha-chain.elf"
    meta = invoke(["info",elf])
    check(meta)
    meta["elf_sha256"] = checksum(elf)
    return meta


def prove(tmp, tag, prefix, meta):
    path = tmp/(tag+".receipt")
    trace = tmp/(tag+".opens")
    log = tmp/(tag+".log")
    env = dict(os.environ,RISC0_HOME=str(RZ),RISC0_PROVER="ipc",RISC0_SERVER_PATH=str(SERVER),
               RUST_LOG="info",TMPDIR=str(tmp))
    cmd = [HOST,"prove",prefix.hex(),path,meta["image"]]
    # Only trace the small preliminary proof. Timed samples run without ptrace.
    if tag=="smoke":
        cmd = ["strace","-f","-qq","-s","320","-e","trace=execve,openat","-o",trace,*cmd]
    with log.open("wb") as err:
        out = subprocess.check_output(cmd,stderr=err,env=env,timeout=600)
        # r0vm inherits stdout. Only the final host record is a JSON document.
        messages, _, record = out.rstrip().rpartition(b"\n")
        err.write(messages)
    result = json.loads(record)
    j,s = parts(result,prefix,meta["image"])
    assert path.stat().st_size == result["receipt_bytes"]
    replay = invoke(["verify",prefix.hex(),path,meta["image"]])
    assert parts(replay,prefix,meta["image"]) == (j,s)
    if tag=="smoke":
        lines = trace.read_text().splitlines()
        observed = {}
        for label,key in [("ipc",'execve("'+str(SERVER)+'"'), ("gpu","/dev/nvidia0"),
                          ("graph",str(PARAMS/"stark_verify_graph.bin")),
                          ("zkey",str(PARAMS/"stark_verify_final.zkey"))]:
            row = next((l for l in lines if key in l and " = -1" not in l and (label!="ipc" or "--port" in l)), None)
            assert row, ("missing proof trace",key)
            observed[label] = row[:200] if label!="ipc" else row.split("], ")[0]+"])"
        observed["params_opened"] = sorted(p.name for p in PARAMS.iterdir()
                                           if any(str(p) in line and " = -1" not in line for line in lines))
        observed["shrink_wrap"] = next((l[-180:] for l in log.read_text(errors="replace").splitlines()
                                        if "shrink_wrap:" in l),None)
        assert len(observed["params_opened"]) == 4
        observed["shrink_wrap"] = re.sub(r"\x1b\[[0-9;]*m", "", observed["shrink_wrap"] or "")
        assert "risc0_groth16::prove::cuda" in observed["shrink_wrap"]
        assert len({observed[k].split()[0] for k in ("ipc","gpu","graph","zkey")})==1
        result["observed"] = observed
    result["receipt_sha256"] = checksum(path)
    result["offline_ms"] = replay["verify_ms"]
    result["check"] = "PASS"
    print("proof",tag,result["cycles"],result["segments"],round(result["prove_ms"],2),
          round(result["verify_ms"],2),result["receipt_bytes"], flush=True)
    return result


def preflight(tmp,meta):
    seed = sha(b"n42-preflight")
    prefix = encode(FIELDS,[1337,"0x"+"11"*20,sha(b"preflight"),1,seed,1])
    sample = prove(tmp,"smoke",prefix,meta)
    assert bytes.fromhex(sample["journal"])[-32:]==sha(seed)
    receipt = tmp/"smoke.receipt"
    tests = {}
    for label,changes,wrong in [("dev",{"RISC0_DEV_MODE":"1"},False),
                                ("mock",{"RISC0_MOCK_IMAGE_ID":"1"},False),
                                ("wrong_image",{},True)]:
        r = subprocess.run([HOST,"verify",prefix.hex(),receipt,"00"*32 if wrong else meta["image"]],
                           capture_output=True,timeout=30,env=dict(os.environ,**changes))
        assert r.returncode != 0 and (b"untrusted image" if wrong else b"forbidden setting") in r.stderr
        tests[label]="PASS"
    for k,v in [("version","3.0.5"),("parameters","8b38038c"+meta["parameters"][8:])]:
        try:
            check({**meta,k:v})
        except ValueError:
            tests["wrong_"+k]="PASS"
        else:
            raise AssertionError(k)
    return dict(observed=sample["observed"],checks=tests,prove_ms=sample["prove_ms"],
                verify_ms=sample["verify_ms"],cycles=sample["cycles"])


def reference(seed, rounds):
    begin = time.perf_counter_ns()
    value = seed
    for _ in range(rounds):
        value = sha(value)
    return value, (time.perf_counter_ns()-begin)/1e6


def check_report(data):
    # Only task A ships a receipt. Recompute all three public results and
    # reconcile the report with its transaction list independently.
    assert data["scope"] == "N42-Groth16-3.1.0"
    assert data["outcome"] == data["restart"] == data["rpc_log_consistency"] == "PASS"
    txs = data["transactions"]
    assert len(txs) == len({t["tx"] for t in txs}) == 44
    assert all(t["check"] == "PASS" and t["status"] in (0, 1) for t in txs)
    assert sum(t["status"] for t in txs) == data["success"] == 20
    assert data["reverted"] == 24
    assert len(data["tasks"]) == 3
    for i, task in enumerate(data["tasks"]):
        tag = "ABC"[i]
        assert (task["id"], task["tag"], task["rounds"]) == (i+1, tag, 100*10**i)
        seed = sha(("N42/sha-chain/"+tag).encode())
        assert task["seed"] == seed.hex()
        assert task["result"] == reference(seed, task["rounds"])[0].hex()
        gas = task["gas"]
        for action in ("create", "direct", "verify", "submit"):
            rows = [t for t in txs if t["name"] == action+"-"+tag]
            assert len(rows) == 1 and rows[0]["status"] == 1 and rows[0]["gas"] == gas[action]
        assert gas["business"] == gas["create"] + gas["submit"]


def offline(folder):
    data = json.loads((folder/"results.json").read_text())
    check_report(data)
    check(data["guest"])
    for task in data["tasks"]:
        file = folder/("task-"+str(task["id"])+".receipt")
        if not file.exists() and task["id"]!=1:
            continue
        assert checksum(file) == task["receipt_sha256"]
        prefix = encode(FIELDS,[data["chain"],data["app"],bytes.fromhex(data["deployment"]),
                                task["id"],bytes.fromhex(task["seed"]),task["rounds"]])
        image = data["guest"]["image"]
        res = invoke(["verify",prefix.hex(),file,image])
        j,s = parts(res,prefix,image)
        assert sha(s).hex() == task["seal_sha256"]
        if task["id"] == 1:
            assert j == (folder/"journal.bin").read_bytes() and s == (folder/"seal.bin").read_bytes()
        assert j[-32:] == reference(bytes.fromhex(task["seed"]),task["rounds"])[0]
        assert res["claim"]==task["claim"] and res["journal_digest"]==task["journal_digest"]
        print("PASS offline",task["id"],res["claim"],res["verify_ms"])
