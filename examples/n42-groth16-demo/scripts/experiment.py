from datetime import datetime
import json
import shutil
import signal
import subprocess
import sys
import tomllib
from pathlib import Path
from zoneinfo import ZoneInfo

from contracts import ROOT, N42_ROOT, BUILD, SOLC, checksum, compile_contracts, sha
from prover import info, offline, preflight, SERVER, HOST, PARAMS
from chain import Chain
from application import create, deploy, formal, negative_cases, complete

def source():
    expected = {"risc0-zkvm":"3.1.0","risc0-groth16":"3.0.6","risc0-zkp":"3.0.6",
                "risc0-circuit-rv32im":"4.1.0","risc0-circuit-recursion":"4.1.0"}
    for lock in ["Cargo.lock",".build/risc0/Cargo.lock"]:
        packages=tomllib.loads((ROOT/lock).read_text())["package"]
        need = expected | ({"risc0-ethereum-contracts":"3.1.0"} if lock=="Cargo.lock" else {"risc0-r0vm":"3.1.0"})
        for name,ver in need.items():
            assert [x["version"] for x in packages if x["name"]==name]==[ver],name
    def output(*args, cwd=ROOT):
        return subprocess.check_output(args,cwd=cwd,text=True).strip()
    rv = output(SERVER,"--version")
    assert "3.1.0" in rv
    assert "0.8.28" in output(SOLC,"--version")
    assert "1.97.1" in output("rustc","-V")
    files = [BUILD/"n42",HOST,SERVER,SOLC,BUILD/"rzup",ROOT/"Cargo.lock",ROOT/"methods/guest/Cargo.lock",
             BUILD/"risc0/Cargo.lock",ROOT/"requirements.lock",ROOT/".cargo/config.toml",ROOT/"rust-toolchain.toml",ROOT/"methods/guest/src/main.rs",ROOT/"host/src/main.rs"]
    files += [ROOT/f for f in ["Cargo.toml","host/Cargo.toml","methods/Cargo.toml","methods/guest/Cargo.toml",
                               "methods/build.rs","methods/guest-rustc.sh","methods/src/lib.rs"]]
    files += sorted((ROOT/"scripts").glob("*.py"))+sorted((ROOT/"scripts").glob("*.sh"))
    files += [N42_ROOT/"internal/node/devp2p_adapter.go",N42_ROOT/"internal/node/devp2p_isolation_test.go"]
    files += [N42_ROOT/f for f in ["internal/api/filters/filter_query.go","internal/api/filters/topic_bytes_test.go",
                               "modules/utils.go","modules/storage_index_key_test.go",
                               "internal/api/debug_trace.go","internal/api/trace_state_test.go"]]
    files += [BUILD/f for f in ["risc0.tar.gz","risc0-ethereum.tar.gz","oz.tar.gz",
        "risc0/risc0/circuit/recursion-zkrs/src/zkrs.tar.xz",
        "risc0/risc0/circuit/recursion-control-zkrs/src/zkrs.tar.xz",
        "risc0/risc0/zkvm/src/host/server/prove/mod.rs",
        "risc0/risc0/groth16/src/prove/cuda.rs","risc0/risc0/groth16/src/prove/mod.rs"]]
    return dict(n42=output("git","rev-parse","HEAD",cwd=N42_ROOT),go=output("go","version",cwd=N42_ROOT),
                n42_status=output("git","status","--short",cwd=N42_ROOT),rust=output("rustc","-V"),
                cargo=output("cargo","-V"),guest_rust=output("rustc","+risc0","-V"),
                zkvm="22c5fb90522cb4d9427d4af6c05e747d20be2b7f", ethereum="ff30da77ba4afdd496290ebebedb205348b15d83",
                openzeppelin="acd4ff74de833399287ed6b31b4debf6b2b35527",oz_version="5.2.0",
                rust_deps=expected|{"risc0-ethereum-contracts":"3.1.0","risc0-build":"3.0.7"},
                solc=output(SOLC,"--version"),compiler="paris optimize runs=200",
                nvcc=output("nvcc","--version").splitlines()[-2],
                gpu=output("nvidia-smi","--query-gpu=name,driver_version","--format=csv,noheader"),
                setup="2026-10-20.1",component="0.2.0",rzup=output(BUILD/"rzup","--version"),
                server=rv, features=["cuda","disable-dev-mode"],server_path=str(SERVER),
                manifest="https://artifacts.risczero.net/rzup/components/risc0-groth16/distribution_manifest.json",
                component_sha256="173354ab0bd18417ba1080a0094b4398098a62b9c7460ba1dc34988b2baa57e5",
                parameters={p.name:checksum(p) for p in PARAMS.iterdir() if p.is_file()},
                sha256={str(f):checksum(f) for f in files},
                baseline_api=[l.split()[2] for l in (BUILD/"api.log").read_text().splitlines()
                              if l.startswith("--- FAIL:")] if (BUILD/"api.log").exists() else [])


def save(tmp,report):
    staging = tmp/"verified"
    shutil.copyfile(tmp/"A.receipt",staging/"task-1.receipt")
    (staging/"results.json").write_text(json.dumps(report,ensure_ascii=False,indent=2)+"\n")
    offline(staging)
    target = BUILD/"evidence"
    if target.exists():
        if any(target.iterdir()):
            target.rename(BUILD/("evidence-"+datetime.now().strftime("%Y%m%d-%H%M%S-%f")))
        else:
            target.rmdir()
    staging.rename(target)


def run(tmp,smoke=False):
    def stop(sig,frame):
        raise SystemExit(128+sig)
    signal.signal(signal.SIGTERM,stop)
    report = dict(scope="N42-Groth16-3.1.0",time=datetime.now(ZoneInfo("Asia/Shanghai")).isoformat())
    try:
        report["source"]=source()
        meta = report["guest"]=info(tmp)
        contracts,report["solidity"]=compile_contracts()
        report["preflight"]=preflight(tmp,meta)
        if smoke:
            print("PASS preflight",report["preflight"])
            return
        c=Chain(tmp,report)
        try:
            c.start()
            c.vectors()
            c.send("fund",c.relayer.address,value=10**18)
            app=deploy(c,contracts,meta)
            ids={}
            for tag,n in [("A",100),("B",1000),("C",10000)]:
                seed=sha(("N42/sha-chain/"+tag).encode())
                ids[tag]=create(c,app,tag,seed,n)
                if tag=="A":
                    assert create(c,report["second"],"second",seed,n)==ids[tag]
            samples={tag:formal(c,meta,tag,i) for tag,i in ids.items()}
            negative_cases(c,meta,samples)
            complete(c,meta,samples)
            assert len(c.txs)==len({r["tx"] for r in c.txs})
            assert all(r["check"]=="PASS" for r in c.txs)
            assert sum(not r["status"] for r in c.txs)==24
            report["check_counts"]={k:sum(t.get("phase")==k for t in c.txs) for k in
                                    ("configuration","format","range","crypto","task","domain","replay")}
            report["success"]=sum(r["status"] for r in c.txs)
            report["reverted"]=len(c.txs)-report["success"]
        finally:
            c.stop()
        report["outcome"]="PASS"
        report["rpc_log_consistency"]="PASS" if all(v["status"]=="PASS" for v in report["log_queries"].values()) else "FAIL"
        if report["rpc_log_consistency"]!="PASS":
            raise RuntimeError("eth_getLogs did not match persisted receipts")
        (tmp/"verified").mkdir()
        (tmp/"verified/journal.bin").write_bytes(samples["A"][0])
        (tmp/"verified/seal.bin").write_bytes(samples["A"][1])
        save(tmp,report)
        print("N42 transactions verified, log filter consistency",report["rpc_log_consistency"],report["success"],report["reverted"],report["app"],report["verifier"])
    except BaseException:
        report["outcome"]="FAIL"
        (tmp/"failed.json").write_text(json.dumps(report,ensure_ascii=False,indent=2)+"\n")
        raise


if __name__=="__main__":
    if not __debug__:
        raise RuntimeError("assertions required")
    if sys.argv[1]=="offline":
        offline(Path(sys.argv[2]))
    else:
        run(Path(sys.argv[2]),sys.argv[1]=="smoke")
