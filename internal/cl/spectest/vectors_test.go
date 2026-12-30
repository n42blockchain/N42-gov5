//go:build n42el

// Run with N42_CL_VECTORS=/path/to/tests go test -tags n42el -count=1 -v -timeout=1h ./internal/cl/spectest
package spectest

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/utils"
)

type vector struct {
	dir, runner, handler string
	v                    clparams.StateVersion
	cfg                  *clparams.BeaconChainConfig
}

// Counts from the v1.7.4 release manifests, in minimal Fulu/Gloas,
// mainnet Fulu/Gloas order. A missing handler must not shrink the run.
var inventory = map[string][4]int{
	"ssz_static":        {7380, 9065, 300, 451},
	"operations":        {373, 460, 337, 419},
	"epoch_processing":  {158, 176, 143, 158},
	"sanity":            {103, 105, 91, 90},
	"finality":          {5, 5, 5, 5},
	"random":            {16, 16, 16, 16},
	"rewards":           {46, 46, 46, 46},
	"fork":              {20, 47, 18, 45},
	"transition":        {31, 37, 25, 29},
	"fork_choice":       {74, 98, 43, 60},
	"merkle_proof":      {4, 0, 4, 0},
	"fast_confirmation": {193, 196, 0, 0},
	"light_client":      {14, 12, 4, 4},
	"networking":        {221, 337, 220, 336},
	"sync":              {1, 0, 1, 0},
}

func TestCLVectors(t *testing.T) {
	root := os.Getenv("N42_CL_VECTORS")
	if root == "" {
		t.Skip("set N42_CL_VECTORS to the extracted v1.7.4 tests directory")
	}
	global := clparams.GetBeaconConfig()
	if global == nil {
		global = new(clparams.BeaconChainConfig)
		clparams.InitGlobalStaticConfig(global, &clparams.CaplinConfig{})
	}
	for i, pair := range []string{"minimal/fulu", "minimal/gloas", "mainnet/fulu", "mainnet/gloas"} {
		cfg := clparams.MainnetBeaconConfig
		if i < 2 {
			clparams.ApplyMinimalPreset(&cfg)
		}
		version := clparams.FuluVersion
		if i%2 == 1 {
			version = clparams.GloasVersion
		}
		*global = cfg
		for runner, counts := range inventory {
			if counts[i] == 0 {
				continue
			}
			dir := filepath.Join(root, pair, runner)
			var passed, failed, skipped int
			err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.Name() != "manifest.yaml" {
					return nil
				}
				rel, err := filepath.Rel(dir, path)
				if err != nil {
					return err
				}
				handler, _, _ := strings.Cut(rel, "/")
				local := cfg
				c := vector{filepath.Dir(path), runner, handler, version, &local}
				status, reason := c.run()
				switch status {
				case "pass":
					passed++
				case "fail":
					failed++
				case "not-run":
					skipped++
				}
				fmt.Printf("CASE\t%s/%s/%s\t%s\t%q\n", pair, runner, filepath.Dir(rel), status, reason)
				return nil
			})
			fmt.Printf("SUM\t%s\t%s\t%d\t%d\t%d\n", pair, runner, passed, failed, skipped)
			if err != nil || passed+failed+skipped != counts[i] {
				t.Errorf("%s: read %d of %d cases: %v", dir, passed+failed+skipped, counts[i], err)
			}
			if failed > 0 {
				t.Errorf("%s: %d failed", dir, failed)
			}
		}
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func (c vector) read(name string) []byte { return must(os.ReadFile(filepath.Join(c.dir, name))) }
func (c vector) ssz(name string) []byte {
	return must(utils.DecompressSnappy(c.read(name+".ssz_snappy"), false))
}
func (c vector) yaml(name string, out any) {
	if err := yaml.Unmarshal(c.read(name+".yaml"), out); err != nil {
		panic(err)
	}
}

type object interface {
	DecodeSSZ([]byte, int) error
	EncodeSSZ([]byte) ([]byte, error)
	HashSSZ() ([32]byte, error)
}

func (c vector) decode(x object, data []byte) {
	if err := c.decodeSSZ(x, data); err != nil {
		panic(err)
	}
}

func (c vector) decodeSSZ(x object, data []byte) error {
	if o, ok := x.(interface {
		DecodeSSZWithConfig([]byte, int, *clparams.BeaconChainConfig) error
	}); ok {
		return o.DecodeSSZWithConfig(data, int(c.v), c.cfg)
	}
	if err := x.DecodeSSZ(data, int(c.v)); err != nil {
		return err
	}
	// Nested attestation decoding infers the vector width but needs the preset for the bitlist limit.
	switch o := x.(type) {
	case *cltypes.AggregateAndProof:
		return o.Aggregate.ValidateForConfig(c.cfg, c.v)
	case *cltypes.SignedAggregateAndProof:
		return o.Message.Aggregate.ValidateForConfig(c.cfg, c.v)
	}
	return nil
}

// A panic in a decoder or transition is always a failure, even on a negative vector.
func (c vector) run() (status, reason string) {
	defer func() {
		if e := recover(); e != nil {
			status, reason = "fail", fmt.Sprint(e)
		}
	}()
	switch c.runner {
	case "ssz_static", "merkle_proof":
		name, input := c.handler, "serialized"
		if c.runner == "merkle_proof" {
			name = filepath.Base(filepath.Dir(c.dir))
			input = "object"
		}
		if name == "Eth1Block" || name == "PowBlock" {
			return "not-run", "not used by a follower: " + name
		}
		x := c.newObject(name)
		if x == nil {
			return "not-run", "unmapped SSZ type " + name
		}
		data := c.ssz(input)
		meta := struct{ Valid bool }{true}
		if c.has("meta.yaml") {
			c.yaml("meta", &meta)
		}
		err := c.decodeSSZ(x, data)
		if !meta.Valid {
			if err == nil {
				return "fail", "accepted invalid SSZ"
			}
			return "pass", ""
		}
		if err != nil {
			return "fail", err.Error()
		}
		if !bytes.Equal(data, must(x.EncodeSSZ(nil))) {
			return "fail", "SSZ round trip"
		}
		var root [32]byte
		if progressive, ok := x.(interface{ HashSSZProgressive() ([32]byte, error) }); ok && c.v >= clparams.GloasVersion {
			root = must(progressive.HashSSZProgressive())
		} else {
			root = must(x.HashSSZ())
		}
		if c.runner == "ssz_static" {
			var want struct{ Root string }
			c.yaml("roots", &want)
			if fmt.Sprintf("0x%x", root) != want.Root {
				return "fail", "SSZ root"
			}
		} else {
			var p struct {
				Leaf   string
				Index  uint64 `yaml:"leaf_index"`
				Branch []string
			}
			c.yaml("proof", &p)
			branch := make([]common.Hash, len(p.Branch))
			for i, h := range p.Branch {
				branch[i] = common.HexToHash(h)
			}
			if !utils.IsValidMerkleBranch(common.HexToHash(p.Leaf), branch, uint64(len(branch)), p.Index, root) {
				return "fail", "Merkle branch"
			}
		}
	case "networking", "light_client", "fast_confirmation", "sync":
		return "not-run", "outside CL0"
	default:
		return c.stateCase()
	}
	return "pass", ""
}
