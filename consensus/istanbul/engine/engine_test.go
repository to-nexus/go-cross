package engine

import (
	"bytes"
	"crypto/ecdsa"
	"fmt"
	"math"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/istanbul"
	"github.com/ethereum/go-ethereum/consensus/istanbul/validator"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/contracts"
	"github.com/ethereum/go-ethereum/contracts/breakpoint"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/bls"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var validators = []common.Address{
	common.BytesToAddress(hexutil.MustDecode("0x44add0ec310f115a0e603b2d7db9f067778eaf8a")),
	common.BytesToAddress(hexutil.MustDecode("0x294fc7e8f22b3bcdcf955dd7ff3ba2ed833f8212")),
	common.BytesToAddress(hexutil.MustDecode("0x6beaaed781d2d2ab6350f5c4566a2c6eaac407a6")),
	common.BytesToAddress(hexutil.MustDecode("0x8be76812f765c24641ec63dc2852b378aba2b440")),
}

func TestEnginePrepare(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	blsKey, err := bls.RandKey()
	require.NoError(t, err)

	address := crypto.PubkeyToAddress(key.PublicKey)
	// Keep the parent ahead of the wall clock so Prepare picks a deterministic timestamp.
	parent := &types.Header{
		Number:    big.NewInt(0),
		Time:      uint64(time.Now().Unix()) + 30,
		GasLimit:  10_000_000,
		BaseFee:   big.NewInt(1_000_000_000),
		MixDigest: types.IstanbulDigest,
	}

	for _, test := range []struct {
		name   string
		fork   *uint64
		digest common.Hash
		posa   bool
		commit bool // the next block carries the parent commit
	}{
		{"disabled", nil, types.IstanbulDigest, true, false},
		{"before bravo", newUint64(parent.Time + 2), types.IstanbulDigest, true, true}, // the next block is at bravo
		{"at bravo", newUint64(parent.Time + 1), types.IstanbulDigestV2, true, true},
		{"after bravo", newUint64(parent.Time), types.IstanbulDigestV2, true, true},
		{"bravo at genesis", newUint64(0), types.IstanbulDigestV2, true, true},
		{"bravo without posa", newUint64(0), types.IstanbulDigestV2, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := &params.ChainConfig{
				ChainID:             big.NewInt(1),
				LondonBlock:         big.NewInt(0),
				BreakpointBravoTime: test.fork,
				Istanbul:            &params.IstanbulConfig{},
			}
			if test.posa {
				config.BreakpointTime = newUint64(0)
				config.Istanbul.PoSA = &params.PoSAConfig{}
			}

			chain := &mockChainHeaderReader{config: config, headers: map[common.Hash]*types.Header{parent.Hash(): parent}}
			cfg := istanbul.NewConfig(config)
			cfg.AllowedFutureBlockTime = 120

			engine := NewEngine(cfg, address, func(data []byte) ([]byte, error) {
				return crypto.Sign(crypto.Keccak256(data), key)
			}, nil, func(data []byte) ([]byte, error) {
				return blsKey.Sign(data).Marshal(), nil
			}, nil, nil)

			valSet := validator.NewSet([]common.Address{address}, []types.BLSPublicKey{types.BytesToBLSPublicKey(blsKey.PublicKey().Marshal())}, cfg.ProposerPolicy)
			header := &types.Header{
				Number:     big.NewInt(1),
				ParentHash: parent.Hash(),
				GasLimit:   parent.GasLimit,
				UncleHash:  types.EmptyUncleHash,
			}
			header.BaseFee = eip1559.CalcBaseFee(config, parent)
			// Prepare must overwrite a stale version and use its final timestamp.
			header.MixDigest[15] = 0xff

			err := engine.Prepare(chain, header, valSet)
			require.NoError(t, err)
			assert.Equal(t, parent.Time+1, header.Time)
			assert.Equal(t, test.digest[:16], header.MixDigest[:16])

			header.Coinbase = address
			err = engine.VerifyHeader(chain, header, nil, valSet)
			assert.ErrorIs(t, err, istanbul.ErrEmptyCommittedSeals)

			hash := header.Hash()
			seal, err := crypto.Sign(PrepareCommittedSeal(header, 0), key)
			require.NoError(t, err)

			if test.posa {
				seal = blsKey.Sign(PrepareCommittedSeal(header, 0)).Marshal()
			}

			err = engine.CommitHeader(chain, header, []istanbul.SignedSeal{signedSeal{0, seal}}, big.NewInt(0))
			require.NoError(t, err)
			assert.Equal(t, hash, header.Hash())

			err = engine.VerifyHeader(chain, header, nil, valSet)
			require.NoError(t, err)

			for _, version := range []byte{0x20, 0x32, 0xff} {
				if version == test.digest[15] {
					continue
				}
				bad := types.CopyHeader(header)
				bad.MixDigest[15] = version
				err = engine.VerifyHeader(chain, bad, nil, valSet)
				assert.ErrorIs(t, err, istanbul.ErrInvalidMixDigest)
			}

			bad := types.CopyHeader(header)
			bad.MixDigest[31] ^= 1
			err = engine.VerifyHeader(chain, bad, nil, valSet)
			assert.ErrorIs(t, err, istanbul.ErrInvalidMixDigest)

			// PREVRANDAO includes the prefix as well as the random seed.
			random := core.NewEVMBlockContext(header, &chainMock{config: config}, &address).Random
			require.NotNil(t, random)
			assert.Equal(t, crypto.Keccak256Hash(header.MixDigest[:]), *random)
			other := types.CopyHeader(header)
			other.MixDigest[15] ^= 0x20 ^ 0x32
			otherRandom := core.NewEVMBlockContext(other, &chainMock{config: config}, &address).Random
			assert.NotEqual(t, *random, *otherRandom)

			// Verify the next block with a versioned parent, including a legacy-to-v2 transition.
			chain.headers[header.Hash()] = header
			next := &types.Header{Number: big.NewInt(2), ParentHash: header.Hash(), GasLimit: header.GasLimit, UncleHash: types.EmptyUncleHash}
			next.BaseFee = eip1559.CalcBaseFee(config, header)

			err = engine.Prepare(chain, next, valSet)
			require.NoError(t, err)

			// ##CROSS: parent commit
			extra, err := types.ExtractIstanbulExtra(next)
			require.NoError(t, err)

			if test.commit {
				want, err := extractParentCommit(header)
				require.NoError(t, err)
				assert.Equal(t, want, extra.ParentCommit)
			} else {
				assert.Nil(t, extra.ParentCommit)
			}
			require.NoError(t, engine.VerifyParentCommit(chain, next, header, valSet))
			// ##

			next.Coinbase = address
			err = engine.VerifyHeader(chain, next, nil, valSet)
			assert.ErrorIs(t, err, istanbul.ErrEmptyCommittedSeals)

			genesis := &types.Header{
				Number:     big.NewInt(0),
				Time:       parent.Time,
				MixDigest:  types.IstanbulDigest,
				UncleHash:  types.EmptyUncleHash,
				Difficulty: istanbul.DefaultDifficulty,
			}
			err = ApplyHeaderIstanbulExtra(genesis)
			require.NoError(t, err)
			err = engine.VerifyHeader(chain, genesis, nil, nil)
			require.NoError(t, err)
			genesis.MixDigest = types.IstanbulDigestV2
			err = engine.VerifyHeader(chain, genesis, nil, nil)
			assert.ErrorIs(t, err, istanbul.ErrInvalidMixDigest)
		})
	}
}

func TestMakeMixHashBLS(t *testing.T) {
	seed := common.Hash{1, 2, 3}
	legacy := types.MakeIstanbulDigest(seed, false)
	v2 := types.MakeIstanbulDigest(seed, true)
	// The random seed chain must not depend on the parent's version byte.
	assert.Equal(t, makeMixHashBLS([]byte{4, 5, 6}, legacy), makeMixHashBLS([]byte{4, 5, 6}, v2))
}

func TestEngineVerifyCommittedSeals(t *testing.T) {
	key, err := bls.RandKey()
	require.NoError(t, err)
	var (
		address   = common.Address{1}
		publicKey = types.BytesToBLSPublicKey(key.PublicKey().Marshal())
		config    = &params.ChainConfig{LondonBlock: big.NewInt(0), BreakpointTime: newUint64(0), Istanbul: &params.IstanbulConfig{PoSA: &params.PoSAConfig{ValidatorEpochLength: 10}}}
		chain     = &chainMock{config: config}
		engine    = NewEngine(istanbul.NewConfig(config), address, nil, nil, nil, nil, nil)
		valSet    = validator.NewSet([]common.Address{address}, []types.BLSPublicKey{publicKey}, istanbul.NewRoundRobinProposerPolicy())
	)
	for _, digest := range []common.Hash{types.IstanbulDigest, types.IstanbulDigestV2} {
		for _, number := range []int64{9, 10} {
			for _, round := range []int64{0, 3} {
				t.Run(fmt.Sprintf("version %x/block %d/round %d", digest[15], number, round), func(t *testing.T) {
					header := &types.Header{Number: big.NewInt(number), Time: 100, MixDigest: digest}
					require.NoError(t, ApplyHeaderIstanbulExtra(header, func(extra *types.IstanbulExtra) error {
						if number == 10 {
							extra.Validators = []common.Address{address}
							extra.Signers = []types.BLSPublicKey{publicKey}
						}
						return nil
					}))
					hash, commitHash := header.Hash(), PrepareCommittedSeal(header, uint32(round))
					assert.Equal(t, hash, sigHash(header))
					seal := key.Sign(commitHash).Marshal()
					require.NoError(t, engine.CommitHeader(chain, header, []istanbul.SignedSeal{signedSeal{0, seal}}, big.NewInt(round)))
					assert.Equal(t, hash, header.Hash())
					assert.Equal(t, commitHash, PrepareCommittedSeal(header, uint32(round)))
					require.NoError(t, engine.verifyCommittedSeals(chain, header, nil, valSet))
					if number == 10 {
						require.NoError(t, ApplyHeaderIstanbulExtra(header, WriteSigners([]types.BLSPublicKey{{1}})))
						err := engine.verifyCommittedSeals(chain, header, nil, valSet)
						if digest == types.IstanbulDigestV2 {
							assert.ErrorIs(t, err, istanbul.ErrInvalidCommittedSeals)
						} else {
							assert.NoError(t, err)
						}
					}
				})
			}
		}
	}
}

// ##CROSS: parent commit
func TestEngineVerifyParentCommit(t *testing.T) {
	var (
		addrs   []common.Address
		pubkeys []types.BLSPublicKey
		keys    []bls.SecretKey
	)
	for i := range 4 {
		key, err := bls.RandKey()
		require.NoError(t, err)
		keys = append(keys, key)
		addrs = append(addrs, common.Address{byte(i + 1)}) // byte-sorted, so key i is bit i
		pubkeys = append(pubkeys, types.BytesToBLSPublicKey(key.PublicKey().Marshal()))
	}
	valSet := validator.NewSet(addrs, pubkeys, istanbul.NewRoundRobinProposerPolicy()) // quorum is 3
	bravo := &params.ChainConfig{LondonBlock: big.NewInt(0), BreakpointTime: newUint64(0), BreakpointBravoTime: newUint64(0), Istanbul: &params.IstanbulConfig{PoSA: &params.PoSAConfig{ValidatorEpochLength: 1000}}}
	noBravo := *bravo
	noBravo.BreakpointBravoTime = nil
	engine := NewEngine(istanbul.NewConfig(bravo), common.Address{}, nil, nil, nil, nil, nil)

	parent := &types.Header{Number: big.NewInt(2), Time: 2, MixDigest: types.IstanbulDigestV2}
	require.NoError(t, ApplyHeaderIstanbulExtra(parent))

	// commit seals a copy of the parent in the round by the signers and returns the certificate a proposer would copy.
	commit := func(round uint32, signers ...int) *types.ParentCommit {
		sealed := types.CopyHeader(parent)
		seals := make([]istanbul.SignedSeal, 0, len(signers))
		for _, i := range signers {
			seals = append(seals, signedSeal{uint(i), keys[i].Sign(PrepareCommittedSeal(parent, round)).Marshal()})
		}
		require.NoError(t, engine.CommitHeader(&chainMock{config: bravo}, sealed, seals, big.NewInt(int64(round))))
		assert.Equal(t, parent.Hash(), sealed.Hash())
		pc, err := extractParentCommit(sealed)
		require.NoError(t, err)
		return pc
	}

	for _, tt := range []struct {
		name         string
		config       *params.ChainConfig
		parent       *types.Header
		parentCommit func() *types.ParentCommit
		valid        bool
	}{
		{"quorum", bravo, parent, func() *types.ParentCommit { return commit(0, 0, 1, 3) }, true},
		{"all validators in a later round", bravo, parent, func() *types.ParentCommit { return commit(2, 0, 1, 2, 3) }, true},
		{"missing", bravo, parent, func() *types.ParentCommit { return nil }, false},
		{"below quorum", bravo, parent, func() *types.ParentCommit { return commit(0, 0, 1) }, false},
		{"signer that did not sign", bravo, parent, func() *types.ParentCommit {
			pc := commit(0, 0, 1, 3)
			pc.SignersBitset = []uint64{pc.SignersBitset[0] | 1<<2}
			return pc
		}, false},
		{"signer outside the validators", bravo, parent, func() *types.ParentCommit {
			pc := commit(0, 0, 1, 3)
			pc.SignersBitset = []uint64{pc.SignersBitset[0] | 1<<4}
			return pc
		}, false},
		{"other round", bravo, parent, func() *types.ParentCommit {
			pc := commit(0, 0, 1, 3)
			pc.Round = 1
			return pc
		}, false},
		{"before BreakpointBravo", &noBravo, parent, func() *types.ParentCommit { return commit(0, 0, 1, 3) }, false},
		{"none before BreakpointBravo", &noBravo, parent, func() *types.ParentCommit { return nil }, true},
		{"genesis parent", bravo, &types.Header{Number: big.NewInt(0)}, func() *types.ParentCommit { return commit(0, 0, 1, 3) }, false},
		{"none on genesis parent", bravo, &types.Header{Number: big.NewInt(0)}, func() *types.ParentCommit { return nil }, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			header := &types.Header{Number: new(big.Int).Add(tt.parent.Number, common.Big1), Time: 3, ParentHash: tt.parent.Hash(), MixDigest: types.IstanbulDigestV2}
			pc := tt.parentCommit()
			require.NoError(t, ApplyHeaderIstanbulExtra(header, func(extra *types.IstanbulExtra) error {
				extra.ParentCommit = pc
				return nil
			}))
			err := engine.VerifyParentCommit(&chainMock{config: tt.config}, header, tt.parent, valSet)
			if tt.valid {
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, istanbul.ErrInvalidParentCommit)
			}
		})
	}
	t.Run("parent's own seal skips the BLS verification", func(t *testing.T) {
		pc := commit(0, 0, 1, 3)
		sealed := types.CopyHeader(parent)
		require.NoError(t, ApplyHeaderIstanbulExtra(sealed, func(extra *types.IstanbulExtra) error {
			extra.Round, extra.SignersBitset, extra.CommittedSeal = pc.Round, pc.SignersBitset, [][]byte{pc.CommittedSeal}
			return nil
		}))
		header := &types.Header{Number: big.NewInt(3), Time: 3, ParentHash: parent.Hash(), MixDigest: types.IstanbulDigestV2}
		require.NoError(t, ApplyHeaderIstanbulExtra(header, func(extra *types.IstanbulExtra) error {
			extra.ParentCommit = pc
			return nil
		}))
		// No validator can verify the seal, so only the skip passes.
		empty := validator.NewSet(nil, nil, istanbul.NewRoundRobinProposerPolicy())
		chain := &chainMock{config: bravo}
		assert.NoError(t, engine.VerifyParentCommit(chain, header, sealed, empty))
		assert.ErrorIs(t, engine.VerifyParentCommit(chain, header, parent, empty), istanbul.ErrInvalidParentCommit)
	})
}

// ##

// ##CROSS: istanbul posa
func TestEngineVerifyBlockProposal(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	blsKey, err := bls.RandKey()
	require.NoError(t, err)

	var (
		address = crypto.PubkeyToAddress(key.PublicKey)
		signer  = types.BytesToBLSPublicKey(blsKey.PublicKey().Marshal())
		// Block 2 starts a validator epoch. A huge council period keeps the council rollover path out of the test.
		config = &params.ChainConfig{
			ChainID:        big.NewInt(1),
			LondonBlock:    big.NewInt(0),
			BreakpointTime: newUint64(0),
			Istanbul: &params.IstanbulConfig{
				PoSA: &params.PoSAConfig{
					ValidatorEpochLength: 2,
					CouncilPeriod:        math.MaxUint64,
				},
			},
		}
		cfg = istanbul.NewConfig(config)
		// The contract returns this validator for every getActiveValidators call.
		method   = string(breakpoint.NewValidatorSet().PackGetActiveValidators()[:4])
		response = packActiveValidatorsResponse(t, []common.Address{address}, [][]byte{signer.Bytes()})
		contract = &mockContractBackend{codeAtBytes: []byte{1}, callResponses: map[string][][]byte{method: slices.Repeat([][]byte{response}, 16)}}
		valSet   = validator.NewSet([]common.Address{address}, []types.BLSPublicKey{signer}, cfg.ProposerPolicy)
	)

	cfg.AllowedFutureBlockTime = 120
	engine := NewEngine(cfg, address, func(data []byte) ([]byte, error) {
		return crypto.Sign(crypto.Keccak256(data), key)
	}, nil, func(data []byte) ([]byte, error) {
		return blsKey.Sign(data).Marshal(), nil
	}, nil, contract)

	// Keep the parents ahead of the wall clock so Prepare picks deterministic timestamps.
	parent0 := &types.Header{
		Number:    big.NewInt(0),
		Time:      uint64(time.Now().Unix()) + 30,
		GasLimit:  10_000_000,
		BaseFee:   big.NewInt(1_000_000_000),
		MixDigest: types.IstanbulDigest,
	}
	parent1 := &types.Header{
		Number:     big.NewInt(1),
		ParentHash: parent0.Hash(),
		Time:       parent0.Time + 1,
		GasLimit:   parent0.GasLimit,
		MixDigest:  types.IstanbulDigest,
	}
	parent1.BaseFee = eip1559.CalcBaseFee(config, parent0)
	chain := &mockChainHeaderReader{
		config: config,
		headers: map[common.Hash]*types.Header{
			parent0.Hash(): parent0,
			parent1.Hash(): parent1,
		},
	}

	// propose builds an unsealed proposal on top of parent the way a proposer does, then applies the edits.
	propose := func(t *testing.T, parent *types.Header, edits ...ApplyExtra) *types.Block {
		header := &types.Header{
			Number:     new(big.Int).Add(parent.Number, common.Big1),
			ParentHash: parent.Hash(),
			GasLimit:   parent.GasLimit,
			UncleHash:  types.EmptyUncleHash,
		}
		header.BaseFee = eip1559.CalcBaseFee(config, parent)
		require.NoError(t, engine.Prepare(chain, header, valSet))
		header.Coinbase = address
		require.NoError(t, ApplyHeaderIstanbulExtra(header, edits...))
		return types.NewBlock(header, &types.Body{}, nil, trie.NewStackTrie(nil))
	}

	t.Run("accepts a proposal outside an epoch", func(t *testing.T) {
		_, err := engine.VerifyBlockProposal(chain, propose(t, parent0), valSet)
		require.NoError(t, err)
	})
	t.Run("rejects validators outside an epoch", func(t *testing.T) {
		// The proposal has no seal yet, so this was accepted and only failed after commit.
		_, err := engine.VerifyBlockProposal(chain, propose(t, parent0, WriteValidators([]common.Address{address})), valSet)
		require.ErrorIs(t, err, istanbul.ErrInvalidCommittedSeals)
	})
	t.Run("accepts epoch validators that match the contract", func(t *testing.T) {
		_, err := engine.VerifyBlockProposal(chain, propose(t, parent1), valSet)
		require.NoError(t, err)
	})
	t.Run("rejects epoch validators that differ from the contract", func(t *testing.T) {
		_, err := engine.VerifyBlockProposal(chain, propose(t, parent1, WriteValidators([]common.Address{{2}})), valSet)
		require.ErrorIs(t, err, errValidatorSetMismatch)
	})
}

// ##

func TestPrepareExtra(t *testing.T) {
	expectedResult := hexutil.MustDecode("0xf87ba00000000000000000000000000000000000000000000000000000000000000000f8549444add0ec310f115a0e603b2d7db9f067778eaf8a94294fc7e8f22b3bcdcf955dd7ff3ba2ed833f8212946beaaed781d2d2ab6350f5c4566a2c6eaac407a6948be76812f765c24641ec63dc2852b378aba2b440c080c080")

	h := &types.Header{}
	err := ApplyHeaderIstanbulExtra(
		h,
		WriteValidators(validators),
	)
	require.NoError(t, err)
	assert.Equal(t, h.Extra, expectedResult)
}

// ##CROSS: consensus system contract
func TestIsSystemTransaction(t *testing.T) {
	t.Parallel()

	key, err := crypto.GenerateKey()
	require.NoError(t, err)

	to := contracts.ValidatorSetAddr
	header := &types.Header{Coinbase: crypto.PubkeyToAddress(key.PublicKey)}
	signer := types.LatestSignerForChainID(params.TestChainConfig.ChainID)
	engine := &Engine{}

	t.Run("legacy tx", func(t *testing.T) {
		legacyTx := types.MustSignNewTx(key, signer, &types.LegacyTx{
			Nonce:    0,
			GasPrice: big.NewInt(0),
			Gas:      21000,
			To:       &to,
		})
		isSystemTx, err := engine.IsSystemTransaction(legacyTx, header, signer)
		require.NoError(t, err)
		assert.True(t, isSystemTx)
	})

	t.Run("dynamic fee tx", func(t *testing.T) {
		dynamicFeeTx := types.MustSignNewTx(key, signer, &types.DynamicFeeTx{
			ChainID:   params.TestChainConfig.ChainID,
			Nonce:     1,
			GasTipCap: big.NewInt(0),
			GasFeeCap: big.NewInt(0),
			Gas:       21000,
			To:        &to,
		})
		isSystemTx, err := engine.IsSystemTransaction(dynamicFeeTx, header, signer)
		require.NoError(t, err)
		assert.False(t, isSystemTx)
	})
}

// newTestStateDB creates an empty in-memory state database for testing.
func newTestStateDB(t *testing.T) *state.StateDB {
	t.Helper()
	sdb := state.NewDatabaseForTesting()
	statedb, err := state.New(types.EmptyRootHash, sdb)
	require.NoError(t, err)
	return statedb
}

// TestApplySystemTransaction verifies that replaying a system transaction keeps
// consensus execution semantics and results in the same state as the consensus path.
func TestApplySystemTransaction(t *testing.T) {
	t.Parallel()

	key, err := crypto.GenerateKey()
	require.NoError(t, err)

	var (
		sender      = crypto.PubkeyToAddress(key.PublicKey)
		to          = contracts.ValidatorSetAddr
		value       = big.NewInt(100)
		data        = []byte("system call data")
		chainConfig = params.TestChainConfig
		signer      = types.LatestSignerForChainID(chainConfig.ChainID)
		funds       = uint256.NewInt(1_000_000)
		engine      = &Engine{}
	)
	header := &types.Header{
		Number:     big.NewInt(100),
		Coinbase:   sender,
		BaseFee:    big.NewInt(1_000_000_000), // non-zero to prove no fee is charged
		GasLimit:   10_000_000,
		Difficulty: big.NewInt(0),
		Time:       1_000_000_000,
	}
	rules := chainConfig.Rules(header.Number, false, header.Time)
	tx := types.MustSignNewTx(key, signer, &types.LegacyTx{
		Nonce:    0,
		GasPrice: big.NewInt(0),
		Gas:      math.MaxUint64 / 2,
		To:       &to,
		Value:    value,
		Data:     data,
	})
	isSystemTx, err := engine.IsSystemTransaction(tx, header, signer)
	require.NoError(t, err)
	require.True(t, isSystemTx)

	var replayRoot, consensusRoot common.Hash

	t.Run("replay path", func(t *testing.T) {
		// Replay the transaction with consensus execution semantics
		stateDB := newTestStateDB(t)
		stateDB.AddBalance(sender, funds, tracing.BalanceChangeUnspecified)
		blockCtx := core.NewEVMBlockContext(header, &chainMock{config: chainConfig}, &header.Coinbase)
		evm := vm.NewEVM(blockCtx, stateDB, chainConfig, vm.Config{})

		require.NoError(t, engine.ApplySystemTransaction(evm, header, tx, 0))

		// No intrinsic gas or fee is charged; only the value is transferred
		assert.Equal(t, uint64(1), stateDB.GetNonce(sender))
		assert.Equal(t, uint256.NewInt(100), stateDB.GetBalance(to))
		assert.Equal(t, new(uint256.Int).Sub(funds, uint256.NewInt(100)), stateDB.GetBalance(sender))

		replayRoot = stateDB.IntermediateRoot(rules)
	})

	t.Run("consensus path", func(t *testing.T) {
		// Apply the same transaction through the consensus path and compare the state
		stateDB := newTestStateDB(t)
		stateDB.AddBalance(sender, funds, tracing.BalanceChangeUnspecified)
		var (
			txs      []*types.Transaction
			receipts []*types.Receipt
			usedGas  uint64
		)
		msg := newSystemMessage(sender, to, data, value)
		err = engine.applySystemTransaction(msg, tx, stateDB, header, &chainMock{config: chainConfig}, header.Coinbase, &txs, &receipts, &usedGas, nil)
		require.NoError(t, err)

		consensusRoot = stateDB.IntermediateRoot(rules)
	})

	// Both state should be equal
	assert.Equal(t, replayRoot, consensusRoot)

	t.Run("tx end hook", func(t *testing.T) {
		// Tracers such as callTracer only set OnTxEndV2, which must see the system transaction end.
		stateDB := newTestStateDB(t)
		stateDB.AddBalance(sender, funds, tracing.BalanceChangeUnspecified)
		var receipt *types.Receipt
		hooks := &tracing.Hooks{
			OnTxEndV2: func(r *types.Receipt, _ *tracing.TxGasUsage, err error) {
				require.NoError(t, err)
				receipt = r
			},
		}
		blockCtx := core.NewEVMBlockContext(header, &chainMock{config: chainConfig}, &header.Coinbase)
		evm := vm.NewEVM(blockCtx, stateDB, chainConfig, vm.Config{Tracer: hooks})

		require.NoError(t, engine.ApplySystemTransaction(evm, header, tx, 0))
		require.NotNil(t, receipt)
		assert.Equal(t, tx.Hash(), receipt.TxHash)
	})
}

// ##

// ##CROSS: bls seal
type signedSeal struct {
	index     uint
	signature []byte
}

func (c signedSeal) Index() uint            { return c.index }
func (c signedSeal) Signer() common.Address { return common.Address{} }
func (c signedSeal) Signature() []byte      { return c.signature }

type chainMock struct {
	config *params.ChainConfig
}

func (c *chainMock) Engine() consensus.Engine                                { return nil }
func (c *chainMock) Config() *params.ChainConfig                             { return c.config }
func (c *chainMock) CurrentHeader() *types.Header                            { return nil }
func (c *chainMock) GetHeader(hash common.Hash, number uint64) *types.Header { return nil }
func (c *chainMock) GetHeaderByNumber(number uint64) *types.Header           { return nil }
func (c *chainMock) GetHeaderByHash(hash common.Hash) *types.Header          { return nil }
func (c *chainMock) GetTd(hash common.Hash, number uint64) *big.Int          { return nil }

// ##

// ##CROSS: consensus system contract
// capChainMock is a chainMock that also advertises a system-call gas cap.
type capChainMock struct {
	*chainMock
	cap uint64
}

func (c capChainMock) SystemCallGasCap() uint64 { return c.cap }

func TestApplySystemTransaction_SystemCallGasCap(t *testing.T) {
	t.Parallel()

	key, err := crypto.GenerateKey()
	require.NoError(t, err)

	var (
		sender      = crypto.PubkeyToAddress(key.PublicKey)
		to          = contracts.RewardHubAddr
		chainConfig = params.TestChainConfig
		engine      = &Engine{}
		// JUMPDEST; PUSH1 0; POP; PUSH1 0; JUMP -> infinite loop
		loopCode = common.FromHex("0x5b600050600056")
		gasCap   = uint64(1_000_000)
	)
	header := &types.Header{
		Number:     big.NewInt(100),
		Coinbase:   sender,
		BaseFee:    big.NewInt(1_000_000_000),
		GasLimit:   10_000_000,
		Difficulty: big.NewInt(0),
		Time:       1_000_000_000,
	}
	capReader := capChainMock{chainMock: &chainMock{config: chainConfig}, cap: gasCap}

	// The cap is read only from a simulation chain reader.
	require.Equal(t, uint64(0), systemCallGasCap(&chainMock{config: chainConfig}))
	require.Equal(t, uint64(0), systemCallGasCap(&chainContext{Chain: &chainMock{config: chainConfig}}))
	require.Equal(t, gasCap, systemCallGasCap(&chainContext{Chain: capReader}))

	// A looping system-call target is bounded by the cap instead of running on
	// the MaxUint64/2 consensus budget.
	stateDB := newTestStateDB(t)
	stateDB.SetCode(to, loopCode, tracing.CodeChangeUnspecified)
	var (
		txs      []*types.Transaction
		receipts []*types.Receipt
		usedGas  uint64
	)
	msg := newSystemMessage(sender, to, nil, nil)
	tx := types.NewTransaction(0, to, big.NewInt(0), msg.GasLimit, big.NewInt(0), nil)
	err = engine.applySystemTransaction(msg, tx, stateDB, header, &chainContext{Chain: capReader}, header.Coinbase, &txs, &receipts, &usedGas, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "out of gas")
	require.Equal(t, gasCap, msg.GasLimit)
}

// ##

func TestWriteCommittedSeals(t *testing.T) {
	istRawData := hexutil.MustDecode("0xf89f80f8549444add0ec310f115a0e603b2d7db9f067778eaf8a94294fc7e8f22b3bcdcf955dd7ff3ba2ed833f8212946beaaed781d2d2ab6350f5c4566a2c6eaac407a6948be76812f765c24641ec63dc2852b378aba2b440c080f843b841010203000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000080")
	expectedCommittedSeal := append([]byte{1, 2, 3}, bytes.Repeat([]byte{0x00}, types.IstanbulExtraSeal-3)...)
	expectedIstExtra := &types.IstanbulExtra{
		VanityData:    []byte{},
		Validators:    validators,
		CommittedSeal: [][]byte{expectedCommittedSeal},
		Round:         0,
		Vote:          nil,
		RandomReveal:  []byte{},
	}

	h := &types.Header{
		Extra: istRawData,
	}

	// normal case
	err := ApplyHeaderIstanbulExtra(
		h,
		writeCommittedSeals(nil, h, []istanbul.SignedSeal{signedSeal{0, expectedCommittedSeal}}),
	)
	require.NoError(t, err)

	// verify istanbul extra-data
	istExtra, err := getExtra(h)
	require.NoError(t, err)
	assert.Equal(t, istExtra, expectedIstExtra)

	// invalid seal
	unexpectedCommittedSeal := append(expectedCommittedSeal, make([]byte, 1)...)
	err = ApplyHeaderIstanbulExtra(
		h,
		writeCommittedSeals(nil, h, []istanbul.SignedSeal{signedSeal{0, unexpectedCommittedSeal}}),
	)
	assert.ErrorIs(t, err, istanbul.ErrInvalidCommittedSeals)
}

// ##CROSS: bls seal
func TestWriteCommittedSealsBLS(t *testing.T) {
	committedSeals := []istanbul.SignedSeal{
		signedSeal{0, hexutil.MustDecode("0x86e181c931b609a0e718a53f92bee1952bf8a4c59a5df4779d1d03917f68c16ca7a231011920c6462a5f5fc9e4a1674e0b09f31805c1a3dc2f2584624c69d96394b1946bf7ff4f78be9577aee4c7a8ae35138aada623fb17cc19d5ce81442e37")},
		signedSeal{1, hexutil.MustDecode("0xb07aa34a480b2ebdad484311dc71eb75e26fb8bea8aa572946faa98521a2890922396e78655f6c77b9c63b55f5867ed003683f4a4ecd76fe331f5902fc67cf3536a84313b4e7841085bffa1e632b739a582ee46fe5d357ea3d4f38d724dfca02")},
		signedSeal{2, hexutil.MustDecode("0x82e4a75a84ead6b7af96d24816b3d75cd531117fcee36a430d992a3118df521bcfcbd0e6e0d22d2911548e4a5d1d89a308ddbfe71db361e3dfcd9d95dc0b575b2d024d9f28b7712f46c7b6cdc4b8ff62f48859df943e55263e727384c81bf8f7")},
	}
	expectedCommittedSeal := hexutil.MustDecode("0xad370a3cb337a6f2ed0f2084cf643cb066a9db4f5b77b6c72457f1f4f0e8f82f98130d66a686571b5088ea832080f89d1567c18c7a0cd697ae619ae20dc58a950524e7ff89563fc8f2ee761d9e34fabe1fb7260d75ddb3f85449c7aa043a8002")
	expectedIstExtra := &types.IstanbulExtra{
		VanityData:    bytes.Repeat([]byte{0x00}, types.IstanbulExtraVanity),
		Validators:    []common.Address{},
		CommittedSeal: [][]byte{expectedCommittedSeal},
		RandomReveal:  []byte{},
		SignersBitset: []uint64{7},
		Signers:       nil,
	}

	h := &types.Header{
		Extra:  []byte{},
		Number: big.NewInt(10),
		Time:   1000,
	}

	chain := &chainMock{
		config: &params.ChainConfig{
			LondonBlock:    big.NewInt(0),
			BreakpointTime: newUint64(0),
			Istanbul: &params.IstanbulConfig{
				PoSA: &params.PoSAConfig{},
			},
		},
	}

	err := ApplyHeaderIstanbulExtra(
		h,
		writeCommittedSeals(chain, h, committedSeals),
	)
	require.NoError(t, err)

	// verify istanbul extra-data
	istExtra, err := getExtra(h)
	require.NoError(t, err)
	assert.Equal(t, expectedIstExtra, istExtra)
}

func TestWriteSigners(t *testing.T) {
	signers := []types.BLSPublicKey{
		types.BytesToBLSPublicKey(signer1),
		types.BytesToBLSPublicKey(signer2),
		types.BytesToBLSPublicKey(signer3),
		types.BytesToBLSPublicKey(signer4),
	}
	expectedIstExtra := &types.IstanbulExtra{
		VanityData:    bytes.Repeat([]byte{0x00}, types.IstanbulExtraVanity),
		Validators:    validators,
		CommittedSeal: [][]byte{},
		RandomReveal:  []byte{},
		SignersBitset: []uint64{},
		Signers:       signers,
	}

	h := &types.Header{
		Extra:  []byte{},
		Number: big.NewInt(10),
		Time:   1000,
	}

	err := ApplyHeaderIstanbulExtra(
		h,
		WriteValidators(validators),
		WriteSigners(signers),
	)
	require.NoError(t, err)

	// verify istanbul extra-data
	istExtra, err := getExtra(h)
	require.NoError(t, err)
	assert.Equal(t, expectedIstExtra, istExtra)
}

func TestBLSSigners(t *testing.T) {
	t.Parallel()

	t.Run("uses byte sorted validator order", func(t *testing.T) {
		addrs := []common.Address{
			common.HexToAddress("0xc53f2189bf6d7bf56722731787127f90d319e112"),
			common.HexToAddress("0xed2d479591fe2c5626ce09bca4ed2a62e00e5bc2"),
			common.HexToAddress("0xc8417f834995aaeb35f342a67a4961e19cd4735c"),
			common.HexToAddress("0x784ae51f5013b51c8360afdf91c6bc5a16f586ea"),
			common.HexToAddress("0xecf0974e6f0630fd91ea4da8399cdb3f59e5220f"),
			common.HexToAddress("0x411c4d11acd714b82a5242667e36de14b9e1d10b"),
		}
		signers := make([]types.BLSPublicKey, len(addrs))
		for i := range signers {
			signers[i] = types.BytesToBLSPublicKey([]byte{byte(i + 1)})
		}

		stringPolicy := istanbul.NewProposerPolicyByIdAndSortFunc(istanbul.RoundRobin, istanbul.ValidatorSortByString())
		valSet := validator.NewSet(addrs, signers, stringPolicy)
		require.Equal(t, addrs[1], valSet.List()[3].Address(), "test fixture must differ between string and byte order")
		h := &types.Header{
			Extra:  []byte{},
			Number: big.NewInt(10),
			Time:   1000,
		}
		err := ApplyHeaderIstanbulExtra(
			h,
			WriteValidators(addrs),
			WriteSigners(signers),
			func(extra *types.IstanbulExtra) error {
				extra.SignersBitset = []uint64{1 << 3}
				return nil
			},
		)
		require.NoError(t, err)

		gotAddrs, gotPubkeys, err := (Engine{}).BLSSigners(h, valSet)
		require.NoError(t, err)
		require.Len(t, gotAddrs, 1)
		require.Len(t, gotPubkeys, 1)
		assert.Equal(t, addrs[2], gotAddrs[0])
		assert.Equal(t, signers[2], gotPubkeys[0])
	})

	t.Run("invalid signers bitset", func(t *testing.T) {
		signers := []types.BLSPublicKey{
			types.BytesToBLSPublicKey(signer1),
			types.BytesToBLSPublicKey(signer2),
			types.BytesToBLSPublicKey(signer3),
			types.BytesToBLSPublicKey(signer4),
		}
		valSet := validator.NewSet(validators, signers, istanbul.NewRoundRobinProposerPolicy())

		tests := []struct {
			name          string
			signersBitset []uint64
		}{
			{
				name:          "out of range set bit",
				signersBitset: []uint64{1 << uint(len(validators))},
			},
			{
				name:          "trailing zero word",
				signersBitset: []uint64{1, 0},
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				h := &types.Header{
					Extra:  []byte{},
					Number: big.NewInt(10),
					Time:   1000,
				}
				err := ApplyHeaderIstanbulExtra(
					h,
					WriteValidators(validators),
					WriteSigners(signers),
					func(extra *types.IstanbulExtra) error {
						extra.SignersBitset = tt.signersBitset
						return nil
					},
				)
				require.NoError(t, err)

				_, _, err = (Engine{}).BLSSigners(h, valSet)
				assert.ErrorIs(t, err, istanbul.ErrInvalidSignersBitset)
			})
		}
	})

	t.Run("sparse signers bitset", func(t *testing.T) {
		addrs := make([]common.Address, 100)
		signers := make([]types.BLSPublicKey, 100)
		for i := range addrs {
			addrs[i] = common.BytesToAddress([]byte{byte(i + 1)})
			signers[i] = types.BytesToBLSPublicKey([]byte{byte(i + 1)})
		}

		h := &types.Header{
			Extra:  []byte{},
			Number: big.NewInt(10),
			Time:   1000,
		}
		err := ApplyHeaderIstanbulExtra(
			h,
			WriteValidators(addrs),
			WriteSigners(signers),
			func(extra *types.IstanbulExtra) error {
				extra.SignersBitset = []uint64{0, uint64(1) << 35}
				return nil
			},
		)
		require.NoError(t, err)

		valSet := validator.NewSet(addrs, signers, istanbul.NewRoundRobinProposerPolicy())
		expectedSigner := valSet.List()[99]

		gotAddrs, gotPubkeys, err := (Engine{}).BLSSigners(h, valSet)
		require.NoError(t, err)
		require.Len(t, gotAddrs, 1)
		require.Len(t, gotPubkeys, 1)
		assert.Equal(t, expectedSigner.Address(), gotAddrs[0])
		assert.Equal(t, expectedSigner.SignerAddress(), gotPubkeys[0])
	})
}

// ##

func TestWriteRoundNumber(t *testing.T) {
	istRawData := hexutil.MustDecode("0xf85b80f8549444add0ec310f115a0e603b2d7db9f067778eaf8a94294fc7e8f22b3bcdcf955dd7ff3ba2ed833f8212946beaaed781d2d2ab6350f5c4566a2c6eaac407a6948be76812f765c24641ec63dc2852b378aba2b440c005c080")
	expectedIstExtra := &types.IstanbulExtra{
		VanityData:    []byte{},
		Validators:    validators,
		CommittedSeal: [][]byte{},
		Round:         5,
		Vote:          nil,
		RandomReveal:  []byte{},
	}

	h := &types.Header{
		Extra: istRawData,
	}

	// normal case
	err := ApplyHeaderIstanbulExtra(
		h,
		writeRoundNumber(big.NewInt(5)),
	)
	require.NoError(t, err)

	// verify istanbul extra-data
	istExtra, err := getExtra(h)
	require.NoError(t, err)
	assert.Equal(t, istExtra, expectedIstExtra)
}

func TestWriteValidatorVote(t *testing.T) {
	vanity := bytes.Repeat([]byte{0x00}, types.IstanbulExtraVanity)
	istRawData := hexutil.MustDecode("0xf83da00000000000000000000000000000000000000000000000000000000000000000c0d79444add0ec310f115a0e603b2d7db9f0677712345681ff80c080")
	vote := &types.ValidatorVote{RecipientAddress: common.BytesToAddress(hexutil.MustDecode("0x44add0ec310f115a0e603b2d7db9f06777123456")), VoteType: types.IstanbulAuthVote}
	expectedIstExtra := &types.IstanbulExtra{
		VanityData:    vanity,
		Validators:    []common.Address{},
		CommittedSeal: [][]byte{},
		Round:         0,
		Vote:          vote,
	}

	h := &types.Header{
		Extra: istRawData,
	}

	// normal case
	err := ApplyHeaderIstanbulExtra(
		h,
		WriteVote(common.BytesToAddress(hexutil.MustDecode("0x44add0ec310f115a0e603b2d7db9f06777123456")), true),
	)
	require.NoError(t, err)

	// verify istanbul extra-data
	istExtra, err := getExtra(h)
	require.NoError(t, err)
	assert.Equal(t, istExtra.Vote, expectedIstExtra.Vote)
}

// ##CROSS: istanbul validation
func TestVerifyProposalTransactions(t *testing.T) {
	t.Parallel()

	chainConfig := &params.ChainConfig{
		ChainID:        big.NewInt(612088),
		HomesteadBlock: big.NewInt(0),
		EIP155Block:    big.NewInt(0),
		BerlinBlock:    big.NewInt(0),
		LondonBlock:    big.NewInt(0),
		AdventureTime:  newUint64(0),
	}
	chain := &chainMock{config: chainConfig}
	engine := &Engine{}

	proposerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	senderKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	feePayerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	wrongFeePayerKey, err := crypto.GenerateKey()
	require.NoError(t, err)

	recipient := common.HexToAddress("0x1000000000000000000000000000000000000001")
	header := &types.Header{
		Number:   big.NewInt(1),
		Time:     1,
		GasLimit: 3 * params.TxGas,
		Coinbase: crypto.PubkeyToAddress(proposerKey.PublicKey),
	}
	signer := types.MakeSigner(chainConfig, header.Number, header.Time)
	systemSigner := types.LatestSignerForChainID(chainConfig.ChainID)

	normalTx := types.MustSignNewTx(senderKey, signer, &types.DynamicFeeTx{
		ChainID:   chainConfig.ChainID,
		Nonce:     0,
		GasTipCap: big.NewInt(1),
		GasFeeCap: big.NewInt(2),
		Gas:       21_000,
		To:        &recipient,
	})
	systemTx := types.MustSignNewTx(proposerKey, systemSigner, &types.LegacyTx{
		Nonce:    0,
		GasPrice: big.NewInt(0),
		Gas:      21_000,
		To:       &contracts.ValidatorSetAddr,
	})
	invalidSenderTx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   chainConfig.ChainID,
		Nonce:     1,
		GasTipCap: big.NewInt(1),
		GasFeeCap: big.NewInt(2),
		Gas:       21_000,
		To:        &recipient,
	})
	validFeePayerTx := newFeeDelegatedTx(chainConfig.ChainID, senderKey, feePayerKey, crypto.PubkeyToAddress(feePayerKey.PublicKey), &recipient)
	invalidFeePayerTx := newFeeDelegatedTx(chainConfig.ChainID, senderKey, wrongFeePayerKey, crypto.PubkeyToAddress(feePayerKey.PublicKey), &recipient)

	tests := []struct {
		name    string
		txs     []*types.Transaction
		wantErr string
	}{
		{
			name: "accepts normal, fee delegated and system transactions",
			txs:  []*types.Transaction{normalTx, validFeePayerTx, systemTx},
		},
		{
			name:    "rejects normal transaction after system transaction",
			txs:     []*types.Transaction{systemTx, normalTx},
			wantErr: "after system transaction",
		},
		{
			name:    "rejects invalid sender signature",
			txs:     []*types.Transaction{invalidSenderTx},
			wantErr: "invalid sender",
		},
		{
			name:    "rejects invalid fee payer signature",
			txs:     []*types.Transaction{invalidFeePayerTx},
			wantErr: "invalid fee payer",
		},
		{
			name:    "rejects more transactions than gas limit allows",
			txs:     []*types.Transaction{invalidSenderTx, normalTx, validFeePayerTx, systemTx},
			wantErr: "too many transactions: have 4, max 3",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block := types.NewBlockWithHeader(header).WithBody(types.Body{Transactions: tt.txs})
			err := engine.verifyProposalTransactions(chain, block)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func newFeeDelegatedTx(chainID *big.Int, senderKey, feePayerKey *ecdsa.PrivateKey, feePayer common.Address, to *common.Address) *types.Transaction {
	signer := types.NewAdventureSigner(chainID)
	senderTx := types.MustSignNewTx(senderKey, signer, &types.DynamicFeeTx{
		ChainID:   chainID,
		Nonce:     0,
		GasTipCap: big.NewInt(1),
		GasFeeCap: big.NewInt(2),
		Gas:       21_000,
		To:        to,
	})

	v, r, s := senderTx.RawSignatureValues()
	senderTxData := types.DynamicFeeTx{
		ChainID:    chainID,
		Nonce:      senderTx.Nonce(),
		GasTipCap:  senderTx.GasTipCap(),
		GasFeeCap:  senderTx.GasFeeCap(),
		Gas:        senderTx.Gas(),
		To:         senderTx.To(),
		Value:      senderTx.Value(),
		Data:       senderTx.Data(),
		AccessList: senderTx.AccessList(),
		V:          new(big.Int).Set(v),
		R:          new(big.Int).Set(r),
		S:          new(big.Int).Set(s),
	}

	feeDelegationSigner := types.NewFeeDelegationSigner(chainID)
	return types.MustSignNewTx(feePayerKey, feeDelegationSigner, types.NewFeeDelegatedDynamicFeeTx(&feePayer, senderTxData))
}

// ##

func newUint64(val uint64) *uint64 { return &val }
