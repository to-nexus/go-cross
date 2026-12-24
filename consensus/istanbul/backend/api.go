// Copyright 2017 The go-ethereum Authors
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

package backend

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/istanbul"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
)

// maxStatusBlocks is the largest block range that Status accepts (one day of 1s blocks).
const maxStatusBlocks = 86400 // ##CROSS: istanbul status limit

// API is a user facing RPC API to dump Istanbul state
type API struct {
	chain   consensus.ChainHeaderReader
	backend *Backend
}

// BlockSigners is contains who created and who signed a particular block, denoted by its number and hash
type BlockSigners struct {
	Number     uint64
	Hash       common.Hash
	Author     common.Address
	Committers []common.Address
}

type Status struct {
	SigningStatus map[common.Address]int `json:"sealerActivity"`
	NumBlocks     uint64                 `json:"numBlocks"`
}

// NodeAddress returns the public address that is used to sign block headers before Breakpoint hardfork.
func (api *API) NodeAddress() common.Address {
	return api.backend.Address()
}

// SignerAddress returns the BLS public key that is used to sign block headers after Breakpoint hardfork.
func (api *API) SignerAddress() types.BLSPublicKey {
	return api.backend.SignerAddress()
}

// GetSignersFromBlock returns the signers and minter for a given block number, or the
// latest block available if none is specified
func (api *API) GetSignersFromBlock(number *rpc.BlockNumber) (*BlockSigners, error) {
	// Retrieve the requested block number (or current if none requested)
	var header *types.Header
	if number == nil || *number == rpc.LatestBlockNumber {
		header = api.chain.CurrentHeader()
	} else {
		header = api.chain.GetHeaderByNumber(uint64(number.Int64()))
	}

	if header == nil {
		return nil, istanbul.ErrUnknownBlock
	}

	return api.signers(header)
}

// GetSignersFromBlockByHash returns the signers and minter for a given block hash
func (api *API) GetSignersFromBlockByHash(hash common.Hash) (*BlockSigners, error) {
	header := api.chain.GetHeaderByHash(hash)
	if header == nil {
		return nil, istanbul.ErrUnknownBlock
	}

	return api.signers(header)
}

func (api *API) signers(header *types.Header) (*BlockSigners, error) {
	author, err := api.backend.Author(header)
	if err != nil {
		return nil, err
	}

	committers, err := api.backend.Signers(api.chain, header)
	if err != nil {
		return nil, err
	}

	return &BlockSigners{
		Number:     header.Number.Uint64(),
		Hash:       header.Hash(),
		Author:     author,
		Committers: committers,
	}, nil
}

// GetSnapshot retrieves the state snapshot at a given block.
func (api *API) GetSnapshot(number *rpc.BlockNumber) (*Snapshot, error) {
	// Retrieve the requested block number (or current if none requested)
	var header *types.Header
	if number == nil || *number == rpc.LatestBlockNumber {
		header = api.chain.CurrentHeader()
	} else {
		header = api.chain.GetHeaderByNumber(uint64(number.Int64()))
	}
	// Ensure we have an actually valid block and return its snapshot
	if header == nil {
		return nil, istanbul.ErrUnknownBlock
	}
	return api.backend.snapshot(api.chain, header.Number.Uint64(), header.Hash(), nil)
}

// GetSnapshotAtHash retrieves the state snapshot at a given block.
func (api *API) GetSnapshotAtHash(hash common.Hash) (*Snapshot, error) {
	header := api.chain.GetHeaderByHash(hash)
	if header == nil {
		return nil, istanbul.ErrUnknownBlock
	}
	return api.backend.snapshot(api.chain, header.Number.Uint64(), header.Hash(), nil)
}

// GetValidators retrieves the list of authorized validators at the specified block.
func (api *API) GetValidators(number *rpc.BlockNumber) ([]common.Address, error) {
	// Retrieve the requested block number (or current if none requested)
	var header *types.Header
	if number == nil || *number == rpc.LatestBlockNumber {
		header = api.chain.CurrentHeader()
	} else {
		header = api.chain.GetHeaderByNumber(uint64(number.Int64()))
	}
	// Ensure we have an actually valid block and return the validators from its snapshot
	if header == nil {
		return nil, istanbul.ErrUnknownBlock
	}
	snap, err := api.backend.snapshot(api.chain, header.Number.Uint64(), header.Hash(), nil)
	if err != nil {
		return nil, err
	}
	return snap.validators(), nil
}

// GetValidatorsAtHash retrieves the state snapshot at a given block.
func (api *API) GetValidatorsAtHash(hash common.Hash) ([]common.Address, error) {
	header := api.chain.GetHeaderByHash(hash)
	if header == nil {
		return nil, istanbul.ErrUnknownBlock
	}
	snap, err := api.backend.snapshot(api.chain, header.Number.Uint64(), header.Hash(), nil)
	if err != nil {
		return nil, err
	}
	return snap.validators(), nil
}

// Candidates returns the current candidates the node tries to uphold and vote on.
func (api *API) Candidates() map[common.Address]bool {
	api.backend.candidatesLock.RLock()
	defer api.backend.candidatesLock.RUnlock()

	proposals := make(map[common.Address]bool)
	for address, auth := range api.backend.candidates {
		proposals[address] = auth
	}
	return proposals
}

// Propose injects a new authorization candidate that the validator will attempt to
// push through.
func (api *API) Propose(address common.Address, auth bool) {
	api.backend.candidatesLock.Lock()
	defer api.backend.candidatesLock.Unlock()

	api.backend.candidates[address] = auth
}

// Discard drops a currently running candidate, stopping the validator from casting
// further votes (either for or against).
func (api *API) Discard(address common.Address) {
	api.backend.candidatesLock.Lock()
	defer api.backend.candidatesLock.Unlock()

	delete(api.backend.candidates, address)
}

// Status counts the blocks authored by each validator in the given range, or in the last 64 blocks if no range is given.
func (api *API) Status(ctx context.Context, startBlockNum *rpc.BlockNumber, endBlockNum *rpc.BlockNumber) (*Status, error) {
	var (
		numBlocks   uint64
		header      = api.chain.CurrentHeader()
		start       uint64
		end         uint64
		blockNumber rpc.BlockNumber
	)
	if startBlockNum != nil && endBlockNum == nil {
		return nil, errors.New("pass the end block number")
	}
	if startBlockNum == nil && endBlockNum != nil {
		return nil, errors.New("pass the start block number")
	}

	if startBlockNum == nil && endBlockNum == nil {
		numBlocks = uint64(64)
		header = api.chain.CurrentHeader()
		end = header.Number.Uint64()
		start = end - numBlocks
		blockNumber = rpc.BlockNumber(header.Number.Int64())
	} else {
		end = uint64(*endBlockNum)
		start = uint64(*startBlockNum)
		if start > end {
			return nil, errors.New("start block number should be less than end block number")
		}
		// ##CROSS: istanbul status limit
		if end-start > maxStatusBlocks {
			return nil, fmt.Errorf("range too large: max %d blocks", maxStatusBlocks)
		}
		// ##

		if end > api.chain.CurrentHeader().Number.Uint64() {
			return nil, errors.New("end block number should be less than or equal to current block height")
		}

		numBlocks = end - start
		blockNumber = rpc.BlockNumber(end)
	}

	signers, err := api.GetValidators(&blockNumber)

	if err != nil {
		return nil, err
	}

	if numBlocks >= end {
		start = 1
		if end > start {
			numBlocks = end - start
		} else {
			numBlocks = 0
		}
	}
	signStatus := make(map[common.Address]int)
	for _, s := range signers {
		signStatus[s] = 0
	}
	// ##CROSS: istanbul status limit
	for n := start; n < end; n++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		header := api.chain.GetHeaderByNumber(n)
		if header == nil {
			return nil, istanbul.ErrUnknownBlock
		}
		author, err := api.backend.Author(header)
		if err != nil {
			return nil, err
		}
		signStatus[author]++
	}
	// ##
	return &Status{
		SigningStatus: signStatus,
		NumBlocks:     numBlocks,
	}, nil
}

func (api *API) IsValidator(blockNum *rpc.BlockNumber) (bool, error) {
	var blockNumber rpc.BlockNumber
	if blockNum != nil {
		blockNumber = *blockNum
	} else {
		header := api.chain.CurrentHeader()
		blockNumber = rpc.BlockNumber(header.Number.Int64())
	}
	s, _ := api.GetValidators(&blockNumber)

	for _, v := range s {
		if v == api.backend.address {
			return true, nil
		}
	}
	return false, nil
}

type IstanbulConfig struct {
	RequestTimeout           uint64           `json:"requestTimeout"`
	BlockPeriod              uint64           `json:"blockPeriod"`
	EmptyBlockPeriod         uint64           `json:"emptyBlockPeriod"`
	ProposerPolicy           uint64           `json:"proposerPolicy"`
	Epoch                    uint64           `json:"epoch"`
	AllowedFutureBlockTime   uint64           `json:"allowedFutureBlockTime"`
	Validators               []common.Address `json:"validators"`
	MaxRequestTimeout        uint64           `json:"maxRequestTimeout"`
	GasLimit                 uint64           `json:"gasLimit"`
	ElasticityMultiplier     uint64           `json:"elasticityMultiplier"`
	BaseFeeChangeDenominator uint64           `json:"baseFeeChangeDenominator"`
	MaxBaseFee               *big.Int         `json:"maxBaseFee"`
	MinBaseFee               *big.Int         `json:"minBaseFee"`
	// ##CROSS: istanbul posa
	CouncilPeriod        uint64   `json:"councilPeriod"`
	ValidatorEpochLength uint64   `json:"validatorEpochLength"`
	RewardStartBlock     *big.Int `json:"rewardStartBlock"`
	// ##
}

func (api *API) GetConfig(number *rpc.BlockNumber) (*IstanbulConfig, error) {
	var header *types.Header
	if number == nil || *number == rpc.LatestBlockNumber {
		header = api.chain.CurrentHeader()
	} else {
		header = api.chain.GetHeaderByNumber(uint64(number.Int64()))
	}

	if header == nil {
		return nil, istanbul.ErrUnknownBlock
	}

	istConfig := api.backend.config.GetConfig(header.Number)

	ret := &IstanbulConfig{
		RequestTimeout:         istConfig.RequestTimeout,
		BlockPeriod:            istConfig.BlockPeriod,
		EmptyBlockPeriod:       istConfig.EmptyBlockPeriod,
		Epoch:                  istConfig.Epoch,
		AllowedFutureBlockTime: istConfig.AllowedFutureBlockTime,
		MaxRequestTimeout:      istConfig.MaxRequestTimeoutSeconds,
		// ##CROSS: istanbul posa
		CouncilPeriod:        istConfig.CouncilPeriod,
		ValidatorEpochLength: istConfig.ValidatorEpochLength,
		// ##
	}
	if istConfig.ProposerPolicy != nil {
		ret.ProposerPolicy = uint64(istConfig.ProposerPolicy.Id)
	}
	ret.Validators, _ = api.backend.ValidatorsAt(api.chain, header)

	chainConfig := api.chain.Config()

	if gasLimit := chainConfig.GetGasLimit(header.Number); gasLimit != nil {
		ret.GasLimit = *gasLimit
	} else {
		ret.GasLimit = header.GasLimit
	}
	ret.ElasticityMultiplier = chainConfig.GetElasticityMultiplier(header.Number)
	ret.BaseFeeChangeDenominator = chainConfig.GetBaseFeeChangeDenominator(header.Number)
	ret.MaxBaseFee = chainConfig.GetMaxBaseFee(header.Number)
	ret.MinBaseFee = chainConfig.GetMinBaseFee(header.Number)
	// ##CROSS: istanbul posa
	if chainConfig.IsIstanbulConsensus() && chainConfig.Istanbul.PoSA != nil {
		ret.RewardStartBlock = chainConfig.Istanbul.PoSA.RewardStartBlock
	}
	// ##

	return ret, nil
}
