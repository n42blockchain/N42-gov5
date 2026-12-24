// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package apos

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/params"
)

// A reward calculation that stops is reported once per interval, with the
// record it stopped at.
func TestDoRewardReportsAStopOncePerInterval(t *testing.T) {
	var lines []string
	previous := logRewardStop
	logRewardStop = func(number uint64, err error) {
		if number != 4 {
			t.Errorf("reported block %d", number)
		}
		lines = append(lines, err.Error())
	}
	setLast := func(last time.Time) {
		rewardStopLog.mu.Lock()
		defer rewardStopLog.mu.Unlock()
		rewardStopLog.last = last
	}
	t.Cleanup(func() { logRewardStop = previous; setLast(time.Time{}) })

	addr := types.HexToAddress("0x04")
	conf := &params.ChainConfig{BeijingBlock: big.NewInt(0), Apos: &params.APosConfig{RewardEpoch: 2, RewardLimit: big.NewInt(100)}}
	errDisk := errors.New("input/output error")
	for _, c := range []struct {
		name, names string
		damage      func(*aposTChain, *block.Body)
	}{
		{"verifiers", "verifiers of block 3", func(_ *aposTChain, b *block.Body) { b.SetUnread(errDisk, nil) }},
		{"deposit", "deposit of " + addr.Hex(), func(c *aposTChain, _ *block.Body) { c.depositErr = errDisk }},
		{"unpaid reward", "unpaid reward of " + addr.Hex(), func(c *aposTChain, _ *block.Body) { c.unpaidErr = errDisk }},
	} {
		chain := newAposTChain()
		var body *block.Body
		for n := uint64(1); n <= 3; n++ {
			chain.add(&block.Header{Number: uint256.NewInt(n)})
			blk, err := chain.GetBlockByNumber(uint256.NewInt(n))
			if err != nil {
				t.Fatal(err)
			}
			aposTSetVerifiers(t, blk, []*block.Verify{{Address: addr}})
			body = blk.Body().(*block.Body)
		}
		chain.depositLow[addr], chain.depositMax[addr] = uint256.NewInt(1), uint256.NewInt(10)
		c.damage(chain, body)
		stop := func() {
			t.Helper()
			if _, _, err := DoReward(conf, nil, &block.Header{Number: uint256.NewInt(4)}, chain); !errors.Is(err, errDisk) {
				t.Fatalf("%s: %v", c.name, err)
			}
		}
		lines = nil
		setLast(time.Time{})
		stop()
		stop()
		if len(lines) != 1 || !strings.Contains(lines[0], c.names) || !strings.Contains(lines[0], errDisk.Error()) {
			t.Errorf("%s: reports %q", c.name, lines)
		}
		setLast(time.Now().Add(-rewardStopLogInterval))
		stop()
		if len(lines) != 2 {
			t.Errorf("%s: %d reports after the interval", c.name, len(lines))
		}
	}
}

// A shutdown is not reported, and an older block that is not there yet is not
// called a damaged record.
func TestDoRewardStopThatIsNoDamage(t *testing.T) {
	var got []error
	previous := logRewardStop
	logRewardStop = func(_ uint64, err error) { got = append(got, err) }
	reset := func() {
		rewardStopLog.mu.Lock()
		defer rewardStopLog.mu.Unlock()
		rewardStopLog.last = time.Time{}
	}
	reset()
	t.Cleanup(func() { logRewardStop = previous; reset() })

	reportRewardStop(4, context.Canceled)
	if len(got) != 0 {
		t.Fatalf("a shutdown is reported: %v", got)
	}
	conf := &params.ChainConfig{BeijingBlock: big.NewInt(0), Apos: &params.APosConfig{RewardEpoch: 2, RewardLimit: big.NewInt(100)}}
	_, _, err := DoReward(conf, nil, &block.Header{Number: uint256.NewInt(4)}, newAposTChain())
	if err == nil || !strings.Contains(err.Error(), "block 3: not found") {
		t.Fatalf("no block 3: %v", err)
	}
	if len(got) != 1 || !errors.Is(got[0], errRewardBlockAbsent) {
		t.Fatalf("reports %v", got)
	}
}
