//go:build n42el

package gossip

import (
	"context"
	"time"
)

type Gossip interface {
	Publish(ctx context.Context, name string, data []byte) error
	SubscribeWithExpiry(name string, expiry time.Time) error
}
