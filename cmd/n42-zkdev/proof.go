package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/api"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

type attachment struct {
	Rules         string
	Genesis, Hash types.Hash
	Number        uint64
	Diff          []change
	Results       []result
	Receipt       []byte
}

type pending struct {
	at               time.Time
	candidate, proof []byte
}

func encode(v any) []byte {
	b, e := json.Marshal(v)
	if e != nil {
		panic(e)
	}
	return b
}

// input must equal a round-trip through the closed v1 schema, including
// number, hex, base64, key order, and null vs empty representation.
func canonical(data []byte, v any) bool {
	return json.Unmarshal(data, v) == nil && bytes.Equal(encode(v), data)
}

const trusted = "fa0c57d873072b85c9e45728ab8d4018762bc851c47584da63443035c80743a9"

type boundedOutput struct{ buf bytes.Buffer }

func (w *boundedOutput) Write(b []byte) (int, error) {
	if len(b)+w.buf.Len() > 512 {
		return 0, errors.New("verifier response too long")
	}
	return w.buf.Write(b)
}

func (s *server) verify(receipt []byte) (types.Hash, error) {
	var journal types.Hash
	if !filepath.IsAbs(s.verifier) {
		return journal, errors.New("absolute local verifier required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	args := []string{"--as=1073741824", "--cpu=8", "--core=0", "--", s.verifier}
	if receipt == nil {
		args = append(args, "--image-id")
	}
	c := exec.CommandContext(ctx, "/usr/bin/prlimit", args...)
	c.Env = []string{"CUDA_VISIBLE_DEVICES="}
	c.Stdin = bytes.NewReader(receipt)
	var out boundedOutput
	c.Stdout = &out
	if err := c.Run(); err != nil {
		return journal, fmt.Errorf("verification failed: %w", err)
	}
	if receipt == nil {
		if out.buf.String() != trusted+"\n" {
			return journal, errors.New("untrusted Guest")
		}
		return journal, nil
	}
	return parseVerifierResponse(out.buf.Bytes())
}

func parseVerifierResponse(data []byte) (types.Hash, error) {
	var journal types.Hash
	var v struct {
		Image   string `json:"image"`
		Journal string `json:"journal"`
		V       int    `json:"v"`
	}
	if !canonical(bytes.TrimSuffix(data, []byte("\n")), &v) || v.V != 1 || v.Image != trusted || len(v.Journal) != 64 {
		return journal, errors.New("invalid verifier response")
	}
	if _, err := hex.Decode(journal[:], []byte(v.Journal)); err != nil {
		return journal, err
	}
	return journal, nil
}

func (s *server) expire(now time.Time) int {
	size := 0
	for k, p := range s.queue {
		if now.Sub(p.at) >= time.Minute {
			delete(s.queue, k)
			continue
		}
		size += len(p.candidate) + len(p.proof)
	}
	return size
}

func (s *server) submit(data []byte, isProof bool) (any, error) {
	now := time.Now()
	size := s.expire(now)
	var id types.Hash
	var n uint64
	if isProof {
		var a attachment
		if !canonical(data, &a) || a.Rules != rules || a.Genesis != s.bc.GenesisBlock().Hash() || len(a.Receipt) == 0 || len(a.Receipt) > 8<<20 || len(encode(a.Diff)) > 256<<10 || len(encode(a.Results)) > 256<<10 {
			return nil, errors.New("bad proof package")
		}
		id, n = a.Hash, a.Number
	} else {
		b, e := s.decode(data)
		if e != nil {
			return nil, fmt.Errorf("invalid block: %w", e)
		}
		id, n = b.Hash(), b.Number64().Uint64()
	}
	head := s.bc.CurrentBlock()
	res := map[string]any{"hash": id, "received": digest(data), "audit": internal.ExecutionCounts(id)}
	if n <= head.Number64().Uint64() {
		if n == head.Number64().Uint64() && id == head.Hash() {
			res["status"] = "known"
			return res, nil
		}
		return nil, errors.New("stale block")
	}
	if n != 1+head.Number64().Uint64() {
		return nil, errors.New("not direct child, retry later")
	}
	p := s.queue[id]
	if p == nil {
		if len(s.queue) >= 8 {
			return nil, errors.New("queue full")
		}
		p = &pending{at: now}
	}
	target := &p.candidate
	if isProof {
		target = &p.proof
	}
	if size-len(*target)+len(data) > 24<<20 {
		return nil, errors.New("pending bytes exceeded")
	}
	*target = data
	s.queue[id] = p
	if p.candidate == nil || p.proof == nil {
		res["status"] = "waiting"
		return res, nil
	}

	res["wait_us"] = now.Sub(p.at).Microseconds()
	if len(p.proof)+len(p.candidate) > limit {
		return nil, errors.New("combined size")
	}
	var a attachment
	if !canonical(p.proof, &a) {
		return nil, errors.New("invalid attachment")
	}
	b, e := s.decode(p.candidate)
	if e != nil {
		return nil, e
	}
	p.proof = nil // bad attachments may be replaced without resending the block
	if b.ParentHash() != head.Hash() {
		delete(s.queue, id)
		return nil, errors.New("wrong parent")
	}
	if e = s.importVerified(b, a, res); e != nil {
		return nil, e
	}
	clear(s.queue) // all other candidates at this height are now stale
	res["status"] = "committed"
	res["audit"] = internal.ExecutionCounts(id)
	res["total_us"] = time.Since(now).Microseconds()
	return res, nil
}

func (s *server) importVerified(b *block.Block, a attachment, res map[string]any) error {
	bc := s.bc
	parent := bc.CurrentBlock()
	if a.Hash != b.Hash() || a.Rules != rules || a.Genesis != bc.GenesisBlock().Hash() || parent.Hash() != b.ParentHash() || a.Number != b.Number64().Uint64() {
		return errors.New("parent or height")
	}
	start := time.Now()
	journal, e := s.verify(a.Receipt)
	if e != nil {
		return e
	}
	res["verify_us"] = time.Since(start).Microseconds()
	res["journal"] = journal
	return s.stage(parent, b, a, journal, res)
}

// stage runs only after successful CPU verification and never dispatches to Process.
func (s *server) stage(parent block.IBlock, b *block.Block, a attachment, journal types.Hash, res map[string]any) error {
	bc := s.bc
	start := time.Now()
	if bc.CurrentBlock().Hash() != parent.Hash() {
		return errors.New("head changed during verification")
	}
	rs, e := unpack(b, a.Results)
	if e != nil {
		return e
	}
	tx, e := bc.DB().BeginRw(context.Background())
	if e != nil {
		return e
	}
	defer tx.Rollback()
	pn := a.Number - 1
	hist, e := commitment.ReadHistoricalMPTRoot(tx, pn)
	if e != nil || hist == (types.Hash{}) {
		return errors.New("missing historical root")
	}
	local, e := commitment.PlainRoot(tx)
	if e != nil || hist != local || hist != parent.StateRoot() {
		return errors.New("parent state")
	}
	prev, e := readState(tx)
	if e != nil {
		return e
	}
	if e = prev.allow(b, s.funded, tx); e != nil {
		return e
	}
	res["parent_us"] = time.Since(start).Microseconds()
	start = time.Now()
	if e = prev.apply(tx, a.Number, a.Diff); e != nil {
		return e
	}
	sender, e := state.NewPlainStateReader(tx).ReadAccountData(s.funded)
	if e != nil || sender == nil || sender.Nonce != prev.accounts[s.funded].Nonce+uint64(len(b.Transactions())) {
		return errors.New("sender nonce")
	}
	res["apply_us"] = time.Since(start).Microseconds()
	start = time.Now()
	if e = commitment.NewMPTRootComputer().SaveCheckpoint(tx, a.Number, types.Hash{}); e != nil {
		return e
	}
	res["checkpoint_us"] = time.Since(start).Microseconds()
	start = time.Now()
	e = bc.CommitParis(tx, b, rs, func() error {
		root, e := commitment.ReadHistoricalMPTRoot(tx, a.Number)
		if e != nil {
			return e
		}
		got, err := api.ParisCandidateHash(parent, b, bc, bc.Config(), root, rs)
		if err != nil {
			return err
		}
		if got != journal {
			return errors.New("journal mismatch")
		}
		res["bind_us"] = time.Since(start).Microseconds()
		start = time.Now()
		return nil
	})
	if e != nil {
		return e
	}
	res["write_us"] = time.Since(start).Microseconds()
	return nil
}
