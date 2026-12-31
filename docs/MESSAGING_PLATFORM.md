# Messaging Platform

Moved out of CLAUDE.md on 2026-10-08. Message relay under internal/distributed/messaging/.

## Tests

```bash
go test ./internal/distributed/messaging/...            # Messaging tests
go test -race ./internal/distributed/messaging/...      # With race detector
go test ./internal/distributed/messaging/ -run "TestRelay|TestProtocol"  # P2P relay
```

### Messaging Platform

`internal/distributed/messaging/` relays signed messages between nodes:

**P2P Message Relay** (`protocol.go`, `relay.go`, `peer_handler.go`):
- `Envelope` wire format: version + sender (compressed secp256k1 pubkey) + topic + payload + timestamp + nonce + signature.
- `Relay` bridges the local `Service` ↔ libp2p GossipSub. Messages are sharded across 8 topics (`/n42/msg/shard/0..7`) for load balancing (configurable via `MessageShards`).
- Ring-buffer dedup cache (default 65536 entries) prevents message re-processing.
- `PeerHandler` implements the `/n42/msg/store_query/1.0.0` stream protocol for peer-to-peer historical message queries.
- P2P topics registered in `internal/p2p/topics.go`; scoring params in `gossip_scoring_params.go` (TopicWeight 0.1, non-critical); subscription filter in `pubsub_filter.go` allows `/n42/msg/` prefix.

**Configuration** (`conf/messaging_config.go` — `MessagingCfg`):

| Field | Default | Description |
|-------|---------|-------------|
| `Enabled` | `false` | Master switch for messaging service |
| `P2PRelayEnabled` | `false` | Enable GossipSub relay bridge |
| `MessageShards` | `8` | Number of GossipSub shard topics |
| `MaxEnvelopeSize` | `262144` | Max envelope size in bytes (256 KiB) |
| `DeduplicateCacheSize` | `65536` | Dedup ring buffer size |
| `MaxMessageSize` | `65536` | Max payload size (64 KiB) |
| `StoreCapacity` | `10000` | In-memory LRU store capacity |
| `StoreTTLSec` | `3600` | In-memory message TTL (1h) |
| `StoreQueryEnabled` | `false` | Enable peer store query protocol |
| `RLNRateLimit` | `10` | Local rate limit (msgs/min) |

The configuration still accepts fields for encryption, RLN, persistence, groups, stream server and DID. They have no effect: that code was never part of a node and has been removed.

**Node integration** (`internal/node/node.go`):
- `messagingService` field (line 162), created at line 1008-1012 when `MessagingCfg.Enabled` is true.
- Relay is injected via `Service.SetRelay()` after P2P service is available.
- Stopped in the "Distributed services" shutdown phase (line 1337-1338).

**P2P integration** (`internal/p2p/`):
- `topics.go`: `GossipMessagePrefix = "message/shard/"`, `GossipMessageFormat = "/n42/msg/shard/%d"`, `StoreQueryProtocol`.
- `gossip_scoring_params.go`: `messagingTopicParams()` — lightweight scoring (TopicWeight 0.1), injected via `topicScoreParams()` switch.
- `pubsub_filter.go`: `CanSubscribe()` allows topics with `/n42/msg/` prefix.
- `P2PPublisher` interface in `relay.go` matches `p2p.Service` methods (`PublishToTopic`, `SubscribeToTopic`).

