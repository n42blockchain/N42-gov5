// Package peers provides information about peers at the Ethereum consensus protocol level.
//
// "Protocol level" is the level above the network level, so this layer never sees or interacts with
// (for example) hosts that are uncontactable due to being down, firewalled, etc. Instead, this works
// with peers that are contactable but may or may not be of the correct fork version, not currently
// required due to the number of current connections, etc.
//
// A peer can have one of a number of states:
//
// - connected if we are able to talk to the remote peer
// - connecting if we are attempting to be able to talk to the remote peer
// - disconnecting if we are attempting to stop being able to talk to the remote peer
// - disconnected if we are not able to talk to the remote peer
//
// For convenience, there are two aggregate states expressed in functions:
//
// - active if we are connecting or connected
// - inactive if we are disconnecting or disconnected
//
// Peer information is persistent for the run of the service. This allows for collection of useful
// long-term statistics such as number of bad responses obtained from the peer, giving the basis for
// decisions to not talk to known-bad peers (by de-scoring them).
package peers

import (
	"context"
	"fmt"
	"math"
	"net"
	"sort"
	"time"

	"github.com/holiman/uint256"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
	"google.golang.org/protobuf/proto"

	"github.com/n42blockchain/N42/common/utils"
	"github.com/n42blockchain/N42/crypto/rand"
	"github.com/n42blockchain/N42/internal/p2p/enr"
	"github.com/n42blockchain/N42/internal/p2p/peers/peerdata"
	"github.com/n42blockchain/N42/internal/p2p/peers/scorers"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/proto/sync_pb"
)

const (
	// PeerDisconnected means there is no connection to the peer.
	PeerDisconnected peerdata.PeerConnectionState = iota
	// PeerDisconnecting means there is an on-going attempt to disconnect from the peer.
	PeerDisconnecting
	// PeerConnected means the peer has an active connection.
	PeerConnected
	// PeerConnecting means there is an on-going attempt to connect to the peer.
	PeerConnecting
)

const (
	// ColocationLimit restricts how many peer identities we can see from a single ip or ipv6 subnet.
	ColocationLimit = 5

	// Additional buffer beyond current peer limit, from which we can store the relevant peer statuses.
	maxLimitBuffer = 0

	// InboundRatio is the proportion of our connected peer limit at which we will allow inbound peers.
	InboundRatio = float64(0.8)

	// MinBackOffDuration minimum amount (in milliseconds) to wait before peer is re-dialed.
	// When node and peer are dialing each other simultaneously connection may fail. In order, to break
	// of constant dialing, peer is assigned some backoff period, and only dialed again once that backoff is up.
	MinBackOffDuration = 500
	// MaxBackOffDuration maximum amount (in milliseconds) to wait before peer is re-dialed.
	MaxBackOffDuration = 30000
)

// Status is the structure holding the peer status information.
type Status struct {
	ctx       context.Context
	scorers   *scorers.Service
	store     *peerdata.Store
	ipTracker map[string]uint64
	rand      *rand.Rand

	// trusted peers are never reported bad, regardless of score — the fixed
	// validator mesh of a static-peer deployment. A transient bad-score episode
	// (status revalidation timeouts under import load, rate-limit penalties)
	// otherwise goodbyes+disconnects a validator and gates its reconnect,
	// degrading the mesh until consensus loses quorum. Set once at startup
	// (SetTrusted) before any connection; read-only afterwards.
	trusted map[peer.ID]struct{}
	// kept peers are not pruned either, but scored like any other peer and not
	// counted as validators. Set once, like trusted.
	kept map[peer.ID]struct{}
}

// StatusConfig represents peer status service params.
type StatusConfig struct {
	// PeerLimit specifies maximum amount of concurrent peers that are expected to be connect to the node.
	PeerLimit int
	// ScorerParams holds peer scorer configuration params.
	ScorerParams *scorers.Config
}

// NewStatus creates a new status entity.
func NewStatus(ctx context.Context, config *StatusConfig) *Status {
	store := peerdata.NewStore(ctx, &peerdata.StoreConfig{
		MaxPeers: maxLimitBuffer + config.PeerLimit,
	})
	return &Status{
		ctx:       ctx,
		store:     store,
		scorers:   scorers.NewService(ctx, store, config.ScorerParams),
		ipTracker: map[string]uint64{},
		// Random generator used to calculate dial backoff period.
		// It is ok to use deterministic generator, no need for true entropy.
		rand: rand.NewDeterministicGenerator(),
	}
}

// Scorers exposes peer scoring management service.
func (p *Status) Scorers() *scorers.Service {
	return p.scorers
}

// MaxPeerLimit returns the max peer limit stored in the current peer store.
func (p *Status) MaxPeerLimit() int {
	return p.store.Config().MaxPeers
}

// Add adds a peer.
// If a peer already exists with this ID its address and direction are updated with the supplied data.
func (p *Status) Add(record *enr.Record, pid peer.ID, address ma.Multiaddr, direction network.Direction) {
	p.store.Lock()
	defer p.store.Unlock()

	if peerData, ok := p.store.PeerData(pid); ok {
		// Peer already exists, just update its address info.
		prevAddress := peerData.Address
		peerData.Address = address
		peerData.Direction = direction
		if record != nil {
			peerData.Enr = record
		}
		if !sameIP(prevAddress, address) {
			p.addIpToTracker(pid)
		}
		return
	}
	peerData := &peerdata.PeerData{
		Address:   address,
		Direction: direction,
		// Peers start disconnected; state will be updated when the handshake process begins.
		ConnState: PeerDisconnected,
	}
	if record != nil {
		peerData.Enr = record
	}
	p.store.SetPeerData(pid, peerData)
	p.addIpToTracker(pid)
}

// Address returns the multiaddress of the given remote peer.
// This will error if the peer does not exist.
func (p *Status) Address(pid peer.ID) (ma.Multiaddr, error) {
	p.store.RLock()
	defer p.store.RUnlock()

	if peerData, ok := p.store.PeerData(pid); ok {
		return peerData.Address, nil
	}
	return nil, peerdata.ErrPeerUnknown
}

// Direction returns the direction of the given remote peer.
// This will error if the peer does not exist.
func (p *Status) Direction(pid peer.ID) (network.Direction, error) {
	p.store.RLock()
	defer p.store.RUnlock()

	if peerData, ok := p.store.PeerData(pid); ok {
		return peerData.Direction, nil
	}
	return network.DirUnknown, peerdata.ErrPeerUnknown
}

// ENR returns the enr for the corresponding peer id.
func (p *Status) ENR(pid peer.ID) (*enr.Record, error) {
	p.store.RLock()
	defer p.store.RUnlock()

	if peerData, ok := p.store.PeerData(pid); ok {
		return peerData.Enr, nil
	}
	return nil, peerdata.ErrPeerUnknown
}

// IP returns the ip address for the corresponding peer id.
func (p *Status) IP(pid peer.ID) (net.IP, error) {
	p.store.RLock()
	defer p.store.RUnlock()

	if peerData, ok := p.store.PeerData(pid); ok {
		IP, err := manet.ToIP(peerData.Address)
		if err != nil {
			return nil, err
		}
		return IP, nil
	}
	return nil, peerdata.ErrPeerUnknown
}

// DialArgs returns the ip address for the corresponding peer id.
func (p *Status) DialArgs(pid peer.ID) (string, error) {
	p.store.RLock()
	defer p.store.RUnlock()

	if peerData, ok := p.store.PeerData(pid); ok && peerData.Address != nil {
		protocol, details, err := manet.DialArgs(peerData.Address)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s://%s", protocol, details), nil
	}
	return "", peerdata.ErrPeerUnknown
}

// ConnState returns the connection state of the given remote peer.
// This will error if the peer does not exist.
func (p *Status) ConnState(pid peer.ID) (peerdata.PeerConnectionState, error) {
	p.store.RLock()
	defer p.store.RUnlock()

	if peerData, ok := p.store.PeerData(pid); ok {
		return peerData.ConnState, nil
	}
	return 0, peerdata.ErrPeerUnknown
}

// SetChainState sets the chain state of the given remote peer.
func (p *Status) SetChainState(pid peer.ID, chainState *sync_pb.Status) {
	p.scorers.PeerStatusScorer().SetPeerStatus(pid, chainState, nil)
}

// ForgetHeight makes the height that a peer announced 0 until its next status: its
// blocks are not of this chain, so the height is no aim.
func (p *Status) ForgetHeight(pid peer.ID) {
	st, err := p.ChainState(pid)
	if err != nil || st == nil {
		return
	}
	p.SetChainState(pid, &sync_pb.Status{GenesisHash: st.GenesisHash, CurrentHeight: utils.ConvertUint256IntToH256(uint256.NewInt(0))})
}

// ChainState gets the chain state of the given remote peer.
// This will error if the peer does not exist.
// This will error if there is no known chain state for the peer.
func (p *Status) ChainState(pid peer.ID) (*sync_pb.Status, error) {
	return p.scorers.PeerStatusScorer().PeerStatus(pid)
}

// IsActive checks if a peers is active and returns the result appropriately.
func (p *Status) IsActive(pid peer.ID) bool {
	p.store.RLock()
	defer p.store.RUnlock()

	peerData, ok := p.store.PeerData(pid)
	return ok && (peerData.ConnState == PeerConnected || peerData.ConnState == PeerConnecting)
}

// IsAboveInboundLimit checks if we are above our current inbound
// peer limit.
func (p *Status) IsAboveInboundLimit() bool {
	p.store.RLock()
	defer p.store.RUnlock()
	totalInbound := 0
	for _, peerData := range p.store.Peers() {
		if peerData.ConnState == PeerConnected &&
			peerData.Direction == network.DirInbound {
			totalInbound++
		}
	}
	inboundLimit := int(float64(p.ConnectedPeerLimit()) * InboundRatio)
	return totalInbound > inboundLimit
}

// InboundLimit returns the current inbound
// peer limit.
func (p *Status) InboundLimit() int {
	p.store.RLock()
	defer p.store.RUnlock()
	return int(float64(p.ConnectedPeerLimit()) * InboundRatio)
}

// SetPing sets the ping data for the given remote peer.
func (p *Status) SetPing(pid peer.ID, ping *sync_pb.Ping) {
	p.store.Lock()
	defer p.store.Unlock()

	peerData := p.store.PeerDataGetOrCreate(pid)
	peerData.Ping = ping
}

// GetPing returns the ping data for the given remote peer.
// This will error if the peer does not exist.
func (p *Status) GetPing(pid peer.ID) (*sync_pb.Ping, error) {
	p.store.RLock()
	defer p.store.RUnlock()

	if peerData, ok := p.store.PeerData(pid); ok {
		if peerData.Ping == nil {
			return nil, nil
		}
		return proto.Clone(peerData.Ping).(*sync_pb.Ping), nil
	}
	return nil, peerdata.ErrPeerUnknown
}

// SetConnectionState sets the connection state of the given remote peer.
func (p *Status) SetConnectionState(pid peer.ID, state peerdata.PeerConnectionState) {
	p.store.Lock()
	defer p.store.Unlock()

	peerData := p.store.PeerDataGetOrCreate(pid)
	peerData.ConnState = state
}

// ConnectionState gets the connection state of the given remote peer.
// This will error if the peer does not exist.
func (p *Status) ConnectionState(pid peer.ID) (peerdata.PeerConnectionState, error) {
	p.store.RLock()
	defer p.store.RUnlock()

	if peerData, ok := p.store.PeerData(pid); ok {
		return peerData.ConnState, nil
	}
	return PeerDisconnected, peerdata.ErrPeerUnknown
}

// ChainStateLastUpdated gets the last time the chain state of the given remote peer was updated.
// This will error if the peer does not exist.
func (p *Status) ChainStateLastUpdated(pid peer.ID) (time.Time, error) {
	p.store.RLock()
	defer p.store.RUnlock()

	if peerData, ok := p.store.PeerData(pid); ok {
		return peerData.ChainStateLastUpdated, nil
	}
	return time.Now(), peerdata.ErrPeerUnknown
}

// IsBad states if the peer is to be considered bad (by *any* of the registered scorers).
// If the peer is unknown this will return `false`, which makes using this function easier than returning an error.
func (p *Status) IsBad(pid peer.ID) bool {
	p.store.RLock()
	defer p.store.RUnlock()
	return p.isBad(pid)
}

// SetTrusted marks peers as permanently exempt from bad-peer classification
// (static validator mesh). Call once at startup before connections exist.
func (p *Status) SetTrusted(ids []peer.ID) {
	m := make(map[peer.ID]struct{}, len(ids))
	for _, id := range ids {
		m[id] = struct{}{}
	}
	p.trusted = m
}

// IsTrusted reports whether pid is a configured static/validator-mesh peer.
// Trusted peers form a fully mutual-trust channel: exempt from bad-peer
// classification, request rate limiting, and the scoring penalties both
// impose — the open-network heuristics that otherwise fight a small fixed
// validator mesh point by point.
func (p *Status) IsTrusted(pid peer.ID) bool {
	_, ok := p.trusted[pid]
	return ok
}

// SetKept exempts peers from pruning only. Call once at startup before
// connections exist.
func (p *Status) SetKept(ids []peer.ID) {
	p.kept = make(map[peer.ID]struct{}, len(ids))
	for _, id := range ids {
		p.kept[id] = struct{}{}
	}
}

// isBad is the lock-free version of IsBad.
func (p *Status) isBad(pid peer.ID) bool {
	if _, ok := p.trusted[pid]; ok {
		return false
	}
	return p.isfromBadIP(pid) || p.scorers.IsBadPeerNoLock(pid)
}

// NextValidTime gets the earliest possible time it is to contact/dial
// a peer again. This is used to back-off from peers in the event
// they are 'full' or have banned us.
func (p *Status) NextValidTime(pid peer.ID) (time.Time, error) {
	p.store.RLock()
	defer p.store.RUnlock()

	if peerData, ok := p.store.PeerData(pid); ok {
		return peerData.NextValidTime, nil
	}
	return time.Now(), peerdata.ErrPeerUnknown
}

// SetNextValidTime sets the earliest possible time we are
// able to contact this peer again.
func (p *Status) SetNextValidTime(pid peer.ID, nextTime time.Time) {
	p.store.Lock()
	defer p.store.Unlock()

	peerData := p.store.PeerDataGetOrCreate(pid)
	peerData.NextValidTime = nextTime
}

// RandomizeBackOff adds extra backoff period during which peer will not be dialed.
func (p *Status) RandomizeBackOff(pid peer.ID) {
	p.store.Lock()
	defer p.store.Unlock()

	peerData := p.store.PeerDataGetOrCreate(pid)

	// No need to add backoff period, if the previous one hasn't expired yet.
	if !time.Now().After(peerData.NextValidTime) {
		return
	}

	duration := time.Duration(math.Max(MinBackOffDuration, float64(p.rand.Intn(MaxBackOffDuration)))) * time.Millisecond
	peerData.NextValidTime = time.Now().Add(duration)
}

// IsReadyToDial checks whether the given peer is ready to be dialed again.
func (p *Status) IsReadyToDial(pid peer.ID) bool {
	p.store.RLock()
	defer p.store.RUnlock()

	peerData, ok := p.store.PeerData(pid)
	if !ok {
		// If no record exists, we don't restrict dials to the peer.
		return true
	}
	// Peer is ready if backoff time is zero or has already elapsed.
	return peerData.NextValidTime.IsZero() || !peerData.NextValidTime.After(time.Now())
}

// filterPeers returns all peer IDs matching the given predicate.
// The caller must NOT hold the store lock; this method acquires a read lock internally.
func (p *Status) filterPeers(match func(*peerdata.PeerData) bool) []peer.ID {
	p.store.RLock()
	defer p.store.RUnlock()
	peers := make([]peer.ID, 0)
	for pid, peerData := range p.store.Peers() {
		if match(peerData) {
			peers = append(peers, pid)
		}
	}
	return peers
}

// Connecting returns the peers that are connecting.
func (p *Status) Connecting() []peer.ID {
	return p.filterPeers(func(d *peerdata.PeerData) bool {
		return d.ConnState == PeerConnecting
	})
}

// Connected returns the peers that are connected.
func (p *Status) Connected() []peer.ID {
	return p.filterPeers(func(d *peerdata.PeerData) bool {
		return d.ConnState == PeerConnected
	})
}

// Inbound returns the current batch of inbound peers.
func (p *Status) Inbound() []peer.ID {
	return p.filterPeers(func(d *peerdata.PeerData) bool {
		return d.Direction == network.DirInbound
	})
}

// InboundConnected returns the current batch of inbound peers that are connected.
func (p *Status) InboundConnected() []peer.ID {
	return p.filterPeers(func(d *peerdata.PeerData) bool {
		return d.ConnState == PeerConnected && d.Direction == network.DirInbound
	})
}

// Outbound returns the current batch of outbound peers.
func (p *Status) Outbound() []peer.ID {
	return p.filterPeers(func(d *peerdata.PeerData) bool {
		return d.Direction == network.DirOutbound
	})
}

// OutboundConnected returns the current batch of outbound peers that are connected.
func (p *Status) OutboundConnected() []peer.ID {
	return p.filterPeers(func(d *peerdata.PeerData) bool {
		return d.ConnState == PeerConnected && d.Direction == network.DirOutbound
	})
}

// Active returns the peers that are connecting or connected.
func (p *Status) Active() []peer.ID {
	return p.filterPeers(func(d *peerdata.PeerData) bool {
		return d.ConnState == PeerConnecting || d.ConnState == PeerConnected
	})
}

// Disconnecting returns the peers that are disconnecting.
func (p *Status) Disconnecting() []peer.ID {
	return p.filterPeers(func(d *peerdata.PeerData) bool {
		return d.ConnState == PeerDisconnecting
	})
}

// Disconnected returns the peers that are disconnected.
func (p *Status) Disconnected() []peer.ID {
	return p.filterPeers(func(d *peerdata.PeerData) bool {
		return d.ConnState == PeerDisconnected
	})
}

// Inactive returns the peers that are disconnecting or disconnected.
func (p *Status) Inactive() []peer.ID {
	return p.filterPeers(func(d *peerdata.PeerData) bool {
		return d.ConnState == PeerDisconnecting || d.ConnState == PeerDisconnected
	})
}

// Bad returns the peers that are bad.
func (p *Status) Bad() []peer.ID {
	return p.scorers.BadResponsesScorer().BadPeers()
}

// All returns all the peers regardless of state.
func (p *Status) All() []peer.ID {
	p.store.RLock()
	defer p.store.RUnlock()
	pids := make([]peer.ID, 0, len(p.store.Peers()))
	for pid := range p.store.Peers() {
		pids = append(pids, pid)
	}
	return pids
}

// Prune clears out and removes outdated and disconnected peers.
func (p *Status) Prune() {
	p.store.Lock()
	defer p.store.Unlock()

	// Exit early if there is nothing to prune.
	if len(p.store.Peers()) <= p.store.Config().MaxPeers {
		return
	}
	// A peer is kept for its own record, not for the many others of its address.
	notBadPeer := func(pid peer.ID) bool {
		return !p.scorers.IsBadPeerNoLock(pid)
	}
	type peerResp struct {
		pid   peer.ID
		score float64
	}
	peersToPrune := make([]*peerResp, 0)
	// Select disconnected peers with a smaller bad response count.
	for pid, peerData := range p.store.Peers() {
		if peerData.ConnState == PeerDisconnected && notBadPeer(pid) {
			peersToPrune = append(peersToPrune, &peerResp{
				pid:   pid,
				score: p.Scorers().ScoreNoLock(pid),
			})
		}
	}

	// Sort peers in descending order, so the peers with the
	// highest score are pruned first. This
	// is to protect the node from malicious/lousy peers so
	// that their memory is still kept.
	sort.Slice(peersToPrune, func(i, j int) bool {
		return peersToPrune[i].score > peersToPrune[j].score
	})

	limitDiff := len(p.store.Peers()) - p.store.Config().MaxPeers
	if limitDiff > len(peersToPrune) {
		limitDiff = len(peersToPrune)
	}

	peersToPrune = peersToPrune[:limitDiff]

	// Delete peers from map.
	for _, peerData := range peersToPrune {
		p.store.DeletePeerData(peerData.pid)
	}
	p.tallyIPTracker()
}

// BestPeers returns the highest blockNumber higher than ours,
// and is shared by at least minPeers.
func (p *Status) BestPeers(wantPeers int, ourCurrentHeight *uint256.Int) (*uint256.Int, []peer.ID) {
	connected := p.Connected()

	pidHead := make(map[peer.ID]*uint256.Int, len(connected))
	potentialPIDs := make([]peer.ID, 0, len(connected))
	p.store.RLock() // Connected has given its lock back
	for _, pid := range connected {
		peerData, ok := p.store.PeerData(pid)
		if !ok {
			continue
		}
		// Security fix: Check for nil CurrentHeight to prevent nil pointer dereference
		peerHeight := peerData.CurrentHeight()
		if peerHeight == nil {
			continue
		}
		if peerHeight.Cmp(ourCurrentHeight) == 1 {
			pidHead[pid] = peerHeight
			potentialPIDs = append(potentialPIDs, pid)
		}
	}
	p.store.RUnlock()

	// Sort PIDs by CurrentHeight, in decreasing order.
	sort.Slice(potentialPIDs, func(i, j int) bool {
		return pidHead[potentialPIDs[i]].Cmp(pidHead[potentialPIDs[j]]) == 1
	})

	if len(potentialPIDs) > wantPeers {
		potentialPIDs = potentialPIDs[:wantPeers]
	}

	if len(potentialPIDs) == 0 {
		return uint256.NewInt(0), []peer.ID{}
	}

	// Target the HIGHEST advertised height. The old lowest-of-the-set pick
	// (conservative against one lying peer) pinned equal-height-fork recovery:
	// with the cluster split across a same-height sibling, the target froze at
	// the LAGGING group's height, so the fetched range never included the
	// blocks whose embedded CommitQC commits past the fork — the canonical
	// head could not advance and the catch-up tick looped forever (observed
	// live: from=13019397 to=13019398 every 8s while peers sat at 13019490).
	// A lying peer's inflated height is harmless here: fetching from it fails
	// or returns nothing and the fetch loop falls through to the next peer.
	targetBlockNumber := pidHead[potentialPIDs[0]]
	return targetBlockNumber, potentialPIDs
}

// QuorumHeight returns the k-th highest block height advertised by distinct
// connected peers, and how many peers advertise a height above
// ourCurrentHeight. It returns nil when fewer than k peers advertise a height
// above ourCurrentHeight, so up to k-1 peers cannot move the result above our
// head no matter what they claim.
//
// Validator identity is not known at this layer. When a static validator mesh
// is configured (SetTrusted), only trusted peers are counted: they are the
// operator-declared validator peers. Otherwise every distinct connected peer
// ID counts as one voice; that assumes an attacker cannot cheaply hold k
// connections with distinct peer IDs (the connection limit and the IP
// colocation tracker bound this, they do not prevent it). Callers must
// therefore treat the result as a liveness hint, never as proof.
func (p *Status) QuorumHeight(k int, ourCurrentHeight *uint256.Int) (*uint256.Int, int) {
	if k < 1 {
		k = 1
	}
	onlyTrusted := len(p.trusted) > 0
	connected := p.Connected()
	heights := make([]*uint256.Int, 0, len(connected))
	p.store.RLock()
	for _, pid := range connected {
		if onlyTrusted {
			if _, ok := p.trusted[pid]; !ok {
				continue
			}
		}
		peerData, ok := p.store.PeerData(pid)
		if !ok {
			continue
		}
		h := peerData.CurrentHeight()
		if h == nil || h.Cmp(ourCurrentHeight) <= 0 {
			continue
		}
		heights = append(heights, h)
	}
	p.store.RUnlock()
	if len(heights) < k {
		return nil, len(heights)
	}
	sort.Slice(heights, func(i, j int) bool { return heights[i].Cmp(heights[j]) > 0 })
	return heights[k-1], len(heights)
}

// PeerHeight returns the height pid last advertised in its Status, or nil
// when it never sent one.
func (p *Status) PeerHeight(pid peer.ID) *uint256.Int {
	p.store.RLock()
	defer p.store.RUnlock()
	peerData, ok := p.store.PeerData(pid)
	if !ok {
		return nil
	}
	return peerData.CurrentHeight()
}

// PeersToPrune selects the most suitable inbound peers
// to disconnect the host peer from. As of this moment
// the pruning relies on simple heuristics such as
// bad response count. In the future scoring will be used
// to determine the most suitable peers to take out.
func (p *Status) PeersToPrune() []peer.ID {
	connLimit := p.ConnectedPeerLimit()
	inBoundLimit := uint64(p.InboundLimit())
	activePeers := p.Active()
	numInboundPeers := uint64(len(p.InboundConnected()))
	// Exit early if we are still below our max
	// limit.
	if uint64(len(activePeers)) <= connLimit {
		return []peer.ID{}
	}
	p.store.Lock()
	defer p.store.Unlock()

	type peerResp struct {
		pid   peer.ID
		score float64
	}
	peersToPrune := make([]*peerResp, 0)
	// Select connected and inbound peers to prune.
	for pid, peerData := range p.store.Peers() {
		// Static validator-mesh peers are NEVER pruned. Same-host meshes end up
		// with all-inbound connections on later-started nodes (dial dedup keeps
		// one direction), so the inbound-limit heuristic goodbyed a validator
		// every maintainPeerStatuses tick — observed live as a deterministic
		// ~4-minute disconnect wave (6→4→6 peers) that dropped proposals/votes
		// and produced a view-timeout cluster every ~33 views. Trust exemption
		// already covers scoring (SetTrusted); pruning must honor it too.
		if _, trusted := p.trusted[pid]; trusted {
			continue
		}
		if _, kept := p.kept[pid]; kept {
			continue
		}
		if peerData.ConnState == PeerConnected &&
			peerData.Direction == network.DirInbound {
			peersToPrune = append(peersToPrune, &peerResp{
				pid:   pid,
				score: p.scorers.ScoreNoLock(pid),
			})
		}
	}

	// Sort in ascending order to favour pruning peers with a
	// lower score.
	sort.Slice(peersToPrune, func(i, j int) bool {
		return peersToPrune[i].score < peersToPrune[j].score
	})

	// Determine amount of peers to prune using our
	// max connection limit.
	if connLimit > uint64(len(activePeers)) {
		// This should never happen.
		log.Error("Failed to determine amount of peers to prune")
		return []peer.ID{}
	}

	amountToPrune := uint64(len(activePeers)) - connLimit

	// Also check for inbound peers above our limit.
	excessInbound := uint64(0)
	if numInboundPeers > inBoundLimit {
		excessInbound = numInboundPeers - inBoundLimit
	}
	// Prune the largest amount between excess peers and
	// excess inbound peers.
	if excessInbound > amountToPrune {
		amountToPrune = excessInbound
	}
	if amountToPrune < uint64(len(peersToPrune)) {
		peersToPrune = peersToPrune[:amountToPrune]
	}
	ids := make([]peer.ID, 0, len(peersToPrune))
	for _, pr := range peersToPrune {
		ids = append(ids, pr.pid)
	}
	return ids
}

// HighestBlockNumber returns the highest epoch reported epoch amongst peers.
func (p *Status) HighestBlockNumber() *uint256.Int {
	p.store.RLock()
	defer p.store.RUnlock()
	var highestSlot *uint256.Int
	for _, peerData := range p.store.Peers() {
		if peerData == nil || peerData.ChainState == nil {
			continue
		}
		currentHeight := peerData.CurrentHeight()
		if currentHeight == nil {
			continue
		}
		// Security fix: Handle nil highestSlot correctly
		if highestSlot == nil || currentHeight.Cmp(highestSlot) == 1 {
			highestSlot = currentHeight
		}
	}
	if highestSlot == nil {
		return uint256.NewInt(0)
	}
	return highestSlot.Clone()
}

// ConnectedPeerLimit returns the peer limit of
// concurrent peers connected to the beacon-node.
func (p *Status) ConnectedPeerLimit() uint64 {
	maxLim := p.MaxPeerLimit()
	if maxLim <= maxLimitBuffer {
		return 0
	}
	return uint64(maxLim) - maxLimitBuffer
}

// isfromBadIP checks if the peer originates from an IP that exceeds the colocation limit.
// This method assumes the store lock is already held.
func (p *Status) isfromBadIP(pid peer.ID) bool {
	peerData, ok := p.store.PeerData(pid)
	if !ok || peerData.Address == nil {
		return false
	}
	ip, err := manet.ToIP(peerData.Address)
	if err != nil {
		return true
	}
	return p.ipTracker[ip.String()] > ColocationLimit
}

func (p *Status) addIpToTracker(pid peer.ID) {
	data, ok := p.store.PeerData(pid)
	if !ok || data.Address == nil {
		return
	}
	ip, err := manet.ToIP(data.Address)
	if err != nil || ip.IsLoopback() {
		return
	}
	p.ipTracker[ip.String()]++
}

// tallyIPTracker counts the known peers per IP again. As in addIpToTracker,
// loopback does not count: the nodes of one machine share that address.
func (p *Status) tallyIPTracker() {
	tracker := make(map[string]uint64)
	for _, peerData := range p.store.Peers() {
		if peerData.Address == nil {
			continue
		}
		ip, err := manet.ToIP(peerData.Address)
		if err != nil || ip.IsLoopback() {
			continue
		}
		tracker[ip.String()]++
	}
	p.ipTracker = tracker
}

func sameIP(firstAddr, secondAddr ma.Multiaddr) bool {
	// Exit early if we do get nil multiaddresses
	if firstAddr == nil || secondAddr == nil {
		return false
	}
	firstIP, err := manet.ToIP(firstAddr)
	if err != nil {
		return false
	}
	secondIP, err := manet.ToIP(secondAddr)
	if err != nil {
		return false
	}
	return firstIP.Equal(secondIP)
}
