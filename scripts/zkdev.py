#!/usr/bin/env python3
"""One local A / prover / strict B / serial C experiment. Requires prebuilt binaries."""
import base64
import copy
import hashlib
import http.server
import json
import os
from pathlib import Path
import re
import socket
import subprocess as sp
import tempfile
import threading
import time
import urllib.error
import urllib.request

G = Path(__file__).resolve().parents[1]
Z = G.parent / "N42-zeth/target/release"
BIN = G / "build/bin/n42-zkdev"
VERIFY = Z / "n42-verify"
PROBE = """// SPDX-License-Identifier: MIT
pragma solidity 0.8.19;
contract StorageProbe {
    uint256 public value;
    event Changed(uint256 value);
    function set(uint256 x) external { value=x; emit Changed(x); }
    function increment() external { value+=1; emit Changed(value); }
    function fail() external { value=99; emit Changed(99); revert("rollback"); }
}
"""
EOA = "0x" + "00" * 18 + "1234"
ENV = dict(os.environ, N42_MPT_HISTORY_PROOFS="1", RISC0_PROVER="ipc",
           RISC0_SERVER_PATH=str(G.parent / "risc0/target/release/r0vm"),
           RISC0_PIPELINED_PREFLIGHT="1", RISC0_FRI_BATCH_OPEN="1", RUST_LOG="info")
ENV.pop("RISC0_DEV_MODE", None)
ENV.pop("RISC0_MOCK_IMAGE_ID", None)
processes = {}
urls = {}
requests_b = []
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def encode(value):
    return json.dumps(value, separators=(",", ":")).encode()


def sha(data):
    return hashlib.sha256(data).hexdigest()


def b64(data):
    return base64.b64encode(data).decode()


def port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def post(node, path, value):
    raw = value if isinstance(value, bytes) else encode(value)
    req = urllib.request.Request(urls[node] + "/" + path, raw, {"Content-Type": "application/json"})
    with opener.open(req, timeout=40) as resp:
        return json.load(resp)


def rpc(node, method, *params):
    r = post(node, "", dict(jsonrpc="2.0", id=1, method="eth_" + method, params=params))
    assert "result" in r, r
    return r["result"]


def head(node):
    return post(node, "head", {})


def stop(name):
    p = processes.pop(name, None)
    if p and p.poll() is None:
        p.terminate()
        try:
            p.wait(timeout=10)
        except sp.TimeoutExpired:
            p.kill()
            p.wait()


def start(name, role, alloc="", db=None):
    num = port()
    urls[name] = f"http://127.0.0.1:{num}"
    args = [BIN, "--ethdev", "--role", role, "--port", str(num),
            "--data.dir", tmp / (db or name), "--alloc", alloc, "--verifier", VERIFY]
    with open(tmp / (name + ".log"), "ab") as log:
        p = processes[name] = sp.Popen(args, env=ENV, stdout=log, stderr=log)
    for _ in range(150):
        if p.poll() is not None:
            break
        try:
            return head(name)
        except OSError:
            time.sleep(.05)
    raise RuntimeError((tmp / (name + ".log")).read_text()[-900:])


class Upstream(http.server.BaseHTTPRequestHandler):
    """Only B can supply the pre-state proofs. Candidate and post-state come from A."""
    parent = None

    def log_message(self, *args):
        pass

    def do_POST(self):
        req = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        method = req["method"]
        params = req.get("params", [])
        node = "A"
        if method == "eth_getProof" and self.parent:
            ref = params[-1]
            h = ref.get("blockHash", ref.get("blockNumber")) if isinstance(ref, dict) else ref
            if h in self.parent:
                node = "B"
                requests_b.append(params)
        reply = encode(post(node, "", req))
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(reply)))
        self.end_headers()
        self.wfile.write(reply)


def proxy(server):
    num = port()
    urls["P"] = f"http://127.0.0.1:{num}"
    with open(tmp / "proxy.log", "wb") as log:
        processes["P"] = sp.Popen([Z / "zeth-rpc-proxy", "--rpc-url",
                                   f"http://127.0.0.1:{server.server_port}",
                                   "--bind-address", f"127.0.0.1:{num}",
                                   "--preimage-cache-nibbles", "3"], env=ENV, stdout=log, stderr=log)
    for _ in range(100):
        try:
            assert int(rpc("P", "chainId"), 16) == 1337
            return
        except OSError:
            time.sleep(.1)
    raise RuntimeError("proxy not ready")


def prove(n, kind):
    path = tmp / f"r{n}-{kind}"
    cmd = [Z / "cli", "--eth-rpc-url", urls["P"], "--block", str(n), "--cache-dir",
           tmp / "cache", "prove", "--segment-po2", "20", "--receipt-kind", kind, "--receipt-out", path]
    if kind=="succinct":
        cmd.append("--split-compression")
    run = sp.run(cmd, env=ENV, stdout=sp.PIPE, stderr=sp.STDOUT, text=True, timeout=240)
    if run.returncode:
        raise RuntimeError(run.stdout[-1300:] + (tmp / "proxy.log").read_text()[-760:])
    raw = path.read_bytes()
    if kind=="succinct":
        print("SPLIT", n, *re.search(r"composite_us=(\d+) compress_us=(\d+) composite_bytes=(\d+)", run.stdout).groups())
    metrics = re.findall(r"[1234]\. [^:\n]+:\s+([0-9.]+)s", run.stdout)
    print("PROVE", n, kind, len(raw), sha(raw), metrics[-4:])
    return raw


def inspect(name, n, funded, contract):
    h = head(name)
    assert h["number"] == n, h
    b = rpc(name, "getBlockByNumber", hex(n), True)
    assert h["actual"] == h["historical"] == h["root"] == b["stateRoot"]
    assert h["bloom"] == b["logsBloom"]
    accounts = []
    for address in filter(None, [funded, EOA, contract]):
        accounts.append([rpc(name, method, address, "latest")
                         for method in ("getBalance", "getTransactionCount", "getCode")])
    receipts = []
    for t in b["transactions"]:
        rc = rpc(name, "getTransactionReceipt", t["hash"])
        assert rc and rc["blockHash"] == h["hash"] and rc["transactionHash"] == t["hash"]
        receipts.append(rc)
    logs = rpc(name, "getLogs", {"fromBlock": hex(n), "toBlock": hex(n)})
    assert len(logs or []) == sum(len(r["logs"] or []) for r in receipts)
    slot = proof = None
    if contract:
        slot = rpc(name, "getStorageAt", contract, "0x0", "latest")
        proof = rpc(name, "getProof", contract, ["0x0"], hex(n))
        assert int(proof["storageProof"][0]["value"], 16) == int(slot[2:] or "0", 16)
    return h, b, accounts, receipts, logs, slot, proof


def compare(n, funded, contract):
    a = inspect("A", n, funded, contract)
    for name in ("C", "B"):
        other = inspect(name, n, funded, contract)
        for k, (x, y) in enumerate(zip(a, other)):
            assert x == y, (name, n, k, str(x)[:500], str(y)[:500])
    h, b, accounts, receipts, logs, slot, _ = a
    if n >= 2:
        assert len(accounts[-1][2]) == 2 + 473 * 2
        assert int(slot[2:] or "0", 16) == [0, 1, 2, 2, 2, 2, 0][n-2]
    print("NATIVE", n, h["tx"], h["receipts"], h["difficulty"], h["parent"], h["bloom"] if n==3 else "")
    print("MATCH", n, h["hash"], b["hash"], h["root"], b["transactionsRoot"], b["receiptsRoot"],
          b["gasUsed"], b["baseFeePerGas"], accounts[0][:2], slot, [r["status"] for r in receipts], len(logs or []))
    return a


def reject(node, path, data, label, check_state, reason=""):
    before = check_state()
    try:
        post(node, path, data)
    except urllib.error.HTTPError as exc:
        msg = exc.read().decode().strip()
        assert exc.code in (400, 413) and reason in msg, (label, msg)
        assert check_state() == before, label
        print("REJECT", label, msg[:96])
        return
    raise AssertionError(label + " unexpectedly accepted")


def negative(saved, funded, contract):
    start("N", "strict", funded)
    b, original = saved[0]
    a = copy.deepcopy(original)
    rc = base64.b64decode(a["Receipt"])

    def snapshot():
        info = head("N")
        n = info["number"]
        assert info["actual"] == info["historical"] == info["root"]
        if n < 3:
            tx = rpc("A", "getBlockByNumber", hex(n+1), True)["transactions"][0]["hash"]
            assert rpc("N", "getTransactionReceipt", tx) is None
            assert rpc("N", "getBlockByNumber", hex(n+1), False) is None
        return (info, rpc("N", "getTransactionCount", funded, "latest"),
                rpc("N", "getBalance", funded, "latest"), rpc("N", "getCode", contract, "latest"),
                rpc("N", "getProof", funded, [], hex(n)))

    def bad(payload, why, reason="", path="proof"):
        reject("N", path, payload, why, snapshot, reason)

    bad(dict(b, Rules="v2"), "wrong rules", path="block")
    bad(dict(b, Genesis=b["Hash"]), "wrong genesis", path="block")
    bad(dict(b, Hash=b["Genesis"]), "wrong native hash", path="block")
    bad(dict(b, Number=3), "wrong height", path="block")
    bad(dict(b, Transactions=["AAAA"]), "invalid transaction", path="block")
    bad(dict(a, Rules="v0"), "unknown package")
    bad(encode(a) + b" ", "noncanonical JSON")
    bad(encode(a).replace(b'{"Rules"', b'{"Number":1,"Rules"', 1), "duplicate key")
    bad(dict(a, Receipt=b64(bytes((8 << 20)+1))), "oversize receipt")
    bad(b"x" * ((13 << 20)+1), "oversize request")
    assert post("N", "block", dict(b, Transactions=b["Transactions"][::-1]))["status"] == "waiting"
    bad(a, "reordered body", "transaction order")
    assert post("N", "block", b)["status"] == "waiting"
    for label, raw in (("invalid type", b"\xff"*64), ("truncated", rc[:-1]),
                       ("seal mutation", rc[:128]+bytes([rc[128] ^ 1])+rc[129:])):
        bad(dict(a, Receipt=b64(raw)), label, "verification failed")
    d = a["Diff"]
    bad(dict(a, Diff=d[::-1]), "unsorted")
    bad(dict(a, Diff=d+d[-1:]), "duplicate address")
    bad(dict(a, Diff=d[:1]), "omitted account")
    bad(dict(a, Diff=[dict(d[0], Nonce=52)]+d[1:]), "unauthorized nonce")
    extra = dict(d[0], Address="0x"+"ff"*20)
    bad(dict(a, Diff=d+[extra]), "extra account")
    bad(dict(a, Results=[dict(a["Results"][0], Status=0), a["Results"][1]]), "receipt mutation")
    assert post("N", "proof", a)["status"] == "committed"
    b, a = saved[1]
    assert post("N", "block", b)["status"] == "waiting"
    changed = copy.deepcopy(a)
    next(x for x in changed["Diff"] if x["Code"])["Code"] = "AQ=="
    bad(changed, "bytecode", "code hash")
    assert post("N", "proof", a)["status"] == "committed"
    b, a = saved[2]
    assert post("N", "block", b)["status"] == "waiting"
    changed = copy.deepcopy(a)
    next(x for x in changed["Diff"] if x["Slots"])["Slots"][0]["Value"] = "0x"+"00"*31+"02"
    bad(changed, "slot mutation", "state root")
    changed = copy.deepcopy(a)
    next(x for x in changed["Diff"] if x["Slots"])["Slots"] *= 2
    bad(changed, "duplicate slot", "slot order")

    for blk, payload in saved[2:6]:
        post("N", "block", blk)
        assert post("N", "proof", payload)["status"] == "committed"
    # Equal state, no tx, no receipts, valid proof of a different block.
    other = dict(saved[5][1], Hash=saved[6][0]["Hash"], Number=7)
    post("N", "block", saved[6][0])
    bad(other, "another genuine empty block", "journal mismatch")
    old = snapshot()
    stop("N")
    start("N", "strict", funded)
    assert snapshot() == old
    post("N", "proof", saved[6][1])
    assert post("N", "block", saved[6][0])["status"] == "committed"
    stop("N")
    print("PASS negative and retry")


def repeated(saved, funded):
    for trial in range(3):
        start("X", "strict", funded, "x"+str(trial))
        start("Y", "control", funded, "y"+str(trial))
        for n, (b, a) in enumerate(saved[:3], 1):
            assert head("X") == head("Y")
            evm = post("Y", "block", b)
            post("X", "block", b)
            proof = post("X", "proof", a)
            assert proof["status"] == "committed" and not any(proof["audit"].values())
            assert head("X") == head("Y")
            print("REPEAT_US", trial, n, evm["audit"]["ExecutionUS"], evm["us"],
                  proof["verify_us"], proof["total_us"])
        stop("X")
        stop("Y")



def experiment():
    if not __debug__:
        raise RuntimeError("assertions required")
    source = tmp / "Probe.sol"
    source.write_text(PROBE)
    compiled = sp.check_output(["solc", "--evm-version", "paris", "--metadata-hash", "none",
                                "--optimize", "--bin", source], text=True)
    init = bytes.fromhex(compiled.strip().splitlines()[-1])
    assert sha(init) == "0f0b952b97525b85ddfed7374400df51df529b3254e3b32b57826f6cc53533c7"
    genesis = start("A", "producer")
    proxy(upstream)
    funded = genesis["alloc"]
    assert start("C", "control", funded) == genesis
    assert start("B", "strict", funded) == genesis
    print("GENESIS", {k:v for k,v in genesis.items() if k!="bloom"}, rpc("A", "getBlockByNumber", "0x0", False)["hash"])
    contract = None
    saved = []
    before = 10**27
    for n in range(1, 9):
        if n == 4:
            old = inspect("B", 3, funded, contract)
            stop("B")
            start("B", "strict", funded)
            assert old == inspect("B", 3, funded, contract)
            print("RESTART", n-1, old[5])
        parent = rpc("B", "getBlockByNumber", hex(n-1), False)
        Upstream.parent = (parent["hash"], hex(n-1))
        calls = []
        if n == 1:
            calls = [{"To": EOA, "Value": 12345}, {"To": EOA, "Value": 6789}]
        elif n == 2:
            calls = [{"Data": b64(init)}]
        elif n in (3, 4, 5, 8):
            code = {3: "60fe47b1" + format(1, "064x"), 4: "d09de08a",
                    5: "a9cc4718", 8: "60fe47b1" + "00"*32}[n]
            calls = [{"To": contract, "Data": b64(bytes.fromhex(code))}]
        delivery = post("A", "mine", calls)
        t0 = time.perf_counter()
        blk, a = delivery["Block"], delivery["Proof"]
        if n == 2:
            contract = next(x["Address"] for x in a["Diff"] if x["Code"])
            print("CONTRACT", contract)
        c = post("C", "block", blk)
        assert c["hash"] == blk["Hash"] and c["audit"]["Transactions"] == len(calls)
        assert head("B")["number"] == n-1
        requests_b.clear()
        proof_first = n in (2, 4, 6)
        first, last = ("proof", "block") if proof_first else ("block", "proof")
        if not proof_first:
            started = time.perf_counter()
            waiting = post("B", first, blk)
            first_ms = (time.perf_counter()-started)*1000
            assert waiting["status"] == "waiting" and not any(waiting["audit"].values())
        raw = prove(n, "succinct")
        if n == 4:
            print("PARENT_WITNESS", requests_b)
            assert any(p[0].lower() == contract and p[1] for p in requests_b)
        a["Receipt"] = b64(raw)
        if proof_first:
            started = time.perf_counter()
            waiting = post("B", first, a)
            first_ms = (time.perf_counter()-started)*1000
            assert waiting["status"] == "waiting" and not any(waiting["audit"].values())
        assert waiting["received"] == sha(encode(a if proof_first else blk))
        ts = time.perf_counter()
        result = post("B", last, blk if proof_first else a)
        end = time.perf_counter()
        print("TRANSPORT", n, first, round(first_ms,3), round((end-ts)*1000-result["total_us"]/1000,3))
        assert result["received"] == sha(encode(blk if proof_first else a))
        assert result["status"] == "committed" and not any(result["audit"].values())
        assert post("B", "proof", a)["status"] == "known"
        saved.append((blk, a))
        print("CHECKPOINT", n, next(line for line in reversed((tmp/"B.log").read_text().splitlines())
                                    if "historical_mpt_rebuild" in line and f" block={n} " in line))
        if n == 3:
            print("REPRESENTATIVE", sha(encode(blk)), sha(encode(a)), a["Diff"], a["Results"])
        print("IMPORT", n, len(encode(blk)), len(encode(a["Diff"])), len(encode(a["Results"])),
              len(encode(a)), round((end-t0)*1000, 2), round((end-ts)*1000, 2), c, result)

        h, b, accounts, receipts, logs, slot, _ = compare(n, funded, contract)
        assert result["journal"] == b["hash"]
        # The miner is the funded sender. Net fee is the burned base fee.
        after = int(accounts[0][0], 16)
        assert before - after == int(b["baseFeePerGas"], 16) * int(b["gasUsed"], 16) + sum(c.get("Value", 0) for c in calls)
        before = after
        assert all(r["status"] == ("0x0" if n == 5 else "0x1") for r in receipts)
        if n == 5:
            assert not logs and len(a["Diff"]) == 1 and int(accounts[0][1], 16) == 6
    print("PASS continuous imports")
    old_value = rpc("B", "getProof", contract, ["0x0"], "0x3")["storageProof"][0]["value"]
    assert int(old_value, 16) == 1
    print("HISTORICAL",old_value)
    stop("B")
    start("B","strict",funded)
    compare(8, funded,contract)
    negative(saved, funded, contract)
    fixture = tmp / "fixture.json"
    fixture.write_bytes(encode(dict(Funded=funded, Verifier=str(VERIFY), Samples=[dict(Block=b,Proof=a) for b,a in saved[:3]])))
    sp.run(["go","test","-v","-count=1","./cmd/n42-zkdev","-run","TestRealImportFaults"], cwd=G, env=dict(ENV,N42_TEST_INPUT=str(fixture)), check=True)
    repeated(saved, funded)
    sp.run([Z/"cli", "--eth-rpc-url", urls["P"], "--block", "1", "--cache-dir",
            tmp/"cache", "prove", "--segment-po2", "20"], env=ENV, check=True, stdout=sp.DEVNULL,
           stderr=sp.PIPE, timeout=240)
    print("PASS original CLI")
    comp = prove(1, "composite")
    assert json.loads(sp.check_output([VERIFY],input=comp))["journal"] == rpc("A","getBlockByNumber","0x1",False)["hash"][2:]
    sp.run(["cargo","test","--locked","--release","-p","zeth-host","--bin","n42-verify","--","--ignored"],
           cwd=G.parent/"N42-zeth", check=True,env=dict(ENV,N42_TEST_RECEIPT=str(tmp/"r1-succinct")))
    print("PASS all")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix=".zkdev-", dir=G.parent) as work:
        tmp = Path(work)
        upstream = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Upstream)
        threading.Thread(target=upstream.serve_forever, daemon=True).start()
        try:
            experiment()
        except Exception:
            for f in tmp.glob("*.log"):
                print(f.name, f.read_text()[-550:])
            raise
        finally:
            for name in list(processes):
                stop(name)
            upstream.shutdown()
            upstream.server_close()
