package encoder

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"sync"

	"github.com/golang/snappy"
	"github.com/n42blockchain/N42/log"
	fastssz "github.com/prysmaticlabs/fastssz"
)

var _ NetworkEncoding = (*SszNetworkEncoder)(nil)

// MaxGossipSize is the maximum allowed size for gossip messages (1 MiB by
// default). It caps the practical block size: a block whose encoded gossip
// message exceeds it cannot propagate, so validators never import it, never
// vote, and the chain livelocks. N42_MAX_GOSSIP_MB raises it for high-gas-limit
// throughput testing — every node in the network MUST use the same value.
var MaxGossipSize = sizeFromEnvMB("N42_MAX_GOSSIP_MB", 1<<20)

// MaxChunkSize is the default maximum allowed size for ordinary RPC chunks.
// Block transfer protocols use MaxBlockChunkSize so raising the throughput
// profile does not widen memory exposure for unrelated RPC methods.
var MaxChunkSize = uint64(1 << 20)

// MaxBlockChunkSize is the block-only stream cap, never below the 64 MiB
// default that preserves the HotStuff cross-client stress profile.
//
// N42_MAX_GOSSIP_MB can raise it but deliberately cannot lower it. The gossip
// cap bounds what a producer may seal from now on; this one bounds what a peer
// may fetch from a chain that already exists. Blocks sealed under a larger cap
// stay in that chain forever, so lowering this only makes them unservable --
// and a node that falls behind across such a block then has no way back. That
// stranded a validator for hundreds of blocks while the chain ran on without
// it. Lowering it protects nothing either: the blocks are already on disk.
//
// Producers are unaffected, because MaxWireMessageSize takes the smaller of the
// two bounds and so still follows the gossip cap down.
var MaxBlockChunkSize = maxUint64(sizeFromEnvMB("N42_MAX_GOSSIP_MB", 64<<20), 64<<20)

// StandardBlockBytes is the common N42 sync standard's chain-level block cap
// (MAX_BLOCK_BYTES, the decoded RLP block). The Rust clients refuse any block
// chunk above it.
const StandardBlockBytes = uint64(64 << 20)

// WarnIfBlockCapNonStandard logs when N42_MAX_GOSSIP_MB lifts the block chunk
// cap above the standard 64 MiB. It does not change the cap: lowering it would
// strand blocks already in the chain (see MaxBlockChunkSize). A block larger
// than the standard cap is refused by n42-26 and n42-rs peers, so a mixed
// network must keep the variable at or below 64.
func WarnIfBlockCapNonStandard() {
	if MaxBlockChunkSize > StandardBlockBytes {
		log.Warn("N42_MAX_GOSSIP_MB raises the block chunk cap above the 64 MiB network standard; "+
			"n42-26 and n42-rs peers refuse blocks above 64 MiB, keep it <= 64 on a mixed network",
			"capMiB", MaxBlockChunkSize>>20)
	}
}

// SetMaxBlockBytes makes n the only block-size bound of the p2p layer: the
// gossip cap (and with it the pubsub router cap, see MaxGossipWireSize) and
// the block chunk cap of every block stream (push, by-hash, ranges) both
// become n, so MaxWireMessageSize, and the producer budget derived from it,
// is n too. Profile 1 (mixed production standard B15/AM2) calls it once at
// start-up with the genesis maxBlockBytes, before the p2p service starts;
// N42_MAX_GOSSIP_MB is refused on such a chain. A chain outside the profile
// never calls it and keeps the env-driven caps above. n = 0 is ignored.
func SetMaxBlockBytes(n uint64) {
	if n == 0 {
		return
	}
	MaxGossipSize = n
	MaxBlockChunkSize = n
}

func maxUint64(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}

// MaxWireMessageSize returns the largest payload the p2p layer can carry on
// EITHER delivery path: gossip (EncodeGossip, bounded by MaxGossipSize) or a
// direct block stream (EncodeWithMaxLengthLimit, bounded by
// MaxBlockChunkSize). Both bounds are checked against the UNCOMPRESSED
// serialized bytes — snappy is applied after the check — so producers must
// size their payload before compression.
//
// Block producers derive their packing budget from this so a sealed block is
// never too large to propagate (an unpropagatable block livelocks HotStuff:
// followers cannot import it, import-gated voting never fires, no quorum ever
// forms). Raising N42_MAX_GOSSIP_MB automatically raises the packing budget.
func MaxWireMessageSize() uint64 {
	if MaxBlockChunkSize < MaxGossipSize {
		return MaxBlockChunkSize
	}
	return MaxGossipSize
}

// MaxGossipWireSize is the largest number of bytes a legal gossip message can
// occupy ON THE WIRE, i.e. the cap the pubsub router must be configured with.
//
// It is NOT MaxGossipSize. EncodeGossip bounds the UNCOMPRESSED payload and then
// snappy-encodes it, and snappy expands incompressible input, so a payload that
// is legal by MaxGossipSize can serialize to more bytes than that. Configuring
// the router at MaxGossipSize would make the router drop messages this encoder
// considers valid. Widening it costs nothing in safety: DecodeGossip still
// rejects anything whose DECODED size exceeds MaxGossipSize.
func MaxGossipWireSize() uint64 {
	if n := snappy.MaxEncodedLen(int(MaxGossipSize)); n > 0 {
		return uint64(n)
	}
	// snappy.MaxEncodedLen returns -1 once the source exceeds ~3.7 GiB. Passing
	// that through would wrap to a negative router cap and silently reject every
	// gossip message — the exact failure this bound exists to prevent. Reproduce
	// snappy's formula in uint64 instead, where no realistic value can overflow.
	return 32 + MaxGossipSize + MaxGossipSize/6
}

// sizeFromEnvMB reads a size in MiB from env, falling back to def bytes when
// unset or invalid.
func sizeFromEnvMB(name string, def uint64) uint64 {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.ParseUint(v, 10, 32); err == nil && n > 0 {
			return n << 20
		}
	}
	return def
}

var bufWriterPool = new(sync.Pool)
var bufReaderPool = new(sync.Pool)

// SszNetworkEncoder supports p2p networking encoding using SSZ
// with snappy compression.
type SszNetworkEncoder struct{}

// ProtocolSuffixSSZSnappy is the suffix appended to protocol IDs to identify SSZ+snappy encoding.
const ProtocolSuffixSSZSnappy = "ssz_snappy"

// EncodeGossip serializes msg via SSZ, validates the size, compresses with
// snappy, and writes the result to w.
func (SszNetworkEncoder) EncodeGossip(w io.Writer, msg fastssz.Marshaler) (int, error) {
	if msg == nil {
		return 0, nil
	}
	b, err := msg.MarshalSSZ()
	if err != nil {
		return 0, err
	}
	if uint64(len(b)) > MaxGossipSize {
		return 0, fmt.Errorf("gossip message exceeds max gossip size: %d bytes > %d bytes", len(b), MaxGossipSize)
	}
	b = snappy.Encode(nil, b)
	return w.Write(b)
}

// EncodeWithMaxLength serializes msg via SSZ, prefixes the stream with a
// varint-encoded length, and writes snappy-compressed data to w.
// Returns an error if the serialized message exceeds MaxChunkSize.
func (SszNetworkEncoder) EncodeWithMaxLength(w io.Writer, msg fastssz.Marshaler) (int, error) {
	return EncodeWithMaxLengthLimit(w, msg, MaxChunkSize)
}

// EncodeWithMaxLengthLimit is the same wire format as EncodeWithMaxLength but
// allows block-only protocols to use their dedicated, explicitly bounded cap.
func EncodeWithMaxLengthLimit(w io.Writer, msg fastssz.Marshaler, maxChunkSize uint64) (int, error) {
	if msg == nil {
		return 0, nil
	}
	b, err := msg.MarshalSSZ()
	if err != nil {
		return 0, err
	}
	if uint64(len(b)) > maxChunkSize {
		return 0, fmt.Errorf("encoded message size %d exceeds max chunk size %d", len(b), maxChunkSize)
	}
	if _, err = w.Write(EncodeVarint(uint64(len(b)))); err != nil {
		return 0, err
	}
	return writeSnappyBuffer(w, b)
}

// DecodeGossip decompresses a snappy-encoded gossip message and unmarshals
// the result via SSZ into dst.
func (SszNetworkEncoder) DecodeGossip(b []byte, dst fastssz.Unmarshaler) error {
	decoded, err := DecodeSnappy(b, MaxGossipSize)
	if err != nil {
		return err
	}
	return dst.UnmarshalSSZ(decoded)
}

// maxSnappyRatio is above what one byte of a snappy block can decode to: the
// densest element is a copy of 64 bytes in 3.
const maxSnappyRatio = 22

// DecodeSnappy decompresses a snappy message, returning an error if the
// decoded size exceeds maxSize. The announced size is reserved only when the
// message is long enough to decode to it.
func DecodeSnappy(msg []byte, maxSize uint64) ([]byte, error) {
	if _, err := snappySize(msg, maxSize); err != nil {
		return nil, err
	}
	return snappy.Decode(nil, msg)
}

// snappySize is the size a snappy message announces, when it is at most maxSize
// and the message is long enough for it.
func snappySize(msg []byte, maxSize uint64) (uint64, error) {
	size, err := snappy.DecodedLen(msg)
	if err != nil {
		return 0, err
	}
	if uint64(size) > maxSize {
		return 0, fmt.Errorf("snappy message exceeds max size: %d bytes > %d bytes", size, maxSize)
	}
	if uint64(size) > uint64(len(msg))*maxSnappyRatio {
		return 0, fmt.Errorf("snappy message of %d bytes announces %d: %w", len(msg), size, snappy.ErrCorrupt)
	}
	return uint64(size), nil
}

// DecodeSnappyHead decodes the first n bytes of a snappy message, all of them
// when it has fewer, and returns the size the message announces. It works on no
// more of the message than these bytes need and doesn't check the rest.
func DecodeSnappyHead(msg []byte, maxSize uint64, n int) (head []byte, total uint64, err error) {
	if total, err = snappySize(msg, maxSize); err != nil {
		return nil, 0, err
	}
	_, k := binary.Uvarint(msg)
	src, want := msg[k:], int(min(total, uint64(n)))
	head = make([]byte, 0, want)
	for len(head) < want {
		if len(src) == 0 {
			return nil, 0, snappy.ErrCorrupt
		}
		tag := src[0]
		length, offset, used := 1+int(tag>>2), 0, 1
		switch tag & 3 {
		case 0: // literal; above 60 the length follows in 1 to 4 bytes
			if ext := length - 60; ext > 0 {
				if used += ext; len(src) < used {
					return nil, 0, snappy.ErrCorrupt
				}
				length = 0
				for i := ext; i > 0; i-- {
					length = length<<8 | int(src[i])
				}
				length++
			}
			if src = src[used:]; length > len(src) {
				return nil, 0, snappy.ErrCorrupt
			}
			head = append(head, src[:min(length, want-len(head))]...)
			src = src[length:]
			continue
		case 1:
			used = 2
		case 2:
			used = 3
		case 3:
			used = 5
		}
		if len(src) < used {
			return nil, 0, snappy.ErrCorrupt
		}
		switch used {
		case 2:
			length, offset = 4+int(tag>>2&7), int(tag&0xe0)<<3|int(src[1])
		case 3:
			offset = int(binary.LittleEndian.Uint16(src[1:]))
		case 5:
			offset = int(binary.LittleEndian.Uint32(src[1:]))
		}
		src = src[used:]
		if offset == 0 || offset > len(head) {
			return nil, 0, snappy.ErrCorrupt
		}
		for ; length > 0 && len(head) < want; length-- {
			head = append(head, head[len(head)-offset])
		}
	}
	return head, total, nil
}

// DecodeWithMaxLength reads a varint length prefix from r, then reads and
// decompresses the snappy-encoded payload, and unmarshals it via SSZ into dst.
// Returns an error if the declared message length exceeds MaxChunkSize.
func (e SszNetworkEncoder) DecodeWithMaxLength(r io.Reader, dst fastssz.Unmarshaler) error {
	return DecodeWithMaxLengthLimit(r, dst, MaxChunkSize)
}

const (
	// readFirstStep is the first buffer of ReadInSteps, and readStep how many
	// times longer the next one is.
	readFirstStep = 64 << 10
	readStep      = 8
)

// ReadInSteps reads n bytes from r. n is only announced, so the buffer grows with
// what has come: it is never longer than readFirstStep or readStep times that.
func ReadInSteps(r io.Reader, n uint64) ([]byte, error) { return readInSteps(r, n, nil) }

// headError is an error of the callback of DecodeWithHead.
type headError struct{ error }

func readInSteps(r io.Reader, n uint64, onHead func(head []byte, total uint64) error) ([]byte, error) {
	buf := make([]byte, min(n, readFirstStep))
	for got := 0; ; {
		if _, err := io.ReadFull(r, buf[got:]); err != nil {
			if got > 0 && err == io.EOF { // it ended with a step
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		if got == 0 && onHead != nil {
			if err := onHead(buf, n); err != nil {
				return nil, headError{err}
			}
		}
		got = len(buf)
		if uint64(got) == n {
			return buf, nil
		}
		next := make([]byte, min(n, uint64(got)*readStep))
		copy(next, buf)
		buf = next
	}
}

// DecodeWithMaxLengthLimit decodes the standard varint + framed-Snappy wire
// format with a protocol-specific uncompressed-size cap.
func DecodeWithMaxLengthLimit(r io.Reader, dst fastssz.Unmarshaler, maxChunkSize uint64) error {
	return DecodeWithHead(r, dst, maxChunkSize, nil)
}

// DecodeWithHead is DecodeWithMaxLengthLimit that calls onHead, when it is not
// nil, with the first bytes of the payload (up to 64 KiB) and its announced
// length, before it reads or reserves the rest. An error of onHead ends the read
// and is returned as it is.
func DecodeWithHead(r io.Reader, dst fastssz.Unmarshaler, maxChunkSize uint64, onHead func(head []byte, total uint64) error) error {
	msgLen, err := readVarint(r)
	if err != nil {
		return fmt.Errorf("failed to read varint: %w", err)
	}
	if msgLen > maxChunkSize {
		return fmt.Errorf("message length %d exceeds max chunk size %d", msgLen, maxChunkSize)
	}
	if msgLen > uint64(math.MaxInt) {
		return fmt.Errorf("message length %d exceeds maximum int value", msgLen)
	}

	msgMax, err := (SszNetworkEncoder{}).MaxLength(msgLen)
	if err != nil {
		return err
	}

	snappyReader := newBufferedReader(io.LimitReader(r, int64(msgMax)))
	defer bufReaderPool.Put(snappyReader)

	buf, err := readInSteps(snappyReader, msgLen, onHead)
	if err != nil {
		var refused headError
		if errors.As(err, &refused) {
			return refused.error
		}
		return fmt.Errorf("failed to read snappy data (expected %d bytes, msgMax=%d): %w", msgLen, msgMax, err)
	}
	if err := dst.UnmarshalSSZ(buf); err != nil {
		return fmt.Errorf("SSZ unmarshal failed (type=%T, bufLen=%d): %w", dst, len(buf), err)
	}
	return nil
}

// ProtocolSuffix returns the protocol ID suffix for SSZ+snappy encoding.
func (SszNetworkEncoder) ProtocolSuffix() string {
	return "/" + ProtocolSuffixSSZSnappy
}

// MaxLength returns the maximum possible snappy-encoded length for the given
// uncompressed payload size.
func (SszNetworkEncoder) MaxLength(length uint64) (int, error) {
	if length > uint64(math.MaxInt) {
		return 0, fmt.Errorf("length %d exceeds maximum int value", length)
	}
	maxLen := snappy.MaxEncodedLen(int(length))
	if maxLen < 0 {
		return 0, fmt.Errorf("max encoded length is negative: %d", maxLen)
	}
	return maxLen, nil
}

// writeSnappyBuffer writes b through a pooled snappy buffered writer.
func writeSnappyBuffer(w io.Writer, b []byte) (int, error) {
	bufWriter := newBufferedWriter(w)
	defer bufWriterPool.Put(bufWriter)

	num, err := bufWriter.Write(b)
	if err != nil {
		_ = bufWriter.Close()
		return 0, err
	}
	return num, bufWriter.Close()
}

// newBufferedReader returns a snappy.Reader from the pool, or creates a new one.
func newBufferedReader(r io.Reader) *snappy.Reader {
	if v := bufReaderPool.Get(); v != nil {
		if reader, ok := v.(*snappy.Reader); ok {
			reader.Reset(r)
			return reader
		}
	}
	return snappy.NewReader(r)
}

// newBufferedWriter returns a snappy.Writer from the pool, or creates a new one.
func newBufferedWriter(w io.Writer) *snappy.Writer {
	if v := bufWriterPool.Get(); v != nil {
		if writer, ok := v.(*snappy.Writer); ok {
			writer.Reset(w)
			return writer
		}
	}
	return snappy.NewBufferedWriter(w)
}
