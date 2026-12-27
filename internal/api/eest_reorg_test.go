// eest_reorg_test.go runs the steps of a blockchain_tests_engine_reorg fixture
// as Hive's eels/consume-reorg does: an answer must match one of the outcomes
// the step lists, and that outcome's branch runs next. Engine requests go to an
// in-process JSON-RPC server, eth requests to eth-el's public RPC service.

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/params"
	"github.com/n42blockchain/N42/tests/eest"
)

// EESTPublicRPC starts eth-el's public RPC service over a node's chaindata and
// pool. eest_publicrpc_test.go sets it: that package imports this one.
var EESTPublicRPC func(*params.ChainConfig, consensus.Engine, kv.RwDB, common.ITxsPool) (url string, stop func() error, err error)

type eestReorgStep struct {
	Type     string                     `json:"type"`
	Expect   json.RawMessage            `json:"expect"`
	Branches map[string][]eestReorgStep `json:"branches"`

	Block      string          `json:"block"`   // newPayload, assertReceipt
	Version    string          `json:"version"` // forkchoiceUpdated, getPayload
	Head       string          `json:"head"`
	Safe       string          `json:"safe"`
	Finalized  string          `json:"finalized"`
	Attributes json.RawMessage `json:"payloadAttributes"`
	Bind       string          `json:"bind"`
	Parent     string          `json:"parent"`
	Include    []eestTxRef     `json:"transactionsInclude"`
	Exclude    []eestTxRef     `json:"transactionsExclude"`
	Latest     string          `json:"latest"`

	Blocks    json.RawMessage            `json:"blocks"` // assertCanonical, assertLogs
	At        string                     `json:"at"`
	Accounts  map[string]eestAccountWant `json:"accounts"`
	Tx        eestTxRef                  `json:"tx"`
	Status    string                     `json:"status"`
	Included  string                     `json:"includedIn"`
	Address   string                     `json:"address"`
	FromBlock string                     `json:"fromBlock"`
	ToBlock   string                     `json:"toBlock"`
}

type eestAccountWant struct {
	Balance *eest.Big            `json:"balance"`
	Nonce   *eest.Big            `json:"nonce"`
	Code    *string              `json:"code"`
	Storage map[string]*eest.Big `json:"storage"`
}

type eestTxRef struct {
	Block string      `json:"block"`
	Index eest.Uint64 `json:"index"`
}

type eestOutcome struct {
	ID              string  `json:"id"`
	Status          string  `json:"status"`
	LatestValidHash *string `json:"latestValidHash"`
	ErrorCode       string  `json:"errorCode"`
	AnyError        bool    `json:"anyError"`
	HeadMoved       *bool   `json:"headMoved"`
	ValidationError string  `json:"validationError"`
	PayloadID       string  `json:"payloadId"`
}

type eestReorgBlock struct {
	Payload eestEngineCallJSON `json:"payload"`
}

type eestPayloadHead struct {
	BlockHash    types.Hash      `json:"blockHash"`
	ParentHash   types.Hash      `json:"parentHash"`
	BlockNumber  string          `json:"blockNumber"`
	Transactions []hexutil.Bytes `json:"transactions"`
	Timestamp    string          `json:"timestamp"`
	PrevRandao   string          `json:"prevRandao"`
}

type eestReorgRunner struct {
	engine     *jsonrpc.Client
	eth        *jsonrpc.Client
	genesis    types.Hash
	blocks     map[string]eestReorgBlock
	heads      map[string]eestPayloadHead
	payloadID  *string
	attributes json.RawMessage
}

func runEESTReorgSteps(n *eestNode, fx *eestBlockchainFixture) error {
	if len(fx.Steps) == 0 {
		return errors.New("fixture has no steps")
	}
	r := &eestReorgRunner{genesis: fx.GenesisHeader.Hash, heads: map[string]eestPayloadHead{}}
	if err := json.Unmarshal(fx.Blocks, &r.blocks); err != nil {
		return err
	}
	for label, b := range r.blocks {
		if err := r.setHead(label, b.Payload.Params[0]); err != nil {
			return err
		}
	}
	srv := jsonrpc.NewServer()
	defer srv.Stop()
	for _, svc := range []any{n.v1, n.blob, n.v4} {
		if err := srv.RegisterName("engine", svc); err != nil {
			return err
		}
	}
	r.engine = jsonrpc.DialInProc(srv)
	defer r.engine.Close()
	url, stop, err := EESTPublicRPC(n.cfg, n.core.engine, n.db, n.pool)
	if err != nil {
		return err
	}
	defer stop()
	if r.eth, err = jsonrpc.Dial(url); err != nil {
		return err
	}
	defer r.eth.Close()
	return r.run(fx.Steps)
}

func (r *eestReorgRunner) setHead(label string, payload json.RawMessage) error {
	var h eestPayloadHead
	if err := json.Unmarshal(payload, &h); err != nil {
		return fmt.Errorf("block %s: %w", label, err)
	}
	r.heads[label] = h
	return nil
}

func (r *eestReorgRunner) hash(label string) (types.Hash, error) {
	switch label {
	case "zero":
		return types.Hash{}, nil
	case "genesis":
		return r.genesis, nil
	}
	h, ok := r.heads[label]
	if !ok {
		return types.Hash{}, fmt.Errorf("unknown block label %q", label)
	}
	return h.BlockHash, nil
}

func (r *eestReorgRunner) call(dst any, method string, args ...any) error {
	client := r.eth
	if strings.HasPrefix(method, "engine_") {
		client = r.engine
	}
	return client.CallContext(context.Background(), dst, method, args...)
}

func (r *eestReorgRunner) run(steps []eestReorgStep) error {
	for i := range steps {
		s := &steps[i]
		next, err := r.step(s)
		if err != nil {
			return fmt.Errorf("step %d/%d %s: %w", i+1, len(steps), s.Type, err)
		}
		if err := r.run(next); err != nil {
			return fmt.Errorf("step %d/%d %s: %w", i+1, len(steps), s.Type, err)
		}
	}
	return nil
}

func (r *eestReorgRunner) step(s *eestReorgStep) ([]eestReorgStep, error) {
	switch s.Type {
	case "newPayload":
		b, ok := r.blocks[s.Block]
		if !ok {
			return nil, fmt.Errorf("unknown block label %q", s.Block)
		}
		args := make([]any, len(b.Payload.Params))
		for i, p := range b.Payload.Params {
			args[i] = p
		}
		var status PayloadStatusV1
		err := r.call(&status, "engine_newPayloadV"+b.Payload.NewPayloadVersion, args...)
		return r.outcome(s, &status, nil, err)

	case "forkchoiceUpdated":
		var fc ForkchoiceStateV1
		for label, dst := range map[*string]*types.Hash{&s.Head: &fc.HeadBlockHash, &s.Safe: &fc.SafeBlockHash, &s.Finalized: &fc.FinalizedBlockHash} {
			h, err := r.hash(*label)
			if err != nil {
				return nil, err
			}
			*dst = h
		}
		var attributes any
		if len(s.Attributes) > 0 {
			attributes = s.Attributes
		}
		var resp struct {
			PayloadStatus PayloadStatusV1 `json:"payloadStatus"`
			PayloadID     *string         `json:"payloadId"`
		}
		err := r.call(&resp, "engine_forkchoiceUpdatedV"+s.Version, &fc, attributes)
		if err == nil {
			r.payloadID, r.attributes = resp.PayloadID, s.Attributes
		}
		return r.outcome(s, &resp.PayloadStatus, resp.PayloadID, err)

	case "getPayload":
		return nil, r.getPayload(s)

	case "assertHead":
		for tag, label := range map[string]string{"latest": s.Latest, "safe": s.Safe, "finalized": s.Finalized} {
			if label == "" {
				continue
			}
			if err := r.checkBlock(tag, &label); err != nil {
				return nil, err
			}
		}
		return nil, nil

	case "assertCanonical":
		var want map[string]*string
		if err := json.Unmarshal(s.Blocks, &want); err != nil {
			return nil, err
		}
		for number, label := range want {
			if err := r.checkBlock(number, label); err != nil {
				return nil, err
			}
		}
		return nil, nil

	case "assertState":
		return nil, r.checkState(s)

	case "assertReceipt":
		hash, err := r.txHash(s.Tx)
		if err != nil {
			return nil, err
		}
		var got *struct {
			BlockHash types.Hash  `json:"blockHash"`
			Status    eest.Uint64 `json:"status"`
		}
		if err := r.call(&got, "eth_getTransactionReceipt", hash); err != nil {
			return nil, err
		}
		if s.Block == "" || got == nil {
			if s.Block != "" || got != nil {
				return nil, fmt.Errorf("receipt of %v is %v, want block %q", s.Tx, got, s.Block)
			}
			return nil, nil
		}
		want, err := r.hash(s.Block)
		if err != nil {
			return nil, err
		}
		if got.BlockHash != want {
			return nil, fmt.Errorf("receipt of %v is in %s, want %s %s", s.Tx, got.BlockHash, s.Block, want)
		}
		if s.Status != "" {
			if status, err := eest.ParseBig(s.Status); err != nil || status.Uint64() != uint64(got.Status) {
				return nil, fmt.Errorf("receipt status of %v is %d, want %s", s.Tx, got.Status, s.Status)
			}
		}
		return nil, nil

	case "assertLogs":
		var labels []string
		if err := json.Unmarshal(s.Blocks, &labels); err != nil {
			return nil, err
		}
		var got, want []string
		for _, label := range labels {
			h, err := r.hash(label)
			if err != nil {
				return nil, err
			}
			want = append(want, h.Hex())
		}
		var logs []struct {
			BlockHash types.Hash `json:"blockHash"`
		}
		if err := r.call(&logs, "eth_getLogs", map[string]string{"address": s.Address, "fromBlock": s.FromBlock, "toBlock": s.ToBlock}); err != nil {
			return nil, err
		}
		for _, l := range logs {
			got = append(got, l.BlockHash.Hex())
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			return nil, fmt.Errorf("logs are from %v, want %v", got, want)
		}
		return nil, nil

	case "sendRawTransaction":
		raw, err := r.tx(s.Tx)
		if err != nil {
			return nil, err
		}
		var want []string
		if err := json.Unmarshal(s.Expect, &want); err != nil {
			return nil, err
		}
		got := "accepted"
		if err = r.call(nil, "eth_sendRawTransaction", raw); err != nil {
			var rpcErr jsonrpc.Error
			if !errors.As(err, &rpcErr) {
				return nil, err
			}
			got = "rejected"
		}
		if !slices.Contains(want, got) {
			return nil, fmt.Errorf("tx %v was %s (%v), want %v", s.Tx, got, err, want)
		}
		return nil, nil

	case "assertTxStatus":
		hash, err := r.txHash(s.Tx)
		if err != nil {
			return nil, err
		}
		var want []string
		if err := json.Unmarshal(s.Expect, &want); err != nil {
			return nil, err
		}
		if len(want) == 0 {
			return nil, errors.New("no expected status")
		}
		// The first status is the preferred one; a transaction may take a
		// while to get back into the pool.
		var got string
		var in types.Hash
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			var tx *struct {
				BlockHash *types.Hash `json:"blockHash"`
			}
			if err := r.call(&tx, "eth_getTransactionByHash", hash); err != nil {
				return nil, err
			}
			switch {
			case tx == nil:
				got = "dropped"
			case tx.BlockHash == nil:
				got = "pending"
			default:
				got, in = "included", *tx.BlockHash
			}
			if got == want[0] || time.Now().After(deadline) {
				break
			}
		}
		if !slices.Contains(want, got) {
			return nil, fmt.Errorf("tx %v is %s, want %v", s.Tx, got, want)
		}
		if got == "included" && s.Included != "" {
			if h, err := r.hash(s.Included); err != nil || in != h {
				return nil, fmt.Errorf("tx %v is in %s, want %s", s.Tx, in, s.Included)
			}
		}
		return nil, nil
	}
	return nil, fmt.Errorf("unsupported step type %q", s.Type)
}

// outcome returns the branch of the first listed outcome the answer matches.
func (r *eestReorgRunner) outcome(s *eestReorgStep, status *PayloadStatusV1, payloadID *string, callErr error) ([]eestReorgStep, error) {
	var expect []eestOutcome
	if err := json.Unmarshal(s.Expect, &expect); err != nil {
		return nil, err
	}
	code := ""
	if callErr != nil {
		var rpcErr jsonrpc.Error
		if !errors.As(callErr, &rpcErr) {
			return nil, callErr
		}
		code = strconv.Itoa(rpcErr.ErrorCode())
	}
	for i := range expect {
		o := &expect[i]
		ok, err := r.matches(s, o, status, payloadID, code)
		if err != nil {
			return nil, err
		}
		if ok {
			return s.Branches[o.ID], nil
		}
	}
	return nil, fmt.Errorf("answer %s latestValidHash %v payloadId %v error %v matches none of %s",
		statusString(status), status.LatestValidHash, payloadID, callErr, s.Expect)
}

func (r *eestReorgRunner) matches(s *eestReorgStep, o *eestOutcome, status *PayloadStatusV1, payloadID *string, code string) (bool, error) {
	if o.ErrorCode != "" || o.AnyError || code != "" {
		return code != "" && (o.AnyError || o.ErrorCode == code), nil
	}
	if o.Status != "" && o.Status != status.Status {
		return false, nil
	}
	if o.LatestValidHash != nil && *o.LatestValidHash != "any" {
		if *o.LatestValidHash == "null" {
			if status.LatestValidHash != nil {
				return false, nil
			}
		} else {
			want, err := r.hash(*o.LatestValidHash)
			if err != nil {
				return false, err
			}
			if status.LatestValidHash == nil || *status.LatestValidHash != want {
				return false, nil
			}
		}
	}
	if (o.ValidationError == "required" && status.ValidationError == nil) || (o.ValidationError == "none" && status.ValidationError != nil) ||
		(o.PayloadID == "nonNull" && payloadID == nil) || (o.PayloadID == "null" && payloadID != nil) {
		return false, nil
	}
	if o.HeadMoved != nil {
		head, err := r.blockHash("latest")
		if err != nil {
			return false, err
		}
		want, err := r.hash(s.Head)
		if err != nil {
			return false, err
		}
		return *o.HeadMoved == (head != nil && *head == want), nil
	}
	return true, nil
}

// getPayload fetches the payload the last forkchoiceUpdated started and binds
// it to a label, ready to be sent back with newPayload.
func (r *eestReorgRunner) getPayload(s *eestReorgStep) error {
	if r.payloadID == nil {
		return errors.New("no payload was started")
	}
	var resp struct {
		ExecutionPayload  json.RawMessage `json:"executionPayload"`
		ExecutionRequests json.RawMessage `json:"executionRequests"`
		BlobsBundle       struct {
			Commitments []json.RawMessage `json:"commitments"`
		} `json:"blobsBundle"`
	}
	if err := r.call(&resp, "engine_getPayloadV"+s.Version, *r.payloadID); err != nil {
		return err
	}
	if err := r.setHead(s.Bind, resp.ExecutionPayload); err != nil {
		return err
	}
	built := r.heads[s.Bind]
	parent, err := r.hash(s.Parent)
	if err != nil {
		return err
	}
	var want struct {
		Timestamp  string          `json:"timestamp"`
		PrevRandao string          `json:"prevRandao"`
		BeaconRoot json.RawMessage `json:"parentBeaconBlockRoot"`
	}
	if err := json.Unmarshal(r.attributes, &want); err != nil {
		return err
	}
	if built.ParentHash != parent || built.Timestamp != want.Timestamp || built.PrevRandao != want.PrevRandao {
		return fmt.Errorf("built payload %+v, want parent %s and attributes %s", built, parent, r.attributes)
	}
	if len(resp.BlobsBundle.Commitments) != 0 {
		return errors.New("built payload has blobs, which this runner does not send back")
	}
	for i, ref := range append(slices.Clone(s.Include), s.Exclude...) {
		raw, err := r.tx(ref)
		if err != nil {
			return err
		}
		in := slices.ContainsFunc(built.Transactions, func(tx hexutil.Bytes) bool { return bytes.Equal(tx, raw) })
		if in != (i < len(s.Include)) {
			return fmt.Errorf("built payload has tx %v: %t", ref, in)
		}
	}
	for label, h := range r.heads {
		if label != s.Bind && h.BlockHash == built.BlockHash {
			return fmt.Errorf("built payload is the one of %s", label)
		}
	}
	call := eestEngineCallJSON{Params: []json.RawMessage{resp.ExecutionPayload}}
	switch s.Version {
	case "1", "2":
		call.NewPayloadVersion = s.Version
	case "3":
		call.NewPayloadVersion = "3"
		call.Params = append(call.Params, json.RawMessage("[]"), want.BeaconRoot)
	case "4", "5", "6":
		if len(resp.ExecutionRequests) == 0 || resp.ExecutionRequests[0] != '[' {
			return fmt.Errorf("executionRequests is %q, want an array", resp.ExecutionRequests)
		}
		call.NewPayloadVersion = "4"
		if s.Version == "6" {
			call.NewPayloadVersion = "5"
		}
		call.Params = append(call.Params, json.RawMessage("[]"), want.BeaconRoot, resp.ExecutionRequests)
	default:
		return fmt.Errorf("unsupported getPayload version %q", s.Version)
	}
	r.blocks[s.Bind] = eestReorgBlock{Payload: call}
	return nil
}

func (r *eestReorgRunner) blockHash(tag string) (*types.Hash, error) {
	var got *struct {
		Hash types.Hash `json:"hash"`
	}
	if err := r.call(&got, "eth_getBlockByNumber", tag, false); err != nil {
		return nil, fmt.Errorf("eth_getBlockByNumber(%s): %w", tag, err)
	}
	if got == nil {
		return nil, nil
	}
	return &got.Hash, nil
}

// checkBlock compares the block at a tag or height with a label; nil means
// that no block may be there.
func (r *eestReorgRunner) checkBlock(tag string, label *string) error {
	got, err := r.blockHash(tag)
	if err != nil {
		return err
	}
	if label == nil {
		if got != nil {
			return fmt.Errorf("block %s is %s, want none", tag, got)
		}
		return nil
	}
	want, err := r.hash(*label)
	if err != nil {
		return err
	}
	if got == nil || *got != want {
		return fmt.Errorf("block %s is %v, want %s %s", tag, got, *label, want)
	}
	return nil
}

func (r *eestReorgRunner) checkState(s *eestReorgStep) error {
	at := s.At
	if at == "genesis" {
		at = "0x0"
	} else if at != "latest" {
		at = r.heads[at].BlockNumber
	}
	if s.At != "latest" {
		if err := r.checkBlock(at, &s.At); err != nil {
			return err
		}
	}
	number := func(want *eest.Big, method string, args ...any) error {
		if want == nil {
			return nil
		}
		var got eest.Big
		if err := r.call(&got, method, args...); err != nil {
			return err
		}
		if got.ToInt().Cmp(want.ToInt()) != 0 {
			return fmt.Errorf("%s%v is %s, want %s", method, args, got.ToInt(), want.ToInt())
		}
		return nil
	}
	for addr, want := range s.Accounts {
		if err := number(want.Balance, "eth_getBalance", addr, at); err != nil {
			return err
		}
		if err := number(want.Nonce, "eth_getTransactionCount", addr, at); err != nil {
			return err
		}
		for key, value := range want.Storage {
			if err := number(value, "eth_getStorageAt", addr, key, at); err != nil {
				return err
			}
		}
		if want.Code != nil {
			var got string
			if err := r.call(&got, "eth_getCode", addr, at); err != nil {
				return err
			}
			if got != *want.Code {
				return fmt.Errorf("code of %s is %s, want %s", addr, got, *want.Code)
			}
		}
	}
	return nil
}

func (r *eestReorgRunner) tx(ref eestTxRef) (hexutil.Bytes, error) {
	txs := r.heads[ref.Block].Transactions
	if uint64(ref.Index) >= uint64(len(txs)) {
		return nil, fmt.Errorf("no transaction %v", ref)
	}
	return txs[ref.Index], nil
}

func (r *eestReorgRunner) txHash(ref eestTxRef) (types.Hash, error) {
	raw, err := r.tx(ref)
	return crypto.Keccak256Hash(raw), err
}
