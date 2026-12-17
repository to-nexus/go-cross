package miner

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	istanbulBackend "github.com/ethereum/go-ethereum/consensus/istanbul/backend"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/txpool/legacypool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/bls"
	"github.com/ethereum/go-ethereum/eth/downloader"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/stretchr/testify/require"
)

// ##CROSS: istanbul

func TestMiner_Update(t *testing.T) {
	for _, mode := range []ethconfig.SyncMode{ethconfig.FullSync, ethconfig.SnapSync} {
		t.Run(fmt.Sprintf("keeps consensus running across failed %v syncs", mode), func(t *testing.T) {
			miner, backend := newIstanbulMiner(t)
			startMiner(t, miner)
			chain := miner.worker.chain
			dl := downloader.New(chain.TrieDB().Disk(), mode, chain, nil, nil, false)
			t.Cleanup(dl.Terminate)
			backend.forward(t, dl)

			for i := 0; i < 3; i++ {
				peer := &withheldHeadPeer{requested: make(chan struct{}, 1)}
				id := fmt.Sprintf("attacker-%d", i)
				require.NoError(t, dl.RegisterPeer(id, eth.ETH68, peer))

				head, td := peer.Head()
				done := make(chan error, 1)
				go func() { done <- dl.LegacySync(id, head, td, nil) }()
				select {
				case <-peer.requested:
				case <-time.After(time.Second):
					t.Fatal("missing head request")
				}
				// The downloader posts SyncStarted before it asks for the head.
				backend.send(downloader.SyncEvent{Type: downloader.SyncStarted})
				requireRunning(t, miner)

				dl.Cancel() // End the withheld request without waiting for the network timeout.
				select {
				case err := <-done:
					require.Error(t, err)
				case <-time.After(time.Second):
					t.Fatal("head request was not canceled")
				}
				backend.send(downloader.SyncEvent{Type: downloader.SyncStarted})
				require.Empty(t, miner.worker.startCh, "a failed sync must not restart the running engine")
				require.NoError(t, dl.UnregisterPeer(id))
			}
		})
	}

	t.Run("follows new chain heads during a sync", func(t *testing.T) {
		miner, backend := newIstanbulMiner(t)
		startMiner(t, miner)
		backend.send(downloader.SyncEvent{Type: downloader.SyncStarted})

		chain := miner.worker.chain
		header := types.CopyHeader(chain.CurrentBlock())
		statedb, err := chain.StateAt(header.Root, header.Number, header.Time)
		require.NoError(t, err)

		header.ParentHash = header.Hash()
		header.Number = new(big.Int).Add(header.Number, common.Big1)
		header.Time++

		_, err = chain.WriteBlockAndSetHead(types.NewBlockWithHeader(header), nil, nil, statedb, false, false)
		require.NoError(t, err)
		require.NoError(t, miner.worker.istanbulBackend.NewChainHead())
		require.Eventually(t, func() bool {
			_, view := miner.worker.istanbulBackend.CurrentStat()
			return view.Sequence.Uint64() == header.Number.Uint64()+1
		}, time.Second, time.Millisecond)
		requireRunning(t, miner)
	})

	t.Run("starts right away during a sync", func(t *testing.T) {
		miner, backend := newIstanbulMiner(t)
		backend.send(downloader.SyncEvent{Type: downloader.SyncStarted})
		startMiner(t, miner)
		requireRunning(t, miner)
	})

	t.Run("keeps a manual stop during a sync", func(t *testing.T) {
		miner, backend := newIstanbulMiner(t)
		startMiner(t, miner)
		backend.send(downloader.SyncEvent{Type: downloader.SyncStarted})
		miner.Stop()
		backend.send(downloader.SyncEvent{Type: downloader.SyncFailed, Err: errors.New("header timeout")})
		backend.send(downloader.SyncEvent{Type: downloader.SyncCompleted, Latest: miner.worker.chain.CurrentHeader()})
		miner.Stop() // The loop takes this only after it handled the first stop and the events.
		require.False(t, miner.Mining())
		require.False(t, miner.worker.istanbulBackend.Started())
		require.Empty(t, miner.worker.startCh)
	})
}

// syncBackend serves the downloader sync events to the miner.
type syncBackend struct {
	Backend
	feed event.Feed
}

func (b *syncBackend) SubscribeSyncEvents(ch chan<- downloader.SyncEvent) event.Subscription {
	return b.feed.Subscribe(ch)
}

func (b *syncBackend) send(ev downloader.SyncEvent) {
	b.feed.Send(ev)
}

// forward passes the sync events of the downloader on to the miner.
func (b *syncBackend) forward(t *testing.T, dl *downloader.Downloader) {
	ch := make(chan downloader.SyncEvent, 16)
	sub := dl.SubscribeSyncEvents(ch)
	t.Cleanup(sub.Unsubscribe)
	go func() {
		for {
			select {
			case ev := <-ch:
				b.send(ev)
			case <-sub.Err():
				return
			}
		}
	}()
}

// startMiner starts the miner and waits until the worker has started the engine.
func startMiner(t *testing.T, miner *Miner) {
	t.Helper()
	miner.Start()
	select {
	case <-miner.worker.startCh:
	case <-time.After(time.Second):
		t.Fatal("miner did not start")
	}
}

func requireRunning(t *testing.T, miner *Miner) {
	t.Helper()
	require.True(t, miner.Mining())
	require.True(t, miner.worker.istanbulBackend.Started())
	require.False(t, miner.worker.syncing.Load())
}

// withheldHeadPeer claims a high TD and never answers header requests.
type withheldHeadPeer struct {
	downloader.Peer
	requested chan struct{}
}

func (p *withheldHeadPeer) Head() (common.Hash, *big.Int) {
	return common.Hash{0xff}, new(big.Int).Lsh(big.NewInt(1), 99)
}

func (p *withheldHeadPeer) RequestHeadersByHash(common.Hash, int, int, bool, chan *eth.Response) (*eth.Request, error) {
	p.requested <- struct{}{}
	return &eth.Request{}, nil
}

// newIstanbulMiner runs the real PoSA backend and Miner event loop without the block-building worker loops.
func newIstanbulMiner(t *testing.T) (*Miner, *syncBackend) {
	t.Helper()

	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	blsKey, err := bls.RandKey()
	require.NoError(t, err)

	address := crypto.PubkeyToAddress(key.PublicKey)
	config := *params.CrossTestChainConfig
	config.Istanbul = &params.IstanbulConfig{
		PoSA: &params.PoSAConfig{
			Admin:                address,
			CouncilPeriod:        86400,
			ValidatorEpochLength: 300,
			Validators: []params.PoSAValidator{
				{Operator: address, Validator: address, Signer: blsKey.PublicKey().Marshal(), ID: "validator"},
			},
		},
	}
	extra, err := rlp.EncodeToBytes(&types.IstanbulExtra{
		Validators: []common.Address{address}, Signers: []types.BLSPublicKey{types.BytesToBLSPublicKey(blsKey.PublicKey().Marshal())},
	})
	require.NoError(t, err)

	genesis := &core.Genesis{
		Config:     &config,
		GasLimit:   30_000_000,
		Difficulty: big.NewInt(1),
		Mixhash:    types.IstanbulDigest,
		ExtraData:  extra,
	}
	err = core.MakeGenesis(genesis, core.GenesisContracts{Breakpoint: true})
	require.NoError(t, err)

	db := rawdb.NewMemoryDatabase()
	engine := istanbulBackend.New(&config, key, blsKey, db, nil)
	chain, err := core.NewBlockChain(db, genesis, engine, nil)
	require.NoError(t, err)
	t.Cleanup(func() { chain.Stop(); db.Close() })

	// Install a PoSA head; block verification is not part of this lifecycle test.
	statedb, err := chain.StateAt(chain.Genesis().Root(), chain.Genesis().Number(), chain.Genesis().Time())
	require.NoError(t, err)

	header := chain.Genesis().Header()
	header.ParentHash, header.Number, header.Time, header.Coinbase = header.Hash(), big.NewInt(1), 1, address
	header.Extra, err = rlp.EncodeToBytes(&types.IstanbulExtra{})
	require.NoError(t, err)

	_, err = chain.WriteBlockAndSetHead(types.NewBlockWithHeader(header), nil, nil, statedb, false, false)
	require.NoError(t, err)
	require.True(t, config.IsIstanbulPoSA(header.Number, header.Time))

	backend := new(syncBackend)
	miner := &Miner{chainConfig: &config, engine: engine, chain: chain}
	miner.worker = &worker{
		miner:           miner,
		eth:             backend,
		chain:           chain,
		chainConfig:     &config,
		istanbulBackend: engine,
		startCh:         make(chan struct{}, 2),
		exitCh:          make(chan struct{}),
		minerStartCh:    make(chan struct{}),
		minerStopCh:     make(chan struct{}),
	}
	miner.worker.wg.Add(1)
	go miner.worker.update()
	t.Cleanup(func() {
		miner.Close()
		if engine.Started() {
			require.NoError(t, engine.Stop())
		}
	})
	miner.Stop() // Returns once update has set up its downloader subscription.
	return miner, backend
}

// TestWorker_BuildImportParity builds an Istanbul PoSA block through both block
// building paths of the worker and checks that an independent node imports it
// with the same receipts.
func TestWorker_BuildImportParity(t *testing.T) {
	key, _ := crypto.GenerateKey()
	blsKey, _ := bls.RandKey()
	address := crypto.PubkeyToAddress(key.PublicKey)
	importKey, _ := crypto.GenerateKey()
	importBls, _ := bls.RandKey()

	senderKey, _ := crypto.GenerateKey()
	sender := crypto.PubkeyToAddress(senderKey.PublicKey)
	payerKey, _ := crypto.GenerateKey()
	payer := crypto.PubkeyToAddress(payerKey.PublicKey)
	beneficiary := common.HexToAddress("0xbeef")

	config := *params.CrossTestChainConfig
	config.Istanbul = &params.IstanbulConfig{
		Beneficiary: &beneficiary,
		PoSA: &params.PoSAConfig{
			Admin:                address,
			CouncilPeriod:        86400,
			ValidatorEpochLength: 300,
			Validators: []params.PoSAValidator{
				{Operator: address, Validator: address, Signer: blsKey.PublicKey().Marshal(), ID: "validator"},
			},
		},
	}
	extra, err := rlp.EncodeToBytes(&types.IstanbulExtra{
		Validators: []common.Address{address}, Signers: []types.BLSPublicKey{types.BytesToBLSPublicKey(blsKey.PublicKey().Marshal())},
	})
	require.NoError(t, err)
	funds := new(big.Int).Mul(big.NewInt(1000), big.NewInt(params.Ether))
	genesis := &core.Genesis{
		Config:     &config,
		GasLimit:   30_000_000,
		Difficulty: big.NewInt(1),
		Mixhash:    types.IstanbulDigest,
		ExtraData:  extra,
		Alloc: types.GenesisAlloc{
			testBankAddress: {Balance: funds},
			sender:          {Balance: funds},
			payer:           {Balance: funds},
		},
	}
	require.NoError(t, core.MakeGenesis(genesis, core.GenesisContracts{Breakpoint: true}))

	db := rawdb.NewMemoryDatabase()
	engine := istanbulBackend.New(&config, key, blsKey, db, nil)
	chain, err := core.NewBlockChain(db, genesis, engine, &core.BlockChainConfig{ArchiveMode: true})
	require.NoError(t, err)
	defer chain.Stop()

	idb := rawdb.NewMemoryDatabase()
	iengine := istanbulBackend.New(&config, importKey, importBls, idb, nil)
	ichain, err := core.NewBlockChain(idb, genesis, iengine, &core.BlockChainConfig{ArchiveMode: true})
	require.NoError(t, err)
	defer ichain.Stop()
	require.Equal(t, chain.Genesis().Hash(), ichain.Genesis().Hash())

	poolConfig := legacypool.DefaultConfig
	poolConfig.Journal = ""
	pool, err := txpool.New(poolConfig.PriceLimit, chain, []txpool.SubPool{legacypool.New(poolConfig, chain)})
	require.NoError(t, err)
	defer pool.Close()

	w := New(&testWorkerBackend{chain: chain, txPool: pool}, Config{Recommit: time.Second, GasCeil: 30_000_000, GasPrice: big.NewInt(params.GWei)}, engine)
	defer w.Close()

	// Contract creation, a call that emits a log, a legacy transfer and a fee
	// delegated call, followed by the system transactions of the engine.
	var (
		signer   = types.LatestSigner(&config)
		feeCap   = big.NewInt(100 * params.GWei)
		tip      = big.NewInt(2 * params.GWei)
		contract = crypto.CreateAddress(testBankAddress, 0)
		setCall  = append(common.FromHex("0x98a213cf"), common.LeftPadBytes(big.NewInt(7).Bytes(), 32)...)
	)
	senderTx := types.MustSignNewTx(senderKey, types.NewLondonSigner(config.ChainID), &types.DynamicFeeTx{ChainID: config.ChainID, GasTipCap: tip, GasFeeCap: feeCap, Gas: 100_000, To: &contract, Data: setCall})
	v, r, s := senderTx.RawSignatureValues()
	inner := types.DynamicFeeTx{ChainID: config.ChainID, GasTipCap: tip, GasFeeCap: feeCap, Gas: 100_000, To: &contract, Data: setCall, V: v, R: r, S: s}
	feeDelegatedTx, err := types.SignTx(types.NewTx(types.NewFeeDelegatedDynamicFeeTx(&payer, inner)), types.NewFeeDelegationSigner(config.ChainID), payerKey)
	require.NoError(t, err)
	txs := []*types.Transaction{
		types.MustSignNewTx(testBankKey, signer, &types.DynamicFeeTx{ChainID: config.ChainID, Nonce: 0, GasTipCap: tip, GasFeeCap: feeCap, Gas: 300_000, Data: common.FromHex(testCode)}),
		types.MustSignNewTx(testBankKey, signer, &types.DynamicFeeTx{ChainID: config.ChainID, Nonce: 1, GasTipCap: tip, GasFeeCap: feeCap, Gas: 100_000, To: &contract, Data: setCall}),
		types.MustSignNewTx(testBankKey, signer, &types.LegacyTx{Nonce: 2, To: &testUserAddress, Value: big.NewInt(1000), Gas: params.TxGas, GasPrice: feeCap}),
		feeDelegatedTx,
	}
	for i, err := range pool.Add(txs, true) {
		require.NoError(t, err, "tx %d", i)
	}
	require.NoError(t, pool.Sync())

	// importBlock checks that a node with another key imports the block with the
	// same receipts and log indexes as the builder.
	importBlock := func(block *types.Block, receipts []*types.Receipt) {
		t.Helper()
		header := block.Header()
		header.Coinbase = address // Seal sets the proposer as coinbase.
		block = block.WithSeal(header)

		parent := ichain.GetBlockByHash(block.ParentHash())
		require.NotNil(t, parent)
		require.NoError(t, ichain.Validator().ValidateBody(block))
		statedb, err := ichain.StateAt(parent.Root(), parent.Number(), parent.Time())
		require.NoError(t, err)
		res, err := ichain.Processor().Process(context.Background(), block, statedb, nil, nil, vm.Config{}, nil, nil)
		require.NoError(t, err)
		require.NoError(t, ichain.Validator().ValidateState(block, statedb, res, false, nil))

		require.Len(t, res.Receipts, len(receipts))
		var built, imported []uint
		for i := range res.Receipts {
			require.Equal(t, receipts[i].CumulativeGasUsed, res.Receipts[i].CumulativeGasUsed, "receipt %d", i)
			require.Equal(t, receipts[i].GasUsed, res.Receipts[i].GasUsed, "receipt %d", i)
			require.Equal(t, receipts[i].TransactionIndex, res.Receipts[i].TransactionIndex, "receipt %d", i)
			for _, l := range receipts[i].Logs {
				built = append(built, l.Index)
			}
			for _, l := range res.Receipts[i].Logs {
				imported = append(imported, l.Index)
			}
		}
		require.Equal(t, built, imported)
	}
	genesisHash := chain.Genesis().Hash()

	t.Run("generateWork", func(t *testing.T) {
		res := w.generateWork(context.Background(), &generateParams{timestamp: uint64(time.Now().Unix()), coinbase: address, parentHash: genesisHash}, false)
		require.NoError(t, res.err)
		require.Greater(t, len(res.block.Transactions()), len(txs), "missing system transactions")
		importBlock(res.block, res.receipts)
	})
	t.Run("legacy commit", func(t *testing.T) {
		env, err := w.prepareWork(context.Background(), &generateParams{timestamp: uint64(time.Now().Unix()), coinbase: address, parentHash: genesisHash}, false)
		require.NoError(t, err)
		defer env.discard()
		require.NoError(t, w.fillTransactions(context.Background(), nil, env))
		require.Equal(t, len(txs), env.tcount)

		// A commit after mining stopped must not publish the unfinished block.
		require.NoError(t, w.worker.commit(env, nil, true, time.Now()))
		require.Nil(t, w.worker.snapshotBlock, "unfinished block published as pending")

		// Commit through the worker without sealing and read back the pending block.
		w.worker.skipSealHook = func(*task) bool { return true }
		w.worker.running.Store(true)
		defer w.worker.running.Store(false)
		require.NoError(t, w.worker.commit(env, nil, true, time.Now()))

		block, receipts, _ := w.worker.pending()
		require.Greater(t, len(block.Transactions()), env.tcount, "missing system transactions")
		importBlock(block, receipts)

		// The pending receipts and their logs must point to the pending block.
		var logs int
		for i, receipt := range receipts {
			require.Equal(t, block.Hash(), receipt.BlockHash, "receipt %d", i)
			for _, l := range receipt.Logs {
				require.Equal(t, block.Hash(), l.BlockHash, "receipt %d log %d", i, l.Index)
				logs++
			}
		}
		require.NotZero(t, logs, "no logs to check")

		// A pending block built on another head is not served.
		w.worker.snapshotMu.Lock()
		w.worker.snapshotBlock = block.WithSeal(&types.Header{ParentHash: common.Hash{1}, Number: block.Number()})
		w.worker.snapshotMu.Unlock()
		block, _, _ = w.worker.pending()
		require.Equal(t, chain.CurrentBlock().Hash(), block.Hash(), "stale pending block served")
	})
}
