// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.

package core

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/contracts"
	"github.com/ethereum/go-ethereum/contracts/breakpoint"
	"github.com/ethereum/go-ethereum/contracts/latest"
	"github.com/ethereum/go-ethereum/contracts/predeploy"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	paramspredeploy "github.com/ethereum/go-ethereum/params/predeploy"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/holiman/uint256"
)

// ##CROSS: make genesis

const initialOperatorStake = 1_000_000

var (
	reserveGenesisABI = mustGenesisABI(`[
		{"type":"function","name":"initialize","inputs":[{"name":"owner","type":"address"},{"name":"account","type":"address"}]},
		{"type":"function","name":"addManager","inputs":[{"name":"manager","type":"address"}]}
	]`)
	poolGenesisABI = mustGenesisABI(`[
		{"type":"function","name":"initialize","inputs":[{"name":"owner","type":"address"},{"name":"router","type":"address"},{"name":"crossReserve","type":"address"},{"name":"protocolReserve","type":"address"},{"name":"startBlock","type":"uint256"}]},
		{"type":"function","name":"setPosaActivation","inputs":[{"name":"blockNumber","type":"uint256"}]}
	]`)
	stakeHubGenesisABI = mustGenesisABI(`[
		{"type":"function","name":"stakeFor","inputs":[{"name":"account","type":"address"}]}
	]`)
)

// makeBreakpointGenesis creates a Breakpoint genesis allocation with initialized contracts and state.
func makeBreakpointGenesis(genesis *Genesis) error {
	if err := prepareBreakpointConfig(genesis); err != nil {
		return err
	}
	if err := addBreakpointGenesisCode(genesis); err != nil {
		return err
	}
	statedb, err := makeBreakpointState(genesis.Alloc)
	if err != nil {
		return err
	}
	if err := initializeBreakpointState(genesis, statedb); err != nil {
		return err
	}
	alloc, err := dumpBreakpointState(statedb, genesis.Config)
	if err != nil {
		return err
	}
	genesis.Alloc = alloc
	return genesis.validateBreakpointAlloc()
}

// prepareBreakpointConfig checks the genesis config for Breakpoint requirements and sets default fork times and PoSA parameters.
func prepareBreakpointConfig(genesis *Genesis) error {
	if genesis == nil || genesis.Config == nil {
		return errors.New("genesis chain config is required")
	}

	// Check config.
	config := genesis.Config
	if config.ChainID == nil {
		return errors.New("genesis chain ID is required")
	}
	if !config.IsLondon(common.Big0) {
		return errors.New("requires London active at genesis")
	}
	if config.Istanbul == nil || config.Istanbul.PoSA == nil {
		return errors.New("requires Istanbul PoSA config")
	}

	// Check PoSA config.
	posa := config.Istanbul.PoSA
	if posa.Admin == (common.Address{}) {
		return errors.New("requires PoSA admin")
	}
	if posa.CouncilPeriod == 0 || posa.ValidatorEpochLength == 0 {
		return errors.New("requires PoSA council period and validator epoch length to be positive")
	}
	if len(posa.Validators) == 0 {
		return errors.New("requires at least one PoSA validator")
	}
	for i, validator := range posa.Validators {
		if validator.Operator == (common.Address{}) || validator.Validator == (common.Address{}) || validator.ID == "" {
			return fmt.Errorf("requires PoSA validator %d to be complete", i)
		}
		if len(validator.Signer) != types.BLSPublicKeyLength {
			return fmt.Errorf("validator %d signer has length %d, want %d", i, len(validator.Signer), types.BLSPublicKeyLength)
		}
	}

	// Set default fork times and PoSA parameters.
	zero := uint64(0)
	config.ShanghaiTime = &zero
	config.AdventureTime = &zero
	config.CancunTime = &zero
	config.PragueTime = &zero
	config.BreakpointTime = &zero
	if config.BreakpointAlphaTime != nil {
		config.BreakpointAlphaTime = &zero
	}
	config.BreakpointBravoTime = &zero
	config.OsakaTime = &zero
	posa.DelegationPool = contracts.DelegationPoolAddr
	posa.RewardStartBlock = big.NewInt(1)
	return config.CheckConfigForkOrder()
}

// addBreakpointGenesisCode adds the Breakpoint contracts to the genesis allocation.
func addBreakpointGenesisCode(genesis *Genesis) error {
	if genesis.Alloc == nil {
		genesis.Alloc = make(types.GenesisAlloc)
	}

	// Replacements: the Breakpoint CrossEx replaces the legacy one, keeping only its balance.
	if crossEx, ok := genesis.Alloc[contracts.CrossExAddr]; ok {
		genesis.Alloc[contracts.CrossExAddr] = types.Account{Balance: crossEx.Balance}
	}

	// List up the Breakpoint contracts to add.
	tmpl := types.GenesisAlloc{
		contracts.CrossExAddr:            {Balance: new(big.Int), Nonce: 1, Code: common.Hex2Bytes(breakpoint.CrossExCode)},
		params.BeaconRootsAddress:        {Balance: new(big.Int), Nonce: 1, Code: params.BeaconRootsCode},
		params.HistoryStorageAddress:     {Balance: new(big.Int), Nonce: 1, Code: params.HistoryStorageCode},
		params.WithdrawalQueueAddress:    {Balance: new(big.Int), Nonce: 1, Code: params.WithdrawalQueueCode},
		params.ConsolidationQueueAddress: {Balance: new(big.Int), Nonce: 1, Code: params.ConsolidationQueueCode},
	}
	maps.Insert(tmpl, maps.All(paramspredeploy.BreakpointGenesisAlloc()))

	// Add the Breakpoint contracts to the genesis allocation.
	for addr, account := range tmpl {
		if existing, ok := genesis.Alloc[addr]; ok {
			// If the existing account has non-zero nonce, code, or storage, consider it as a conflict.
			if existing.Nonce != 0 || len(existing.Code) != 0 || len(existing.Storage) != 0 {
				return fmt.Errorf("genesis allocation conflicts with Breakpoint contract at %s", addr)
			}
			// Preserve the existing balance if it is non-zero.
			if existing.Balance != nil {
				account.Balance = new(big.Int).Set(existing.Balance)
			}
		}
		genesis.Alloc[addr] = account
	}
	return nil
}

// makeBreakpointState creates a new state database initialized with the given genesis allocation.
func makeBreakpointState(alloc types.GenesisAlloc) (*state.StateDB, error) {
	db := rawdb.NewMemoryDatabase()
	tdb := triedb.NewDatabase(db, &triedb.Config{Preimages: true})
	statedb, err := state.New(types.EmptyRootHash, state.NewDatabase(tdb, nil))
	if err != nil {
		return nil, err
	}

	for addr, account := range alloc {
		balance := account.Balance
		if balance == nil {
			balance = new(big.Int)
		}
		statedb.SetBalance(addr, uint256.MustFromBig(balance), tracing.BalanceIncreaseGenesisBalance)
		statedb.SetNonce(addr, account.Nonce, tracing.NonceChangeGenesis)
		statedb.SetCode(addr, account.Code, tracing.CodeChangeGenesis)
		for key, value := range account.Storage {
			statedb.SetState(addr, key, value)
		}
	}
	return statedb, nil
}

// initializeBreakpointState runs the initialization calls for every Breakpoint contract.
func initializeBreakpointState(genesis *Genesis, statedb *state.StateDB) error {
	posa := genesis.Config.Istanbul.PoSA
	admin := posa.Admin
	one := big.NewInt(1)

	// Run the PoSA contract initialization calls.
	calls := []genesisCall{
		{admin, contracts.CrossReserveAddr, reserveGenesisABI, "initialize", nil, []any{admin, contracts.DelegationPoolAddr}},
		{admin, contracts.ProtocolReserveAddr, reserveGenesisABI, "initialize", nil, []any{admin, contracts.DelegationPoolAddr}},
		{admin, contracts.DelegationPoolAddr, poolGenesisABI, "initialize", nil, []any{admin, contracts.StakeHubAddr, contracts.CrossReserveAddr, contracts.ProtocolReserveAddr, one}},
		{admin, contracts.CrossReserveAddr, reserveGenesisABI, "addManager", nil, []any{admin}},
		{admin, contracts.ProtocolReserveAddr, reserveGenesisABI, "addManager", nil, []any{admin}},
		{admin, contracts.DelegationPoolAddr, poolGenesisABI, "setPosaActivation", nil, []any{one}},
	}
	for _, call := range calls {
		if err := runGenesisCall(genesis, statedb, call); err != nil {
			return err
		}
	}

	// Collect parameters from the PoSA validators.
	var (
		operators  = make([]common.Address, 0, len(posa.Validators))
		validators = make([]common.Address, 0, len(posa.Validators))
		signers    = make([][]byte, 0, len(posa.Validators))
		ids        = make([]string, 0, len(posa.Validators))
	)
	for _, validator := range posa.Validators {
		operators = append(operators, validator.Operator)
		validators = append(validators, validator.Validator)
		signers = append(signers, common.CopyBytes(validator.Signer))
		ids = append(ids, validator.ID)
	}

	// Run the Breakpoint system contract initialization calls.
	system := params.SystemAddress
	systemCalls := []struct {
		to   common.Address
		data []byte
	}{
		{contracts.ValidatorSetAddr, packValidatorSetInitialize(admin, posa.Validators)},
		{contracts.StakeHubAddr, latest.NewStakeHub().PackInitialize(contracts.DelegationPoolAddr, admin, operators, validators, signers, ids)},
		{contracts.RewardHubAddr, latest.NewRewardHub().PackInitialize(contracts.DelegationPoolAddr, admin, one)},
		{contracts.ValidatorSlashAddr, latest.NewValidatorSlash().PackInitialize(admin)},
	}
	for _, call := range systemCalls {
		if err := runPackedGenesisCall(genesis, statedb, system, call.to, nil, call.data); err != nil {
			return err
		}
	}

	// Stake the initial operator stake for each validator.
	stake := new(big.Int).Mul(big.NewInt(initialOperatorStake), big.NewInt(params.Ether))
	totalStake := new(big.Int).Mul(stake, new(big.Int).SetUint64(uint64(len(operators))))
	statedb.AddBalance(system, uint256.MustFromBig(totalStake), tracing.BalanceIncreaseGenesisBalance)
	for _, operator := range operators {
		call := genesisCall{system, contracts.StakeHubAddr, stakeHubGenesisABI, "stakeFor", stake, []any{operator}}
		if err := runGenesisCall(genesis, statedb, call); err != nil {
			return err
		}
	}
	return nil
}

func packValidatorSetInitialize(admin common.Address, validatorConfig []params.PoSAValidator) []byte {
	validators := make([]common.Address, 0, len(validatorConfig))
	signers := make([][]byte, 0, len(validatorConfig))
	for _, validator := range validatorConfig {
		validators = append(validators, validator.Validator)
		signers = append(signers, common.CopyBytes(validator.Signer))
	}
	return latest.NewValidatorSet().PackInitialize(admin, validators, signers)
}

type genesisCall struct {
	caller common.Address
	to     common.Address
	abi    abi.ABI
	method string
	value  *big.Int
	args   []any
}

func runGenesisCall(genesis *Genesis, statedb *state.StateDB, call genesisCall) error {
	data, err := call.abi.Pack(call.method, call.args...)
	if err != nil {
		return fmt.Errorf("pack %s: %w", call.method, err)
	}
	return runPackedGenesisCall(genesis, statedb, call.caller, call.to, call.value, data)
}

func runPackedGenesisCall(genesis *Genesis, statedb *state.StateDB, caller, to common.Address, value *big.Int, data []byte) error {
	if value == nil {
		value = new(big.Int)
	}
	baseFee := genesis.BaseFee
	if baseFee == nil {
		baseFee = new(big.Int)
	}
	random := common.Hash{}
	blockContext := vm.BlockContext{
		CanTransfer: CanTransfer,
		Transfer:    Transfer,
		GetHash:     func(uint64) common.Hash { return common.Hash{} },
		Coinbase:    params.SystemAddress,
		BlockNumber: new(big.Int),
		Time:        genesis.Timestamp,
		Difficulty:  new(big.Int),
		BaseFee:     baseFee,
		BlobBaseFee: big.NewInt(params.BlobTxMinBlobGasprice),
		GasLimit:    math.MaxUint64,
		Random:      &random,
	}
	evm := vm.NewEVM(blockContext, statedb, genesis.Config, vm.Config{})
	evm.SetTxContext(vm.TxContext{Origin: caller, GasPrice: new(uint256.Int)})
	rules := genesis.Config.Rules(common.Big0, true, genesis.Timestamp)
	statedb.Prepare(rules, caller, params.SystemAddress, &to, vm.ActivePrecompiles(rules), nil)
	// Since upstream 01fe1d716 the EVM skips the value transfer of calls from the system address,
	// so transfer the value here like the EVM did before. This keeps the generated genesis unchanged.
	amount := uint256.MustFromBig(value)
	if caller == params.SystemAddress {
		if !amount.IsZero() && !CanTransfer(statedb, caller, amount) {
			return fmt.Errorf("genesis call to %s failed: %w", to, vm.ErrInsufficientBalance)
		}
		Transfer(statedb, caller, to, amount, &rules)
	}
	ret, _, err := evm.Call(caller, to, data, vm.NewGasBudget(math.MaxUint64, 0), amount)
	if err != nil {
		if reason, unpackErr := abi.UnpackRevert(ret); unpackErr == nil {
			return fmt.Errorf("genesis call to %s reverted: %s", to, reason)
		}
		return fmt.Errorf("genesis call to %s failed: %w", to, err)
	}
	return nil
}

// dumpBreakpointState dumps the state of the given state database into a genesis allocation.
func dumpBreakpointState(statedb *state.StateDB, config *params.ChainConfig) (types.GenesisAlloc, error) {
	root, err := statedb.Commit(params.Rules{IsEIP158: config.IsEIP158(common.Big0)}, 0)
	if err != nil {
		return nil, err
	}
	statedb, err = state.New(root, statedb.Database())
	if err != nil {
		return nil, err
	}
	alloc := make(genesisAllocDump)
	statedb.DumpToCollector(alloc, &state.DumpConfig{OnlyWithAddresses: true})
	return types.GenesisAlloc(alloc), nil
}

type genesisAllocDump types.GenesisAlloc

func (genesisAllocDump) OnRoot(common.Hash) {}

func (alloc genesisAllocDump) OnAccount(addr *common.Address, account state.DumpAccount) {
	if addr == nil {
		return
	}
	balance, _ := new(big.Int).SetString(account.Balance, 0)
	storage := make(map[common.Hash]common.Hash, len(account.Storage))
	for key, value := range account.Storage {
		storage[key] = common.HexToHash(value)
	}
	alloc[*addr] = types.Account{Balance: balance, Nonce: account.Nonce, Code: account.Code, Storage: storage}
}

func mustGenesisABI(input string) abi.ABI {
	parsed, err := abi.JSON(strings.NewReader(input))
	if err != nil {
		panic(err)
	}
	return parsed
}

var (
	bridgeGenesisABI = mustGenesisABI(`[
		{"type":"function","name":"initialize","inputs":[{"name":"owner","type":"address"},{"name":"dev","type":"address"},{"name":"threshold","type":"uint8"}]}
	]`)
)

// GenesisContracts selects the contracts that MakeGenesis adds to a custom genesis.
type GenesisContracts struct {
	Breakpoint       bool // Breakpoint system contracts, active from genesis
	Bridge           bool // CrossBridge proxy and implementation
	Multicall        bool // Multicall3
	SingletonFactory bool // deterministic deployment proxies

	BridgeOwner     common.Address // bridge admin; the PoSA admin if zero
	BridgeDev       common.Address // bridge reward wallet; BridgeOwner if zero
	BridgeThreshold uint8          // required bridge validator signatures; 1 if zero
}

// MakeGenesis adds CrossEx and the selected contracts to a custom genesis, and initializes them.
// Accounts that already hold a balance keep it.
func MakeGenesis(genesis *Genesis, opts GenesisContracts) error {
	if genesis == nil || genesis.Config == nil {
		return errors.New("genesis chain config is required")
	}
	// Fill missing blob settings without changing a shared input schedule.
	schedule := params.BlobScheduleConfig{}
	if genesis.Config.BlobScheduleConfig != nil {
		schedule = *genesis.Config.BlobScheduleConfig
	}
	if schedule.Cancun == nil {
		schedule.Cancun = params.DefaultBlobSchedule.Cancun
	}
	if schedule.Prague == nil {
		schedule.Prague = params.DefaultBlobSchedule.Prague
	}
	genesis.Config.BlobScheduleConfig = &schedule

	// Copy the map, so a shared allocation such as a built-in genesis stays unchanged.
	genesis.Alloc = maps.Clone(genesis.Alloc)
	if genesis.Alloc == nil {
		genesis.Alloc = make(types.GenesisAlloc)
	}
	if opts.Breakpoint {
		if err := makeBreakpointGenesis(genesis); err != nil {
			return err
		}
	}

	// balance keeps the existing balance. Genesis JSON requires a balance on every account.
	balance := func(addr common.Address) *big.Int {
		if existing := genesis.Alloc[addr].Balance; existing != nil {
			return new(big.Int).Set(existing)
		}
		return new(big.Int)
	}

	// CrossEx is always added. The Breakpoint fork replaces its code, so pick the code active at genesis.
	crossEx := types.Account{Balance: balance(contracts.CrossExAddr), Nonce: 1, Code: common.Hex2Bytes(predeploy.CrossExCode)}
	if genesis.Config.IsBreakpoint(common.Big0, genesis.Timestamp) {
		crossEx.Code = common.Hex2Bytes(breakpoint.CrossExCode)
	}
	genesis.Alloc[contracts.CrossExAddr] = crossEx

	extra := make(types.GenesisAlloc)
	if opts.Bridge {
		extra[contracts.BridgeAddr] = types.Account{
			Nonce: 1,
			Code:  common.Hex2Bytes(predeploy.CrossBridgeCode),
			Storage: map[common.Hash]common.Hash{
				contracts.ProxyImplSlot: common.BytesToHash(contracts.BridgeImplAddr.Bytes()),
			},
		}
		// Genesis code never runs a constructor, so disable the implementation initializer here.
		extra[contracts.BridgeImplAddr] = types.Account{
			Nonce:   1,
			Code:    common.Hex2Bytes(predeploy.CrossBridgeImplCode),
			Storage: map[common.Hash]common.Hash{contracts.InitializableSlot: contracts.InitializersDisabled},
		}
	}
	if opts.Multicall {
		extra[contracts.Multicall3Addr] = types.Account{Nonce: 1, Code: common.Hex2Bytes(predeploy.Multicall3Code)}
	}
	if opts.SingletonFactory {
		extra[contracts.SingletonFactoryAddr] = types.Account{Nonce: 1, Code: common.Hex2Bytes(predeploy.SingletonFactoryCode)}
		extra[contracts.SingletonFactory2Addr] = types.Account{Nonce: 1, Code: common.Hex2Bytes(predeploy.SingletonFactoryCode)}
	}
	if genesis.Config.IsPrague(common.Big0, genesis.Timestamp) && len(genesis.Alloc[params.HistoryStorageAddress].Code) == 0 {
		extra[params.HistoryStorageAddress] = types.Account{Nonce: 1, Code: params.HistoryStorageCode}
	}
	for addr, account := range extra {
		existing, ok := genesis.Alloc[addr]
		if ok && (existing.Nonce != 0 || len(existing.Code) != 0 || len(existing.Storage) != 0) {
			return fmt.Errorf("genesis allocation conflicts with contract at %s", addr)
		}
		account.Balance = balance(addr)
		genesis.Alloc[addr] = account
	}

	if opts.Bridge {
		if err := initializeGenesisBridge(genesis, opts); err != nil {
			return err
		}
	}
	return genesis.validateBreakpointAlloc()
}

// initializeGenesisBridge runs the CrossBridge initializer, so no one else can take the bridge after genesis.
func initializeGenesisBridge(genesis *Genesis, opts GenesisContracts) error {
	owner := opts.BridgeOwner
	if owner == (common.Address{}) && genesis.Config.Istanbul != nil && genesis.Config.Istanbul.PoSA != nil {
		owner = genesis.Config.Istanbul.PoSA.Admin
	}
	if owner == (common.Address{}) {
		return errors.New("bridge owner is required without a PoSA admin")
	}
	dev := opts.BridgeDev
	if dev == (common.Address{}) {
		dev = owner
	}
	threshold := opts.BridgeThreshold
	if threshold == 0 {
		threshold = 1
	}

	statedb, err := makeBreakpointState(genesis.Alloc)
	if err != nil {
		return err
	}
	call := genesisCall{owner, contracts.BridgeAddr, bridgeGenesisABI, "initialize", nil, []any{owner, dev, threshold}}
	if err := runGenesisCall(genesis, statedb, call); err != nil {
		return err
	}
	if statedb.GetState(contracts.BridgeAddr, contracts.InitializableSlot) == (common.Hash{}) {
		return errors.New("bridge is still uninitialized after its initializer ran")
	}
	alloc, err := dumpBreakpointState(statedb, genesis.Config)
	if err != nil {
		return err
	}
	genesis.Alloc = alloc
	return nil
}

// ##
