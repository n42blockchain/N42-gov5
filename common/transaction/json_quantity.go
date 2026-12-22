// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package transaction

import "github.com/n42blockchain/N42/common/hexutil"

// MarshalJSON implements json.Marshaler. It keeps the uint256 quantities in
// the 0x hex form, with the default keys and order, whatever holiman/uint256
// version is linked (v1.3 marshals decimal); the default decoder accepts hex
// under every version.
func (auth Authorization) MarshalJSON() ([]byte, error) {
	type plain Authorization
	return hexutil.MarshalJSONHexU256(plain(auth))
}
