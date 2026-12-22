# Profile-1 precompile vectors

Public upstream precompile vectors, run by `TestP1PrecompileVectors`
(`internal/p1_precompile_vectors_test.go`) through the Profile-1 execution
path on chain 94 (standard Profile-1 genesis config with chainId 94,
`ValidateProfile1` accepted): `NewEVMBlockContext` + `vm.NewEVM` (registry
nil, as the P1 state processor builds it), a direct `evm.Call` from an EOA,
a signed type-2 transaction through `ApplyTransaction` to a proxy contract
that `CALL`s the precompile, and a cross-check on `precompiles.NewRegistry`.

Run:

    go test -tags nosqlite,noboltdb ./internal/ -run TestP1PrecompileVectors -v

Every file below is byte-identical to upstream (sha256 of the upstream
file; the two `.gz` files are `gzip -9 -n` of the upstream file and the
digest is of the decompressed bytes).

## go-ethereum `core/vm/testdata/precompiles`

Source: https://github.com/ethereum/go-ethereum/tree/91bc0a9482cbab7c2f05696eb73dd4b9a0fea5b1/core/vm/testdata/precompiles
(commit 91bc0a9482cbab7c2f05696eb73dd4b9a0fea5b1). Not copied: the repository
already vendors these files at `internal/vm/testdata/precompiles`, and every
one is identical to that upstream commit:

```
1a53af443a6312e1d5ffb4f6185de8a80ba090aca00f154b6cabea74ee1c1f69  blake2F.json
5422535e26e76c5ce11b463db4efb8031ced35e18062348a6a63bd392c555cac  blsG1Add.json
617b956de9b3bbbdda8c46d7702c2d82e2c93bc44c4986031875fc826a8e30d2  blsG1Mul.json
b2603f681b9695e6ceb3cc7562c3c922b6db709882c26e84050774c0db7ce33a  blsG1MultiExp.json
dda1457ba7e3d48dc48fc37f827c69d1a76e3b40652ddfb085db8e3914baf5a0  blsG2Add.json
a7d52d2f6f9031dbce0a5af27b95ac81a500d3f35713b175b6e468c2a518099d  blsG2Mul.json
f9b3fabe719b89883be935d7482805ac1fe734419e5ec77707dc262b0fdad926  blsG2MultiExp.json
0306496993880223cb3d56a718de6746dc3cfee77dae572b9ba30bbbc64d2b24  blsMapG1.json
8e3aa0a738693ef2b2eac2f12dfad9252642c30129bf8bfeab79dd59e7186700  blsMapG2.json
163ca9fe1345bd310afe399350b008e2e649e2e0539caca5fb4e7281e1896f85  blsPairing.json
a5e6e81aceb187e41006a14583a7feebcb03060f9b9f083613271477b9091fae  bn256Add.json
1011b31345f6470ebc409b674f0f4a9318ac23e9a0fab5052aee3b77901310f1  bn256Pairing.json
aed562c718b07d13363748b1311614b5c709b9517a230eb86e347c78bfbdae19  bn256ScalarMul.json
58c02c28fbe2739e13d77444fa6cd44b1109b3eed6a92926681bcbf032576e7d  ecRecover.json
a0c8bd027888d6e3a098c1c4b98483ae26e5480e93011337add3ad2370abcb70  fail-blake2f.json
240555c02a269e381af81fc58cca0e4a36ef186938d8e994a56da0fd2f9a2ad1  fail-blsG1Add.json
54328387084e0419884e06172053e876ac20efedb65a19ea736d778fde516c70  fail-blsG1Mul.json
68d9429031d410a16493dc13e0be795dd0ff603609dfc943f016c4b85438ce36  fail-blsG1MultiExp.json
a153b084e499c1c4a5ae86c9d09869d6398212e1816ce2d33011c4f6b3e374bd  fail-blsG2Add.json
a75ba7cb25b8d13271e0b75e882d8fafe5995d7ca45e79dd14ae035a04d6ae60  fail-blsG2Mul.json
31a6f97c0993dd46da273cc8de4cbf39293cb4a49caae949f37ca97964930dbc  fail-blsG2MultiExp.json
2dd3304500423bdf5aa1fa1d3886307f32b88b3cc913727d7ebc8adf0c0e8323  fail-blsMapG1.json
101e4e994c1c265a8f49b1ea220f7ee9e9b208a63473fcd86a55a0d5e4a2bd37  fail-blsMapG2.json
438333fb984ac7adef12bfad2d797f32d7c2480f8eaacf21bed16ae22453bf79  fail-blsPairing.json
efc968652f64694616969a4d136f5c5d050fc754cb2d8aeb8b98601be136ea96  modexp_eip2565.json
b66970a383617ebbd036460547e555967b1ce953e3d2a2f5969d5fdff1719983  modexp_eip7883.json
4f7e9a14b39ffdaafcd2ad4b3cca38f45fccfc192bd29eff1e48f6db2eb93902  modexp.json
72be71957c3e4292d874b3e2a6a2fc2142524433b01cb9a9552b9bb2528c214d  p256Verify.json
e831a6e4b7c848ae012e75adfe7724caeb95e2ecb79af7e853e26ccdbe5cdc9d  pointEvaluation.json
```

Pricing notes: `modexp.json` and `modexp_eip2565.json` carry pre-Osaka gas;
the test re-prices them with an independent EIP-2565 + EIP-7883 oracle that
must first reproduce every gas value of the Osaka-priced
`modexp_eip7883.json` and EEST `eip7883/vectors.json`. `blsG1Mul.json` /
`blsG2Mul.json` run against the MSM addresses 0x0c / 0x0e (k = 1).

## ethereum/execution-spec-tests vector files (`eest/`)

Source: https://github.com/ethereum/execution-spec-tests/tree/10eaa63d5da2f50b63d4359968f36542212f9f50/tests
(commit 10eaa63d5da2f50b63d4359968f36542212f9f50, 2026-07-02).

```
da3a96ca5a963362d2845321bcb2bf49507e137302127b9821dd7123ba069516  eip2537/add_G1_bls.json  <- tests/prague/eip2537_bls_12_381_precompiles/vectors/add_G1_bls.json
d55a96fa1a30649f2ca1cd8e5020bf172ffcb3cea70e105d60228388af91defc  eip2537/add_G2_bls.json  <- tests/prague/eip2537_bls_12_381_precompiles/vectors/add_G2_bls.json
2e6c1c0116ae0e2ef4c3a12857afb2dd1a2aa41ce9a4d455a2e78d692d880507  eip2537/fail-add_G1_bls.json  <- tests/prague/eip2537_bls_12_381_precompiles/vectors/fail-add_G1_bls.json
96e6a124f4a4e9daec46c39c86725bc46bb2fdeb44a82640615eb70e29f1630c  eip2537/fail-add_G2_bls.json  <- tests/prague/eip2537_bls_12_381_precompiles/vectors/fail-add_G2_bls.json
101e4e994c1c265a8f49b1ea220f7ee9e9b208a63473fcd86a55a0d5e4a2bd37  eip2537/fail-map_fp2_to_G2_bls.json  <- tests/prague/eip2537_bls_12_381_precompiles/vectors/fail-map_fp2_to_G2_bls.json
2dd3304500423bdf5aa1fa1d3886307f32b88b3cc913727d7ebc8adf0c0e8323  eip2537/fail-map_fp_to_G1_bls.json  <- tests/prague/eip2537_bls_12_381_precompiles/vectors/fail-map_fp_to_G1_bls.json
76df82c81135e89d0fb97ad9bb93167326a477e18a01a426edceaba380901d66  eip2537/fail-msm_G1_bls.json  <- tests/prague/eip2537_bls_12_381_precompiles/vectors/fail-msm_G1_bls.json
2cf18adfc4517861783f2582fb36600485a916ca77877b23a8adb170b1469108  eip2537/fail-msm_G2_bls.json  <- tests/prague/eip2537_bls_12_381_precompiles/vectors/fail-msm_G2_bls.json
2b0ffc1de889c33f590d2243bfa8d66fba25628c2a69f7990643b141a77f5c12  eip2537/fail-mul_G1_bls.json  <- tests/prague/eip2537_bls_12_381_precompiles/vectors/fail-mul_G1_bls.json
5f88baf4b14ca815b19692232eedfbfafdaa1b44db9e94f30c3cc37d2e6be9e5  eip2537/fail-mul_G2_bls.json  <- tests/prague/eip2537_bls_12_381_precompiles/vectors/fail-mul_G2_bls.json
211a34539d38684f16b18301fbb9149427ca990b2fdb19cede59150426b47689  eip2537/fail-pairing_check_bls.json  <- tests/prague/eip2537_bls_12_381_precompiles/vectors/fail-pairing_check_bls.json
00f39be8b922fa22a0d0f20b23dd270b9fe0882c5066873228492eea8eb520c8  eip2537/map_fp2_to_G2_bls.json  <- tests/prague/eip2537_bls_12_381_precompiles/vectors/map_fp2_to_G2_bls.json
5669bf7e0e2a22a884aa8c2e4436db956216709bbe5c7ff6e982e54b393c5fd5  eip2537/map_fp_to_G1_bls.json  <- tests/prague/eip2537_bls_12_381_precompiles/vectors/map_fp_to_G1_bls.json
3518be34a3bb4fdf92ed21ee4ed4a083cfd4597b797dbeafa650a6d43b498b3d  eip2537/mul_G1_bls.json  <- tests/prague/eip2537_bls_12_381_precompiles/vectors/mul_G1_bls.json
2af1e85ed661cf12f8b3b9516bb2cc59cddd2332c2f907ac428c7a8da7235582  eip2537/mul_G2_bls.json  <- tests/prague/eip2537_bls_12_381_precompiles/vectors/mul_G2_bls.json
01c49b33eef4c825a4e38f6bbcd00d88d723874dcee9990015ba5d1797ae43b3  eip2537/pairing_check_bls.json  <- tests/prague/eip2537_bls_12_381_precompiles/vectors/pairing_check_bls.json
163fadfa24cf73b38f890a4aac6f8385b115b2e0755f83f1f295309974378787  eip2537/msm_G1_bls.json.gz  <- tests/prague/eip2537_bls_12_381_precompiles/vectors/msm_G1_bls.json
df0ffb2cc586a5d60fdbba1a0ce9004e54070cae2ae2739895a2e120fd6a314e  eip2537/msm_G2_bls.json.gz  <- tests/prague/eip2537_bls_12_381_precompiles/vectors/msm_G2_bls.json
464e5cfcca0f7c47d4f6cc302e21954289f1f1538f2a5c03ad551b8332081388  eip4844/go_kzg_4844_verify_kzg_proof.json  <- tests/cancun/eip4844_blobs/point_evaluation_vectors/go_kzg_4844_verify_kzg_proof.json
943980f96ac39fe3b3c8edb41f29f0b372a4b3656c4b01f59313ac968d506bcf  eip7883/legacy.json  <- tests/osaka/eip7883_modexp_gas_increase/vector/legacy.json
1cee4245560ec9d8d14c76924dc5840b8871c2424ad88662a6453c487cfe6eae  eip7883/vectors.json  <- tests/osaka/eip7883_modexp_gas_increase/vector/vectors.json
056ed7e78cf85861f94a4c0a9992370fb78d9bd23df5b26371d45eb114048928  eip7951/secp256r1_k_and_s.json  <- tests/osaka/eip7951_p256verify_precompiles/vectors/secp256r1_k_and_s.json
c327016b9766d10a3cadd91bcc409851317442b9e284790635ee2cc0c21ddb64  eip7951/secp256r1_modified_r_s.json  <- tests/osaka/eip7951_p256verify_precompiles/vectors/secp256r1_modified_r_s.json
a5f579e6f0889e84d195da97fa92b407c8e9fca37fcf7fde0b5be670c228d7d6  eip7951/secp256r1_public_key.json  <- tests/osaka/eip7951_p256verify_precompiles/vectors/secp256r1_public_key.json
b2fd24dcd79b765978b40d01482957fc024d9411bb262cc480b6a094d5ec48ea  eip7951/secp256r1_shamir_multiplication.json  <- tests/osaka/eip7951_p256verify_precompiles/vectors/secp256r1_shamir_multiplication.json
27faceaff5aac49d8ba38e1e136fb7e2ad544a775d778a9fa79a288aa1f900ff  eip7951/secp256r1_signature_specific.json  <- tests/osaka/eip7951_p256verify_precompiles/vectors/secp256r1_signature_specific.json
8c7f67874c1f628767b517569464bcf18eb8821dc5710760ec739ac31ee8c6f1  eip7951/secp256r1_small_large_r_s.json  <- tests/osaka/eip7951_p256verify_precompiles/vectors/secp256r1_small_large_r_s.json
69bfe6db7005006dca735c3a5f73a1541c0e5358f1af9cd80c1f835fd44ba1dc  eip7951/secp256r1_special_case_hash.json  <- tests/osaka/eip7951_p256verify_precompiles/vectors/secp256r1_special_case_hash.json
44680b22d8f0951f56daf2fcc7a3cc06e6906346a96a19f6b2f41b206ded5403  eip7951/secp256r1_special_case_r_s.json  <- tests/osaka/eip7951_p256verify_precompiles/vectors/secp256r1_special_case_r_s.json
cf1f4d8d759a611b1191c2eefdddbf156b16f5c3f88597df145866cd23bdf133  eip7951/secp256r1_special_points.json  <- tests/osaka/eip7951_p256verify_precompiles/vectors/secp256r1_special_points.json
1b7fe51fe6c633ed609d3046b4c454d00a6be779476ea72a9b6bfc6c18c4bbfb  eip7951/secp256r1_u1_u2.json  <- tests/osaka/eip7951_p256verify_precompiles/vectors/secp256r1_u1_u2.json
```

Format notes: `eip4844/go_kzg_4844_verify_kzg_proof.json` holds
(commitment, z, y, proof) and true/false/null; the test builds the 192-byte
precompile input with versioned hash `0x01 || sha256(commitment)[1:]`, expects
`FIELD_ELEMENTS_PER_BLOB || BLS_MODULUS` (taken from geth's
`pointEvaluation.json`) at 50000 gas for true and a failure for false/null.
`eip7883/vectors.json` gas is `GasNew` (Osaka); `eip7883/legacy.json` has no
gas and takes the oracle price.

## Derived vectors (`p1_precompile_vectors_derived_test.go`)

Built in code from an upstream vector by one mutation, expected outcome from
the EIP text alone: point evaluation (wrong length, version byte 0x00/0x02,
hash mismatch, wrong y, flipped proof byte), P256VERIFY (input not 160 bytes,
r = 0, public key (0,0): empty output, 6900 gas), MODEXP EIP-7823 (each
length at 1024 runs, at 1025 fails, length 2^255 fails), ecrecover (v = 29,
v high byte, r = 0, s = n, empty input: empty output, 3000 gas), bn254
(point off the curve, coordinate = field modulus, pairing length not a
multiple of 192, empty pairing = 1 at 45000 gas).
