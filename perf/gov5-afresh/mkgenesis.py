#!/usr/bin/env python3
"""Build the fresh-genesis bench chain for gov5 perf case A-fresh.

Pure Python (no third-party modules): keccak-256 and secp256k1 are
implemented here so the genesis can be built without compiling anything.

Config: the qs/5m-int chainspec mainnet_qmdb_staggered.json (read from git,
commit given on the command line) with
  * chainId -> --chain-id (a bench-only id),
  * shanghaiBlock / cancunBlock -> 0 (every fork the seed head ran under is
    active from block 0; the time forks are already past at the genesis time).
Alloc: the four system contracts of that chain's own alloc (EIP-2935, 4788,
7002, 7251), plus every txflood sender of the bench (sender-offset + f*1e6 + i,
f < floods, i < senders) prefunded, so no faucet funding is needed.

Prints no key material: sender keys are derived the way txflood derives them
(keccak("n42-txflood-sender-v1" || be64(offset+i+1))) and only addresses are
written.
"""
import argparse, json, subprocess, sys, time

# ---------------------------------------------------------------- keccak ---
RC = [0x0000000000000001, 0x0000000000008082, 0x800000000000808A, 0x8000000080008000,
      0x000000000000808B, 0x0000000080000001, 0x8000000080008081, 0x8000000000008009,
      0x000000000000008A, 0x0000000000000088, 0x0000000080008009, 0x000000008000000A,
      0x000000008000808B, 0x800000000000008B, 0x8000000000008089, 0x8000000000008003,
      0x8000000000008002, 0x8000000000000080, 0x000000000000800A, 0x800000008000000A,
      0x8000000080008081, 0x8000000000008080, 0x0000000080000001, 0x8000000080008008]
ROT = [[0, 36, 3, 41, 18], [1, 44, 10, 45, 2], [62, 6, 43, 15, 61],
       [28, 55, 25, 21, 56], [27, 20, 39, 8, 14]]
M64 = (1 << 64) - 1

def _rol(x, n):
    n %= 64
    return ((x << n) | (x >> (64 - n))) & M64 if n else x

def _f(A):
    for rc in RC:
        C = [A[x][0] ^ A[x][1] ^ A[x][2] ^ A[x][3] ^ A[x][4] for x in range(5)]
        D = [C[(x - 1) % 5] ^ _rol(C[(x + 1) % 5], 1) for x in range(5)]
        A = [[A[x][y] ^ D[x] for y in range(5)] for x in range(5)]
        B = [[0] * 5 for _ in range(5)]
        for x in range(5):
            for y in range(5):
                B[y][(2 * x + 3 * y) % 5] = _rol(A[x][y], ROT[x][y])
        A = [[B[x][y] ^ ((~B[(x + 1) % 5][y]) & B[(x + 2) % 5][y]) for y in range(5)] for x in range(5)]
        A[0][0] ^= rc
    return A

def keccak256(data: bytes) -> bytes:
    rate = 136
    msg = bytearray(data) + b'\x01'
    while len(msg) % rate:
        msg += b'\x00'
    msg[-1] |= 0x80
    A = [[0] * 5 for _ in range(5)]
    for off in range(0, len(msg), rate):
        blk = msg[off:off + rate]
        for i in range(rate // 8):
            x, y = i % 5, i // 5
            A[x][y] ^= int.from_bytes(blk[8 * i:8 * i + 8], 'little')
        A = _f(A)
    out = b''
    for i in range(4):
        x, y = i % 5, i // 5
        out += A[x][y].to_bytes(8, 'little')
    return out

# ------------------------------------------------------------- secp256k1 ---
P = 2**256 - 2**32 - 977
N = 0xFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEBAAEDCE6AF48A03BBFD25E8CD0364141
G = (0x79BE667EF9DCBBAC55A06295CE870B07029BFCDB2DCE28D959F2815B16F81798,
     0x483ADA7726A3C4655DA4FBFC0E1108A8FD17B448A68554199C47D08FFB10D4B8)

def _jadd(p, q):
    if p is None: return q
    if q is None: return p
    X1, Y1, Z1 = p; X2, Y2, Z2 = q
    Z1Z1 = Z1 * Z1 % P; Z2Z2 = Z2 * Z2 % P
    U1 = X1 * Z2Z2 % P; U2 = X2 * Z1Z1 % P
    S1 = Y1 * Z2 * Z2Z2 % P; S2 = Y2 * Z1 * Z1Z1 % P
    if U1 == U2:
        if S1 != S2: return None
        return _jdbl(p)
    H = (U2 - U1) % P; R = (S2 - S1) % P
    H2 = H * H % P; H3 = H * H2 % P; U1H2 = U1 * H2 % P
    X3 = (R * R - H3 - 2 * U1H2) % P
    Y3 = (R * (U1H2 - X3) - S1 * H3) % P
    Z3 = H * Z1 * Z2 % P
    return (X3, Y3, Z3)

def _jdbl(p):
    if p is None: return None
    X, Y, Z = p
    if Y == 0: return None
    S = 4 * X * Y * Y % P; M = 3 * X * X % P
    X3 = (M * M - 2 * S) % P
    Y3 = (M * (S - X3) - 8 * Y**4) % P
    Z3 = 2 * Y * Z % P
    return (X3, Y3, Z3)

def pubkey(k: int):
    R = None; Q = (G[0], G[1], 1)
    while k:
        if k & 1: R = _jadd(R, Q)
        Q = _jdbl(Q); k >>= 1
    X, Y, Z = R
    zi = pow(Z, P - 2, P)
    return (X * zi * zi % P, Y * zi * zi * zi % P)

def address_of_key(k: int) -> str:
    x, y = pubkey(k)
    return '0x' + keccak256(x.to_bytes(32, 'big') + y.to_bytes(32, 'big'))[12:].hex()

def txflood_sender(index: int) -> str:
    # txflood deriveKey: seed = keccak("n42-txflood-sender-v1" || be64(senderOffset+i+1))
    seed = keccak256(b'n42-txflood-sender-v1' + (index + 1).to_bytes(8, 'big'))
    k = int.from_bytes(seed, 'big')
    assert 0 < k < N
    return address_of_key(k)

def selftest():
    assert keccak256(b'').hex() == 'c5d2460186f7233c927e7db2dcc703c0e500b653ca82273b7bfad8045d85a470'
    assert keccak256(b'abc').hex() == '4e03657aea45a94fc7d47ba826c8d667c0d1e6e33a64a036ec44f58fa12d6c45'
    assert address_of_key(1) == '0x7e5f4552091a69125d5dfcb7b8c2659029395bdf'
    assert address_of_key(2) == '0x2b5ad5c4795c026514f8317c7a215e218dccd6cf'

def main():
    ap = argparse.ArgumentParser()
    ap.add_argument('--repo', required=True)
    ap.add_argument('--commit', required=True)
    ap.add_argument('--chain-id', type=int, required=True)
    ap.add_argument('--offset', type=int, required=True)
    ap.add_argument('--floods', type=int, required=True)
    ap.add_argument('--senders', type=int, required=True)
    ap.add_argument('--balance-wei', default=str(100 * 10**18))
    ap.add_argument('--gas-limit', type=int, required=True)
    ap.add_argument('--timestamp', type=int, default=0)
    ap.add_argument('--out', required=True)
    a = ap.parse_args()
    selftest()

    def show(path):
        return subprocess.check_output(['git', '-C', a.repo, 'show', f'{a.commit}:{path}'])
    cfg = json.loads(show('params/chainspecs/mainnet_qmdb_staggered.json'))
    base_alloc = json.loads(show('internal/allocs/mainnet_qmdb_staggered.json'))
    cfg['chainId'] = a.chain_id
    cfg['shanghaiBlock'] = 0
    cfg['cancunBlock'] = 0

    alloc = {}
    for addr, acct in base_alloc.items():
        code = acct.get('code')
        if not code:
            continue
        import base64
        raw = base64.b64decode(code)
        ent = {'balance': hex(int(acct.get('balance', 0) or 0)), 'code': '0x' + raw.hex()}
        if acct.get('nonce'):
            ent['nonce'] = hex(int(acct['nonce']))
        if acct.get('storage'):
            sys.exit('system contract with storage: not handled')
        alloc[addr.lower()] = ent
    nsys = len(alloc)
    bal = hex(int(a.balance_wei))
    for f in range(a.floods):
        base = a.offset + f * 1_000_000
        for i in range(a.senders):
            addr = txflood_sender(base + i)
            if addr in alloc:
                sys.exit(f'collision at {addr}')
            alloc[addr] = {'balance': bal}
    genesis = {
        'config': cfg,
        'nonce': '0x0',
        'timestamp': hex(a.timestamp or int(time.time())),
        'extraData': '0x',
        'gasLimit': hex(a.gas_limit),
        'difficulty': hex(131072),
        'mixHash': '0x' + '00' * 32,
        'coinbase': '0x' + '00' * 20,
        'miners': ['0xA2142AB3F25EAA9985F22C3F5B1FF9FA378DAC21'],
        'number': '0x0',
        'gasUsed': '0x0',
        'parentHash': '0x' + '00' * 32,
        'alloc': alloc,
    }
    with open(a.out, 'w') as fh:
        json.dump(genesis, fh, indent=1, sort_keys=True)
        fh.write('\n')
    print(f'wrote {a.out}: chainId={a.chain_id} systemContracts={nsys} prefundedSenders={len(alloc) - nsys} '
          f'allocTotal={len(alloc)} gasLimit={a.gas_limit} timestamp={genesis["timestamp"]}')

if __name__ == '__main__':
    main()
