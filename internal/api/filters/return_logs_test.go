package filters

import (
	"encoding/json"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
)

// eth_getLogs must serve a log the way Ethereum does: hex data and quantities, and
// "topics": [] (not null) for a LOG0.
func TestReturnLogsJSON(t *testing.T) {
	got, err := json.Marshal((&FilterAPI{}).returnLogs([]*block.Log{{BlockNumber: uint256.NewInt(18), TxIndex: 2, Index: 3}}))
	if err != nil {
		t.Fatal(err)
	}
	zero := "0x0000000000000000000000000000000000000000000000000000000000000000"
	want := `[{"address":"0x0000000000000000000000000000000000000000","topics":[],"data":"0x","blockNumber":"0x12",` +
		`"transactionHash":"` + zero + `","transactionIndex":"0x2","blockHash":"` + zero + `","logIndex":"0x3","removed":false}]`
	if string(got) != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if got, _ := json.Marshal((&FilterAPI{}).returnLogs(nil)); string(got) != "[]" {
		t.Fatalf("no logs: got %s, want []", got)
	}
}
