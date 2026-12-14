#!/usr/bin/env bash
set -Eeuo pipefail
cd "$(dirname "$0")/.."
B=$PWD/.build
mkdir -p "$B"
fetch() {
    local url=$1 dst=$2 sum=$3
    if [[ ! -f $dst ]]; then
        curl -fsSL --connect-timeout 20 --max-time 900 --retry 3 "$url" -o "$dst.part"
        echo "$sum  $dst.part" | sha256sum -c -
        mv "$dst.part" "$dst"
    fi
    echo "$sum  $dst" | sha256sum -c -
}
unpack() {
    fetch "$2" "$B/$1.tar.gz" "$3"
    if [[ ! -d $B/$1 ]]; then
        mkdir -p "$B/$1.new"
        tar -xzf "$B/$1.tar.gz" --strip-components=1 -C "$B/$1.new"
        mv "$B/$1.new" "$B/$1"
    fi
}
unpack risc0 https://codeload.github.com/risc0/risc0/tar.gz/refs/tags/v3.1.0 9391aa05429fdadc45133f99972804e14404f71e22c2af40a09aa983b276cbaa
unpack risc0-ethereum https://codeload.github.com/risc0/risc0-ethereum/tar.gz/refs/tags/v3.1.0 98d3b0f17cb2cf6a08feee6b5a6dad8ec14061d54b02856e46ff95546216429b
unpack oz https://codeload.github.com/OpenZeppelin/openzeppelin-contracts/tar.gz/acd4ff74de833399287ed6b31b4debf6b2b35527 7ca6287b8a0d0db67b5923c047365025e612dbaf58a49cbe74d05aa5213e36f9
fetch https://artifacts.risczero.net/rzup/prod/Linux-X64/rzup "$B/rzup" 2cbb8081730ca42acac6818a279c7f218878b571a7f9ff76970f60688f54ddf5
chmod 700 "$B/rzup"
"$B/rzup" --version |grep -F '0.6.0'
if [[ ! -d "$B/rz/extensions/v0.2.0-risc0-groth16" ]]; then
    RISC0_HOME="$B/rz" "$B/rzup" install -v risc0-groth16 0.2.0
fi
sha256sum -c - <<'CHECKSUMS'
4eae7bb032bb6cc17536d888f18fbf167e8d50efb7cf37458150d9bfaa6bb004  .build/rz/extensions/v0.2.0-risc0-groth16/fuzzed_msm_results.bin
706f1779d778d454e110873c372c97120f114eade99ce47acec32ee410833e17  .build/rz/extensions/v0.2.0-risc0-groth16/preprocessed_coeffs.bin
2da7b0932f2a9f11500346351ddac71189ffe349bbb1bdf7ed7401fd43cf3c6d  .build/rz/extensions/v0.2.0-risc0-groth16/stark_verify_final.zkey
887aa345d6adc25773723e30ea66eb769efb35e4c22c4cc9a4ee9a4e2b66302a  .build/rz/extensions/v0.2.0-risc0-groth16/stark_verify_graph.bin
d96be3277757e5fc3fa07592d4a7944ed0996edc84b9661bdb78a04c6932e4e1  .build/risc0/Cargo.lock
CHECKSUMS
echo "9a0fb7e0db2c0641dbae1c5cc645dc686820c83af516226abb1c0a2f76636f25  $HOME/.local/share/svm/0.8.28/solc-0.8.28" |sha256sum -c -
python3 scripts/circuits.py
python3 scripts/vendor.py
if [[ ! -d "$B/python/eth_account" ]]; then
    python3 -m pip install --disable-pip-version-check --no-input --target "$B/python" -r requirements.lock
fi
PYTHONPATH="$B/python" python3 - <<'PY'
import importlib.metadata, pathlib
for l in pathlib.Path("requirements.lock").read_text().splitlines():
    name,version=l.split("==")
    assert importlib.metadata.version(name)==version,name
PY
