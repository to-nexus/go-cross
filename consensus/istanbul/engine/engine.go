package engine

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"sync"
	"time"

	"github.com/bits-and-blooms/bitset"
	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/common/lru"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/istanbul"
	"github.com/ethereum/go-ethereum/consensus/istanbul/validator"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/consensus/misc/eip4844"
	"github.com/ethereum/go-ethereum/contracts"
	"github.com/ethereum/go-ethereum/contracts/breakpoint"
	"github.com/ethereum/go-ethereum/contracts/latest"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/bls"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"
	"golang.org/x/crypto/sha3"
)

var (
	nilUncleHash = types.CalcUncleHash(nil) // Always Keccak256(RLP([])) as uncles are meaningless outside of PoW.

	slashSystemTxSkippedMeter    = metrics.NewRegisteredMeter("consensus/istanbul/engine/systemtx/slash/skipped", nil)
	mitigateSystemTxSkippedMeter = metrics.NewRegisteredMeter("consensus/istanbul/engine/systemtx/mitigate/skipped", nil)

	// ##CROSS: validator slash
	errSystemTxMismatch = errors.New("system tx mismatch")
	errOmittedSystemTx  = errors.New("block omits a required system tx")
	// ##
)

type SignerFn func(data []byte) ([]byte, error)
type SignerTxFn func(accounts.Account, *types.Transaction, *big.Int) (*types.Transaction, error)
type BLSSignerFn func(data []byte) ([]byte, error) // ##CROSS: bls random reveal

type Engine struct {
	cfg *istanbul.Config

	signer common.Address // Ethereum address of the signing key
	sign   SignerFn       // Signer function to authorize hashes with

	blsSign BLSSignerFn // ##CROSS: bls random reveal

	// ##CROSS: consensus system contract
	contractBackend bind.ContractBackend
	signTx          SignerTxFn
	consensus       consensus.Engine

	// system contracts
	validatorSet   *breakpoint.ValidatorSet
	stakeHub       *breakpoint.StakeHub
	rewardHub      *breakpoint.RewardHub
	validatorSlash *breakpoint.ValidatorSlash
	stakeHubLatest *latest.StakeHub // calls that only the latest StakeHub has
	// ##

	// permissioning cache. Kept as a pointer to avoid copying the Engine value (copylocks).
	validatorCache *validatorCache
}

// validatorCacheSize bounds the number of per-address eligibility entries kept in memory.
const validatorCacheSize = 4096

// validatorCache holds the peer-permissioning caches with a TTL: the global
// minValidatorStake value and per-address eligibility results.
type validatorCache struct {
	// per-address eligibility: capacity-bounded LRU + per-entry TTL. lru.Cache is internally
	// synchronized, so it needs no external lock and cannot grow unbounded.
	eligible *lru.Cache[common.Address, eligibilityEntry]

	// minValidatorStake (global) with its own TTL, guarded by mu.
	mu          sync.Mutex
	minStake    *big.Int  // cached minValidatorStake (nil if unset)
	minStakeExp time.Time // minStake expiry
}

// eligibilityEntry is a cached IsEligibleValidator result with its expiry.
type eligibilityEntry struct {
	ok  bool
	exp time.Time
}

func NewEngine(cfg *istanbul.Config, signer common.Address, sign SignerFn, signTx SignerTxFn, blsSign BLSSignerFn, ce consensus.Engine, contractBackend bind.ContractBackend) *Engine {
	e := &Engine{
		cfg:     cfg,
		signer:  signer,
		sign:    sign,
		blsSign: blsSign, // ##CROSS: bls random reveal
		// ##CROSS: consensus system contract
		contractBackend: contractBackend,
		signTx:          signTx,
		consensus:       ce,
		validatorSet:    breakpoint.NewValidatorSet(),
		stakeHub:        breakpoint.NewStakeHub(),
		rewardHub:       breakpoint.NewRewardHub(),
		validatorSlash:  breakpoint.NewValidatorSlash(),
		stakeHubLatest:  latest.NewStakeHub(),
		// ##
		validatorCache: &validatorCache{eligible: lru.NewCache[common.Address, eligibilityEntry](validatorCacheSize)},
	}
	return e
}

// ##CROSS: consensus system contract

// IsSystemTransaction checks if the transaction is a system transaction.
// A system transaction is a transaction to a system contract with gas price 0 and sender is the block proposer.
// If the block coinbase is not set, it uses the engine's signer as the coinbase.
func (e *Engine) IsSystemTransaction(tx *types.Transaction, header *types.Header, signer types.Signer) (bool, error) {
	if tx.Type() != types.LegacyTxType {
		return false, nil
	}
	if to := tx.To(); to == nil || !contracts.IsSystemContract(*to) {
		return false, nil
	}
	if tx.GasPrice().Sign() != 0 {
		return false, nil
	}
	sender, err := types.Sender(signer, tx)
	if err != nil {
		return false, err
	}
	coinbase := header.Coinbase
	if coinbase == (common.Address{}) {
		coinbase = e.signer
	}
	return sender == coinbase, nil
}

func (e *Engine) IsSystemContract(to *common.Address) bool {
	if to == nil {
		return false
	}
	return contracts.IsSystemContract(*to)
}

const (
	systemTxsGasBreakpoint = 3_000_000
	systemTxsGasNewPeriod  = 2_000_000
	systemTxsGasUsual      = 900_000
)

func (e *Engine) EstimateGasForSystemTxs(chain consensus.ChainHeaderReader, header *types.Header) uint64 {
	if !chain.Config().IsBreakpoint(header.Number, header.Time) {
		// No system transactions yet
		return 0
	}

	parent := chain.GetHeaderByHash(header.ParentHash)
	if parent != nil {
		// Possible system transactions and approx. gas costs:
		//   Initialize system contracts (on hardfork): 2,200,000 on Breakpoint
		//   Slash and jail a validator: 326,000
		//   Distribute rewards: 384,000
		//   Mitigate slash counters (on new day block): 82,000
		//   Update validator set (on new day block): 786,000
		if chain.Config().IsOnBreakpoint(header.Number, parent.Time, header.Time) {
			return systemTxsGasBreakpoint
		}
		// Parent block also should be PoSA to check council period rollover
		if chain.Config().IsIstanbulPoSA(parent.Number, parent.Time) {
			if e.cfg.OnNewCouncilPeriod(parent.Time, header.Time) {
				return systemTxsGasNewPeriod
			}
		}
	}
	return systemTxsGasUsual
}

// ##

// Author returns the author of the block, which is the block proposer.
func (e *Engine) Author(header *types.Header) (common.Address, error) {
	return header.Coinbase, nil
}

// CommitHeader commits the header with given seals and round number.
func (e *Engine) CommitHeader(chain consensus.ChainHeaderReader, header *types.Header, seals []istanbul.SignedSeal, round *big.Int) error {
	return ApplyHeaderIstanbulExtra(
		header,
		writeCommittedSeals(chain, header, seals),
		writeRoundNumber(round),
	)
}

// writeCommittedSeals writes the extra-data field of a block header with given committed seals.
func writeCommittedSeals(chain consensus.ChainHeaderReader, header *types.Header, committedSeals []istanbul.SignedSeal) ApplyExtra {
	// ##CROSS: bls seal
	if chain != nil && header != nil && chain.Config().IsIstanbulPoSA(header.Number, header.Time) {
		return func(extra *types.IstanbulExtra) error {
			if len(committedSeals) == 0 {
				return istanbul.ErrInvalidCommittedSeals
			}

			// aggregate seal signatures
			bs := bitset.New(uint(len(committedSeals)))
			sigs := make([][]byte, 0, len(committedSeals))
			for _, seal := range committedSeals {
				if bs.Test(seal.Index()) {
					return istanbul.ErrDuplicatedSigner
				}
				if len(seal.Signature()) != types.IstanbulExtraSealBLS {
					return istanbul.ErrInvalidCommittedSeals
				}
				sigs = append(sigs, seal.Signature())
				bs.Set(seal.Index())
			}

			aggSig, err := bls.AggregateCompressedSignatures(sigs)
			if err != nil {
				return err
			}

			extra.SignersBitset = bs.Words()
			extra.CommittedSeal = [][]byte{aggSig.Marshal()}
			return nil
		}
	}
	// ##
	return func(extra *types.IstanbulExtra) error {
		if len(committedSeals) == 0 {
			return istanbul.ErrInvalidCommittedSeals
		}
		extra.CommittedSeal = make([][]byte, 0, len(committedSeals))
		for _, seal := range committedSeals {
			if len(seal.Signature()) != types.IstanbulExtraSeal {
				return istanbul.ErrInvalidCommittedSeals
			}
			extra.CommittedSeal = append(extra.CommittedSeal, seal.Signature())
		}

		return nil
	}
}

// writeRoundNumber writes the extra-data field of a block header with given round.
func writeRoundNumber(round *big.Int) ApplyExtra {
	return func(extra *types.IstanbulExtra) error {
		extra.Round = uint32(round.Uint64())
		return nil
	}
}

// VerifyBlockProposal verifies the block proposal.
func (e *Engine) VerifyBlockProposal(chain consensus.ChainHeaderReader, block *types.Block, validators istanbul.ValidatorSet) (time.Duration, error) {
	// check block body
	txnHash := types.DeriveSha(block.Transactions(), trie.NewStackTrie(nil))
	if txnHash != block.Header().TxHash {
		return 0, istanbul.ErrMismatchTxhashes
	}

	uncleHash := types.CalcUncleHash(block.Uncles())
	if uncleHash != nilUncleHash {
		return 0, istanbul.ErrInvalidUncleHash
	}

	// verify the header of proposed block
	err := e.VerifyHeader(chain, block.Header(), nil, validators)
	if err == nil || err == istanbul.ErrEmptyCommittedSeals {
		// ignore errEmptyCommittedSeals error because we don't have the committed seals yet
		// ##CROSS: istanbul validation
		if err := e.verifyProposalTransactions(chain, block); err != nil {
			return 0, err
		}
		// ##
		// ##CROSS: istanbul posa
		// Check the epoch validator list before voting. Finalize checks it again on import,
		// so a wrong list that gets committed can never be imported and would stall the chain.
		if chain.Config().IsIstanbulPoSA(block.Number(), block.Time()) {
			if err := e.verifyValidators(chain, block.Header()); err != nil {
				return 0, err
			}
		}
		// ##
		// ##CROSS: blob sidecars
		// Check blob data before voting. Sidecars travel outside the signed proposal, and a block that is
		// committed without them can never be imported, which would lock validators on it.
		if err := core.IsDataAvailable(chain, block); err != nil {
			return 0, fmt.Errorf("%w: %w", istanbul.ErrUnavailableBlobData, err)
		}
		// ##
		return 0, nil
	} else if err == consensus.ErrFutureBlock {
		return time.Until(time.Unix(int64(block.Header().Time), 0)), consensus.ErrFutureBlock
	}

	parentHeader := chain.GetHeaderByHash(block.ParentHash())
	if parentHeader == nil {
		return 0, err
	}
	config := e.cfg.GetConfig(parentHeader.Number)

	if config.EmptyBlockPeriod > config.BlockPeriod && len(block.Transactions()) == 0 {
		if block.Header().Time < parentHeader.Time+config.EmptyBlockPeriod {
			return 0, fmt.Errorf("empty block verification fail")
		}
	}

	return 0, err
}

// ##CROSS: istanbul validation
// verifyProposalTransactions quick-checks order and senders of transactions before they enter round progress.
func (e *Engine) verifyProposalTransactions(chain consensus.ChainHeaderReader, block *types.Block) error {
	header := block.Header()
	// Reject long list before recovering any sender.
	if n, limit := len(block.Transactions()), header.GasLimit/params.TxGas; uint64(n) > limit {
		return fmt.Errorf("too many transactions: have %d, max %d", n, limit)
	}

	signer := types.MakeSigner(chain.Config(), header.Number, header.Time)

	var seenSystemTx bool
	for i, tx := range block.Transactions() {
		isSystemTx, err := e.IsSystemTransaction(tx, header, signer)
		if err != nil {
			return fmt.Errorf("invalid system transaction %d [%v]: %w", i, tx.Hash(), err)
		}
		if isSystemTx {
			seenSystemTx = true
			continue
		}
		// No normal tx after system tx
		if seenSystemTx {
			return fmt.Errorf("normal tx %d [%v] after system transaction", i, tx.Hash())
		}
		// Check sender is valid
		if _, err := types.Sender(signer, tx); err != nil {
			return fmt.Errorf("invalid sender in transaction %d [%v]: %w", i, tx.Hash(), err)
		}
		// Check fee payer
		if tx.Type() == types.FeeDelegatedDynamicFeeTxType {
			feePayer := tx.FeePayer()
			if feePayer == nil {
				return fmt.Errorf("invalid fee payer in transaction %d [%v]: %w: fee payer is nil", i, tx.Hash(), core.ErrInvalidFeePayer)
			}
			recovered, err := types.FeePayer(signer, tx)
			if err != nil {
				return fmt.Errorf("invalid fee payer in transaction %d [%v]: %w: %w", i, tx.Hash(), core.ErrInvalidFeePayer, err)
			}
			if recovered != *feePayer {
				return fmt.Errorf("invalid fee payer in transaction %d [%v]: %w: feepayer: %v, sig: %v", i, tx.Hash(), core.ErrInvalidFeePayer, *feePayer, recovered)
			}
		}
	}
	return nil
}

// ##

// VerifyHeader verifies the header of the block.
func (e *Engine) VerifyHeader(chain consensus.ChainHeaderReader, header *types.Header, parents []*types.Header, validators istanbul.ValidatorSet) error {
	return e.verifyHeader(chain, header, parents, validators)
}

// verifyHeader checks whether a header conforms to the consensus rules. The
// caller may optionally pass in a batch of parents (ascending order) to avoid
// looking those up from the database. This is useful for concurrently verifying
// a batch of new headers.
func (e *Engine) verifyHeader(chain consensus.ChainHeaderReader, header *types.Header, parents []*types.Header, validators istanbul.ValidatorSet) error {
	if header.Number == nil {
		return istanbul.ErrUnknownBlock
	}

	// Don't waste time checking blocks from the future (adjusting for allowed threshold)
	adjustedTimeNow := time.Now().Add(time.Duration(e.cfg.AllowedFutureBlockTime) * time.Second).Unix()
	if header.Time > uint64(adjustedTimeNow) {
		return consensus.ErrFutureBlock
	}

	if _, err := types.ExtractIstanbulExtra(header); err != nil {
		return istanbul.ErrInvalidExtraDataFormat
	}

	// Ensure that the mix digest is zero as we don't have fork protection currently
	if !types.IsIstanbulDigest(header.MixDigest) {
		return istanbul.ErrInvalidMixDigest
	}

	// Ensure that the block doesn't contain any uncles which are meaningless in Istanbul
	if header.UncleHash != nilUncleHash {
		return istanbul.ErrInvalidUncleHash
	}

	// Ensure that the block's difficulty is meaningful (may not be correct at this point)
	if header.Difficulty == nil || header.Difficulty.Cmp(istanbul.DefaultDifficulty) != 0 {
		return istanbul.ErrInvalidDifficulty
	}

	// Verify the existence / non-existence of cancun-specific header fields
	cancun := chain.Config().IsCancun(header.Number, header.Time)
	if !cancun {
		switch {
		case header.ExcessBlobGas != nil:
			return fmt.Errorf("invalid excessBlobGas: have %d, expected nil", header.ExcessBlobGas)
		case header.BlobGasUsed != nil:
			return fmt.Errorf("invalid blobGasUsed: have %d, expected nil", header.BlobGasUsed)
		case header.WithdrawalsHash != nil && header.Number.Uint64() > 0:
			// ##CROSS: fork
			// Withdrawals root was at genesis but not in blocks between genesis and cancun activation.
			// So we check if withdrawals root exists in block between genesis and cancun activation.
			return fmt.Errorf("invalid withdrawalsHash: have %x, expected nil", header.WithdrawalsHash)
		case header.ParentBeaconRoot != nil:
			return fmt.Errorf("invalid parentBeaconRoot, have %#x, expected nil", header.ParentBeaconRoot)
		}
	} else {
		switch {
		case !header.EmptyWithdrawalsHash():
			return errors.New("header has wrong WithdrawalsHash")
		case header.ParentBeaconRoot == nil || *header.ParentBeaconRoot != (common.Hash{}):
			return fmt.Errorf("invalid parentBeaconRoot, have %#x, expected zero hash", header.ParentBeaconRoot)
		}
	}

	prague := chain.Config().IsPrague(header.Number, header.Time)
	if !prague {
		if header.RequestsHash != nil {
			return fmt.Errorf("invalid RequestsHash, have %#x, expected nil", header.RequestsHash)
		}
	} else {
		if header.RequestsHash == nil {
			return errors.New("header has nil RequestsHash after Prague")
		}
	}

	return e.verifyCascadingFields(chain, header, validators, parents)
}

// VerifyHeaders verifies the headers of the block.
func (e *Engine) VerifyHeaders(chain consensus.ChainHeaderReader, headers []*types.Header, seals []bool, validators istanbul.ValidatorSet) (chan<- struct{}, <-chan error) {
	abort := make(chan struct{})
	results := make(chan error, len(headers))
	go func() {
		errored := false
		for i, header := range headers {
			var err error
			if errored {
				err = consensus.ErrUnknownAncestor
			} else {
				err = e.verifyHeader(chain, header, headers[:i], validators)
			}

			if err != nil {
				errored = true
			}

			select {
			case <-abort:
				return
			case results <- err:
			}
		}
	}()
	return abort, results
}

// verifyCascadingFields verifies all the header fields that are not standalone,
// rather depend on a batch of previous headers. The caller may optionally pass
// in a batch of parents (ascending order) to avoid looking those up from the
// database. This is useful for concurrently verifying a batch of new headers.
func (e *Engine) verifyCascadingFields(chain consensus.ChainHeaderReader, header *types.Header, validators istanbul.ValidatorSet, parents []*types.Header) error {
	// Genesis has no parent or signer to verify, but must keep the legacy prefix.
	number := header.Number.Uint64()
	if number == 0 {
		if !bytes.Equal(header.MixDigest[:16], types.IstanbulDigest[:16]) { // ##CROSS: istanbul digest
			return istanbul.ErrInvalidMixDigest
		}
		return nil
	}

	// Check parent
	var parent *types.Header
	if len(parents) > 0 {
		parent = parents[len(parents)-1]
	} else {
		parent = chain.GetHeader(header.ParentHash, number-1)
	}

	// Ensure that the block's parent has right number and hash
	if parent == nil || parent.Number.Uint64() != number-1 || parent.Hash() != header.ParentHash {
		return consensus.ErrUnknownAncestor
	}

	// Ensure that the block's timestamp isn't too close to it's parent
	// When the BlockPeriod is reduced it is reduced for the proposal.
	// e.g when blockperiod is 1 from block 10 the block period between 9 and 10 is 1
	if parent.Time+e.cfg.GetConfig(header.Number).BlockPeriod > header.Time {
		return istanbul.ErrInvalidTimestamp
	}

	// Verify that the gas limit is <= 2^63-1
	if header.GasLimit > params.MaxGasLimit {
		return fmt.Errorf("invalid gasLimit: have %v, max %v", header.GasLimit, params.MaxGasLimit)
	}
	// Verify that the gasUsed is <= gasLimit
	if header.GasUsed > header.GasLimit {
		return fmt.Errorf("invalid gasUsed: have %d, gasLimit %d", header.GasUsed, header.GasLimit)
	}

	// Verify the header's EIP-1559 attributes.
	if err := eip1559.VerifyEIP1559Header(chain.Config(), parent, header); err != nil {
		return err
	}
	if chain.Config().IsCancun(header.Number, header.Time) {
		// Verify the header's EIP-4844 attributes.
		if err := eip4844.VerifyEIP4844Header(chain.Config(), parent, header); err != nil {
			return err
		}
	}

	// Verify signer
	if err := e.verifySigner(chain, header, parents, validators); err != nil {
		return err
	}

	return e.verifyCommittedSeals(chain, header, parents, validators)
}

func (e *Engine) verifySigner(chain consensus.ChainHeaderReader, header *types.Header, parents []*types.Header, validators istanbul.ValidatorSet) error {
	// Verifying the genesis block is not supported
	number := header.Number.Uint64()
	if number == 0 {
		return istanbul.ErrUnknownBlock
	}

	// Resolve the authorization key and check against signers
	signer, err := e.Author(header)
	if err != nil {
		return err
	}

	// Signer should be in the validator set of previous block's extraData.
	_, validator := validators.GetByAddress(signer)
	if validator == nil {
		return istanbul.ErrUnauthorized
	}

	extra, err := types.ExtractIstanbulExtra(header)
	if err != nil {
		return err
	}

	var parent *types.Header
	if len(parents) > 0 {
		parent = parents[len(parents)-1]
	} else {
		parent = chain.GetHeader(header.ParentHash, number-1)
	}
	if parent == nil {
		return consensus.ErrUnknownAncestor
	}
	var (
		signature        = extra.RandomReveal
		randomRevealData = makeRandomRevealData(header.Number, chain.Config().ChainID)
		mixHash          common.Hash
	)
	if chain.Config().IsIstanbulPoSA(header.Number, header.Time) {
		// ##CROSS: bls random reveal
		// Verify the BLS signature
		signerPubKey := validator.SignerAddress()
		if signerPubKey == (types.BLSPublicKey{}) {
			return istanbul.ErrInvalidPublicKey
		}
		pubkey, err := bls.PublicKeyFromBytes(signerPubKey.Bytes())
		if err != nil {
			return err
		}
		sig, err := bls.SignatureFromBytes(signature)
		if err != nil {
			return err
		}
		if !sig.Verify(pubkey, randomRevealData) {
			return istanbul.ErrInvalidSignature
		}

		mixHash = makeMixHashBLS(signature, parent.MixDigest)
		// ##
	} else {
		// Verify the ECDSA signature
		if pub, err := crypto.SigToPub(crypto.Keccak256(randomRevealData), signature); err != nil {
			return err
		} else if crypto.PubkeyToAddress(*pub) != signer {
			return istanbul.ErrMismatchedRandomSignature
		}

		mixHash = makeMixHash(signature)
	}

	// Verify the mix digest
	if header.MixDigest != istanbulDigest(chain, header, mixHash) {
		return istanbul.ErrInvalidMixDigest
	}

	return nil
}

// verifyCommittedSeals checks whether every committed seal is signed by one of the parent's validators
func (e *Engine) verifyCommittedSeals(chain consensus.ChainHeaderReader, header *types.Header, _ []*types.Header, validators istanbul.ValidatorSet) error {
	number := header.Number.Uint64()

	if number == 0 {
		// We don't need to verify committed seals in the genesis block
		return nil
	}

	extra, err := types.ExtractIstanbulExtra(header)
	if err != nil {
		return err
	}
	committedSeal := extra.CommittedSeal
	posa := chain.Config().IsIstanbulPoSA(header.Number, header.Time)

	// ##CROSS: bls seal
	// Validators and signers list are only set on the boundary of new validator epoch.
	// Check it before the empty seal return, because a proposal has no seal yet and would otherwise be voted on.
	if posa && !e.cfg.GetConfig(header.Number).OnNewValidatorEpoch(number) && (len(extra.Signers) > 0 || len(extra.Validators) > 0) {
		return istanbul.ErrInvalidCommittedSeals
	}
	// ##

	// The length of Committed seals should be larger than 0
	if len(committedSeal) == 0 {
		return istanbul.ErrEmptyCommittedSeals
	}

	if posa {
		// ##CROSS: bls seal
		// For BLS seal, only one committed seal must be present
		if len(committedSeal) != 1 {
			return istanbul.ErrInvalidCommittedSeals
		}

		// Verify the BLS aggregated signature
		proposalSeal := prepareCommittedSealHash(header, extra.Round)
		if err := verifyAggregatedSeal(extra.SignersBitset, committedSeal[0], proposalSeal, validators); err != nil {
			log.Debug("Istanbul: failed to verify aggregated seal", "number", header.Number.Uint64(), "hash", header.Hash(), "err", err)
			return err
		}
		// ##
	} else {
		validatorsCpy := validators.Copy()

		// Check whether the committed seals are generated by validators
		validSeal := 0
		committers, err := e.Signers(header)
		if err != nil {
			return err
		}

		for _, addr := range committers {
			if validatorsCpy.RemoveValidator(addr) {
				validSeal++
				continue
			}
			log.Error("Istanbul: unknown committer",
				"number", header.Number.Uint64(),
				"addr", addr,
				"committers", committers,
				"validators", validators.List(),
				"extra", hexutil.Encode(header.Extra),
			)
			return istanbul.ErrInvalidCommittedSeals
		}

		if validSeal < validators.QuorumSize() {
			log.Error("Istanbul: not enough quorum",
				"number", header.Number.Uint64(),
				"validSeal", validSeal,
				"quorum", validators.QuorumSize(),
				"committers", committers,
				"validators", validators.List(),
				"extra", hexutil.Encode(header.Extra),
			)
			return istanbul.ErrInvalidCommittedSeals
		}
	}

	return nil
}

// ##CROSS: bls seal
// verifyAggregatedSeal checks that the signers in the bitset reach the quorum of the validators and that seal is their aggregated signature of hash.
func verifyAggregatedSeal(signersBitset []uint64, seal []byte, hash common.Hash, validators istanbul.ValidatorSet) error {
	_, pubs, err := blsSigners(signersBitset, validators)
	if err != nil {
		return err
	}
	pubkeys := make([]bls.PublicKey, 0, len(pubs))
	for _, pub := range pubs {
		pubkey, err := bls.PublicKeyFromBytes(pub.Bytes())
		if err != nil {
			return err
		}
		pubkeys = append(pubkeys, pubkey)
	}

	if len(pubkeys) < validators.QuorumSize() {
		return istanbul.ErrInvalidCommittedSeals
	}

	sig, err := bls.SignatureFromBytes(seal)
	if err != nil {
		return err
	}
	if !sig.FastAggregateVerify(pubkeys, hash) {
		return istanbul.ErrInvalidCommittedSeals
	}
	return nil
}

// ##

// ##CROSS: parent commit
// ParentCommitRequired reports whether the header must carry the commit certificate of its parent.
func ParentCommitRequired(config *params.ChainConfig, header, parent *types.Header) bool {
	return config.IsBreakpointBravo(header.Number, header.Time) && config.IsIstanbulPoSA(parent.Number, parent.Time)
}

// VerifyParentCommit checks the parent commit certificate in the header.
// The validators must be the set that sealed the parent, which is the grandparent's snapshot: they are only read when required.
// The parent must have passed header verification, as its own seal is trusted.
func (e *Engine) VerifyParentCommit(chain consensus.ChainHeaderReader, header, parent *types.Header, validators istanbul.ValidatorSet) error {
	extra, err := types.ExtractIstanbulExtra(header)
	if err != nil {
		return istanbul.ErrInvalidExtraDataFormat
	}
	pc := extra.ParentCommit
	if !ParentCommitRequired(chain.Config(), header, parent) {
		if pc != nil {
			return fmt.Errorf("%w: not allowed at block %d", istanbul.ErrInvalidParentCommit, header.Number)
		}
		return nil
	}
	if pc == nil {
		return fmt.Errorf("%w: missing at block %d", istanbul.ErrInvalidParentCommit, header.Number)
	}
	// The parent's own seal is already verified.
	if own, err := extractParentCommit(parent); err == nil && own.Round == pc.Round &&
		slices.Equal(own.SignersBitset, pc.SignersBitset) && bytes.Equal(own.CommittedSeal, pc.CommittedSeal) {
		return nil
	}
	// Commit seals sign the parent hash with the round, so only the round they were made in verifies.
	if err := verifyAggregatedSeal(pc.SignersBitset, pc.CommittedSeal, prepareCommittedSealHash(parent, pc.Round), validators); err != nil {
		return fmt.Errorf("%w: %w", istanbul.ErrInvalidParentCommit, err)
	}
	return nil
}

// extractParentCommit copies the commit certificate from the local copy of the parent.
func extractParentCommit(parent *types.Header) (*types.ParentCommit, error) {
	extra, err := types.ExtractIstanbulExtra(parent)
	if err != nil {
		return nil, err
	}
	if len(extra.CommittedSeal) != 1 {
		return nil, istanbul.ErrInvalidCommittedSeals
	}
	return &types.ParentCommit{Round: extra.Round, SignersBitset: extra.SignersBitset, CommittedSeal: extra.CommittedSeal[0]}, nil
}

// ##

// VerifyUncles verifies that the given block's uncles conform to the consensus
// rules of a given engine.
func (e *Engine) VerifyUncles(chain consensus.ChainReader, block *types.Block) error {
	if len(block.Uncles()) > 0 {
		return istanbul.ErrInvalidUncleHash
	}
	return nil
}

// VerifySeal checks whether the crypto seal on a header is valid according to
// the consensus rules of the given engine.
func (e *Engine) VerifySeal(chain consensus.ChainHeaderReader, header *types.Header, validators istanbul.ValidatorSet) error {
	// get parent header and ensure the signer is in parent's validator set
	number := header.Number.Uint64()
	if number == 0 {
		return istanbul.ErrUnknownBlock
	}

	// ensure that the difficulty equals to istanbul.DefaultDifficulty
	if header.Difficulty.Cmp(istanbul.DefaultDifficulty) != 0 {
		return istanbul.ErrInvalidDifficulty
	}

	return e.verifySigner(chain, header, nil, validators)
}

func makeMixHash(randomReveal []byte) common.Hash {
	return crypto.Keccak256Hash(randomReveal)
}

// ##CROSS: bls random reveal
func makeRandomRevealData(number *big.Int, chainID *big.Int) []byte {
	return append(number.Bytes(), chainID.Bytes()...)
}

func makeMixHashBLS(randomReveal []byte, lastMixHash common.Hash) (mixHash common.Hash) {
	randomRevealHash := crypto.Keccak256Hash(randomReveal)
	// IstanbulDigest has 16 bytes of fixed prefix, so we only take the last 16 bytes of the mix digest
	lastMixHashPart := lastMixHash[16:]
	for i := 0; i < 16; i++ {
		// Only the first 16 bytes of mixHash will be merged into the IstanbulDigest
		mixHash[i] = lastMixHashPart[i] ^ randomRevealHash[i]
	}
	return
}

// ##

// ##CROSS: istanbul digest v2
func istanbulDigest(chain consensus.ChainHeaderReader, header *types.Header, mixHash common.Hash) common.Hash {
	return types.MakeIstanbulDigest(mixHash, chain.Config().IsBreakpointBravo(header.Number, header.Time))
}

// ##

func (e *Engine) Prepare(chain consensus.ChainHeaderReader, header *types.Header, validators istanbul.ValidatorSet) error {
	header.Coinbase = common.Address{}
	header.Nonce = istanbul.EmptyBlockNonce

	// copy the parent extra data as the header extra data
	parent := chain.GetHeader(header.ParentHash, header.Number.Uint64()-1)
	if parent == nil {
		return consensus.ErrUnknownAncestor
	}

	// set header's timestamp
	header.Time = parent.Time + e.cfg.GetConfig(header.Number).BlockPeriod
	header.Time = max(header.Time, uint64(time.Now().Unix()))

	// make mixdigest
	randomRevealData := makeRandomRevealData(header.Number, chain.Config().ChainID)

	var (
		err          error
		randomReveal []byte
		mixHash      common.Hash
	)
	if chain.Config().IsIstanbulPoSA(header.Number, header.Time) {
		// ##CROSS: bls random reveal
		// Use BLS signature for random reveal
		randomReveal, err = e.blsSign(randomRevealData)
		if err != nil {
			return err
		}
		mixHash = makeMixHashBLS(randomReveal, parent.MixDigest)
		// ##
	} else {
		randomReveal, err = e.sign(randomRevealData)
		if err != nil {
			return err
		}
		mixHash = makeMixHash(randomReveal)
	}

	header.MixDigest = istanbulDigest(chain, header, mixHash) // ##CROSS: istanbul digest

	// use the same difficulty for all blocks
	header.Difficulty = istanbul.DefaultDifficulty

	applies := []ApplyExtra{
		WriteRandomReveal(chain, header, randomReveal),
	}

	// ##CROSS: parent commit
	var parentCommit *types.ParentCommit
	if ParentCommitRequired(chain.Config(), header, parent) {
		if parentCommit, err = extractParentCommit(parent); err != nil {
			return err
		}
	}
	applies = append(applies, func(extra *types.IstanbulExtra) error {
		extra.ParentCommit = parentCommit
		return nil
	})
	// ##

	applyValidators, err := e.prepareValidators(chain, header, validators)
	if err != nil {
		return err
	}

	// add validators in snapshot to extraData's validators section
	if err := ApplyHeaderIstanbulExtra(header, append(applies, applyValidators...)...); err != nil {
		return err
	}
	return nil
}

func (e *Engine) prepareValidators(chain consensus.ChainHeaderReader, header *types.Header, validators istanbul.ValidatorSet) ([]ApplyExtra, error) {
	if !chain.Config().IsIstanbulPoSA(header.Number, header.Time) {
		return []ApplyExtra{WriteValidators(validator.SortedAddresses(validators.List()))}, nil
	}

	// ##CROSS: istanbul posa
	// only update validator set on the beginning of a new epoch
	if !e.cfg.GetConfig(header.Number).OnNewValidatorEpoch(header.Number.Uint64()) {
		return nil, nil
	}

	var (
		validatorList []common.Address
		signerList    []types.BLSPublicKey
		err           error
	)

	// When a validator epoch block is also a council period rollover, the ValidatorSet contract is updated later in this block's Finalize.
	// Reading the contract at parent here would return the pre-rollover council.
	// We pre-compute the post-rollover council manually to match what updateValidatorSet will produce in Finalize.
	parent := chain.GetHeader(header.ParentHash, header.Number.Uint64()-1)
	if parent != nil && chain.Config().IsIstanbulPoSA(parent.Number, parent.Time) &&
		// Parent block also should be PoSA to check council period rollover
		e.cfg.GetConfig(header.Number).OnNewCouncilPeriod(parent.Time, header.Time) {
		validatorList, signerList, err = e.computeNextCouncil(header.Number.Uint64() - 1)
		log.Warn("New epoch + new council period: computing next council manually",
			"number", header.Number.Uint64(),
			"validatorList", validatorList,
			"signerList", signerList)
		if err != nil {
			return nil, err
		}
	}

	// Default path: validator list is managed by the system contract; read parent state.
	if len(validatorList) == 0 {
		validatorList, signerList, err = e.getCurrentValidators(header.Number.Uint64() - 1)
		if err != nil {
			return nil, err
		}
	}

	if len(validatorList) == 0 {
		// if validator list is not updated, use the validators from snapshot
		log.Warn("Prepare: empty validator list, using snapshot", "number", header.Number.Uint64(), "validators", validators.List())
		// ##CROSS: bls seal
		sorted := validator.SortedValidators(validators.List())
		validatorList = make([]common.Address, 0, len(sorted))
		signerList = make([]types.BLSPublicKey, 0, len(sorted))
		for _, validator := range sorted {
			validatorList = append(validatorList, validator.Address())
			signerList = append(signerList, validator.SignerAddress())
		}
		// ##
	}
	return []ApplyExtra{WriteValidators(validatorList), WriteSigners(signerList)}, nil
	// ##
}

func WriteValidators(validators []common.Address) ApplyExtra {
	return func(extra *types.IstanbulExtra) error {
		extra.Validators = validators
		return nil
	}
}

// ##CROSS: bls seal
func WriteSigners(signers []types.BLSPublicKey) ApplyExtra {
	return func(extra *types.IstanbulExtra) error {
		extra.Signers = signers
		return nil
	}
}

// ##

func WriteRandomReveal(chain consensus.ChainHeaderReader, header *types.Header, signature []byte) ApplyExtra {
	return func(extra *types.IstanbulExtra) error {
		if chain.Config().IsIstanbulPoSA(header.Number, header.Time) {
			// ##CROSS: bls random reveal
			if len(signature) != types.IstanbulExtraSealBLS {
				return istanbul.ErrInvalidSignature
			}
			// ##
		} else {
			if len(signature) != types.IstanbulExtraSeal {
				return istanbul.ErrInvalidSignature
			}
		}
		extra.RandomReveal = signature
		return nil
	}
}

// Finalize runs any post-transaction state modifications (e.g. block rewards)
// and assembles the final block.
//
// Note, the block header and state database might be updated to reflect any
// consensus rules that happen at finalization (e.g. block rewards).
//
// All system transactions will be consumed in this function.
func (e *Engine) Finalize(chain consensus.ChainHeaderReader, header *types.Header, state vm.StateDB, body *types.Body, txs *[]*types.Transaction, receipts *types.Receipts, systemTxs *[]*types.Transaction, usedGas *uint64, tracer *tracing.Hooks) error {
	// ##CROSS: istanbul posa
	posa := chain.Config().IsIstanbulPoSA(header.Number, header.Time)
	if posa {
		if err := e.verifyValidators(chain, header); err != nil {
			log.Error("Finalize: failed to verify validators", "error", err, "number", header.Number.Uint64())
			return err
		}
	}
	// ##

	cx := &chainContext{Chain: chain, engine: e.consensus}
	parent := chain.GetHeaderByHash(header.ParentHash)
	if parent == nil {
		return consensus.ErrUnknownAncestor
	}

	// ##CROSS: contract upgrade
	upgraded := contracts.TryUpdateSystemContract(chain.Config(), header, parent.Time, state, true)
	if upgraded {
		// consume system transactions
		initData := contracts.InitSystemContract(chain.Config(), header, parent.Time)
		if len(initData) > 0 {
			// all initData should be included in systemTxs, in same order
			if systemTxs == nil || len(*systemTxs) < len(initData) {
				return errors.New("systemTxs is not enough")
			}

			for _, data := range initData {
				log.Info("Finalize: initializing system contract", "number", header.Number.Uint64(), "contract", data.To, "data", common.Bytes2Hex(data.Data))
				msg := newSystemMessage(header.Coinbase, data.To, data.Data, nil)
				err := e.applyReceivedSystemTransaction(msg, state, header, cx, txs, (*[]*types.Receipt)(receipts), systemTxs, usedGas, tracer)
				if err != nil {
					return err
				}
			}
		}
	}
	// ##

	// ##CROSS: istanbul posa
	if posa {
		// ##CROSS: validator slash
		if err := e.slashValidators(header, state, cx, txs, (*[]*types.Receipt)(receipts), systemTxs, usedGas, tracer); err != nil {
			if errors.Is(err, errOmittedSystemTx) {
				return err
			}
			slashSystemTxSkippedMeter.Mark(1)
			log.Error("Finalize: Failed to slash validators", "error", err, "number", header.Number.Uint64())
		}
		// ##

		// ##CROSS: validator reward
		if err := e.distributeRewards(chain, header, state, cx, txs, (*[]*types.Receipt)(receipts), systemTxs, usedGas, tracer); err != nil {
			log.Error("Finalize: failed to distribute rewards", "error", err, "number", header.Number.Uint64(), "validator", header.Coinbase, "usedGas", *usedGas)
			return err
		}
		// ##

		// At the beginning of a new council period
		if chain.Config().IsIstanbulPoSA(parent.Number, parent.Time) && e.cfg.GetConfig(header.Number).OnNewCouncilPeriod(parent.Time, header.Time) {
			// ##CROSS: validator slash
			if err := e.mitigateSlashedValidators(header, state, cx, txs, (*[]*types.Receipt)(receipts), systemTxs, usedGas, tracer); err != nil {
				if errors.Is(err, errOmittedSystemTx) {
					return err
				}
				mitigateSystemTxSkippedMeter.Mark(1)
				log.Error("Finalize: Failed to mitigate slashed validators", "error", err, "number", header.Number.Uint64())
			}
			// ##

			// ##CROSS: validator set
			// Update validator set so it can be used in the new day
			log.Info("Finalize: updating validator set for the new day", "number", header.Number.Uint64(), "blockTime", header.Time)
			if err := e.updateValidatorSet(header, state, cx, txs, (*[]*types.Receipt)(receipts), systemTxs, usedGas, tracer); err != nil {
				log.Error("Finalize: failed to update validator set", "error", err, "number", header.Number.Uint64(), "blockTime", header.Time)
				return err
			}
		}
	} else {
		// Accumulate any block and uncle rewards and commit the final state root
		e.accumulateRewards(chain, state, header)
	}
	// ##

	// All expected system transactions must be consumed by Finalize; anything left means the block contained an unknown, duplicated, or misordered system tx
	if systemTxs != nil && len(*systemTxs) > 0 {
		return fmt.Errorf("unexpected remaining system transaction(s): count=%d first=%s", len(*systemTxs), (*systemTxs)[0].Hash())
	}
	return nil
}

// FinalizeAndAssemble implements consensus.Engine, ensuring no uncles are set,
// nor block rewards given, and returns the final block.
//
// All system transactions will be created and executed in this function.
func (e *Engine) FinalizeAndAssemble(chain consensus.ChainHeaderReader, header *types.Header, state *state.StateDB, body *types.Body, receipts []*types.Receipt, tracer *tracing.Hooks) (*types.Block, []*types.Receipt, error) {
	// ##CROSS: fork
	if body == nil {
		body = &types.Body{}
	}
	if body.Transactions == nil {
		body.Transactions = make([]*types.Transaction, 0)
	}
	if receipts == nil {
		receipts = make([]*types.Receipt, 0)
	}
	// ##

	// ##CROSS: contract upgrade
	cx := &chainContext{Chain: chain, engine: e.consensus}
	parent := chain.GetHeaderByHash(header.ParentHash)
	if parent == nil {
		return nil, nil, consensus.ErrUnknownAncestor
	}
	upgraded := contracts.TryUpdateSystemContract(chain.Config(), header, parent.Time, state, true)
	if upgraded {
		// init upgraded contracts
		initData := contracts.InitSystemContract(chain.Config(), header, parent.Time)

		for _, data := range initData {
			log.Info("FinalizeAndAssemble: initializing system contract", "number", header.Number.Uint64(), "contract", data.To, "data", common.Bytes2Hex(data.Data))
			msg := newSystemMessage(e.signer, data.To, data.Data, nil)
			err := e.applyGeneratedSystemTransaction(msg, state, header, cx, &body.Transactions, &receipts, &header.GasUsed, tracer)
			if err != nil {
				return nil, nil, err
			}
		}
	}
	// ##

	// ##CROSS: istanbul posa
	if chain.Config().IsIstanbulPoSA(header.Number, header.Time) {
		// ##CROSS: validator slash
		if err := e.slashValidators(header, state, cx, &body.Transactions, &receipts, nil, &header.GasUsed, tracer); err != nil {
			slashSystemTxSkippedMeter.Mark(1)
			log.Error("FinalizeAndAssemble: failed to slash validators", "error", err, "number", header.Number.Uint64())
		}
		// ##

		// ##CROSS: validator reward
		if err := e.distributeRewards(chain, header, state, cx, &body.Transactions, &receipts, nil, &header.GasUsed, tracer); err != nil {
			log.Error("FinalizeAndAssemble: failed to distribute rewards", "error", err, "number", header.Number.Uint64(), "validator", e.signer, "usedGas", header.GasUsed)
			return nil, nil, err
		}
		// ##

		// At the beginning of a new council period
		if chain.Config().IsIstanbulPoSA(parent.Number, parent.Time) && e.cfg.GetConfig(header.Number).OnNewCouncilPeriod(parent.Time, header.Time) {
			// ##CROSS: validator slash
			if err := e.mitigateSlashedValidators(header, state, cx, &body.Transactions, &receipts, nil, &header.GasUsed, tracer); err != nil {
				mitigateSystemTxSkippedMeter.Mark(1)
				log.Error("FinalizeAndAssemble: failed to mitigate slashed validators", "error", err, "number", header.Number.Uint64())
			}
			// ##

			// Update validator set so it can be used in the new day
			log.Info("FinalizeAndAssemble: updating validator set for the new day", "number", header.Number.Uint64(), "blockTime", header.Time)
			if err := e.updateValidatorSet(header, state, cx, &body.Transactions, &receipts, nil, &header.GasUsed, tracer); err != nil {
				log.Error("FinalizeAndAssemble: failed to update validator set", "error", err, "number", header.Number.Uint64(), "blockTime", header.Time)
				return nil, nil, err
			}
		}
	}
	// ##

	// Should not happen. Once happen, stopping the node is better than broadcasting the block
	if header.GasLimit < header.GasUsed {
		return nil, nil, errors.New("gas consumption of system txs exceed the gas limit")
	}

	header.Root = state.IntermediateRoot(chain.Config().Rules(header.Number, false, header.Time))
	header.UncleHash = nilUncleHash

	// Assemble and return the final block for sealing
	blk := types.NewBlock(header, body, receipts, trie.NewStackTrie(nil))
	return blk, receipts, nil
}

// Seal generates a new block for the given input block with the local miner's
// seal place on top.
func (e *Engine) Seal(chain consensus.ChainHeaderReader, block *types.Block, validators istanbul.ValidatorSet) (*types.Block, error) {
	if _, v := validators.GetByAddress(e.signer); v == nil {
		return block, istanbul.ErrUnauthorized
	}

	header := block.Header()
	parent := chain.GetHeader(header.ParentHash, header.Number.Uint64()-1)
	if parent == nil {
		return block, consensus.ErrUnknownAncestor
	}

	// Set Coinbase
	header.Coinbase = e.signer

	return block.WithSeal(header), nil
}

func (e *Engine) SealHash(header *types.Header) common.Hash {
	header.Coinbase = e.signer
	return sigHash(header)
}

func (e *Engine) CalcDifficulty(chain consensus.ChainHeaderReader, time uint64, parent *types.Header) *big.Int {
	return new(big.Int)
}

func (e *Engine) ExtractValidators(header *types.Header) ([]common.Address, []types.BLSPublicKey, error) {
	extra, err := types.ExtractIstanbulExtra(header)
	if err != nil {
		return nil, nil, err
	}

	return extra.Validators, extra.Signers, nil
}

// ##CROSS: bls seal
// BLSSigners extracts the signers bitset from the header and builds the signer list using the given validator set.
func (e Engine) BLSSigners(header *types.Header, validators istanbul.ValidatorSet) ([]common.Address, []types.BLSPublicKey, error) {
	extra, err := types.ExtractIstanbulExtra(header)
	if err != nil {
		return nil, nil, err
	}
	return blsSigners(extra.SignersBitset, validators)
}

// blsSigners resolves a signers bitset against the byte-sorted validators.
func blsSigners(signersBitset []uint64, validators istanbul.ValidatorSet) ([]common.Address, []types.BLSPublicKey, error) {
	bs := bitset.From(signersBitset)
	signerCount := bs.Count()
	if signerCount == 0 {
		return nil, nil, istanbul.ErrEmptySigners
	}

	expected := bitset.New(signerCount) // build expected signers bitset
	addrs := make([]common.Address, 0, signerCount)
	pubkeys := make([]types.BLSPublicKey, 0, signerCount)
	// SignersBitset is encoded against byte-sorted validators
	for index, val := range validator.SortedValidators(validators.List()) {
		if !bs.Test(uint(index)) {
			continue
		}
		expected.Set(uint(index))
		addrs = append(addrs, val.Address())
		pubkeys = append(pubkeys, val.SignerAddress())
	}
	// compare expected signers bitset with actual signers bitset
	if !slices.Equal(signersBitset, expected.Words()) {
		return nil, nil, istanbul.ErrInvalidSignersBitset
	}
	if len(pubkeys) == 0 {
		return nil, nil, istanbul.ErrEmptySigners
	}
	return addrs, pubkeys, nil
}

// ##

func (e *Engine) Signers(header *types.Header) ([]common.Address, error) {
	extra, err := types.ExtractIstanbulExtra(header)
	if err != nil {
		return []common.Address{}, err
	}
	committedSeal := extra.CommittedSeal
	proposalSeal := PrepareCommittedSeal(header, extra.Round)

	var addrs []common.Address
	// 1. Get committed seals from current header
	for _, seal := range committedSeal {
		// 2. Get the original address by seal and parent block hash
		addr, err := istanbul.GetSignatureAddressNoHashing(proposalSeal, seal)
		if err != nil {
			return nil, istanbul.ErrInvalidSignature
		}
		addrs = append(addrs, addr)
	}

	return addrs, nil
}

func (e *Engine) Address() common.Address {
	return e.signer
}

// FIXME: Need to update this for Istanbul
// sigHash returns the hash which is used as input for the Istanbul
// signing. It is the hash of the entire header apart from the 65 byte signature
// contained at the end of the extra data.
//
// Note, the method requires the extra data to be at least 65 bytes, otherwise it
// panics. This is done to avoid accidentally using both forms (signature present
// or not), which could be abused to produce different hashes for the same header.
func sigHash(header *types.Header) (hash common.Hash) {
	hasher := sha3.NewLegacyKeccak256()
	rlp.Encode(hasher, types.IstanbulFilteredHeader(header))
	hasher.Sum(hash[:0])
	return hash
}

// PrepareCommittedSeal returns a committed seal for the given hash
func PrepareCommittedSeal(header *types.Header, round uint32) []byte {
	return prepareCommittedSealHash(header, round).Bytes()
}

func prepareCommittedSealHash(header *types.Header, round uint32) common.Hash {
	h := types.CopyHeader(header)
	return h.IstanbulHashWithRoundNumber(round)
}

func (e *Engine) WriteVote(header *types.Header, candidate common.Address, authorize bool) error {
	return ApplyHeaderIstanbulExtra(
		header,
		WriteVote(candidate, authorize),
	)
}

func WriteVote(candidate common.Address, authorize bool) ApplyExtra {
	return func(extra *types.IstanbulExtra) error {
		voteType := types.IstanbulDropVote
		if authorize {
			voteType = types.IstanbulAuthVote
		}

		vote := &types.ValidatorVote{RecipientAddress: candidate, VoteType: voteType}
		extra.Vote = vote
		return nil
	}
}

func (e *Engine) ReadVote(header *types.Header) (candidate common.Address, authorize bool, err error) {
	extra, err := getExtra(header)
	if err != nil {
		return common.Address{}, false, err
	}

	var vote *types.ValidatorVote
	if extra.Vote == nil {
		vote = &types.ValidatorVote{RecipientAddress: common.Address{}, VoteType: types.IstanbulDropVote}
	} else {
		vote = extra.Vote
	}

	// Tally up the new vote from the validator
	switch {
	case vote.VoteType == types.IstanbulAuthVote:
		authorize = true
	case vote.VoteType == types.IstanbulDropVote:
		authorize = false
	default:
		return common.Address{}, false, istanbul.ErrInvalidVote
	}

	return vote.RecipientAddress, authorize, nil
}

func getExtra(header *types.Header) (*types.IstanbulExtra, error) {
	if len(header.Extra) < types.IstanbulExtraVanity {
		// In this scenario, the header extradata only contains client specific information, hence create a new extra and set vanity
		vanity := append(header.Extra, bytes.Repeat([]byte{0x00}, types.IstanbulExtraVanity-len(header.Extra))...)
		return &types.IstanbulExtra{
			VanityData:    vanity,
			Validators:    []common.Address{},
			CommittedSeal: [][]byte{},
			Round:         0,
			Vote:          nil,
		}, nil
	}

	// This is the case when Extra has already been set
	return types.ExtractIstanbulExtra(header)
}

func setExtra(h *types.Header, extra *types.IstanbulExtra) error {
	payload, err := rlp.EncodeToBytes(extra)
	if err != nil {
		return err
	}

	h.Extra = payload
	return nil
}

// AccumulateRewards credits the beneficiary of the given block with a reward.
func (e *Engine) accumulateRewards(chain consensus.ChainHeaderReader, state vm.StateDB, header *types.Header) {
	// No default rewards for non-PoSA paths
}

// ##CROSS: consensus system contract

// applyGeneratedSystemTransaction applies a system transaction to the state.
// It creates a system transaction from the given message, signs it using the engine's signer function
// and applies it to the state. The created transaction and receipt is appended to the given slices.
//
// This function is called to generate system transactions and append them to the transaction list of the new block.
func (e *Engine) applyGeneratedSystemTransaction(
	msg *core.Message,
	state vm.StateDB,
	header *types.Header,
	chainContext core.ChainContext,
	txs *[]*types.Transaction,
	receipts *[]*types.Receipt,
	usedGas *uint64,
	tracer *tracing.Hooks,
) (err error) {
	msg.From = e.signer // generated system transaction should be signed by the engine's signer
	nonce := state.GetNonce(msg.From)
	tx := types.NewTransaction(nonce, *msg.To, msg.Value.ToBig(), msg.GasLimit, msg.GasPrice.ToBig(), msg.Data)
	tx, err = e.signTx(accounts.Account{Address: msg.From}, tx, chainContext.Config().ChainID)
	if err != nil {
		return err
	}

	return e.applySystemTransaction(msg, tx, state, header, chainContext, e.signer, txs, receipts, usedGas, tracer)
}

// applyReceivedSystemTransaction applies a received system transaction to the state.
// It assumes that the given message is equal to the first element of systemTxs and applies it to the state.
// The applied transaction and receipt is appended to the given slices and removes the transaction from systemTxs.
//
// This function is called to apply system transactions of the received block to the state.
func (e *Engine) applyReceivedSystemTransaction(
	msg *core.Message,
	state vm.StateDB,
	header *types.Header,
	chainContext core.ChainContext,
	txs *[]*types.Transaction,
	receipts *[]*types.Receipt,
	systemTxs *[]*types.Transaction,
	usedGas *uint64,
	tracer *tracing.Hooks,
) error {
	signer := types.LatestSignerForChainID(chainContext.Config().ChainID)
	nonce := state.GetNonce(msg.From)
	expectedTx := types.NewTransaction(nonce, *msg.To, msg.Value.ToBig(), msg.GasLimit, msg.GasPrice.ToBig(), msg.Data)
	expectedHash := signer.Hash(expectedTx)
	if systemTxs == nil || len(*systemTxs) == 0 || (*systemTxs)[0] == nil {
		return fmt.Errorf("%w: supposed to get an actual transaction, but got none", errSystemTxMismatch)
	}

	actualTx := (*systemTxs)[0]
	if !bytes.Equal(signer.Hash(actualTx).Bytes(), expectedHash.Bytes()) {
		expectedJson, _ := expectedTx.MarshalJSON()
		actualJson, _ := actualTx.MarshalJSON()
		log.Error("system tx mismatch", "expected", string(expectedJson), "actual", string(actualJson))
		return fmt.Errorf("%w: expected tx hash %v, get %v, nonce %d, to %s, value %s, gas %d, gasPrice %s, data %s",
			errSystemTxMismatch,
			expectedHash.String(),
			actualTx.Hash().String(),
			expectedTx.Nonce(),
			expectedTx.To().String(),
			expectedTx.Value().String(),
			expectedTx.Gas(),
			expectedTx.GasPrice().String(),
			hexutil.Bytes(expectedTx.Data()).String(),
		)
	}
	// move to next
	*systemTxs = (*systemTxs)[1:]

	return e.applySystemTransaction(msg, actualTx, state, header, chainContext, header.Coinbase, txs, receipts, usedGas, tracer)
}

// ##CROSS: consensus system contract
// systemCallGasCap returns the per-call gas cap that the chain reader opts into, or 0 when it carries none.
func systemCallGasCap(cc core.ChainContext) uint64 {
	ctx, ok := cc.(*chainContext)
	if !ok {
		return 0
	}
	capper, ok := ctx.Chain.(interface{ SystemCallGasCap() uint64 })
	if !ok {
		return 0
	}
	return capper.SystemCallGasCap()
}

// ##

func (e *Engine) applySystemTransaction(
	msg *core.Message,
	tx *types.Transaction,
	state vm.StateDB,
	header *types.Header,
	chainContext core.ChainContext,
	author common.Address,
	txs *[]*types.Transaction,
	receipts *[]*types.Receipt,
	usedGas *uint64,
	tracer *tracing.Hooks,
) error {
	// ##CROSS: consensus system contract
	if gasCap := systemCallGasCap(chainContext); gasCap > 0 && msg.GasLimit > gasCap {
		msg.GasLimit = gasCap
	}
	// ##
	context := core.NewEVMBlockContext(header, chainContext, &author)
	evm := vm.NewEVM(context, state, chainContext.Config(), vm.Config{Tracer: tracer})

	receipt, err := executeSystemTransaction(evm, msg, tx, header, len(*txs), usedGas)
	if err != nil {
		return err
	}
	*txs = append(*txs, tx)
	*receipts = append(*receipts, receipt)
	return nil
}

// ApplySystemTransaction re-applies a system transaction on the given EVM using consensus execution semantics.
// It is intended for historical state reconstruction and tracing; callers must check IsSystemTransaction beforehand.
func (e *Engine) ApplySystemTransaction(evm *vm.EVM, header *types.Header, tx *types.Transaction, txIndex int) error {
	from, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
	if err != nil {
		return err
	}
	// The transaction was validated against the expected message at import time,
	// so the message can be reconstructed from the transaction fields directly.
	msg := &core.Message{
		From:     from,
		To:       tx.To(),
		GasLimit: tx.Gas(),
		GasPrice: uint256.MustFromBig(tx.GasPrice()),
		Value:    uint256.MustFromBig(tx.Value()),
		Data:     tx.Data(),
	}
	// Used gas of the block is not tracked during replay.
	// The receipt built for tracer hooks reports only the gas used by this call.
	var usedGas uint64
	_, err = executeSystemTransaction(evm, msg, tx, header, txIndex, &usedGas)
	return err
}

// executeSystemTransaction executes a system transaction message on the given EVM with consensus execution semantics.
// The gas used is added to usedGas and a receipt built from it is returned.
// This is the single execution path shared by block finalization and historical replay/tracing.
func executeSystemTransaction(evm *vm.EVM, msg *core.Message, tx *types.Transaction, header *types.Header, txIndex int, usedGas *uint64) (receipt *types.Receipt, err error) {
	state := evm.StateDB
	state.SetTxContext(tx.Hash(), txIndex, uint32(txIndex+1))
	evm.SetTxContext(core.NewEVMTxContext(msg))
	state.AddAddressToAccessList(*msg.To)

	if tracer := evm.Config.Tracer; tracer != nil {
		onSystemCallStart(tracer, evm.GetVMContext())
		if tracer.OnTxStart != nil {
			tracer.OnTxStart(evm.GetVMContext(), tx, msg.From)
		}
		if tracer.OnSystemCallEnd != nil {
			defer tracer.OnSystemCallEnd()
		}
		if tracer.OnTxEnd != nil {
			defer func() { tracer.OnTxEnd(receipt, err) }()
		}
	}

	nonce := state.GetNonce(msg.From)
	gasUsed, err := applySystemMessage(msg, evm, state, header)
	if err != nil {
		return nil, err
	}
	// Increment the nonce only after the system call succeeds.
	state.SetNonce(msg.From, nonce+1, tracing.NonceChangeEoACall)

	// Update the state with pending changes.
	var root []byte
	if evm.ChainConfig().IsByzantium(header.Number) {
		state.Finalise(evm.GetRules())
	} else {
		root = state.IntermediateRoot(evm.GetRules()).Bytes()
	}
	*usedGas += gasUsed

	if state.AccessEvents() != nil {
		state.AccessEvents().Merge(evm.AccessEvents)
	}

	receipt = types.NewReceipt(root, false, *usedGas)
	receipt.TxHash = tx.Hash()
	receipt.GasUsed = gasUsed
	receipt.Logs = state.GetLogs(tx.Hash(), header.Number.Uint64(), header.Hash(), header.Time)
	receipt.Bloom = types.CreateBloom(receipt)
	receipt.BlockHash = header.Hash()
	receipt.BlockNumber = header.Number
	receipt.TransactionIndex = uint(state.TxIndex())
	return receipt, nil
}

func applySystemMessage(msg *core.Message, evm *vm.EVM, state vm.StateDB, header *types.Header) (uint64, error) {
	// Apply the transaction to the current state (included in the env)
	if evm.ChainConfig().IsCancun(header.Number, header.Time) {
		rules := evm.ChainConfig().Rules(evm.Context.BlockNumber, evm.Context.Random != nil, evm.Context.Time)
		state.Prepare(rules, msg.From, evm.Context.Coinbase, msg.To, vm.ActivePrecompiles(rules), msg.AccessList)
	}

	gas := vm.NewGasBudget(msg.GasLimit, 0)
	ret, returnGas, err := evm.Call(
		msg.From,
		*msg.To,
		msg.Data,
		gas,
		msg.Value,
	)
	if err != nil {
		log.Error("Apply message failed",
			"err", err,
			"return", common.Bytes2Hex(ret),
			"from", msg.From,
			"to", *msg.To,
			"data", common.Bytes2Hex(msg.Data),
			"value", msg.Value.String(),
		)
	}

	return returnGas.Used(gas), err
}

// applyOptionalSystemTransaction applies a system tx which can be omitted if it would fail.
// From BreakpointBravo, it returns errOmittedSystemTx when the block lacks a call that would succeed.
func (e *Engine) applyOptionalSystemTransaction(
	msg *core.Message,
	state vm.StateDB,
	header *types.Header,
	chainContext core.ChainContext,
	txs *[]*types.Transaction,
	receipts *[]*types.Receipt,
	systemTxs *[]*types.Transaction,
	usedGas *uint64,
	tracer *tracing.Hooks,
) error {
	err := e.applyReceivedSystemTransaction(msg, state, header, chainContext, txs, receipts, systemTxs, usedGas, tracer)
	if errors.Is(err, errSystemTxMismatch) &&
		chainContext.Config().IsBreakpointBravo(header.Number, header.Time) &&
		checkSystemCallSucceeds(msg, state, header, chainContext) {
		return fmt.Errorf("%w: %w", errOmittedSystemTx, err)
	}
	return err
}

// checkSystemCallSucceeds reports whether msg runs without error on the current state, and then reverts every change.
// The EVM has no tracer, but a state wrapped with tracing hooks still reports the trial changes.
func checkSystemCallSucceeds(msg *core.Message, state vm.StateDB, header *types.Header, chainContext core.ChainContext) bool {
	snapshot := state.Snapshot()
	defer state.RevertToSnapshot(snapshot)

	context := core.NewEVMBlockContext(header, chainContext, &header.Coinbase)
	evm := vm.NewEVM(context, state, chainContext.Config(), vm.Config{})
	evm.SetTxContext(core.NewEVMTxContext(msg))
	_, err := applySystemMessage(msg, evm, state, header)
	return err == nil
}

func newSystemMessage(from, toAddress common.Address, data []byte, value *big.Int) *core.Message {
	if value == nil {
		value = big.NewInt(0)
	}
	return &core.Message{
		From:     from,
		GasLimit: math.MaxUint64 / 2,
		GasPrice: new(uint256.Int),
		Value:    uint256.MustFromBig(value),
		To:       &toAddress,
		Data:     data,
	}
}

func onSystemCallStart(tracer *tracing.Hooks, ctx *tracing.VMContext) {
	if tracer.OnSystemCallStartV2 != nil {
		tracer.OnSystemCallStartV2(ctx)
	} else if tracer.OnSystemCallStart != nil {
		tracer.OnSystemCallStart()
	}
}

// chain context
type chainContext struct {
	Chain  consensus.ChainHeaderReader
	engine consensus.Engine
}

func (c chainContext) Engine() consensus.Engine {
	return c.engine
}

func (c chainContext) GetHeader(hash common.Hash, number uint64) *types.Header {
	return c.Chain.GetHeader(hash, number)
}

func (c chainContext) Config() *params.ChainConfig {
	return c.Chain.Config()
}

// ##
