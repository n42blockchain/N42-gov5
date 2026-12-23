// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"slices"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/log"
)

// configuredPeers lists the peers whose consensus messages have a share of
// checking time of their own: the consensus members, --p2p.allow-peers and the
// static peers this node dials (--p2p.peer). The last matter where there is no
// member list (--consensus.no-member-list): the members would otherwise share
// one line with every peer that is not configured. A static peer
// whose entry has no peer id cannot be told from a stranger: it is left out
// and named in the log.
func configuredPeers(members, allowed []peer.ID, static []string) []peer.ID {
	ids := append(slices.Clone(members), allowed...)
	for _, entry := range static {
		if id, err := p2p.ParsePeerIDs([]string{entry}); err == nil {
			ids = append(ids, id...)
		} else {
			log.Warn("static peer without a readable peer id: its consensus messages share the checking time of all strangers",
				"entry", entry, "err", err)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}
