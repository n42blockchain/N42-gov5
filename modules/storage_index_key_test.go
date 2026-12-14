package modules

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestStorageIndexChunkKeyPlainAndLegacy(t *testing.T) {
	address := bytes.Repeat([]byte{0x12}, 20)
	slot := bytes.Repeat([]byte{0xab, 0x34}, 16)
	plain := PlainGenerateCompositeStorageKey(address, slot)
	legacy := append(append(append([]byte{}, address...), 0, 3), slot...)
	for _, key := range [][]byte{plain, legacy} {
		got := StorageIndexChunkKey(key, 9)
		if len(got) != 60 || !bytes.Equal(got[:52], plain) || binary.BigEndian.Uint64(got[52:]) != 9 {
			t.Fatalf("incorrect history key %x for %x", got, key)
		}
	}
}
