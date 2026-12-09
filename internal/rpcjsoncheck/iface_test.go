// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package rpcjsoncheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// allowedInterfaceResults lists every RPC result path that passes through an
// interface kind (interface{}, any, map[string]interface{}), where
// reflection cannot see a *uint256.Int held inside. A path is added here only
// after checking that no raw uint256.Int can be stored in it (a go/types sweep
// of all converters into interfaces at 8094c733 found none); a NEW such path
// fails TestRPCResultTypesHaveNoRawUint256 until it is reviewed and listed.
// Remove entries whose method is gone: stale entries fail too.
var allowedInterfaceResults = map[string]string{}

func init() {
	group := func(reason string, paths ...string) {
		for _, p := range paths {
			allowedInterfaceResults[p] = "reviewed at 8094c733 (sweep found no uint256 path): " + reason
		}
	}
	group("RPCMarshalBlock/RPCMarshalHeader/receipt maps: quantities are built as hexutil.Big/Uint64 values",
		"api.BlockChainAPI.GetBlockByHash{}", "api.BlockChainAPI.GetBlockByNumber{}",
		"api.BlockChainAPI.GetHeaderByHash{}", "api.BlockChainAPI.GetHeaderByNumber{}",
		"api.BlockChainAPI.GetUncleByBlockHashAndIndex{}", "api.BlockChainAPI.GetUncleByBlockNumberAndIndex{}",
		"api.TransactionAPI.GetTransactionReceipt{}",
		"api.DebugAPI.GetBadBlocks[][].Block{}",
		"api.OtterscanAPI.GetBlockDetails[].Block{}", "api.OtterscanAPI.GetBlockTransactions[].FullBlock{}",
		"api.OtterscanAPI.SearchTransactionsAfter[].Txs[]{}", "api.OtterscanAPI.SearchTransactionsBefore[].Txs[]{}")
	group("eth_syncing: false or a map of uint64/hexutil quantities",
		"api.BlockChainAPI.Syncing", "engineapi.EthAPIMinimal.Syncing")
	group("tracer results: json.RawMessage from the tracer, or ExecutionResult with hex-encoded StructLog",
		"api.DebugAPI.TraceBlockByHash[][].Result", "api.DebugAPI.TraceBlockByNumber[][].Result",
		"api.DebugAPI.TraceCall", "api.DebugAPI.TraceTransaction",
		"tracers.API.TraceBlock[][].Result", "tracers.API.TraceBlockByHash[][].Result",
		"tracers.API.TraceBlockByNumber[][].Result", "tracers.API.TraceCall", "tracers.API.TraceTransaction")
	group("trace_* stateDiff is always nil (not produced)",
		"tracers.TraceAPI.Call[].StateDiff", "tracers.TraceAPI.ReplayBlockTransactions[][].StateDiff",
		"tracers.TraceAPI.ReplayTransaction[].StateDiff")
	group("filter changes: hashes or block.Log (hex MarshalJSON), see pushedPayloads",
		"filters.FilterAPI.GetFilterChanges")
	group("string/number metadata maps: no uint256",
		"api.AdminAPI.Peers[][].Protocols{}", "api.PersonalAPI.ListWallets[]{}",
		"api.HotStuffReconfigAPI.PendingReconfigChanges{}",
		"coprocessor.API.GetTaskStatus{}", "coprocessor.API.Status{}", "mobileverify.API.Status{}")
	group("APIs() returns the jsonrpc.API registration entries, not a wire result",
		"api.WitnessAPI.APIs[].Service", "api.ZKProofAPI.APIs[].Service", "api.BridgeAPI.APIs[].Service")
	group("chain config alloc map: encoded by Genesis.MarshalJSON, a hexEncoded type",
		"conf.Genesis.Config[].Bor[].BlockAlloc{}")
}

// checkInterfaceResults fails on any interface-kind result path that has no
// reviewed allowlist entry, and on stale allowlist entries.
func checkInterfaceResults(t *testing.T, found []string) {
	t.Helper()
	seen := map[string]bool{}
	for _, p := range found {
		seen[p] = true
		if _, ok := allowedInterfaceResults[p]; !ok {
			t.Errorf("RPC result %s passes through an interface kind that reflection cannot check for "+
				"uint256.Int; make the type concrete (hexutil quantities) or review it and add it to "+
				"allowedInterfaceResults with a reason", p)
		}
	}
	for p := range allowedInterfaceResults {
		if !seen[p] {
			t.Errorf("allowedInterfaceResults has a stale entry %q (no such interface result any more)", p)
		}
	}
}

// registrationSites pins how many jsonrpc.API{Namespace: ...} literals each
// non-test source file contains. Any new registration changes a count and
// fails TestRPCRegistrationSitesArePinned until the service type is added to
// rpcServices and the count updated here.
var registrationSites = map[string]int{
	"internal/api/api.go":                    9,
	"internal/api/bridge_api.go":             1,
	"internal/api/engine_api_v1.go":          3,
	"internal/api/otterscan_api.go":          1,
	"internal/api/router.go":                 14,
	"internal/api/witness_api.go":            1,
	"internal/api/zkproof_api.go":            1,
	"internal/consensus/apoa/apoa.go":        1,
	"internal/consensus/apos/apos.go":        1,
	"internal/consensus/hotstuff/adapter.go": 1,
	"internal/debug/api.go":                  1,
	"internal/node/ddn.go":                   1,
	"internal/node/node.go":                  8,
	"internal/tracers/api.go":                2,
}

// TestRPCRegistrationSitesArePinned scans the module's real registration
// sites (composite literals with a Namespace key) so that a service registered
// without being added to rpcServices cannot go unnoticed.
func TestRPCRegistrationSitesArePinned(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "vendor", "node_modules", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !strings.Contains(string(src), "Namespace") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			return nil // unparsable (generated/templated) files carry no registrations
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			hasNS, hasSvc := false, false
			for _, e := range lit.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					if id, ok := kv.Key.(*ast.Ident); ok {
						hasNS = hasNS || id.Name == "Namespace"
						hasSvc = hasSvc || id.Name == "Service"
					}
				}
			}
			if hasNS && hasSvc {
				rel, _ := filepath.Rel(root, path)
				got[filepath.ToSlash(rel)]++
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var diffs []string
	for p, n := range got {
		if registrationSites[p] != n {
			diffs = append(diffs, fmt.Sprintf("%s: %d registrations, pinned %d", p, n, registrationSites[p]))
		}
	}
	for p, n := range registrationSites {
		if _, ok := got[p]; !ok {
			diffs = append(diffs, fmt.Sprintf("%s: no registrations, pinned %d", p, n))
		}
	}
	sort.Strings(diffs)
	if len(diffs) > 0 {
		t.Fatalf("RPC registration sites changed; add the new service type to rpcServices and update registrationSites:\n  %s",
			strings.Join(diffs, "\n  "))
	}
}
