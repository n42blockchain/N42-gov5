# n42-p1-7702-oog/2 (EIP-7702 run-time out of gas at the intrinsic cost)

Source: n42-rs main 2078b491f (format /2 adds the per-case `block` receiptsRoot and gas),
`crates/n42/engine-types/testdata/p1_7702_oog_vector.json`, copied byte-exact.

sha256: `ddd46cf5fd546feb5ddc5afa2d9ce7911fa8daa82b61bb39aa224434174a0f3c`

A chain-94 type-4 transaction with one valid authorization and a gas limit of
exactly the 22,816 intrinsic cost: the authorization's runtime charge runs out
of gas, the top frame halts and the delegation is rolled back. A 500k-gas
contrast applies it; a 22,815-gas variant is refused. The vector is public.

Genesis: the vector names the chain-94 genesis, which is secret and not used.
The tests load `../../standard_genesis.json`, set its chainId to 94 and add
the vector's `pre` accounts to the alloc. The vector's executor runs no system
calls; gov5 runs the full Profile-1 block (4788/2935, ApplyTransaction,
7002/7251, reward, QMDB root) and compares the post state right after the
transaction, then checks the block end leaves the sender and authority alone.

Run:
`go test -tags nosqlite,noboltdb ./internal/ -run TestProfile17702OOGVector -v`
`go test -tags nosqlite,noboltdb ./internal/txspool/ -run TestValidateTx_Profile17702OOGVector -v`
