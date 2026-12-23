package node

import (
	"reflect"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/p2p"
)

// Every optional interface the consensus service asks of its p2p layer.
func TestAdapterOffersAll(t *testing.T) {
	a := reflect.TypeOf((*hotstuffP2PAdapter)(nil))
	s := reflect.TypeOf((*p2p.Service)(nil))
	for name, i := range map[string]reflect.Type{
		"ConsensusMsgNetwork":        reflect.TypeFor[hotstuff.ConsensusMsgNetwork](),
		"ConsensusMsgPeerLimiter":    reflect.TypeFor[hotstuff.ConsensusMsgPeerLimiter](),
		"ConsensusMsgSupportChecker": reflect.TypeFor[hotstuff.ConsensusMsgSupportChecker](),
		"TopicPeerCounter":           reflect.TypeFor[hotstuff.TopicPeerCounter](),
		"SubscribedPublisher":        reflect.TypeFor[hotstuff.SubscribedPublisher](),
		"P2PDirectSender":            reflect.TypeFor[hotstuff.P2PDirectSender](),
		"ViewReportNetwork":          reflect.TypeFor[hotstuff.ViewReportNetwork](),
		"ViewCertNetwork":            reflect.TypeFor[hotstuff.ViewCertNetwork](),
		"PubSub":                     reflect.TypeFor[interface{ PubSub() *pubsub.PubSub }](),
		"PeerID":                     reflect.TypeFor[interface{ PeerID() peer.ID }](),
		"Disconnect":                 reflect.TypeFor[interface{ Disconnect(peer.ID) error }](),
		"DenyPeerFor":                reflect.TypeFor[interface{ DenyPeerFor(peer.ID, time.Duration) }](),
		"SetConsensusShed": reflect.TypeFor[interface {
			SetConsensusShed(string, func(peer.ID, []byte) bool)
		}](),
	} {
		t.Logf("%-27s adapter %v service %v", name, a.Implements(i), s.Implements(i))
		if !a.Implements(i) {
			t.Errorf("the adapter does not offer %s", name)
		}
	}
	// What the adapter forwards by a second assertion must exist on the real service.
	if _, ok := any((*p2p.Service)(nil)).(interface{ DenyPeerFor(peer.ID, time.Duration) }); !ok {
		t.Error("p2p.Service has no DenyPeerFor")
	}
}
