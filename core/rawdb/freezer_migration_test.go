// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package rawdb

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/stretchr/testify/require"
)

// ##CROSS: freezer difficulty migration

func TestFreezer_MigrateDifficultyTable(t *testing.T) {
	headers := makeHeaders(5)

	t.Run("migrates", func(t *testing.T) {
		legacyTables := map[string]freezerTableConfig{
			ChainFreezerHeaderTable:  {noSnappy: false},
			ChainFreezerHashTable:    {noSnappy: true},
			ChainFreezerBodiesTable:  {noSnappy: false, tailGroup: ChainFreezerBlockDataGroup},
			ChainFreezerReceiptTable: {noSnappy: false, tailGroup: ChainFreezerBlockDataGroup},
		}

		f, dir := newFreezerForTesting(t, legacyTables)

		require.NoError(t, writeTestAncientChain(f, headers, false))
		require.NoError(t, f.Close())

		f = newFreezerForTestingWithDir(t, chainFreezerTableConfigs, dir)
		defer f.Close()

		require.Equal(t, uint64(len(headers)), f.head.Load())
		require.Equal(t, uint64(len(headers)), f.tables[ChainFreezerDifficultyTable].items.Load())
		require.Equal(t, uint64(0), f.tables[ChainFreezerDifficultyTable].itemHidden.Load())
		checkAncientDifficulty(t, f, 0, 1)
		checkAncientDifficulty(t, f, 1, 3)
		checkAncientDifficulty(t, f, 4, 15)
	})

	t.Run("regenerates pruned table", func(t *testing.T) {
		legacyTables := map[string]freezerTableConfig{
			ChainFreezerHeaderTable:      {noSnappy: false},
			ChainFreezerHashTable:        {noSnappy: true},
			ChainFreezerBodiesTable:      {noSnappy: false, tailGroup: ChainFreezerBlockDataGroup},
			ChainFreezerReceiptTable:     {noSnappy: false, tailGroup: ChainFreezerBlockDataGroup},
			ChainFreezerDifficultyTable:  {noSnappy: true, tailGroup: ChainFreezerBlockDataGroup},
			ChainFreezerBlobSidecarTable: {noSnappy: false, tailGroup: ChainFreezerBlockDataGroup},
		}

		f, dir := newFreezerForTesting(t, legacyTables)

		require.NoError(t, writeTestAncientChain(f, headers, true))
		_, err := f.TruncateTail(ChainFreezerBlockDataGroup, 2)
		require.NoError(t, err)
		require.NoError(t, f.Close())

		f = newFreezerForTestingWithDir(t, chainFreezerTableConfigs, dir)
		defer f.Close()

		require.Equal(t, uint64(len(headers)), f.head.Load())
		require.Equal(t, uint64(len(headers)), f.tables[ChainFreezerDifficultyTable].items.Load())
		require.Equal(t, uint64(0), f.tables[ChainFreezerDifficultyTable].itemHidden.Load())
		checkAncientDifficulty(t, f, 0, 1)
		checkAncientDifficulty(t, f, 4, 15)
	})
}

// ##CROSS: additional database tables
// TestFreezer_OpenLegacyFreezer opens a chain freezer written without the go-cross tables (diffs, blobs)
// and without the upstream bals table, like a node before v1.4.x, and checks that the new tables join it.
func TestFreezer_OpenLegacyFreezer(t *testing.T) {
	var (
		headers      = makeHeaders(6)
		head         = uint64(len(headers))
		legacyTables = map[string]freezerTableConfig{
			ChainFreezerHeaderTable:  {noSnappy: false},
			ChainFreezerHashTable:    {noSnappy: true},
			ChainFreezerBodiesTable:  {noSnappy: false, tailGroup: ChainFreezerBlockDataGroup},
			ChainFreezerReceiptTable: {noSnappy: false, tailGroup: ChainFreezerBlockDataGroup},
		}
	)
	f, dir := newFreezerForTesting(t, legacyTables)
	require.NoError(t, writeTestAncientChain(f, headers, false))
	// Prune the old block data, like history pruning does.
	_, err := f.TruncateTail(ChainFreezerBlockDataGroup, 2)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	t.Run("readonly open needs a writable open first", func(t *testing.T) {
		_, err := NewFreezer(dir, "", true, 2049, chainFreezerTableConfigs)
		require.Error(t, err)
	})

	f = newFreezerForTestingWithDir(t, chainFreezerTableConfigs, dir)
	t.Run("keeps the existing data", func(t *testing.T) {
		require.Equal(t, head, f.head.Load())
		for i, header := range headers {
			enc, err := rlp.EncodeToBytes(header)
			require.NoError(t, err)
			data, err := f.Ancient(ChainFreezerHeaderTable, uint64(i))
			require.NoError(t, err)
			require.Equal(t, enc, data)
			data, err = f.Ancient(ChainFreezerHashTable, uint64(i))
			require.NoError(t, err)
			require.Equal(t, header.Hash().Bytes(), data)
		}
		tail, err := f.Tail(ChainFreezerBlockDataGroup)
		require.NoError(t, err)
		require.Equal(t, uint64(2), tail)
		_, err = f.Ancient(ChainFreezerBodiesTable, 1)
		require.Error(t, err)
		_, err = f.Ancient(ChainFreezerBodiesTable, 2)
		require.NoError(t, err)
	})
	t.Run("backfills the difficulty table from the headers", func(t *testing.T) {
		require.Equal(t, head, f.tables[ChainFreezerDifficultyTable].items.Load())
		require.Equal(t, uint64(0), f.tables[ChainFreezerDifficultyTable].itemHidden.Load())
		checkAncientDifficulty(t, f, 0, 1)
		checkAncientDifficulty(t, f, head-1, 21)
	})
	t.Run("aligns the blob and bal tables to the head", func(t *testing.T) {
		for _, group := range []string{ChainFreezerBlobSidecarGroup, ChainFreezerBALGroup} {
			tail, err := f.Tail(group)
			require.NoError(t, err)
			require.Equal(t, head, tail, group)
		}
		for _, kind := range []string{ChainFreezerBlobSidecarTable, ChainFreezerBALTable} {
			require.Equal(t, head, f.tables[kind].items.Load(), kind)
			_, err := f.Ancient(kind, head-1)
			require.Error(t, err, kind)
		}
	})
	t.Run("appends the next block to every table", func(t *testing.T) {
		_, err := f.ModifyAncients(func(op ethdb.AncientWriteOp) error {
			for _, kind := range []string{ChainFreezerHashTable, ChainFreezerHeaderTable, ChainFreezerBodiesTable, ChainFreezerReceiptTable} {
				if err := op.AppendRaw(kind, head, rlp.EmptyList); err != nil {
					return err
				}
			}
			if err := op.Append(ChainFreezerDifficultyTable, head, big.NewInt(28)); err != nil {
				return err
			}
			if err := op.AppendRaw(ChainFreezerBlobSidecarTable, head, nil); err != nil {
				return err
			}
			return op.AppendRaw(ChainFreezerBALTable, head, nil)
		})
		require.NoError(t, err)
		require.Equal(t, head+1, f.head.Load())
		data, err := f.Ancient(ChainFreezerBlobSidecarTable, head)
		require.NoError(t, err)
		require.Empty(t, data)
		checkAncientDifficulty(t, f, head, 28)
	})
	require.NoError(t, f.Close())

	t.Run("reopens readonly", func(t *testing.T) {
		f, err := NewFreezer(dir, "", true, 2049, chainFreezerTableConfigs)
		require.NoError(t, err)
		defer f.Close()
		frozen, err := f.Ancients()
		require.NoError(t, err)
		require.Equal(t, head+1, frozen)
		tail, err := f.Tail(ChainFreezerBlobSidecarGroup)
		require.NoError(t, err)
		require.Equal(t, head, tail)
	})
}

func makeHeaders(count int) []*types.Header {
	headers := make([]*types.Header, count)
	for i := range count {
		headers[i] = &types.Header{
			Number:     big.NewInt(int64(i)),
			Difficulty: big.NewInt(int64(i + 1)),
		}
	}
	return headers
}

func writeTestAncientChain(f *Freezer, headers []*types.Header, withDifficulty bool) error {
	_, err := f.ModifyAncients(func(op ethdb.AncientWriteOp) error {
		td := new(big.Int)
		for number, header := range headers {
			num := uint64(number)
			td.Add(td, header.Difficulty)
			if err := op.AppendRaw(ChainFreezerHashTable, num, header.Hash().Bytes()); err != nil {
				return err
			}
			if err := op.Append(ChainFreezerHeaderTable, num, header); err != nil {
				return err
			}
			if err := op.AppendRaw(ChainFreezerBodiesTable, num, rlp.EmptyList); err != nil {
				return err
			}
			if err := op.AppendRaw(ChainFreezerReceiptTable, num, rlp.EmptyList); err != nil {
				return err
			}
			if withDifficulty {
				if err := op.Append(ChainFreezerDifficultyTable, num, new(big.Int).Set(td)); err != nil {
					return err
				}
				if err := op.AppendRaw(ChainFreezerBlobSidecarTable, num, nil); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return err
}

func checkAncientDifficulty(t *testing.T, f *Freezer, number uint64, want int64) {
	t.Helper()

	data, err := f.Ancient(ChainFreezerDifficultyTable, number)
	require.NoError(t, err)

	td := new(big.Int)
	require.NoError(t, rlp.DecodeBytes(data, td))
	require.Zero(t, td.Cmp(big.NewInt(want)))
}
