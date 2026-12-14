"""Build a private directory source from locked crates. Use the official cache read-only."""
import concurrent.futures
import hashlib
import json
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import tomllib

root = Path(__file__).resolve().parents[1]
caches = sorted((Path.home()/".cargo/registry/cache").glob("index.crates.io-*"))
dest = root/".build/vendor"
dest.mkdir(exist_ok=True)
crates = {}
for lock in [".build/risc0/Cargo.lock","Cargo.lock","methods/guest/Cargo.lock"]:
    for p in tomllib.loads((root/lock).read_text())["package"]:
        if "source" in p:
            assert p["source"] == "registry+https://github.com/rust-lang/crates.io-index"
            crates[(p["name"],p["version"])] = p["checksum"]


def install(pair):
    name, ver = pair
    key = name+"-"+ver
    expect = crates[pair]
    if (dest/key/".cargo-checksum.json").is_file():
        return
    with tempfile.TemporaryDirectory(dir=dest) as temp:
        path = next((c/(key+".crate") for c in caches if (c/(key+".crate")).is_file()), None)
        if path is None:
            path = Path(temp)/(key+".crate")
            subprocess.run(["curl","-fsSL","--retry","3","--connect-timeout","15","--max-time","600",
                            f"https://static.crates.io/crates/{name}/{key}.crate","-o",path],check=True)
        assert hashlib.sha256(path.read_bytes()).hexdigest()==expect,key
        with tarfile.open(path) as archive:
            archive.extractall(temp,filter="data")
        pkg = Path(temp)/key
        files = {q.relative_to(pkg).as_posix():hashlib.sha256(q.read_bytes()).hexdigest()
                 for q in pkg.rglob("*") if q.is_file()}
        (pkg/".cargo-checksum.json").write_text(json.dumps(dict(files=files,package=expect)))
        pkg.rename(dest/key)


with concurrent.futures.ThreadPoolExecutor(max_workers=6) as pool:
    jobs = {pool.submit(install,c):c for c in crates}
    errors = []
    for i,f in enumerate(concurrent.futures.as_completed(jobs),1):
        try:
            f.result()
        except Exception as e:
            errors.append((jobs[f],str(e)))
        if i%100==0:
            print(i,len(crates),flush=True)
    if errors:
        raise RuntimeError(errors[:12])
home = root/".build/cargo"
home.mkdir(exist_ok=True)
(home/"config.toml").write_text('[source.crates-io]\nreplace-with="locked"\n[source.locked]\ndirectory="'+str(dest)+'"\n[net]\noffline=true\n')
print("checked",len(crates))
