package node

import (
	"testing"

	"github.com/stretchr/testify/require"

	n42api "github.com/n42blockchain/N42/internal/api"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
)

func TestHTTPServerEnableDisableRPC(t *testing.T) {
	h := newHTTPServer()
	require.False(t, h.rpcAllowed())

	require.NoError(t, h.enableRPC(nil, httpConfig{}))
	require.True(t, h.rpcAllowed())

	err := h.enableRPC(nil, httpConfig{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "already enabled")

	require.True(t, h.disableRPC())
	require.False(t, h.rpcAllowed())
	require.False(t, h.disableRPC()) // second call: nothing to disable
}

func TestHTTPServerEnableDisableWS(t *testing.T) {
	h := newHTTPServer()
	require.False(t, h.wsAllowed())

	require.NoError(t, h.enableWS(nil, wsConfig{}))
	require.True(t, h.wsAllowed())

	err := h.enableWS(nil, wsConfig{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "already enabled")

	require.True(t, h.disableWS())
	require.False(t, h.wsAllowed())
	require.False(t, h.disableWS())
}

func TestHTTPServerStopWSAlsoStopsHTTPWhenOnlyWS(t *testing.T) {
	h := newHTTPServer()
	require.NoError(t, h.enableWS(nil, wsConfig{}))
	// doStop is a no-op without a real listener, but stopWS exercises the
	// disableWS + "not rpcAllowed -> doStop" branch regardless.
	h.stopWS()
	require.False(t, h.wsAllowed())
}

func TestHTTPServerStopNoListenerIsNoop(t *testing.T) {
	h := newHTTPServer()
	require.NotPanics(t, func() { h.stop() })
}

func TestRegisterApisFromWhitelistSkipsUnlistedModules(t *testing.T) {
	// exposeAll=false and no modules whitelisted -> nothing registered, no error.
	require.NoError(t, RegisterApisFromWhitelist(nil, nil, nil, false))
}

// The wallet's question is answered on an endpoint that does not list n42; the
// rest of that namespace is not.
func TestPQCapabilitiesOfferedWithoutN42Module(t *testing.T) {
	srv := jsonrpc.NewServer()
	defer srv.Stop()
	require.NoError(t, RegisterApisFromWhitelist((&n42api.API{}).Apis(), []string{"web3"}, srv, false))
	client := jsonrpc.DialInProc(srv)
	defer client.Close()
	var caps map[string]interface{}
	require.NoError(t, client.Call(&caps, "n42_getPQCapabilities"))
	require.Equal(t, "n42-pq-v1", caps["protocol"])
	require.Equal(t, false, caps["enabled"])
	require.ErrorContains(t, client.Call(nil, "n42_getCommittee", "latest"), "does not exist")
}
