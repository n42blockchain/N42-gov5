//go:build n42el

package sentinel

import "testing"

func TestConnectedPeerLimit(t *testing.T) {
	if exceedsPeerLimit(1, 1) {
		t.Error("first connection rejected with one peer allowed")
	}
	if !exceedsPeerLimit(2, 1) {
		t.Error("second connection allowed with one peer allowed")
	}
}
