// Copyright 2023 The go-ethereum Authors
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

// Package locals implements tracking for "local" transactions
package locals

import (
	"cmp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/txpool/legacypool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/params"
)

var (
	recheckInterval = time.Minute
	localGauge      = metrics.GetOrRegisterGauge("txpool/local", nil)
	maxTrackedSize  = uint64(64 * 1024 * 1024) // ##CROSS: txtracker limit
)

// TxTracker is a struct used to track priority transactions; it will check from
// time to time if the main pool has forgotten about any of the transaction
// it is tracking, and if so, submit it again.
// This is used to track 'locals'.
// This struct does not care about transaction validity, price-bumps or account limits,
// but optimistically accepts transactions.
type TxTracker struct {
	all    map[common.Hash]*types.Transaction       // All tracked transactions
	byAddr map[common.Address]*legacypool.SortedMap // Transactions by address

	journal   *journal       // Journal of local transaction to back up to disk
	rejournal time.Duration  // How often to rotate journal
	pool      *txpool.TxPool // The tx pool to interact with
	signer    types.Signer

	shutdownCh chan struct{}
	mu         sync.Mutex
	wg         sync.WaitGroup
	ready      atomic.Bool // ##CROSS: journal readiness
	size       uint64      // ##CROSS: txtracker limit
}

// New creates a new TxTracker
func New(journalPath string, journalTime time.Duration, chainConfig *params.ChainConfig, next *txpool.TxPool) *TxTracker {
	pool := &TxTracker{
		all:        make(map[common.Hash]*types.Transaction),
		byAddr:     make(map[common.Address]*legacypool.SortedMap),
		signer:     types.LatestSigner(chainConfig),
		shutdownCh: make(chan struct{}),
		pool:       next,
	}
	if journalPath != "" {
		pool.journal = newTxJournal(journalPath)
		pool.rejournal = journalTime
	}
	return pool
}

// ##CROSS: journal readiness
// Ready reports whether transactions can be tracked with the configured persistence.
func (tracker *TxTracker) Ready() bool {
	return tracker.journal == nil || tracker.ready.Load()
}

// ##

// Track adds a transaction to the tracked set, returning ErrNotReady if the journal is unavailable.
// Note: blob-type transactions are ignored.
func (tracker *TxTracker) Track(tx *types.Transaction) error {
	return tracker.TrackAll([]*types.Transaction{tx})
}

// TrackAll adds transactions to the tracked set, returning ErrNotReady if the journal is unavailable.
// Note: blob-type transactions are ignored.
func (tracker *TxTracker) TrackAll(txs []*types.Transaction) error {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()

	// ##CROSS: journal readiness
	if !tracker.Ready() {
		return ErrNotReady
	}
	// ##
	// ##CROSS: txtracker limit
	if tracker.trackAll(txs, true) > 0 {
		return ErrTrackerFull
	}
	// ##
	return nil
}

// trackAll updates the tracked set while mu is held. Journal replay skips persistence.
// It returns the number of transactions dropped over the size limit.
func (tracker *TxTracker) trackAll(txs []*types.Transaction, persist bool) (dropped int) { // ##CROSS: txtracker limit
	for _, tx := range txs {
		if tx.Type() == types.BlobTxType {
			continue
		}
		// If we're already tracking it, it's a no-op
		if _, ok := tracker.all[tx.Hash()]; ok {
			continue
		}
		// Theoretically, checking the error here is unnecessary since sender recovery
		// is already part of basic validation. However, retrieving the sender address
		// from the transaction cache is effectively a no-op if it was previously verified.
		// Therefore, the error is still checked just in case.
		addr, err := types.Sender(tracker.signer, tx)
		if err != nil {
			continue
		}
		// ##CROSS: txtracker limit
		// Journal replay skips transactions that recheck would drop as stale.
		if !persist && tx.Nonce() < tracker.pool.Nonce(addr) {
			continue
		}
		// A transaction with the same nonce replaces the tracked one and frees its size.
		var replaced *types.Transaction
		if list := tracker.byAddr[addr]; list != nil {
			replaced = list.Get(tx.Nonce())
		}
		size := tracker.size + tx.Size()
		if replaced != nil {
			size -= replaced.Size()
		}
		if size > maxTrackedSize {
			dropped++
			continue
		}
		if replaced != nil {
			delete(tracker.all, replaced.Hash())
		}
		tracker.size = size
		// ##
		tracker.all[tx.Hash()] = tx
		if tracker.byAddr[addr] == nil {
			tracker.byAddr[addr] = legacypool.NewSortedMap()
		}
		tracker.byAddr[addr].Put(tx)

		// ##CROSS: journal readiness
		if persist && tracker.journal != nil {
			if err := tracker.journal.insert(tx); err != nil {
				log.Warn("Failed to journal local transaction", "hash", tx.Hash(), "err", err)
			}
		}
		// ##
	}
	localGauge.Update(int64(len(tracker.all)))
	return dropped // ##CROSS: txtracker limit
}

// recheck checks and returns any transactions that needs to be resubmitted.
func (tracker *TxTracker) recheck(journalCheck bool) []*types.Transaction {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()

	var (
		numStales = 0
		numGapped = 0 // ##CROSS: txtracker limit
		numOk     = 0
		resubmits []*types.Transaction
	)
	for sender, txs := range tracker.byAddr {
		// Wipe the stales
		next := tracker.pool.Nonce(sender) // ##CROSS: txtracker limit
		stales := txs.Forward(next)
		for _, tx := range stales {
			delete(tracker.all, tx.Hash())
			tracker.size -= tx.Size() // ##CROSS: txtracker limit
		}
		numStales += len(stales)

		// ##CROSS: txtracker limit
		// Only the sender can fill a nonce gap, so drop a tx behind one once the pool has dropped it too.
		for _, tx := range txs.Flatten() {
			if tx.Nonce() != next {
				break
			}
			next++
		}
		gapped := txs.Filter(func(tx *types.Transaction) bool {
			return tx.Nonce() > next && !tracker.pool.Has(tx.Hash())
		})
		for _, tx := range gapped {
			delete(tracker.all, tx.Hash())
			tracker.size -= tx.Size()
		}
		numGapped += len(gapped)
		// ##
		// Drop the sender once all its transactions are gone. Otherwise the
		// tracker retains an entry for every address that ever submitted a
		// transaction, and rechecks become increasingly expensive over time.
		if txs.Len() == 0 {
			delete(tracker.byAddr, sender)
			continue
		}

		// Check the non-stale
		for _, tx := range txs.Flatten() {
			if tracker.pool.Has(tx.Hash()) {
				numOk++
				continue
			}
			resubmits = append(resubmits, tx)
		}
	}

	if journalCheck { // rejournal
		rejournal := make(map[common.Address]types.Transactions)
		for _, tx := range tracker.all {
			addr, _ := types.Sender(tracker.signer, tx)
			rejournal[addr] = append(rejournal[addr], tx)
		}
		// Sort them
		for _, list := range rejournal {
			// cmp(a, b) should return a negative number when a < b,
			slices.SortFunc(list, func(a, b *types.Transaction) int {
				return cmp.Compare(a.Nonce(), b.Nonce())
			})
		}
		// Rejournal the tracker while holding the lock. No new transactions will
		// be added to the old journal during this period, preventing any potential
		// transaction loss.
		if tracker.journal != nil {
			if err := tracker.journal.rotate(rejournal); err != nil {
				log.Warn("Transaction journal rotation failed", "err", err)
			}
		}
	}
	localGauge.Update(int64(len(tracker.all)))
	log.Debug("Tx tracker status", "need-resubmit", len(resubmits), "stale", numStales, "gapped", numGapped, "ok", numOk) // ##CROSS: txtracker limit
	return resubmits
}

// Start implements node.Lifecycle interface
// Start is called after all services have been constructed and the networking
// layer was also initialized to spawn any goroutines required by the service.
func (tracker *TxTracker) Start() error {
	// ##CROSS: journal readiness
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if tracker.journal != nil {
		if err := tracker.journal.load(func(transactions []*types.Transaction) []error {
			// ##CROSS: txtracker limit
			if dropped := tracker.trackAll(transactions, false); dropped > 0 {
				log.Warn("Dropped journaled local transactions over the tracker limit", "count", dropped, "limit", maxTrackedSize)
			}
			// ##
			return nil
		}); err != nil {
			log.Warn("Failed to load local transaction journal", "err", err)
		}
		// Setup the writer for the upcoming transactions
		if err := tracker.journal.setupWriter(); err != nil {
			log.Error("Failed to setup the journal writer", "err", err)
			return err
		}
	}
	// ##

	tracker.wg.Add(1)
	go tracker.loop()

	tracker.ready.Store(true) // ##CROSS: journal readiness
	return nil
}

// Stop implements node.Lifecycle interface
// Stop terminates all goroutines belonging to the service, blocking until they
// are all terminated.
func (tracker *TxTracker) Stop() error {
	tracker.ready.Store(false) // ##CROSS: journal readiness

	close(tracker.shutdownCh)
	tracker.wg.Wait()

	// ##CROSS: journal readiness
	tracker.mu.Lock()
	var err error
	if tracker.journal != nil {
		err = tracker.journal.close()
	}
	tracker.mu.Unlock()
	return err
	// ##
}

func (tracker *TxTracker) loop() {
	defer tracker.wg.Done()

	var (
		lastJournal = time.Now()
		timer       = time.NewTimer(10 * time.Second) // Do initial check after 10 seconds, do rechecks more seldom.
	)
	for {
		select {
		case <-tracker.shutdownCh:
			return
		case <-timer.C:
			var rejournal bool
			if tracker.journal != nil && time.Since(lastJournal) > tracker.rejournal {
				rejournal, lastJournal = true, time.Now()
				log.Debug("Rejournal the transaction tracker")
			}
			resubmits := tracker.recheck(rejournal)
			if len(resubmits) > 0 {
				tracker.pool.Add(resubmits, false)
			}
			timer.Reset(recheckInterval)
		}
	}
}
