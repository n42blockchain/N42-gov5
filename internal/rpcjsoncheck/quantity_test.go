package rpcjsoncheck

import (
	"encoding"
	"encoding/json"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/contracts/deposit"
	"github.com/n42blockchain/N42/internal/ai/coord"
	"github.com/n42blockchain/N42/internal/api"
	"github.com/n42blockchain/N42/internal/api/filters"
	"github.com/n42blockchain/N42/internal/consensus/apoa"
	"github.com/n42blockchain/N42/internal/consensus/apos"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/ddn/gateway"
	"github.com/n42blockchain/N42/internal/debug"
	"github.com/n42blockchain/N42/internal/distributed/coprocessor"
	"github.com/n42blockchain/N42/internal/ethel/engineapi"
	"github.com/n42blockchain/N42/internal/ethel/publicrpc"
	"github.com/n42blockchain/N42/internal/mev"
	"github.com/n42blockchain/N42/internal/mobileverify"
	"github.com/n42blockchain/N42/internal/tracers"
	"github.com/n42blockchain/N42/internal/tracers/logger"
	"github.com/n42blockchain/N42/internal/txspool/encrypted"
	"github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/modules/state"
)

var (
	u256T          = reflect.TypeOf(uint256.Int{})
	jsonMarshalerT = reflect.TypeOf((*json.Marshaler)(nil)).Elem()
	textMarshalerT = reflect.TypeOf((*encoding.TextMarshaler)(nil)).Elem()
	errorT         = reflect.TypeOf((*error)(nil)).Elem()
)

// rpcServices lists the service types registered with the RPC servers (node,
// router, eth-el engine/public RPC, consensus engines, tracers). A new
// service belongs here.
var rpcServices = []any{
	(*api.BlockChainAPI)(nil), api.NewN42API(nil), (*api.TransactionAPI)(nil),
	(*api.Web3API)(nil), (*api.NetAPI)(nil), (*api.DebugAPI)(nil), (*api.TxsPoolAPI)(nil),
	(*api.ConsensusAPI)(nil), (*api.PQAPI)(nil), (*api.AdminAPI)(nil), (*api.PersonalAPI)(nil),
	(*api.MinerAPI)(nil), (*api.RPCAPI)(nil), (*api.BundlerAPI)(nil), (*api.MevAPI)(nil),
	(*api.SnapshotAPI)(nil), (*api.WitnessAPI)(nil), (*api.HotStuffReconfigAPI)(nil),
	(*api.EngineAPIV1)(nil), (*api.EngineAPIBlob)(nil), (*api.EngineAPIv4)(nil),
	(*api.OtterscanAPI)(nil), (*api.ZKProofAPI)(nil), (*api.BridgeAPI)(nil),
	(*filters.FilterAPI)(nil), (*tracers.API)(nil), (*tracers.TraceAPI)(nil),
	(*debug.HandlerT)(nil), (*apos.API)(nil), (*apoa.API)(nil), (*hotstuff.API)(nil),
	(*gateway.API)(nil), (*coprocessor.API)(nil), (*mobileverify.API)(nil),
	(*engineapi.EthAPIMinimal)(nil), (*engineapi.NetAPIMinimal)(nil), (*engineapi.Web3APIMinimal)(nil),
	(*publicrpc.NetPeersAPI)(nil), (*publicrpc.AdminAPI)(nil),
	(*publicrpc.CapabilitiesAPI)(nil), (*engineapi.TestingAPI)(nil), (*api.RawAPI)(nil), (*api.EthereumSimulateAPI)(nil),
}

// pushedPayloads are subscription payloads, which method signatures do not
// show: eth_subscribe logs and the mining-block push read by the mobile SDK.
var pushedPayloads = []any{block.Log{}, state.EntireCode{}, block.Header{}}

// hexEncoded are the types whose MarshalJSON pins uint256 quantities to hex.
var hexEncoded = []any{
	block.Header{}, block.Log{}, block.Receipt{}, block.Reward{}, state.EntireCode{},
	transaction.Authorization{}, logger.StructLog{},
	apos.MinedBlock{}, apos.MinedBlockResponse{}, apos.VerifiedBlockResponse{},
	apos.RewardResponse{}, apos.RewardResponseValue{}, deposit.Info{},
	api.UserOperationResult{}, api.SendUserOperationArgs{},
	mev.BuilderBid{}, mev.ExecutionPayload{},
	coord.TaskSpec{}, coord.Bid{}, coord.Negotiation{}, coord.AgentInfo{},
	encrypted.EncryptedTx{}, vm.UserOperation{}, vm.UserOperationV07{}, vm.AATransaction{},
	conf.Genesis{},
}

// implementsMarshaler mirrors encoding/json: a pointer-receiver marshaler
// is used only when the value is addressable.
func implementsMarshaler(t reflect.Type, addressable bool) bool {
	if t.Implements(jsonMarshalerT) || t.Implements(textMarshalerT) {
		return true
	}
	pt := reflect.PointerTo(t)
	return addressable && (pt.Implements(jsonMarshalerT) || pt.Implements(textMarshalerT))
}

// walk reports every path from t to a uint256.Int that encoding/json would
// encode with the uint256 methods (decimal from v1.3).
// Interface kinds other than error cannot be checked statically: they are
// reported through onIface so that the caller can require a reviewed
// allowlist entry (see allowedInterfaceResults).
func walk(t reflect.Type, addressable bool, path string, seen map[seenKey]bool, report, onIface func(string)) {
	if t == u256T || (t.Kind() == reflect.Pointer && t.Elem() == u256T) {
		report(path)
		return
	}
	// Interface kinds are reported on every path, before the seen check: the
	// same interface type (any) can appear in several fields of one result,
	// and each path needs its own reviewed allowlist entry. A marshaler
	// interface is no exception: a raw uint256.Int satisfies it too.
	if t.Kind() == reflect.Interface {
		if t != errorT {
			onIface(path)
		}
		return
	}
	// A func value cannot be encoded by encoding/json; report it as
	// unsupported so that it is reviewed rather than silently skipped.
	if t.Kind() == reflect.Func {
		onIface(path + "(func)")
		return
	}
	if seen[seenKey{t, addressable}] {
		return
	}
	// seen holds only the types on the current path (cycle guard), so a type
	// reachable through several fields is walked, and reported, once per path.
	seen[seenKey{t, addressable}] = true
	defer delete(seen, seenKey{t, addressable})
	if implementsMarshaler(t, addressable) {
		return
	}
	switch t.Kind() {
	case reflect.Chan:
		walk(t.Elem(), false, path+"<-", seen, report, onIface)
	case reflect.Pointer, reflect.Slice:
		walk(t.Elem(), true, path+"[]", seen, report, onIface)
	case reflect.Array:
		walk(t.Elem(), addressable, path+"[]", seen, report, onIface)
	case reflect.Map:
		walk(t.Key(), false, path+"{key}", seen, report, onIface)
		walk(t.Elem(), false, path+"{}", seen, report, onIface)
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if !f.IsExported() && !f.Anonymous {
				continue
			}
			if tag := f.Tag.Get("json"); tag == "-" {
				continue
			}
			walk(f.Type, addressable, path+"."+f.Name, seen, report, onIface)
		}
	}
}

type seenKey struct {
	t    reflect.Type
	addr bool
}

// TestRPCResultTypesHaveNoRawUint256 walks the result type of every method of
// every registered RPC service, plus the pushed payloads, and fails on any
// uint256.Int that would reach encoding/json without a hex encoder.
func TestRPCResultTypesHaveNoRawUint256(t *testing.T) {
	var bad, ifaces []string
	report := func(p string) { bad = append(bad, p) }
	onIface := func(p string) { ifaces = append(ifaces, p) }
	for _, svc := range rpcServices {
		st := reflect.TypeOf(svc)
		for i := 0; i < st.NumMethod(); i++ {
			m := st.Method(i)
			for j := 0; j < m.Type.NumOut(); j++ {
				out := m.Type.Out(j)
				if out == errorT {
					continue
				}
				walk(out, false, st.Elem().String()+"."+m.Name, map[seenKey]bool{}, report, onIface)
			}
		}
	}
	for _, p := range pushedPayloads {
		t := reflect.TypeOf(p)
		walk(t, false, "push "+t.String(), map[seenKey]bool{}, report, onIface)
	}
	for _, p := range hexEncoded {
		t := reflect.TypeOf(p)
		// Walk the fields, not the type: it has its own MarshalJSON.
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if !f.IsExported() || f.Tag.Get("json") == "-" || f.Type == u256T ||
				(f.Type.Kind() == reflect.Pointer && f.Type.Elem() == u256T) ||
				(f.Type.Kind() == reflect.Slice && f.Type.Elem() == u256T) {
				continue
			}
			walk(f.Type, false, t.String()+"."+f.Name, map[seenKey]bool{}, report, onIface)
		}
	}
	sort.Strings(bad)
	if len(bad) > 0 {
		t.Fatalf("uint256 values reach JSON without a hex encoder (decimal under holiman/uint256 v1.3):\n  %s",
			strings.Join(bad, "\n  "))
	}
	checkInterfaceResults(t, ifaces)
}

// fill sets every uint256 reachable in v to 16 (0x10), allocating pointers,
// slices and map-free structs on the way, so a decimal leak shows as "16".
func fill(v reflect.Value, depth int) {
	if depth > 6 {
		return
	}
	switch {
	case v.Type() == u256T:
		v.Set(reflect.ValueOf(*uint256.NewInt(16)))
		return
	case v.Kind() == reflect.Pointer && v.Type().Elem() == u256T:
		v.Set(reflect.ValueOf(uint256.NewInt(16)))
		return
	}
	switch v.Kind() {
	case reflect.Pointer:
		if v.Type().Elem().Kind() != reflect.Struct || !reaches(v.Type().Elem()) {
			return
		}
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem(), depth+1)
	case reflect.Slice:
		if !reaches(v.Type().Elem()) {
			return
		}
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(v.Index(0), depth+1)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				fill(v.Field(i), depth+1)
			}
		}
	}
}

func reaches(t reflect.Type) bool {
	found := false
	walkAll(t, map[reflect.Type]bool{}, &found)
	return found
}

func walkAll(t reflect.Type, seen map[reflect.Type]bool, found *bool) {
	if *found || seen[t] {
		return
	}
	seen[t] = true
	if t == u256T {
		*found = true
		return
	}
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array:
		walkAll(t.Elem(), seen, found)
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			if t.Field(i).IsExported() {
				walkAll(t.Field(i).Type, seen, found)
			}
		}
	}
}

var decimalQuantity = regexp.MustCompile(`"16"`)

// TestHexEncodedTypesEmitNoDecimalQuantity marshals every hex-encoded type
// with all its uint256 values set to 16 and fails if any comes out as the
// decimal string "16" instead of "0x10".
func TestHexEncodedTypesEmitNoDecimalQuantity(t *testing.T) {
	for _, p := range hexEncoded {
		typ := reflect.TypeOf(p)
		v := reflect.New(typ)
		fill(v.Elem(), 0)
		for _, x := range []any{v.Interface(), v.Elem().Interface()} {
			enc, err := json.Marshal(x)
			if err != nil {
				t.Errorf("%s: marshal: %v", typ, err)
				continue
			}
			if decimalQuantity.Match(enc) {
				t.Errorf("%s: decimal quantity in %s", typ, enc)
			}
			if !strings.Contains(string(enc), `"0x10"`) {
				t.Errorf("%s: no hex quantity in %s", typ, enc)
			}
		}
	}
}
