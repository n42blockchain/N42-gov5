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

// ErrCheckpointSyncRemoved is returned for a configuration that still asks for
// the removed checkpoint sync.
var ErrCheckpointSyncRemoved = errors.New("checkpoint.checkpoint_sync is set, but checkpoint sync was removed: v11 state sync replaces it; take checkpoint out of the configuration")

// CheckpointConfig is kept only so that a configuration which still enables the
// removed checkpoint sync is refused and not ignored.
type CheckpointConfig struct {
	Enable bool `json:"checkpoint_sync" yaml:"checkpoint_sync"`
}

// Validate refuses a configuration that enables checkpoint sync.
func (c *CheckpointConfig) Validate() error {
	if c.Enable {
		return ErrCheckpointSyncRemoved
	}
	return nil
}
