// Copyright 2025 The go-ethereum Authors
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

package contracts

import (
	"fmt"
	"math/big"
	"reflect"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/contracts/breakpoint"
	"github.com/ethereum/go-ethereum/contracts/breakpoint/zonezero"
	"github.com/ethereum/go-ethereum/contracts/predeploy"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/params/forks"
)

// ##CROSS: contract upgrade

type (
	UpgradeConfig struct {
		Name              string
		Commit            string
		ContractAddr      common.Address
		Code              any  // string or []byte
		DeployOnEmptyCode bool // Set nonce 1 on first deployment even if the address was prefunded.
		Storage           map[common.Hash]common.Hash
		Init              func(*params.ChainConfig, *types.Header) ([]byte, error)
	}
	Upgrade struct {
		UpgradeName string
		Configs     []*UpgradeConfig
	}

	ContractInitData struct {
		To   common.Address
		Data []byte
	}
)

var (
	// fork -> chainID -> upgrade; chainID = 0 for default
	upgrades = make(map[forks.Fork]map[uint64]*Upgrade)
)

func init() {
	upgrades[forks.Prague] = make(map[uint64]*Upgrade)
	upgrades[forks.Prague][0] = &Upgrade{
		UpgradeName: forks.Prague.String(),
		Configs: []*UpgradeConfig{
			{
				Name:         "HistoryStorage",
				ContractAddr: params.HistoryStorageAddress,
				Code:         params.HistoryStorageCode,
			},
		},
	}
	// ##CROSS: fork breakpoint
	const posaCommit = "5cbc608bd77ef186120308ec8219a016197efba2"
	crossEx := &UpgradeConfig{
		Name:         "CrossEx",
		Commit:       "4220afc0d36775ff52177f501dd1c165444d7f4c",
		ContractAddr: CrossExAddr,
		Code:         breakpoint.CrossExCode,
	}
	stakeHubProxy := func(commit string, deployOnEmptyCode bool) *UpgradeConfig {
		return &UpgradeConfig{
			Name:              "StakeHubProxy",
			Commit:            commit,
			ContractAddr:      StakeHubAddr,
			Code:              predeploy.ERC1967ProxyCode,
			DeployOnEmptyCode: deployOnEmptyCode,
			Storage: map[common.Hash]common.Hash{
				ProxyImplSlot: common.BytesToHash(StakeHubImplAddr.Bytes()),
			},
			Init: func(config *params.ChainConfig, header *types.Header) ([]byte, error) {
				// PoSA configuration must be set in the Istanbul config
				if !isPoSAConfigured(config) {
					return nil, fmt.Errorf("PoSA configuration is not set")
				}

				pool := config.Istanbul.PoSA.DelegationPool
				admin := config.Istanbul.PoSA.Admin
				if pool == (common.Address{}) || admin == (common.Address{}) {
					return nil, fmt.Errorf("delegation pool or PoSA admin is not set")
				}

				var (
					operators  []common.Address
					validators []common.Address
					signers    [][]byte // ##CROSS: bls seal
					ids        []string
				)
				for _, validator := range config.Istanbul.PoSA.Validators {
					operators = append(operators, validator.Operator)
					validators = append(validators, validator.Validator)
					ids = append(ids, validator.ID)
					signers = append(signers, validator.Signer) // ##CROSS: bls seal
				}
				return breakpoint.NewStakeHub().PackInitialize(pool, admin, operators, validators, signers, ids), nil
			},
		}
	}
	rewardHubProxy := func(commit string, deployOnEmptyCode bool) *UpgradeConfig {
		return &UpgradeConfig{
			Name:              "RewardHubProxy",
			Commit:            commit,
			ContractAddr:      RewardHubAddr,
			Code:              predeploy.ERC1967ProxyCode,
			DeployOnEmptyCode: deployOnEmptyCode,
			Storage: map[common.Hash]common.Hash{
				ProxyImplSlot: common.BytesToHash(RewardHubImplAddr.Bytes()),
			},
			Init: func(config *params.ChainConfig, header *types.Header) ([]byte, error) {
				// PoSA configuration must be set in the Istanbul config
				if !isPoSAConfigured(config) {
					return nil, fmt.Errorf("PoSA configuration is not set")
				}

				pool := config.Istanbul.PoSA.DelegationPool
				admin := config.Istanbul.PoSA.Admin
				if pool == (common.Address{}) || admin == (common.Address{}) {
					return nil, fmt.Errorf("delegation pool or PoSA admin is not set")
				}
				startBlock := config.Istanbul.PoSA.RewardStartBlock
				if startBlock == nil {
					return nil, fmt.Errorf("reward start block is not set")
				}
				return breakpoint.NewRewardHub().PackInitialize(pool, admin, startBlock), nil
			},
		}
	}

	upgrades[forks.Breakpoint] = make(map[uint64]*Upgrade)
	upgrades[forks.Breakpoint][0] = &Upgrade{
		UpgradeName: forks.Breakpoint.String(),
		Configs: []*UpgradeConfig{
			crossEx,
			{
				Name:         "ValidatorSetImpl",
				Commit:       posaCommit,
				ContractAddr: ValidatorSetImplAddr,
				Code:         breakpoint.ValidatorSetMetaData.BinRuntime,
				Storage: map[common.Hash]common.Hash{
					InitializableSlot: InitializersDisabled,
				},
			},
			{
				Name:         "ValidatorSetProxy",
				Commit:       posaCommit,
				ContractAddr: ValidatorSetAddr,
				Code:         predeploy.ERC1967ProxyCode,
				Storage: map[common.Hash]common.Hash{
					ProxyImplSlot: common.BytesToHash(ValidatorSetImplAddr.Bytes()),
				},
				Init: func(config *params.ChainConfig, header *types.Header) ([]byte, error) {
					// PoSA configuration must be set in the Istanbul config
					if config.Istanbul == nil || config.Istanbul.PoSA == nil {
						return nil, fmt.Errorf("PoSA configuration is not set")
					}

					admin := config.Istanbul.PoSA.Admin
					if admin == (common.Address{}) {
						return nil, fmt.Errorf("PoSA admin is not set")
					}

					validators, signers := validatorSetMembers(config.Istanbul.PoSA.Validators)
					return breakpoint.NewValidatorSet().PackInitialize(admin, validators, signers), nil
				},
			},
			{
				Name:         "StakeHubImpl",
				Commit:       posaCommit,
				ContractAddr: StakeHubImplAddr,
				Code:         breakpoint.StakeHubMetaData.BinRuntime,
				Storage: map[common.Hash]common.Hash{
					InitializableSlot: InitializersDisabled,
				},
			},
			stakeHubProxy(posaCommit, false),
			{
				Name:         "RewardHubImpl",
				Commit:       "373dfdd9ec4b53f7f3efc0516a7b7cfaa7cab0f6",
				ContractAddr: RewardHubImplAddr,
				Code:         breakpoint.RewardHubMetaData.BinRuntime,
				Storage: map[common.Hash]common.Hash{
					InitializableSlot: InitializersDisabled,
				},
			},
			rewardHubProxy("373dfdd9ec4b53f7f3efc0516a7b7cfaa7cab0f6", false),
			{
				Name:         "ValidatorSlashImpl",
				Commit:       posaCommit,
				ContractAddr: ValidatorSlashImplAddr,
				Code:         breakpoint.ValidatorSlashMetaData.BinRuntime,
				Storage: map[common.Hash]common.Hash{
					InitializableSlot: InitializersDisabled,
				},
			},
			{
				Name:         "ValidatorSlashProxy",
				Commit:       posaCommit,
				ContractAddr: ValidatorSlashAddr,
				Code:         predeploy.ERC1967ProxyCode,
				Storage: map[common.Hash]common.Hash{
					ProxyImplSlot: common.BytesToHash(ValidatorSlashImplAddr.Bytes()),
				},
				Init: func(config *params.ChainConfig, header *types.Header) ([]byte, error) {
					// PoSA configuration must be set in the Istanbul config
					if config.Istanbul == nil || config.Istanbul.PoSA == nil {
						return nil, fmt.Errorf("PoSA configuration is not set")
					}

					admin := config.Istanbul.PoSA.Admin
					if admin == (common.Address{}) {
						return nil, fmt.Errorf("PoSA admin is not set")
					}
					return breakpoint.NewValidatorSlash().PackInitialize(admin), nil
				},
			},
		},
	}

	// Contract patches for testnet
	// ZoneZero deployed ValidatorSet and ValidatorSlash directly until BreakpointAlpha.
	const zoneZeroCommit = "c6d634a6b498d3babd21992082b95c1714030241"
	upgrades[forks.Breakpoint][params.ZoneZeroChainConfig.ChainID.Uint64()] = &Upgrade{
		UpgradeName: forks.Breakpoint.String(),
		Configs: []*UpgradeConfig{
			crossEx,
			{
				Name:              "ValidatorSet",
				Commit:            zoneZeroCommit,
				ContractAddr:      ValidatorSetAddr,
				Code:              zonezero.ValidatorSetCode,
				DeployOnEmptyCode: true,
				Init: func(config *params.ChainConfig, _ *types.Header) ([]byte, error) {
					if !isPoSAConfigured(config) {
						return nil, fmt.Errorf("PoSA configuration is not set")
					}
					validators, signers := validatorSetMembers(config.Istanbul.PoSA.Validators)
					return breakpoint.NewValidatorSet().PackUpdateValidators(validators, signers), nil
				},
			},
			{
				Name:              "StakeHubImpl",
				Commit:            zoneZeroCommit,
				ContractAddr:      StakeHubImplAddr,
				Code:              zonezero.StakeHubCode,
				DeployOnEmptyCode: true,
				Storage:           map[common.Hash]common.Hash{InitializableSlot: InitializersDisabled},
			},
			stakeHubProxy(zoneZeroCommit, true),
			{
				Name:              "RewardHubImpl",
				Commit:            zoneZeroCommit,
				ContractAddr:      RewardHubImplAddr,
				Code:              zonezero.RewardHubCode,
				DeployOnEmptyCode: true,
				Storage:           map[common.Hash]common.Hash{InitializableSlot: InitializersDisabled},
			},
			rewardHubProxy(zoneZeroCommit, true),
			{
				Name:              "ValidatorSlash",
				Commit:            zoneZeroCommit,
				ContractAddr:      ValidatorSlashAddr,
				Code:              zonezero.ValidatorSlashCode,
				DeployOnEmptyCode: true,
				Init: func(*params.ChainConfig, *types.Header) ([]byte, error) {
					return common.FromHex("8129fc1c"), nil // initialize()
				},
			},
		},
	}

	upgrades[forks.BreakpointAlpha] = make(map[uint64]*Upgrade)
	upgrades[forks.BreakpointAlpha][params.ZoneZeroChainConfig.ChainID.Uint64()] = &Upgrade{
		UpgradeName: forks.BreakpointAlpha.String(),
		Configs: []*UpgradeConfig{
			{
				Name:         "ValidatorSetImpl",
				Commit:       posaCommit,
				ContractAddr: ValidatorSetImplAddr,
				Code:         breakpoint.ValidatorSetMetaData.BinRuntime,
				Storage: map[common.Hash]common.Hash{
					InitializableSlot: InitializersDisabled,
				},
			},
			{
				Name:         "ValidatorSetProxy",
				Commit:       posaCommit,
				ContractAddr: ValidatorSetAddr,
				Code:         predeploy.ERC1967ProxyCode,
				Storage: map[common.Hash]common.Hash{
					ProxyImplSlot: common.BytesToHash(ValidatorSetImplAddr.Bytes()),
					common.HexToHash("0x86f0e39a3c4d21deb4b9249c3b1ec8d10355c59608a22092a826f5aa57331300"): common.BytesToHash(params.ZoneZeroPoSAConfig.Admin.Bytes()),
				},
			},
			{
				Name:         "ValidatorSlashImpl",
				Commit:       posaCommit,
				ContractAddr: ValidatorSlashImplAddr,
				Code:         breakpoint.ValidatorSlashMetaData.BinRuntime,
				Storage: map[common.Hash]common.Hash{
					InitializableSlot: InitializersDisabled,
				},
			},
			{
				Name:         "ValidatorSlashProxy",
				Commit:       posaCommit,
				ContractAddr: ValidatorSlashAddr,
				Code:         predeploy.ERC1967ProxyCode,
				Storage: map[common.Hash]common.Hash{
					ProxyImplSlot:           common.BytesToHash(ValidatorSlashImplAddr.Bytes()),
					common.HexToHash("0x4"): common.BytesToHash(new(big.Int).SetUint64(4).Bytes()),
					common.HexToHash("0x5"): common.BytesToHash(new(big.Int).SetUint64(50).Bytes()),
					common.HexToHash("0x86f0e39a3c4d21deb4b9249c3b1ec8d10355c59608a22092a826f5aa57331300"): common.BytesToHash(params.ZoneZeroPoSAConfig.Admin.Bytes()),
				},
			},
		},
	}
	// ##
}

func validatorSetMembers(validators []params.PoSAValidator) ([]common.Address, [][]byte) {
	addresses := make([]common.Address, len(validators))
	signers := make([][]byte, len(validators))
	for i, validator := range validators {
		addresses[i] = validator.Validator
		signers[i] = types.BytesToBLSPublicKey(validator.Signer).Bytes()
	}
	return addresses, signers
}

func getUpgrade(fork forks.Fork, chainID uint64) *Upgrade {
	upgrade, ok := upgrades[fork][chainID]
	if !ok {
		upgrade = upgrades[fork][0]
	}
	return upgrade
}

// TryUpdateSystemContract checks if the block is exactly on the fork and upgrades the system contracts if it is.
func TryUpdateSystemContract(config *params.ChainConfig, header *types.Header, lastBlockTime uint64, statedb vm.StateDB, writeLog bool) (upgraded bool) {
	if config == nil || header == nil || statedb == nil || reflect.ValueOf(statedb).IsNil() {
		return
	}

	chainID := config.ChainID.Uint64()
	if config.IsOnPrague(header.Number, lastBlockTime, header.Time) {
		applySystemContractUpgrade(getUpgrade(forks.Prague, chainID), header, statedb, writeLog)
		upgraded = true
	}
	if config.IsOnBreakpoint(header.Number, lastBlockTime, header.Time) && isPoSAConfigured(config) {
		applySystemContractUpgrade(getUpgrade(forks.Breakpoint, chainID), header, statedb, writeLog)
		upgraded = true
	}
	if config.IsOnBreakpointAlpha(header.Number, lastBlockTime, header.Time) && isPoSAConfigured(config) {
		applySystemContractUpgrade(getUpgrade(forks.BreakpointAlpha, chainID), header, statedb, writeLog)
		upgraded = true
	}
	return
}

// InitSystemContract checks if the block is exactly on the fork and returns the initialization data for the system contracts if it is.
func InitSystemContract(config *params.ChainConfig, header *types.Header, lastBlockTime uint64) (initData []ContractInitData) {
	if config == nil || header == nil {
		return
	}

	chainID := config.ChainID.Uint64()
	if config.IsOnBreakpoint(header.Number, lastBlockTime, header.Time) && isPoSAConfigured(config) {
		initData = append(initData, getSystemContractInitialization(getUpgrade(forks.Breakpoint, chainID), config, header)...)
	}
	return
}

// ##CROSS: istanbul posa
// isPoSAConfigured reports whether the Istanbul PoSA config is present. When it is
// not, the Breakpoint PoSA system-contract upgrade is skipped and the chain runs in
// pre-PoSA mode.
func isPoSAConfigured(config *params.ChainConfig) bool {
	return config.Istanbul != nil && config.Istanbul.PoSA != nil
}

func applySystemContractUpgrade(upgrade *Upgrade, header *types.Header, statedb vm.StateDB, writeLog bool) {
	var logger log.Logger
	if writeLog {
		logger = log.Root()
	} else {
		logger = log.NewLogger(log.DiscardHandler())
	}

	if upgrade == nil {
		logger.Info("Empty upgrade config", "blockNumber", header.Number.Uint64())
		return
	}

	logger.Info("Upgrading built-in contracts", "name", upgrade.UpgradeName, "blockNumber", header.Number.Uint64())
	for _, cfg := range upgrade.Configs {
		prevCode := statedb.GetCode(cfg.ContractAddr)
		deploy := !statedb.Exist(cfg.ContractAddr)
		if cfg.DeployOnEmptyCode {
			deploy = len(prevCode) == 0
		}
		if deploy {
			logger.Info("Deploy contract", "name", cfg.Name, "address", cfg.ContractAddr.String(), "commit", cfg.Commit)
		} else {
			logger.Info("Upgrade contract", "name", cfg.Name, "address", cfg.ContractAddr.String(), "commit", cfg.Commit)
		}

		// write code
		newCode := parseCode(cfg)
		if len(newCode) > 0 {
			if len(prevCode) > 0 {
				logger.Warn("Overwriting existing code", "name", cfg.Name, "address", cfg.ContractAddr.String())
			}
			if deploy {
				// If it is the first deployment, set the nonce to 1
				statedb.SetNonce(cfg.ContractAddr, 1, tracing.NonceChangeNewContract)
			}
			statedb.SetCode(cfg.ContractAddr, newCode, tracing.CodeChangeSystemContractUpgrade)
		}

		// write storage
		if len(cfg.Storage) > 0 {
			for k, v := range cfg.Storage {
				logger.Info("Writing storage slot", "name", cfg.Name, "address", cfg.ContractAddr.String(), "slot", k.String(), "value", v.String())
				statedb.SetState(cfg.ContractAddr, k, v)
			}
		}
	}
}

func parseCode(cfg *UpgradeConfig) (code []byte) {
	switch v := cfg.Code.(type) {
	case string:
		code = common.FromHex(v)
	case []byte:
		code = v
	}
	return
}

func getSystemContractInitialization(upgrade *Upgrade, config *params.ChainConfig, header *types.Header) (initData []ContractInitData) {
	if upgrade == nil {
		return
	}
	for _, cfg := range upgrade.Configs {
		if cfg.Init != nil {
			data, err := cfg.Init(config, header)
			if err != nil {
				panic(fmt.Errorf("failed to get init data: %s", err.Error()))
			}
			initData = append(initData, ContractInitData{
				To:   cfg.ContractAddr,
				Data: data,
			})
		}
	}
	return
}
