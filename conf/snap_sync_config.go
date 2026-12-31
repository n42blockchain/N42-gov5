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

package conf

import "errors"

// ErrSnapSyncRemoved is returned for a configuration that still asks for the
// removed snap sync client.
var ErrSnapSyncRemoved = errors.New("snap_sync.enable is set, but snap sync was removed: v11 state sync replaces it; take snap_sync out of the configuration")

// SnapSyncConfig is kept only so that a configuration which still enables the
// removed snap sync client is refused and not ignored.
type SnapSyncConfig struct {
	Enable bool `json:"enable" yaml:"enable"`
}

// Validate refuses a configuration that enables snap sync.
func (c *SnapSyncConfig) Validate() error {
	if c.Enable {
		return ErrSnapSyncRemoved
	}
	return nil
}
