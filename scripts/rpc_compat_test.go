//go:build ignore

// Run from execution-apis/tools after make build and importing the fixtures
// and applying tests/headfcu.json on a disposable local node:
// EXECUTION_APIS="$PWD/.." RPC_PORT=8545 go test -count=1 -v /path/to/gov5/scripts/rpc_compat_test.go
package rpccompat

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/ethereum/execution-apis/tools/iofile"
	"github.com/ethereum/execution-apis/tools/spec"
)

func TestRPCCompat(t *testing.T) {
	port, err := strconv.ParseUint(os.Getenv("RPC_PORT"), 10, 16)
	if err != nil || port == 0 {
		t.Fatal("set RPC_PORT to the local test node's port")
	}
	root := os.Getenv("EXECUTION_APIS")
	if root == "" {
		t.Fatal("set EXECUTION_APIS to the fixture repository")
	}
	schema, err := spec.Load(root + "/refs-openrpc.json")
	if err != nil {
		t.Fatal(err)
	}
	cases, err := iofile.LoadDirectory(t, root+"/tests", regexp.MustCompile(".*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("no .io files")
	}
	url := "http://127.0.0.1:" + strconv.Itoa(int(port))
	client := http.Client{
		Timeout:       5 * time.Second,
		Transport:     &http.Transport{},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			checker := spec.NewChecker(schema)
			var replies []json.RawMessage
			if len(tc.Messages) == 0 || len(tc.Messages)%2 != 0 {
				t.Fatal("expected request/response pairs")
			}
			for i := 0; i < len(tc.Messages); i += 2 {
				req, want := tc.Messages[i], tc.Messages[i+1]
				if !req.Send || want.Send {
					t.Fatal("invalid message order")
				}
				if err := checker.Request(req.Data); err != nil {
					t.Log(err)
				}
				resp, err := client.Post(url, "application/json", bytes.NewReader(req.Data))
				if err != nil {
					t.Fatal(err)
				}
				raw, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				replies = append(replies, raw)
				t.Logf("<< %s", raw)
				if err := checker.Response(raw); err != nil {
					t.Fatal(err)
				}
				var got, expected map[string]any
				if json.Unmarshal(raw, &got) != nil || json.Unmarshal(want.Data, &expected) != nil {
					t.Fatal("invalid response")
				}
				if _, hasError := got["error"]; tc.SpecOnly && !hasError {
					continue
				}
				redact(got, expected)
				if !reflect.DeepEqual(got, expected) {
					t.Fatalf("want %s", want.Data)
				}
			}
			if err := tc.RunScript(iofile.ScriptConfig{Log: t, OpenRPC: schema}, replies); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Match rpc-compat: ignore only shared error messages, including nested calls.
func redact(got, want any) {
	switch w := want.(type) {
	case map[string]any:
		g, _ := got.(map[string]any)
		for k, v := range w {
			if k != "error" {
				redact(g[k], v)
				continue
			}
			a, _ := g[k].(map[string]any)
			b, _ := v.(map[string]any)
			_, x := a["message"]
			_, y := b["message"]
			if x && y {
				delete(a, "message")
				delete(b, "message")
			}
		}
	case []any:
		g, _ := got.([]any)
		for i := 0; i < min(len(g), len(w)); i++ {
			redact(g[i], w[i])
		}
	}
}
