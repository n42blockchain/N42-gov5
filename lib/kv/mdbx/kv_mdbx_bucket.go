/*
   Copyright 2021 Erigon contributors

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package mdbx

import (
	"fmt"

	"github.com/erigontech/mdbx-go/mdbx"

	"github.com/n42blockchain/N42/lib/kv"
)

// ListBuckets - all buckets stored as keys of un-named bucket
func (tx *MdbxTx) ListBuckets() ([]string, error) { return tx.tx.ListDBI() }

func (tx *MdbxTx) CreateBucket(name string) error {
	cnfCopy := tx.db.buckets[name]
	dbi, err := tx.tx.OpenDBI(name, mdbx.DBAccede, nil, nil)
	if err != nil && !mdbx.IsNotFound(err) {
		return fmt.Errorf("create table: %s, %w", name, err)
	}
	if err == nil {
		cnfCopy.DBI = kv.DBI(dbi)
		var flags uint
		flags, err = tx.tx.Flags(dbi)
		if err != nil {
			return err
		}
		cnfCopy.Flags = kv.TableFlags(flags)

		tx.db.buckets[name] = cnfCopy
		return nil
	}

	// Bucket does not exist.
	// In ReadOnly or Accede mode, silently skip missing tables instead of
	// failing. This allows opening old databases that lack newer tables
	// (e.g., BlobSidecars, AccountHistoryKeys added in later versions).
	if tx.db.ReadOnly() || tx.db.Accede() {
		return nil
	}

	// Create the bucket in read-write mode.
	flags := tx.db.buckets[name].Flags
	var nativeFlags uint
	nativeFlags |= mdbx.Create
	if flags&kv.DupSort != 0 {
		nativeFlags |= mdbx.DupSort
		flags ^= kv.DupSort
	}
	if flags != 0 {
		return fmt.Errorf("unsupported flags provided for bucket %s", name)
	}

	dbi, err = tx.tx.OpenDBI(name, nativeFlags, nil, nil)
	if err != nil {
		return fmt.Errorf("create table: %s, %w", name, err)
	}
	cnfCopy.DBI = kv.DBI(dbi)
	tx.db.buckets[name] = cnfCopy
	return nil
}

func (tx *MdbxTx) dropEvenIfBucketIsNotDeprecated(name string) error {
	dbi := tx.db.buckets[name].DBI
	// if bucket was not open on db start, then it's may be deprecated
	// try to open it now without `Create` flag, and if fail then nothing to drop
	if dbi == NonExistingDBI {
		nativeDBI, err := tx.tx.OpenDBI(name, 0, nil, nil)
		if err != nil {
			if mdbx.IsNotFound(err) {
				return nil // DBI doesn't exists means no drop needed
			}
			return fmt.Errorf("bucket: %s, %w", name, err)
		}
		dbi = kv.DBI(nativeDBI)
	}

	if err := tx.tx.Drop(mdbx.DBI(dbi), true); err != nil {
		return err
	}
	cnfCopy := tx.db.buckets[name]
	cnfCopy.DBI = NonExistingDBI
	tx.db.buckets[name] = cnfCopy
	return nil
}

func (tx *MdbxTx) ClearBucket(bucket string) error {
	dbi := tx.db.buckets[bucket].DBI
	if dbi == NonExistingDBI {
		return nil
	}
	return tx.tx.Drop(mdbx.DBI(dbi), false)
}

func (tx *MdbxTx) DropBucket(bucket string) error {
	if cfg, ok := tx.db.buckets[bucket]; !(ok && cfg.IsDeprecated) {
		return fmt.Errorf("%w, bucket: %s", kv.ErrAttemptToDeleteNonDeprecatedBucket, bucket)
	}

	return tx.dropEvenIfBucketIsNotDeprecated(bucket)
}

// ForceRecreateBucket drops the bucket (del=true, invalidating its DBI) and
// recreates it using the flags from kv.ChaindataTablesCfg. Unlike ClearBucket,
// this resets the MDBX-level flags (e.g. DUPSORT) so a table whose on-disk
// flags drifted from the app's current config can self-heal. Works in Accede
// mode and bypasses the Accede short-circuit in CreateBucket.
func (tx *MdbxTx) ForceRecreateBucket(name string) error {
	desired, ok := kv.ChaindataTablesCfg[name]
	if !ok {
		return fmt.Errorf("ForceRecreateBucket: no TableCfg for %s", name)
	}

	if err := tx.dropEvenIfBucketIsNotDeprecated(name); err != nil {
		return fmt.Errorf("drop %s: %w", name, err)
	}

	flags := desired.Flags
	var nativeFlags uint
	nativeFlags |= mdbx.Create
	if flags&kv.DupSort != 0 {
		nativeFlags |= mdbx.DupSort
		flags ^= kv.DupSort
	}
	if flags != 0 {
		return fmt.Errorf("ForceRecreateBucket: unsupported flags for %s: %x", name, flags)
	}

	dbi, err := tx.tx.OpenDBI(name, nativeFlags, nil, nil)
	if err != nil {
		return fmt.Errorf("create %s: %w", name, err)
	}

	cnfCopy := desired
	cnfCopy.DBI = kv.DBI(dbi)
	tx.db.buckets[name] = cnfCopy
	return nil
}

// ExistsBucket: a table the store lacks keeps handle 0 when the store was
// opened Readonly or Accede (CreateBucket skips it). Handle 0 is MDBX's own
// free list and never a table.
func (tx *MdbxTx) ExistsBucket(bucket string) (bool, error) {
	if cfg, ok := tx.db.buckets[bucket]; ok {
		return cfg.DBI != NonExistingDBI && cfg.DBI != 0, nil
	}
	return false, nil
}

func (tx *MdbxTx) BucketSize(name string) (uint64, error) {
	st, err := tx.BucketStat(name)
	if err != nil {
		return 0, err
	}
	return (st.LeafPages + st.BranchPages + st.OverflowPages) * tx.db.opts.pageSize, nil
}

func (tx *MdbxTx) BucketStat(name string) (*mdbx.Stat, error) {
	var dbi mdbx.DBI
	switch name {
	case "freelist", "gc", "free_list":
		dbi = 0
	case "root":
		dbi = 1
	default:
		dbi = mdbx.DBI(tx.db.buckets[name].DBI)
	}
	st, err := tx.tx.StatDBI(dbi)
	if err != nil {
		return nil, fmt.Errorf("bucket: %s, %w", name, err)
	}
	return st, nil
}

func (tx *MdbxTx) DBSize() (uint64, error) {
	info, err := tx.db.env.Info(tx.tx)
	if err != nil {
		return 0, err
	}
	return info.Geo.Current, nil
}

func (db *MdbxKV) AllDBI() map[string]kv.DBI {
	res := map[string]kv.DBI{}
	for name, cfg := range db.buckets {
		res[name] = cfg.DBI
	}
	return res
}

func (db *MdbxKV) AllTables() kv.TableCfg {
	return db.buckets
}

func (db *MdbxKV) Env() *mdbx.Env {
	return db.env
}
