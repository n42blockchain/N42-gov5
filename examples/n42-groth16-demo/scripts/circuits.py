"""Materialize only the two official LFS members used by r0vm."""
import hashlib
from pathlib import Path
import subprocess
import tarfile
import tempfile
import io

root=Path(__file__).resolve().parents[1]/".build/risc0"
for name in ("recursion-zkrs","recursion-control-zkrs"):
    rel=f"risc0/circuit/{name}/src/zkrs.tar.xz"
    target=root/rel
    with tarfile.open(root.with_suffix(".tar.gz")) as tar:
        pointer=tar.extractfile(next(m for m in tar if m.name.endswith("/"+rel))).read().decode()
    digest=pointer.split("sha256:")[1].splitlines()[0]
    size=int(pointer.split("size ")[1])
    print(name,digest,size,flush=True)
    def valid(b):
        return len(b)==size and hashlib.sha256(b).hexdigest()==digest
    if valid(target.read_bytes()):
        continue
    assert target.read_text()==pointer
    crate="risc0-circuit-"+name
    for url in [f"https://media.githubusercontent.com/media/risc0/risc0/22c5fb90522cb4d9427d4af6c05e747d20be2b7f/{rel}",
                f"https://static.crates.io/crates/{crate}/{crate}-4.1.0.crate"]:
        try:
            blob=subprocess.check_output(["curl","-fsSL","--connect-timeout","15","--max-time","300",url])
            if url.endswith(".crate"):
                with tarfile.open(fileobj=io.BytesIO(blob)) as tar:
                    blob=tar.extractfile(crate+"-4.1.0/src/zkrs.tar.xz").read()
            if valid(blob):
                target.write_bytes(blob)
                print("matched",url,flush=True)
                break
        except (subprocess.CalledProcessError,tarfile.TarError,KeyError):
            continue
    else:
        raise RuntimeError("Could not obtain pinned LFS object "+name)
