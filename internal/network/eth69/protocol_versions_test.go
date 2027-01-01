package eth69

import (
	"reflect"
	"testing"
)

// The node advertises only the eth versions it speaks to spec. eth/70
// (EIP-7975 partial receipts) and eth/71 (EIP-7928 block access lists) stay
// off until they are implemented; geth, reth and erigon all speak eth/69.
func TestAdvertisedProtocolVersionsArePinned(t *testing.T) {
	if want := []uint{ETH71, ETH69, ETH68}; !reflect.DeepEqual(ProtocolVersions, want) {
		t.Fatalf("ProtocolVersions = %v, want %v", ProtocolVersions, want)
	}
	if ProtocolVersion != ETH69 {
		t.Fatalf("current protocol = %d, want eth/69", ProtocolVersion)
	}
	if IsProtocolVersionSupported(ETH70) {
		t.Fatal("eth/70 must not be supported")
	}
	if _, err := GetProtocolLength(ETH70); err == nil {
		t.Fatal("eth/70 must have no protocol length")
	}
}

// The protocol length bounds the message codes a peer may send: devp2p rejects
// any code at or above it. Every advertised version must cover receipts and,
// from eth/69, BlockRangeUpdate; only eth/71 covers the block access lists.
func TestProtocolLengthsCoverAdvertisedVersions(t *testing.T) {
	want := map[uint]uint64{
		ETH68: 17,
		ETH69: 18,
		ETH71: 20,
	}
	for _, version := range ProtocolVersions {
		got, err := GetProtocolLength(version)
		if err != nil {
			t.Fatalf("version %d: %v", version, err)
		}
		if got != want[version] {
			t.Fatalf("version %d length = %d, want %d", version, got, want[version])
		}
		if uint64(ReceiptsMsg) >= got || uint64(GetReceiptsMsg) >= got {
			t.Fatalf("version %d length %d excludes the receipts messages", version, got)
		}
		if version >= ETH69 && uint64(BlockRangeUpdateMsg) >= got {
			t.Fatalf("version %d length %d excludes BlockRangeUpdate", version, got)
		}
		if covers := uint64(BlockAccessListsMsg) < got; covers != (version >= ETH71) {
			t.Fatalf("version %d length %d: covers the block access lists = %v", version, got, covers)
		}
	}
}
