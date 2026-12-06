package main

// Eth-form block RLP: [header, [tx...], uncles] (plus an empty withdrawals
// list when the header carries a withdrawals root). A legacy transaction is
// an RLP list inline; a typed transaction is its EIP-2718 envelope wrapped as
// an RLP string. N42's verifiers, rewards and zkproof are not included.

// strSize is the RLP-encoded size of a byte string of n bytes that is not a
// single byte below 0x80 (an EIP-2718 envelope never is).
func strSize(n uint64) uint64 { return headSize(n) + n }

// headSize is the size of an RLP string or list prefix for a payload of n.
func headSize(n uint64) uint64 {
	if n < 56 {
		return 1
	}
	return 1 + uint64(lenBytes(n))
}

func lenBytes(n uint64) int {
	c := 0
	for ; n > 0; n >>= 8 {
		c++
	}
	return c
}

func isLegacy(enc []byte) bool { return len(enc) > 0 && enc[0] >= 0xc0 }

func txItemSize(enc []byte) uint64 {
	if isLegacy(enc) {
		return uint64(len(enc))
	}
	return strSize(uint64(len(enc)))
}

// listPayload is the payload size of the block list.
func ethBlockPayload(hdrLen int, encs [][]byte, withdrawals bool) (payload, txPayload uint64) {
	for _, e := range encs {
		txPayload += txItemSize(e)
	}
	payload = uint64(hdrLen) + headSize(txPayload) + txPayload + 1 // + empty uncles
	if withdrawals {
		payload++
	}
	return
}

// ethBlockSize returns len(ethBlockEncode(...)) without building it.
func ethBlockSize(hdrLen int, encs [][]byte, withdrawals bool) uint64 {
	p, _ := ethBlockPayload(hdrLen, encs, withdrawals)
	return headSize(p) + p
}

func appendHead(b []byte, short, long byte, n uint64) []byte {
	if n < 56 {
		return append(b, short+byte(n))
	}
	k := lenBytes(n)
	b = append(b, long+byte(k))
	for i := k - 1; i >= 0; i-- {
		b = append(b, byte(n>>(8*uint(i))))
	}
	return b
}

// ethBlockEncode builds the eth-form block RLP from the encoded header and the
// EIP-2718 transaction encodings.
func ethBlockEncode(hdr []byte, encs [][]byte, withdrawals bool) []byte {
	payload, txPayload := ethBlockPayload(len(hdr), encs, withdrawals)
	out := make([]byte, 0, headSize(payload)+payload)
	out = appendHead(out, 0xc0, 0xf7, payload)
	out = append(out, hdr...)
	out = appendHead(out, 0xc0, 0xf7, txPayload)
	for _, e := range encs {
		if isLegacy(e) {
			out = append(out, e...)
		} else {
			out = appendHead(out, 0x80, 0xb7, uint64(len(e)))
			out = append(out, e...)
		}
	}
	out = append(out, 0xc0) // uncles
	if withdrawals {
		out = append(out, 0xc0)
	}
	return out
}
