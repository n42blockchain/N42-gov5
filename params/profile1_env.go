// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.

package params

import (
	"sort"
	"strings"
)

// Profile1EnvPrefix is the namespace of every N42 tuning variable. A
// Profile-1 node refuses each variable under it unless it is allowed below.
const Profile1EnvPrefix = "N42_"

// profile1EnvAllowed lists the only N42_ variables a Profile-1 node accepts,
// each with the one value it may carry (v1.4 allowlist). Every other N42_
// variable, whatever its value (even empty), is refused: the genesis is the
// only source of a consensus-visible value (standard P3, J4), and a bench
// knob must not ride onto a Profile-1 chain.
var profile1EnvAllowed = map[string]string{
	"N42_SYNC_ANCHOR": "enforce", // anchored ranges are enforced (standard §3)
	// AM35: a commit vote certifies a durably written block, and the vote
	// gate trusts every chaindata commit to be fsynced in order (a durable
	// child implies durable ancestors). safe-nosync would break both, so
	// only the default spelled out is accepted.
	"N42_MDBX_SYNC": "durable",
}

// Profile1EnvAllowlistMessage names the allowed variables for error text.
const Profile1EnvAllowlistMessage = "profile 1 allows only N42_SYNC_ANCHOR=enforce and N42_MDBX_SYNC=durable among N42_* variables"

// Profile1ForbiddenEnv returns, sorted, the names in environ ("KEY=VALUE"
// entries, as os.Environ returns) that a Profile-1 node must refuse: every
// N42_-prefixed name except the allowlist, and an allowed name with any value
// other than the prescribed one. Names without the prefix are ignored.
func Profile1ForbiddenEnv(environ []string) []string {
	var out []string
	for _, kv := range environ {
		key, value, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(key, Profile1EnvPrefix) {
			continue
		}
		if want, ok := profile1EnvAllowed[key]; ok && value == want {
			continue
		}
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}
