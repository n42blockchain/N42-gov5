// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hexutil

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sync"

	"github.com/holiman/uint256"
)

var u256T = reflect.TypeOf((*U256)(nil))

// U256 marshals/unmarshals a uint256.Int as a JSON string with 0x prefix,
// the Ethereum hex quantity form. It pins that form independently of the
// linked holiman/uint256 version: from v1.3 uint256.Int marshals as a
// decimal string. Convert with (*U256)(x) / (*uint256.Int)(u).
type U256 uint256.Int

// MarshalText implements encoding.TextMarshaler.
func (b U256) MarshalText() ([]byte, error) {
	u := uint256.Int(b)
	return []byte(u.Hex()), nil
}

// UnmarshalJSON implements json.Unmarshaler. Only a quoted hex quantity is
// accepted, as uint256 v1.2 did.
func (b *U256) UnmarshalJSON(input []byte) error {
	if !isString(input) {
		return errNonString(u256T)
	}
	return wrapTypeError(b.UnmarshalText(input[1:len(input)-1]), u256T)
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (b *U256) UnmarshalText(input []byte) error {
	return (*uint256.Int)(b).SetFromHex(string(input))
}

// String returns the hex encoding of b.
func (b *U256) String() string {
	return (*uint256.Int)(b).Hex()
}

// U256Ptr converts a *uint256.Int to *U256 for JSON encoding (nil stays nil).
func U256Ptr(x *uint256.Int) *U256 { return (*U256)(x) }

// U256Slice converts a []uint256.Int to []U256 for JSON encoding.
func U256Slice(x []uint256.Int) []U256 {
	if x == nil {
		return nil
	}
	out := make([]U256, len(x))
	for i := range x {
		out[i] = U256(x[i])
	}
	return out
}

var (
	u256IntT      = reflect.TypeOf(uint256.Int{})
	u256PtrT      = reflect.PointerTo(u256IntT)
	u256SliceT    = reflect.SliceOf(u256IntT)
	hexU256T      = reflect.TypeOf(U256{})
	hexU256PtrT   = reflect.PointerTo(hexU256T)
	hexU256SliceT = reflect.SliceOf(hexU256T)
	hexViewTypes  sync.Map // reflect.Type -> reflect.Type
)

// MarshalJSONHexU256 JSON-encodes the struct v exactly as encoding/json
// would (same keys, order and tags) except that every field of type
// uint256.Int, *uint256.Int or []uint256.Int is written as a 0x hex quantity
// (U256). It is the shared MarshalJSON body for types whose JSON must not
// change with the holiman/uint256 version; v must be a struct (or pointer to
// one) of a type without its own MarshalJSON, typically a local
// `type plain T` copy, so the call does not recurse.
func MarshalJSONHexU256(v any) ([]byte, error) {
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return []byte("null"), nil
		}
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct {
		return nil, fmt.Errorf("hexutil: MarshalJSONHexU256 needs a struct, got %s", rv.Type())
	}
	vt, err := hexViewType(rv.Type())
	if err != nil {
		return nil, err
	}
	out := reflect.New(vt).Elem()
	for i, j := 0, 0; i < rv.NumField(); i++ {
		f := rv.Type().Field(i)
		if !f.IsExported() {
			continue
		}
		src := rv.Field(i)
		dst := out.Field(j)
		j++
		switch f.Type {
		case u256PtrT:
			dst.Set(src.Convert(hexU256PtrT))
		case u256IntT:
			dst.Set(src.Convert(hexU256T))
		case u256SliceT:
			if !src.IsNil() {
				dst.Set(reflect.ValueOf(U256Slice(src.Interface().([]uint256.Int))))
			}
		default:
			dst.Set(src)
		}
	}
	return json.Marshal(out.Interface())
}

// hexViewType derives (and caches) t with its uint256 fields retyped to U256
// and its unexported fields, which encoding/json ignores, dropped.
func hexViewType(t reflect.Type) (reflect.Type, error) {
	if vt, ok := hexViewTypes.Load(t); ok {
		return vt.(reflect.Type), nil
	}
	fields := make([]reflect.StructField, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.Anonymous {
			return nil, fmt.Errorf("hexutil: MarshalJSONHexU256 does not support embedded field %s.%s", t, f.Name)
		}
		if !f.IsExported() {
			continue
		}
		switch f.Type {
		case u256PtrT:
			f.Type = hexU256PtrT
		case u256IntT:
			f.Type = hexU256T
		case u256SliceT:
			f.Type = hexU256SliceT
		}
		f.Index = nil
		f.Offset = 0
		fields = append(fields, f)
	}
	vt := reflect.StructOf(fields)
	hexViewTypes.Store(t, vt)
	return vt, nil
}
