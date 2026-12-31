"""Build an offline Go overlay for chain 94's original APoS database.

Never install the resulting executable as a node. Standard Go builds do not
include this overlay. Refuse changed patch sites rather than guessing.
"""
import json
import pathlib
import subprocess
import sys

here = pathlib.Path(__file__).resolve().parent
root = here.parents[1]
out = pathlib.Path(sys.argv[1]).resolve()
out.mkdir(parents=True, exist_ok=True)
if any(out.iterdir()):
    raise SystemExit("Use an empty output directory")
files = {}


def replace(name, before, after):
    path = str(root / name)
    text = files.get(path, pathlib.Path(path).read_text())
    if text.count(before) != 1:
        raise SystemExit(f"Review {name}: expected one occurrence of {before!r}")
    files[path] = text.replace(before, after)


engine = "internal/replay/engine_v2.go"
replace(engine, 'p1SrcReceipts block.Receipts',
        'chain94Source bool\n p1SrcReceipts block.Receipts')
replace(engine, 'Path(e.cfg.SourcePath + "/chaindata").',
        'Path(e.cfg.SourcePath + "/chaindata").Readonly().')
anchor = "// Open/create target DB with full table schema."
replace(engine, anchor, '''if err := e.srcDB.View(ctx, e.detectChain94Source); err != nil {
        e.srcDB.Close()
        return nil, err
    }
    if e.chain94Source { e.log.Info("chain 94 source verified", "genesis", chain94Genesis.Hex(), "sourcePragueTime", "unset") }

    ''' + anchor)
replace(engine, 'p1 := e.profile1() && !funder', '''p1 := e.profile1() && !funder
        vmCfg.Chain94SourceTx = e.chain94OriginalTx(p1, srcHeader.Time)''')
replace("internal/vm/interpreter.go", "type Config struct {",
        "type Config struct {\n Chain94SourceTx bool // Only original transactions in the offline build.")
replace("internal/state_transition.go", "if rules.IsPrague {\n\t\tfloorDataGas = vm2.FloorDataGas",
        """if rules.IsPrague && (!st.evm.Config().Chain94SourceTx || rules.IsGlamsterdam) {
        floorDataGas = vm2.FloorDataGas""")
# A native binary must also reject a resume of this database, so bind the
# source execution policy into the existing digest, not an unknown JSON key.
replace("internal/replay/engine_v2_p1funding.go",
        "r.ChainConfigDigest, err = p1ConfigDigest(e.cfg.ChainConfig)",
        '''var policy any = e.cfg.ChainConfig
        if e.chain94Source { policy = []any{"chain94-apos-prague-unset-v1", policy} }
        r.ChainConfigDigest, err = p1ConfigDigest(policy)''')

mapping = {}
for name, source in files.items():
    dest = out / pathlib.Path(name).name
    if dest.resolve() == pathlib.Path(name):
        raise SystemExit("Use a separate output directory")
    dest.write_text(source)
    subprocess.run(["gofmt", "-w", str(dest)], check=True)
    mapping[name] = str(dest)
for name in ("chain94_source.go", "chain94_source_test.go"):
    path = root / "internal/replay" / name
    if path.exists():
        raise SystemExit(f"Review conflicting file {path}")
    mapping[str(path)] = str(here / (name + ".in"))
mapping[str(root / "internal/chain94_floor_test.go")] = str(here / "data_floor_test.go.in")
(out / "overlay.json").write_text(json.dumps({"Replace": mapping}, indent=2))
