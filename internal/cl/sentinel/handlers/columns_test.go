//go:build n42el

package handlers

import (
	"bytes"
	"context"
	"testing"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/persistence/blob_storage"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice"
	"github.com/n42blockchain/N42/internal/cl/sentinel/communication/ssz_snappy"
	"github.com/n42blockchain/N42/internal/cl/sentinel/handshake"
	"github.com/n42blockchain/N42/internal/cl/utils/eth_clock"
)

type columnStream struct {
	network.Stream
	buf bytes.Buffer
}

func (s *columnStream) Read(b []byte) (int, error)  { return s.buf.Read(b) }
func (s *columnStream) Write(b []byte) (int, error) { return s.buf.Write(b) }

type columnClock struct{ eth_clock.EthereumClock }

func (columnClock) GetCurrentEpoch() uint64                         { return 0 }
func (columnClock) CurrentForkDigest() (common.Bytes4, error)       { return common.Bytes4{1}, nil }
func (columnClock) ComputeForkDigest(uint64) (common.Bytes4, error) { return common.Bytes4{2}, nil }

type columnChain struct {
	forkchoice.ForkChoiceStorageReader
}

func (columnChain) Ancestor(r common.Hash, slot uint64) forkchoice.ForkChoiceNode {
	return forkchoice.ForkChoiceNode{Root: r}
}
func (columnChain) GetHeader(root common.Hash) (*cltypes.BeaconBlockHeader, bool) {
	return &cltypes.BeaconBlockHeader{Slot: 8}, root == common.Hash{7}
}

type heldColumn struct{ blob_storage.NoopColumnStore }

func (heldColumn) ReadColumnSidecarByColumnIndex(_ context.Context, slot uint64, root common.Hash, i int64) (*cltypes.DataColumnSidecar, error) {
	if i != 4 || slot != 8 || root != (common.Hash{7}) {
		return nil, nil
	}
	x := cltypes.NewDataColumnSidecarWithVersion(clparams.GloasVersion)
	x.Index = 4
	x.Slot = slot
	x.BeaconBlockRoot = root
	return x, nil
}
func TestServeColumns(t *testing.T) {
	cfg := &clparams.MainnetBeaconConfig
	if clparams.GetBeaconConfig() == nil {
		clparams.InitGlobalStaticConfig(cfg, &clparams.CaplinConfig{})
	}
	h := handshake.New(t.Context(), columnClock{}, cfg, nil, nil)
	h.SetStatus(&cltypes.Status{HeadRoot: common.Hash{7}, HeadSlot: 8})
	c := ConsensusHandlers{ctx: t.Context(), hs: h, beaconConfig: cfg, ethClock: columnClock{}, forkChoiceReader: columnChain{}, dataColumnStorage: heldColumn{}}
	for _, byRoot := range []bool{false, true} {
		for _, i := range []uint64{4, 6} {
			s := new(columnStream)
			indices := solid.NewUint64ListSSZ(128)
			indices.Append(i)
			var err error
			if byRoot {
				req := solid.NewDynamicListSSZ[*cltypes.DataColumnsByRootIdentifier](1)
				req.Append(&cltypes.DataColumnsByRootIdentifier{BlockRoot: common.Hash{7}, Columns: indices})
				if err = ssz_snappy.EncodeAndWrite(s, req); err == nil {
					err = c.columnsByRoot(s)
				}
			} else {
				req := &cltypes.ColumnSidecarsByRangeRequest{StartSlot: 8, Count: 1, Columns: indices}
				if err = ssz_snappy.EncodeAndWrite(s, req); err == nil {
					err = c.columnsByRange(s)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if i == 6 {
				if s.buf.Len() != 0 {
					t.Fatal("returned unheld column")
				}
				continue
			}
			if !bytes.Equal(s.buf.Next(5), []byte{0, 2, 0, 0, 0}) {
				t.Fatalf("bad prefix byRoot=%t", byRoot)
			}
			x := new(cltypes.DataColumnSidecar)
			if err := ssz_snappy.DecodeAndReadNoForkDigest(s, x, clparams.GloasVersion); err != nil || x.Index != 4 || x.Slot != 8 || x.BeaconBlockRoot != (common.Hash{7}) {
				t.Fatalf("bad response %v", err)
			}
		}
	}
}
