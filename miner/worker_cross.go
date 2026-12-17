// Copyright 2015 The go-ethereum Authors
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

package miner

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	istanbulBackend "github.com/ethereum/go-ethereum/consensus/istanbul/backend"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/eth/downloader"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/miner/minerconfig"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
)

// ##CROSS: legacy sync
// This file keeps the sealing loop that upstream removed with the merge. The worker
// builds a block on every new head with worker.go and hands it to the engine to seal.

const (
	// resultQueueSize is the size of channel listening to sealing result.
	resultQueueSize = 10

	// txChanSize is the size of channel listening to NewTxsEvent.
	// The number is referenced from the size of tx pool.
	txChanSize = 4096

	// chainHeadChanSize is the size of channel listening to ChainHeadEvent.
	chainHeadChanSize = 10

	// resubmitAdjustChanSize is the size of resubmitting interval adjustment channel.
	resubmitAdjustChanSize = 10

	// minRecommitInterval is the minimal time interval to recreate the sealing block with
	// any newly arrived transactions.
	minRecommitInterval = 1 * time.Second

	// maxRecommitInterval is the maximum time interval to recreate the sealing block with
	// any newly arrived transactions.
	maxRecommitInterval = 15 * time.Second

	// intervalAdjustRatio is the impact a single interval adjustment has on sealing work
	// resubmitting interval.
	intervalAdjustRatio = 0.1

	// intervalAdjustBias is applied during the new resubmit interval calculation in favor of
	// increasing upper limit or decreasing lower limit so that the limit can be reachable.
	intervalAdjustBias = 200 * 1000.0 * 1000.0

	// staleThreshold is the maximum depth of the acceptable stale block.
	staleThreshold = 7
)

// task contains all information for consensus engine sealing and result submitting.
type task struct {
	receipts  []*types.Receipt
	state     *state.StateDB
	block     *types.Block
	createdAt time.Time
}

// newWorkReq represents a request for new sealing work submitting with relative interrupt notifier.
type newWorkReq struct {
	interrupt *atomic.Int32
	timestamp int64
}

// intervalAdjust represents a resubmitting interval adjustment.
type intervalAdjust struct {
	ratio float64
	inc   bool
}

// worker is the main object which takes care of submitting new work to consensus engine
// and gathering the sealing result.
type worker struct {
	miner       *Miner
	eth         Backend
	chainConfig *params.ChainConfig
	engine      consensus.Engine
	chain       *core.BlockChain

	istanbulBackend *istanbulBackend.Backend // ##CROSS: istanbul

	// Subscriptions
	mux          *event.TypeMux
	txsCh        chan core.NewTxsEvent
	txsSub       event.Subscription
	chainHeadCh  chan core.ChainHeadEvent // Subscription for this worker.
	chainHeadSub event.Subscription

	// ##CROSS: istanbul
	// Subscription for istanbul consensus engine.
	istanbulChainHeadCh  chan core.ChainHeadEvent
	istanbulChainHeadSub event.Subscription
	// ##

	// Channels
	newWorkCh          chan *newWorkReq
	taskCh             chan *task
	resultCh           chan *types.Block
	startCh            chan struct{}
	exitCh             chan struct{}
	resubmitIntervalCh chan time.Duration
	resubmitAdjustCh   chan *intervalAdjust

	// Channels of the miner update loop
	minerStartCh chan struct{}
	minerStopCh  chan struct{}

	wg sync.WaitGroup

	coinbase common.Address // Protected by miner.confMu

	pendingMu    sync.RWMutex
	pendingTasks map[common.Hash]*task

	snapshotMu       sync.RWMutex // The lock used to protect the snapshots below
	snapshotBlock    *types.Block
	snapshotReceipts types.Receipts
	snapshotState    *state.StateDB

	// atomic status counters
	running atomic.Bool  // The indicator whether the consensus engine is running or not.
	newTxs  atomic.Int32 // New arrival transaction count since last sealing work submitting.
	syncing atomic.Bool  // The indicator whether the node is still syncing.

	// newpayloadTimeout is the maximum time allowance for filling a sealing block.
	newpayloadTimeout time.Duration

	// recommit is the time interval to re-create sealing work.
	recommit time.Duration

	// Test hooks
	newTaskHook  func(*task)                        // Method to call upon receiving a new sealing task.
	skipSealHook func(*task) bool                   // Method to decide whether skipping the sealing.
	fullTaskHook func()                             // Method to call before pushing the full sealing task.
	resubmitHook func(time.Duration, time.Duration) // Method to call upon updating resubmitting interval.
}

func newWorker(miner *Miner, eth Backend) *worker {
	config := miner.config
	worker := &worker{
		miner:              miner,
		eth:                eth,
		chainConfig:        miner.chainConfig,
		engine:             miner.engine,
		chain:              miner.chain,
		mux:                eth.EventMux(),
		coinbase:           config.Etherbase,
		pendingTasks:       make(map[common.Hash]*task),
		txsCh:              make(chan core.NewTxsEvent, txChanSize),
		chainHeadCh:        make(chan core.ChainHeadEvent, chainHeadChanSize),
		newWorkCh:          make(chan *newWorkReq),
		taskCh:             make(chan *task),
		resultCh:           make(chan *types.Block, resultQueueSize),
		startCh:            make(chan struct{}, 1),
		exitCh:             make(chan struct{}),
		resubmitIntervalCh: make(chan time.Duration),
		resubmitAdjustCh:   make(chan *intervalAdjust, resubmitAdjustChanSize),
		minerStartCh:       make(chan struct{}),
		minerStopCh:        make(chan struct{}),
	}
	if config.PendingFeeRecipient != (common.Address{}) {
		worker.coinbase = config.PendingFeeRecipient
	}
	// ##CROSS: istanbul
	if worker.istanbulBackend, _ = miner.engine.(*istanbulBackend.Backend); worker.istanbulBackend == nil {
		if beacon, ok := miner.engine.(*beacon.Beacon); ok {
			worker.istanbulBackend, _ = beacon.InnerEngine().(*istanbulBackend.Backend)
		}
	}
	// ##

	// Subscribe for transaction insertion events (whether from network or resurrects)
	worker.txsSub = miner.txpool.SubscribeTransactions(worker.txsCh, true)
	// Subscribe events for blockchain
	worker.chainHeadSub = miner.chain.SubscribeChainHeadEvent(worker.chainHeadCh)

	// ##CROSS: istanbul
	if worker.istanbulBackend != nil {
		worker.istanbulChainHeadCh = make(chan core.ChainHeadEvent, chainHeadChanSize)
		worker.istanbulChainHeadSub = miner.chain.SubscribeChainHeadEvent(worker.istanbulChainHeadCh)
	}
	// ##

	// Sanitize recommit interval if the user-specified one is too short.
	recommit := config.Recommit
	if recommit < minRecommitInterval {
		log.Warn("Sanitizing miner recommit interval", "provided", recommit, "updated", minRecommitInterval)
		recommit = minRecommitInterval
	}
	worker.recommit = recommit

	// Sanitize the timeout config for creating payload.
	newpayloadTimeout := config.NewPayloadTimeout
	if newpayloadTimeout == 0 {
		log.Warn("Sanitizing new payload timeout to default", "provided", newpayloadTimeout, "updated", minerconfig.DefaultConfig.NewPayloadTimeout)
		newpayloadTimeout = minerconfig.DefaultConfig.NewPayloadTimeout
	}
	if newpayloadTimeout < time.Millisecond*100 {
		log.Warn("Low payload timeout may cause high amount of non-full blocks", "provided", newpayloadTimeout, "default", minerconfig.DefaultConfig.NewPayloadTimeout)
	}
	worker.newpayloadTimeout = newpayloadTimeout

	worker.wg.Add(5)
	go worker.update()
	go worker.mainLoop()
	go worker.newWorkLoop(recommit)
	go worker.resultLoop()
	go worker.taskLoop()

	// ##CROSS: istanbul
	// Notify consensus of new heads on its own goroutine.
	if worker.istanbulBackend != nil {
		worker.wg.Add(1)
		go worker.istanbulNewHeadLoop()
	}
	// ##

	// Submit first work to initialize pending state.
	if !miner.chainConfig.IsIstanbulConsensus() {
		worker.startCh <- struct{}{}
	}
	return worker
}

// update keeps track of the downloader events. Please be aware that this is a one shot type of update loop.
// It's entered once and as soon as `Done` or `Failed` has been broadcasted the events are unregistered and
// the loop is exited. This to prevent a major security vuln where external parties can DOS you with blocks
// and halt your mining operation for as long as the DOS continues.
func (w *worker) update() {
	defer w.wg.Done()

	syncCh := make(chan downloader.SyncEvent, 16)
	syncSub := w.eth.SubscribeSyncEvents(syncCh)
	defer syncSub.Unsubscribe()

	// ##CROSS: istanbul
	// Keep Istanbul running during sync.
	// A node that is behind only sends stale messages that others ignore, and it follows the imported heads.
	if w.istanbulBackend != nil {
		syncSub.Unsubscribe()
		syncCh = nil
	}
	// ##

	shouldStart := false
	canStart := true
	for {
		select {
		case ev := <-syncCh:
			switch ev.Type {
			case downloader.SyncStarted:
				wasMining := w.isRunning()
				w.stop()
				canStart = false
				if wasMining {
					// Resume mining after sync was finished
					shouldStart = true
					log.Info("Mining aborted due to sync")
				}
				w.syncing.Store(true)
				log.Warn("downloader Start")

			case downloader.SyncFailed:
				canStart = true
				if shouldStart {
					w.start()
				}
				w.syncing.Store(false)
				log.Warn("downloader Failed")

			case downloader.SyncCompleted:
				canStart = true
				if shouldStart {
					w.start()
				}
				w.syncing.Store(false)

				// Stop reacting to downloader events
				syncSub.Unsubscribe()
				syncCh = nil
				log.Warn("downloader Done")
			}
		case <-w.minerStartCh:
			if canStart {
				w.start()
			}
			shouldStart = true
		case <-w.minerStopCh:
			shouldStart = false
			w.stop()
		case <-w.exitCh:
			return
		}
	}
}

// Start starts sealing blocks once the node isn't syncing.
func (miner *Miner) Start() {
	select {
	case miner.worker.minerStartCh <- struct{}{}:
	case <-miner.worker.exitCh:
	}
}

// Stop stops sealing blocks.
func (miner *Miner) Stop() {
	select {
	case miner.worker.minerStopCh <- struct{}{}:
	case <-miner.worker.exitCh:
	}
}

// Close terminates the sealing loop. It must be called at most once.
func (miner *Miner) Close() {
	miner.worker.close()
}

// Mining reports whether the miner is sealing blocks.
func (miner *Miner) Mining() bool {
	return miner.worker.isRunning()
}

// SetEtherbase sets the coinbase of the sealed blocks.
func (miner *Miner) SetEtherbase(addr common.Address) {
	miner.confMu.Lock()
	defer miner.confMu.Unlock()
	miner.worker.coinbase = addr
}

// SetRecommitInterval sets the interval for sealing work resubmitting.
func (miner *Miner) SetRecommitInterval(interval time.Duration) {
	select {
	case miner.worker.resubmitIntervalCh <- interval:
	case <-miner.worker.exitCh:
	}
}

// reserveSystemTxsGas takes the gas of the Istanbul system transactions out of the
// pool, so that the user transactions leave room for them.
func (miner *Miner) reserveSystemTxsGas(env *environment) error { // ##CROSS: consensus system contract
	engine := consensus.ToIstanbulEngine(miner.engine)
	if engine == nil {
		return nil
	}
	gasReserved := engine.EstimateGasForSystemTxs(miner.chain, env.header)
	if gasReserved == 0 {
		return nil
	}
	if err := env.gasPool.CheckGasLegacy(gasReserved); err != nil {
		return fmt.Errorf("failed to reserve gas for system transactions: %w", err)
	}
	log.Debug("Reserved gas for system transactions",
		"number", env.header.Number.Uint64(),
		"time", env.header.Time,
		"reserved", gasReserved,
		"available", env.gasPool.Available(false),
	)
	return nil
}

// postExecution runs the post-execution system calls. Istanbul blocks have no
// withdrawals and no consensus-layer requests, so they skip them.
func (miner *Miner) postExecution(ctx context.Context, env *environment, allLogs []*types.Log, withdrawals types.Withdrawals) ([][]byte, *bal.ConstructionBlockAccessList, error) { // ##CROSS: istanbul
	if miner.chainConfig.IsIstanbulConsensus() {
		return nil, nil, nil
	}
	return core.PostExecution(ctx, miner.chainConfig, env.header.Number, env.header.Time, allLogs, withdrawals, env.evm, uint32(env.tcount+1))
}

// etherbase retrieves the configured etherbase address.
func (w *worker) etherbase() common.Address {
	w.miner.confMu.RLock()
	defer w.miner.confMu.RUnlock()
	return w.coinbase
}

// pending returns the block being sealed. If the node isn't sealing, or that
// block is not built on the head block, it returns the head block instead.
func (w *worker) pending() (*types.Block, types.Receipts, *state.StateDB) {
	head := w.chain.CurrentBlock()
	if head == nil {
		return nil, nil, nil
	}
	if w.isRunning() {
		w.snapshotMu.RLock()
		block, receipts, state := w.snapshotBlock, w.snapshotReceipts, w.snapshotState
		w.snapshotMu.RUnlock()
		// A block left from before mining stopped can be built on an older head.
		if block != nil && state != nil && block.ParentHash() == head.Hash() {
			return block, receipts, state.Copy()
		}
	}
	// fallback to latest block
	stateDb, err := w.chain.StateAt(head.Root, head.Number, head.Time)
	if err != nil {
		return nil, nil, nil
	}
	return w.chain.GetBlockByHash(head.Hash()), w.chain.GetReceiptsByHash(head.Hash()), stateDb
}

// start sets the running status as 1 and triggers new work submitting.
func (w *worker) start() {
	w.running.Store(true)

	// ##CROSS: istanbul
	if w.istanbulBackend != nil {
		w.istanbulBackend.Start(w.chain, w.chain.CurrentBlockWithBody, rawdb.HasBadBlock)
	}

	w.startCh <- struct{}{}
}

// stop sets the running status as 0.
func (w *worker) stop() {
	// ##CROSS: istanbul
	if w.istanbulBackend != nil {
		w.istanbulBackend.Stop()
	}

	w.running.Store(false)
}

// isRunning returns an indicator whether worker is running or not.
func (w *worker) isRunning() bool {
	return w.running.Load()
}

// close terminates all background threads maintained by the worker.
// Note the worker does not support being closed multiple times.
func (w *worker) close() {
	w.running.Store(false)
	close(w.exitCh)
	w.wg.Wait()
}

// recalcRecommit recalculates the resubmitting interval upon feedback.
func recalcRecommit(minRecommit, prev time.Duration, target float64, inc bool) time.Duration {
	var (
		prevF = float64(prev.Nanoseconds())
		next  float64
	)
	if inc {
		next = prevF*(1-intervalAdjustRatio) + intervalAdjustRatio*(target+intervalAdjustBias)
		max := float64(maxRecommitInterval.Nanoseconds())
		if next > max {
			next = max
		}
	} else {
		next = prevF*(1-intervalAdjustRatio) + intervalAdjustRatio*(target-intervalAdjustBias)
		min := float64(minRecommit.Nanoseconds())
		if next < min {
			next = min
		}
	}
	return time.Duration(int64(next))
}

// newWorkLoop is a standalone goroutine to submit new sealing work upon received events.
func (w *worker) newWorkLoop(recommit time.Duration) {
	defer w.wg.Done()
	var (
		interrupt   *atomic.Int32
		minRecommit = recommit // minimal resubmit interval specified by user.
		timestamp   int64      // timestamp for each round of sealing.
	)

	timer := time.NewTimer(0)
	defer timer.Stop()
	<-timer.C // discard the initial tick

	// commit aborts in-flight transaction execution with given signal and resubmits a new one.
	commit := func(s int32) {
		if interrupt != nil {
			interrupt.Store(s)
		}
		interrupt = new(atomic.Int32)
		select {
		case w.newWorkCh <- &newWorkReq{interrupt: interrupt, timestamp: timestamp}:
		case <-w.exitCh:
			return
		}
		timer.Reset(recommit)
		w.newTxs.Store(0)
	}
	// clearPending cleans the stale pending tasks.
	clearPending := func(number uint64) {
		w.pendingMu.Lock()
		for h, t := range w.pendingTasks {
			if t.block.NumberU64()+staleThreshold <= number {
				delete(w.pendingTasks, h)
			}
		}
		w.pendingMu.Unlock()
	}

	for {
		select {
		case <-w.startCh:
			clearPending(w.chain.CurrentBlock().Number.Uint64())
			timestamp = time.Now().Unix()
			commit(commitInterruptNewHead)

		case head := <-w.chainHeadCh:
			// ##CROSS: istanbul
			// Consensus is notified of the new head by istanbulNewHeadLoop, so it is not delayed by a busy work loop here.
			clearPending(head.Header.Number.Uint64())
			timestamp = time.Now().Unix()
			commit(commitInterruptNewHead)

		case <-timer.C:
			// If sealing is running resubmit a new work cycle periodically to pull in
			// higher priced transactions. Disable this overhead for pending blocks.
			if w.isRunning() && (w.chainConfig.IsIstanbulConsensus() || // ##CROSS: istanbul
				(w.chainConfig.Clique != nil && w.chainConfig.Clique.Period > 0)) {
				// Short circuit if no new transaction arrives.
				if w.newTxs.Load() == 0 {
					timer.Reset(recommit)
					continue
				}
				commit(commitInterruptResubmit)
			}

		case interval := <-w.resubmitIntervalCh:
			// Adjust resubmit interval explicitly by user.
			if interval < minRecommitInterval {
				log.Warn("Sanitizing miner recommit interval", "provided", interval, "updated", minRecommitInterval)
				interval = minRecommitInterval
			}
			log.Info("Miner recommit interval update", "from", minRecommit, "to", interval)
			minRecommit, recommit = interval, interval

			if w.resubmitHook != nil {
				w.resubmitHook(minRecommit, recommit)
			}

		case adjust := <-w.resubmitAdjustCh:
			// Adjust resubmit interval by feedback.
			if adjust.inc {
				before := recommit
				target := float64(recommit.Nanoseconds()) / adjust.ratio
				recommit = recalcRecommit(minRecommit, recommit, target, true)
				log.Trace("Increase miner recommit interval", "from", before, "to", recommit)
			} else {
				before := recommit
				recommit = recalcRecommit(minRecommit, recommit, float64(minRecommit.Nanoseconds()), false)
				log.Trace("Decrease miner recommit interval", "from", before, "to", recommit)
			}

			if w.resubmitHook != nil {
				w.resubmitHook(minRecommit, recommit)
			}

		case <-w.exitCh:
			return
		}
	}
}

// istanbulNewHeadLoop notifies the Istanbul consensus engine of new chain heads on a dedicated subscription.
// NewChainHead only posts an event asynchronously, so this loop drains quickly and
// consensus progress is never gated by the miner's work loop, even when block build is slow.
func (w *worker) istanbulNewHeadLoop() {
	defer w.wg.Done()
	defer w.istanbulChainHeadSub.Unsubscribe()

	for {
		select {
		case <-w.istanbulChainHeadCh:
			w.istanbulBackend.NewChainHead()
		case <-w.istanbulChainHeadSub.Err():
			return
		case <-w.exitCh:
			return
		}
	}
}

// mainLoop is responsible for generating and submitting sealing work based on
// the received event.
func (w *worker) mainLoop() {
	defer w.wg.Done()
	defer w.txsSub.Unsubscribe()
	defer w.chainHeadSub.Unsubscribe()

	for {
		select {
		case req := <-w.newWorkCh:
			w.commitWork(req.interrupt, req.timestamp)

		case ev := <-w.txsCh:
			// Special case, if the consensus engine is 0 period clique(dev mode),
			// submit sealing work here since all empty submission will be rejected
			// by clique. Of course the advance sealing(empty submission) is disabled.
			if w.chainConfig.Clique != nil && w.chainConfig.Clique.Period == 0 {
				w.commitWork(nil, time.Now().Unix())
			}
			w.newTxs.Add(int32(len(ev.Txs)))

		// System stopped
		case <-w.exitCh:
			return
		case <-w.txsSub.Err():
			return
		case <-w.chainHeadSub.Err():
			return
		}
	}
}

// taskLoop is a standalone goroutine to fetch sealing task from the generator and
// push them to consensus engine.
func (w *worker) taskLoop() {
	defer w.wg.Done()
	var (
		stopCh chan struct{}
		prev   common.Hash
	)

	// interrupt aborts the in-flight sealing task.
	interrupt := func() {
		if stopCh != nil {
			close(stopCh)
			stopCh = nil
		}
	}
	for {
		select {
		case task := <-w.taskCh:
			if w.newTaskHook != nil {
				w.newTaskHook(task)
			}
			// Reject duplicate sealing work due to resubmitting.
			sealHash := w.engine.SealHash(task.block.Header())
			if sealHash == prev {
				continue
			}
			// Interrupt previous sealing operation
			interrupt()
			stopCh, prev = make(chan struct{}), sealHash

			if w.skipSealHook != nil && w.skipSealHook(task) {
				continue
			}
			w.pendingMu.Lock()
			w.pendingTasks[sealHash] = task
			w.pendingMu.Unlock()

			if err := w.engine.Seal(w.chain, task.block, w.resultCh, stopCh); err != nil {
				if err.Error() != "recently signed" {
					log.Warn("Block sealing failed", "err", err)
				}
				w.pendingMu.Lock()
				delete(w.pendingTasks, sealHash)
				w.pendingMu.Unlock()
			}
		case <-w.exitCh:
			interrupt()
			return
		}
	}
}

// resultLoop is a standalone goroutine to handle sealing result submitting
// and flush relative data to the database.
func (w *worker) resultLoop() {
	defer w.wg.Done()
	for {
		select {
		case block := <-w.resultCh:
			// Short circuit when receiving empty result.
			if block == nil {
				continue
			}
			// Short circuit when receiving duplicate result caused by resubmitting.
			if w.chain.HasBlock(block.Hash(), block.NumberU64()) {
				continue
			}
			var (
				sealhash = w.engine.SealHash(block.Header())
				hash     = block.Hash()
			)
			w.pendingMu.RLock()
			task, exist := w.pendingTasks[sealhash]
			w.pendingMu.RUnlock()
			if !exist {
				log.Error("Block found but no relative pending task", "number", block.Number(), "sealhash", sealhash, "hash", hash)
				continue
			}
			// Different block could share same sealhash, deep copy here to prevent write-write conflict.
			var (
				receipts = make([]*types.Receipt, len(task.receipts))
				logs     []*types.Log
			)
			for i, taskReceipt := range task.receipts {
				receipt := new(types.Receipt)
				receipts[i] = receipt
				*receipt = *taskReceipt

				// add block location fields
				receipt.BlockHash = hash
				receipt.BlockNumber = block.Number()
				receipt.TransactionIndex = uint(i)

				// Update the block hash in all logs since it is now available and not when the
				// receipt/log of individual transactions were created.
				receipt.Logs = make([]*types.Log, len(taskReceipt.Logs))
				for i, taskLog := range taskReceipt.Logs {
					log := new(types.Log)
					receipt.Logs[i] = log
					*log = *taskLog
					log.BlockHash = hash
				}
				logs = append(logs, receipt.Logs...)
			}
			// Commit block and state to database.
			_, err := w.chain.WriteBlockAndSetHead(block, receipts, logs, task.state, true, true)
			if err != nil {
				log.Error("Failed writing block to chain", "err", err)
				continue
			}
			log.Info("Successfully sealed new block", "number", block.Number(), "sealhash", sealhash, "hash", hash,
				"elapsed", common.PrettyDuration(time.Since(task.createdAt)))

			// Broadcast the block and announce chain insertion event
			w.mux.Post(core.NewMinedBlockEvent{Block: block})

		case <-w.exitCh:
			return
		}
	}
}

// copy creates a deep copy of environment.
func (env *environment) copy() *environment {
	cpy := &environment{
		signer:   env.signer,
		state:    env.state.Copy(),
		tcount:   env.tcount,
		coinbase: env.coinbase,
		header:   types.CopyHeader(env.header),
		receipts: copyReceipts(env.receipts),
	}
	if env.gasPool != nil {
		gasPool := *env.gasPool
		cpy.gasPool = &gasPool
	}
	cpy.txs = make([]*types.Transaction, len(env.txs))
	copy(cpy.txs, env.txs)

	if env.sidecars != nil {
		cpy.sidecars = make(types.BlobSidecars, len(env.sidecars)) // ##CROSS: blob sidecars
		copy(cpy.sidecars, env.sidecars)
		cpy.blobs = env.blobs
	}
	return cpy
}

// updateSnapshot updates pending snapshot block, receipts and state.
func (w *worker) updateSnapshot(env *environment) {
	w.snapshotMu.Lock()
	defer w.snapshotMu.Unlock()

	body := types.Body{Transactions: env.txs}
	if env.header.EmptyWithdrawalsHash() {
		body.Withdrawals = make([]*types.Withdrawal, 0)
	}
	w.snapshotBlock = types.NewBlock(
		env.header,
		&body,
		env.receipts,
		trie.NewStackTrie(nil),
	)
	w.snapshotReceipts = copyReceipts(env.receipts)
	w.snapshotState = env.state.Copy()
}

// commitWork generates several new sealing tasks based on the parent block
// and submit them to the sealer.
func (w *worker) commitWork(interrupt *atomic.Int32, timestamp int64) {
	// Abort committing if node is still syncing
	if w.syncing.Load() {
		return
	}
	start := time.Now()

	// Set the coinbase if the worker is running or it's required
	if !w.isRunning() {
		return
	}
	coinbase := w.etherbase()
	if coinbase == (common.Address{}) {
		log.Error("Refusing to mine without etherbase")
		return
	}
	work, err := w.miner.prepareWork(context.Background(), &generateParams{
		timestamp: uint64(timestamp),
		coinbase:  coinbase,
	}, false)
	if err != nil {
		return
	}
	defer work.discard()

	// ##CROSS: istanbul build limit
	// Bound the wall-clock time spent filling transactions.
	// The signal is polled between transactions, so the build cannot run
	// far past the round timeout and a proposal is always sealed in time.
	if interrupt != nil && w.chainConfig.IsIstanbulConsensus() && w.newpayloadTimeout > 0 {
		timer := time.AfterFunc(w.newpayloadTimeout, func() {
			// The interrupt is shared with newWorkLoop; keep an earlier reason.
			interrupt.CompareAndSwap(commitInterruptNone, commitInterruptTimeout)
		})
		defer timer.Stop()
	}
	// ##

	// Fill pending transactions from the txpool into the block.
	err = w.miner.fillTransactions(context.Background(), interrupt, work)
	switch {
	case err == nil:
		// The entire block is filled, decrease resubmit interval in case
		// of current interval is larger than the user-specified one.
		w.adjustResubmitInterval(&intervalAdjust{inc: false})

	case errors.Is(err, errBlockInterruptedByTimeout):
		// ##CROSS: istanbul build limit
		// Seal the partial block so a proposal exists before the consensus round times out.
		log.Warn("Block building interrupted by timeout, sealing partial block",
			"allowance", common.PrettyDuration(w.newpayloadTimeout), "number", work.header.Number.Uint64())
		// ##

	case errors.Is(err, errBlockInterruptedByRecommit):
		// Notify resubmit loop to increase resubmitting interval if the
		// interruption is due to frequent commits.
		gaslimit := work.header.GasLimit
		ratio := float64(gaslimit-work.gasPool.Available(false)) / float64(gaslimit)
		if ratio < 0.1 {
			ratio = 0.1
		}
		w.adjustResubmitInterval(&intervalAdjust{
			ratio: ratio,
			inc:   true,
		})

	case errors.Is(err, errBlockInterruptedByNewHead):
		// If the block building is interrupted by newhead event, discard it
		// totally. Committing the interrupted block introduces unnecessary
		// delay, and possibly causes miner to mine on the previous head,
		// which could result in higher uncle rate.
		return
	}
	// Submit the generated block for consensus sealing.
	w.commit(work.copy(), w.fullTaskHook, true, start)
}

// commit runs any post-transaction state modifications, assembles the final block
// and commits new work if consensus engine is running.
// Note the assumption is held that the mutation is allowed to the passed env, do
// the deep copy first.
func (w *worker) commit(env *environment, interval func(), update bool, start time.Time) error {
	if w.isRunning() {
		if interval != nil {
			interval()
		}
		body := types.Body{Transactions: env.txs}
		if env.header.EmptyWithdrawalsHash() {
			body.Withdrawals = make([]*types.Withdrawal, 0)
		}
		block, receipts, err := w.engine.FinalizeAndAssemble(w.chain, env.header, env.state, &body, env.receipts, nil)
		if err != nil {
			return err
		}
		// Check for db errors. If anything happened during the mining or IntermediateRoot, such as a
		// weird flush or a trie node missing, we need to bail out and not create a block.
		if dbErr := env.state.Error(); dbErr != nil {
			return fmt.Errorf("%w: %v", errStateReadFailure, dbErr)
		}
		env.txs = body.Transactions
		env.receipts = receipts

		// The receipts were made before the block hash was known (see applyTransaction).
		hash := block.Hash()
		for _, receipt := range receipts {
			receipt.BlockHash = hash
			for _, l := range receipt.Logs {
				l.BlockHash = hash
			}
		}

		// ##CROSS: blob sidecars
		// If Cancun enabled, sidecars can't be nil then.
		if w.chainConfig.IsCancun(env.header.Number, env.header.Time) && env.sidecars == nil {
			env.sidecars = make(types.BlobSidecars, 0)
		}
		block = block.WithSidecars(env.sidecars)
		// ##

		// Publish the pending block only after it is finalized. If mining stops after the
		// transactions are filled, the block is not assembled and the last snapshot stays.
		if update {
			w.updateSnapshot(env)
		}

		// Create a local environment copy, avoid the data race with snapshot state.
		// https://github.com/ethereum/go-ethereum/issues/24299
		env := env.copy()

		// If we're post merge, just ignore
		if !w.isTTDReached(block.Header()) {
			select {
			case w.taskCh <- &task{receipts: env.receipts, state: env.state, block: block, createdAt: time.Now()}:
				fees := totalFees(block, env.receipts)
				feesInEther := new(big.Float).Quo(new(big.Float).SetInt(fees), big.NewFloat(params.Ether))
				log.Info("Commit new sealing work", "number", block.Number(), "sealhash", w.engine.SealHash(block.Header()),
					"txs", env.tcount, "gas", block.GasUsed(), "fees", feesInEther,
					"elapsed", common.PrettyDuration(time.Since(start)))

			case <-w.exitCh:
				log.Info("Worker has exited")
			}
		}
	}
	return nil
}

// isTTDReached returns the indicator if the given block has reached the total
// terminal difficulty for The Merge transition.
func (w *worker) isTTDReached(header *types.Header) bool {
	td, ttd := w.chain.GetTd(header.ParentHash, header.Number.Uint64()-1), w.chain.Config().TerminalTotalDifficulty
	return td != nil && ttd != nil && td.Cmp(ttd) >= 0
}

// adjustResubmitInterval adjusts the resubmit interval.
func (w *worker) adjustResubmitInterval(message *intervalAdjust) {
	select {
	case w.resubmitAdjustCh <- message:
	default:
		log.Warn("the resubmitAdjustCh is full, discard the message")
	}
}

// copyReceipts makes a deep copy of the given receipts.
func copyReceipts(receipts []*types.Receipt) []*types.Receipt {
	result := make([]*types.Receipt, len(receipts))
	for i, l := range receipts {
		cpy := *l
		result[i] = &cpy
	}
	return result
}

// ##
