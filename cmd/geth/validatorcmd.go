package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/cmd/utils"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/contracts"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	"github.com/urfave/cli/v2"
)

var validatorCommand = &cli.Command{
	Name:  "validator",
	Usage: "Manage validator authorizations",
	Subcommands: []*cli.Command{{
		Name:      "authorize",
		Usage:     "Sign a StakeHub authorization offline with the validator's existing node key",
		ArgsUsage: "<operator-address>",
		Before: func(ctx *cli.Context) error {
			// Global flag migration would otherwise replace the explicitly selected signing key.
			name := utils.NodeKeyFileFlag.Name
			parent := ctx.Lineage()[1]
			if ctx.IsSet(name) && parent.IsSet(name) && ctx.String(name) != parent.String(name) {
				return errors.New("conflicting node keys: check --nodekey and GETH_NODEKEY")
			}
			return nil
		},
		Action: authorizeValidator,
		Flags: []cli.Flag{
			utils.NodeKeyFileFlag,
			chainIDFlag,
			&cli.BoolFlag{Name: "json", Usage: "Print the validator authorization as JSON"},
		},
	}},
}

type validatorAuthorization struct {
	ChainID       uint64         `json:"chainId"`
	StakeHub      common.Address `json:"stakeHub"`
	Operator      common.Address `json:"operator"`
	Validator     common.Address `json:"validator"`
	Authorization hexutil.Bytes  `json:"authorization"`
}

func authorizeValidator(ctx *cli.Context) error {
	if ctx.NArg() != 1 || !common.IsHexAddress(ctx.Args().First()) {
		return errors.New("expected one operator address")
	}
	operator := common.HexToAddress(ctx.Args().First())
	if operator == (common.Address{}) {
		return errors.New("operator address must be nonzero")
	}
	chainID, err := getChainID(ctx)
	if err != nil {
		return err
	}
	path := ctx.String(utils.NodeKeyFileFlag.Name)
	if path == "" {
		return errors.New("--nodekey must specify an existing validator node key file")
	}
	key, err := crypto.LoadECDSA(path)
	if err != nil {
		return fmt.Errorf("load validator node key: %w", err)
	}
	validator := crypto.PubkeyToAddress(key.PublicKey)
	digest, _, err := apitypes.TypedDataAndHash(apitypes.TypedData{
		Types: apitypes.Types{
			"EIP712Domain": {
				{Name: "name", Type: "string"},
				{Name: "version", Type: "string"},
				{Name: "chainId", Type: "uint256"},
				{Name: "verifyingContract", Type: "address"},
			},
			"ValidatorAuthorization": {
				{Name: "operator", Type: "address"},
				{Name: "validator", Type: "address"},
			},
		},
		PrimaryType: "ValidatorAuthorization",
		Domain: apitypes.TypedDataDomain{
			Name:              "StakeHub",
			Version:           "1",
			ChainId:           (*math.HexOrDecimal256)(new(big.Int).SetUint64(chainID)),
			VerifyingContract: contracts.StakeHubAddr.Hex(),
		},
		Message: apitypes.TypedDataMessage{"operator": operator.Hex(), "validator": validator.Hex()},
	})
	if err != nil {
		return err
	}
	sig, err := crypto.Sign(digest, key)
	if err != nil {
		return err
	}
	sig[crypto.RecoveryIDOffset] += 27 // Solidity ecrecover expects v to be 27 or 28.
	result := validatorAuthorization{
		ChainID:       chainID,
		StakeHub:      contracts.StakeHubAddr,
		Operator:      operator,
		Validator:     validator,
		Authorization: sig,
	}
	if ctx.Bool("json") {
		return json.NewEncoder(ctx.App.Writer).Encode(result)
	}
	_, err = fmt.Fprintf(ctx.App.Writer, "Chain ID: %d\nStakeHub: %s\nOperator: %s\nValidator: %s\nAuthorization: %s\n",
		result.ChainID, result.StakeHub, result.Operator, result.Validator, result.Authorization)
	return err
}
