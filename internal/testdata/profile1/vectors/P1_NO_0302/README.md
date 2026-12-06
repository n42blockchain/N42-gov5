# p1-no-0302-v1 (Profile 1 has no precompile at 0x0302)

Source: n42-26, `/data/n42-build/audit-notes/devnet/p1-no-0302-v1/p1_no_0302_vectors.json`
(schema `n42-p1-no-0302-vectors-1`), copied byte-exact.

sha256: `511f2efee8670bd666fb2762bb3482fccbc02fc9edaec84ce6df0ccdfb12410d`

One block of 14 EIP-1559 transactions on the Profile-1 standard genesis
(chain 1144, amsterdamTime 0): seven cases against 0x0302 and the same seven
against the control 0x0101. The test vector is public (no secrets).

Run: `go test -tags nosqlite,noboltdb ./internal/ -run TestProfile1No0302Vectors -v`
(internal/profile1_no0302_test.go). It checks per-tx status, gas, return data,
logs, post state, the QMDB write set and state root, the receipts root, the
block gas, and that every 0x0302 case equals its 0x0101 twin.
