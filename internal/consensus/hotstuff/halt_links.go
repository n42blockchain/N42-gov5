// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// What a found fork rests on, in the halt file, profile 1 only.
//
// The headers that show two chains may have been fetched, and their links are in memory
// only (header_links.go). A stop right after the halt file leaves the other chain's
// certificate in the consensus record, and the next start could not compare it. So the
// file names the blocks of the other chain and the links that are not stored. A start with
// the file reads them back before it takes anything up from the record.
//
// Each has a line of its own. Other lines are for the reader: a file without these, from an
// earlier version or cut off, is a halt all the same.

package hotstuff

import (
	"fmt"
	"slices"
	"strings"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
)

const (
	haltOtherLine = "block of the other chain: %s"
	haltLinkLine  = "header not stored: number %d block %s parent %s"
)

// haltStays is the sentence of the halt file about what stays on disk without it.
var haltStays = fmt.Sprintf("Moving this file away alone does not free the member: the evidence stays in the consensus record "+
	"(table %s, keys %q and %q), and the owner decides what happens to that.\n", modules.HotStuffState, hotstuffStateKey, keptCommitsKey)

// haltLinks are the lines for the halt file, each with its end. Caller must hold e.mu.
func (e *ConsensusEngine) haltLinks() string {
	if !e.profile1() {
		return ""
	}
	if e.ch.chain == nil {
		return haltStays
	}
	c := &e.ch
	var lines strings.Builder
	lines.WriteString(haltStays)
	others := e.otherBlocks()
	for _, h := range others {
		fmt.Fprintf(&lines, haltOtherLine+"\n", h.Hex())
	}
	written := map[types.Hash]bool{}
	link := func(h types.Hash) {
		if l, ok := c.links.known[h]; ok && !written[h] {
			if _, _, stored := c.chain.HeaderInfo(h); !stored {
				written[h] = true
				fmt.Fprintf(&lines, haltLinkLine+"\n", l.num, h.Hex(), l.parent.Hex())
			}
		}
	}
	pairs := [][2]types.Hash{{c.fork.a, c.fork.b}}
	for _, h := range others {
		pairs = append(pairs, [2]types.Hash{h, e.canonicalHeadHash()}, [2]types.Hash{h, c.slot.BlockHash})
	}
	for _, p := range pairs {
		t := e.compareByHeaders(p[0], p[1])
		link(t.low)
		at := t.high
		for n := t.highNum; n > t.lowNum; n-- {
			link(at)
			_, parent, ok := e.boundHeader(at)
			if !ok {
				break
			}
			at = parent
		}
	}
	return lines.String()
}

// moved says what this member had carried out when the fork was found. Caller must hold e.mu.
func (e *ConsensusEngine) moved() string {
	last, lock := e.roundState.LastCommittedQC(), e.roundState.LockedQC()
	var num uint64
	var marker types.Hash
	present, err := false, error(nil)
	if e.ch.chain != nil {
		num, marker, present, err = e.readMarker()
	}
	if err != nil || !present {
		return fmt.Sprintf("no committed head is known here\nlast commit: block %s view %d\nlock: block %s view %d",
			last.BlockHash.Hex(), uint64(last.View), lock.BlockHash.Hex(), uint64(lock.View))
	}
	from := ""
	if c := &e.ch; c.fromStart {
		from = fmt.Sprintf("committed head at the last start, when a commit had no place already: %s number %d; the log of the run before says whether it had moved by then\n", c.from.Hex(), c.fromNum)
	} else if c.from != (types.Hash{}) && c.from != marker {
		from = fmt.Sprintf("committed head before that: %s number %d\n", c.from.Hex(), c.fromNum)
	}
	return fmt.Sprintf("carried out here, committed head: %s number %d\n%slast commit: block %s view %d\nlock: block %s view %d",
		marker.Hex(), num, from, last.BlockHash.Hex(), uint64(last.View), lock.BlockHash.Hex(), uint64(lock.View))
}

// takeHaltLinks takes the lines of haltLinks from a halt file.
func (e *ConsensusEngine) takeHaltLinks(file string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.profile1() || e.ch.chain == nil {
		return
	}
	hash := func(s string) (types.Hash, bool) {
		h := types.HexToHash(s)
		return h, h != types.Hash{} && h.Hex() == s
	}
	links, others := 0, 0
	for _, line := range strings.Split(file, "\n") {
		var num uint64
		var a, b string
		if n, _ := fmt.Sscanf(line, haltLinkLine, &num, &a, &b); n == 3 {
			h, ok := hash(a)
			parent, pok := hash(b)
			if ok && pok {
				if e.ch.links.known == nil {
					e.ch.links.known = make(map[types.Hash]headerLink)
				}
				e.ch.links.known[h] = headerLink{num: num, parent: parent}
				links++
			}
		} else if n, _ := fmt.Sscanf(line, haltOtherLine, &a); n == 1 {
			if h, ok := hash(a); ok && !slices.Contains(e.ch.refused, h) {
				e.ch.refused = append(e.ch.refused, h)
				others++
			}
		}
	}
	if others > 0 {
		e.noteOthers(e.ch.refused)
	}
	if links+others > 0 {
		log.Info("hotstuff: the halt file names blocks of the other chain, no certificate for them is taken up from the record", "blocks", others, "links", links)
	}
}
