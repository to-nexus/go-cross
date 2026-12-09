package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidator_Authorize(t *testing.T) {
	const operator = "0x1111111111111111111111111111111111111111"
	dir := t.TempDir()
	nodeKey := filepath.Join(dir, "nodekey")
	missing := filepath.Join(dir, "missing")
	invalid := filepath.Join(dir, "invalid")
	require.NoError(t, os.WriteFile(nodeKey, []byte(fmt.Sprintf("%064x\n", 1)), 0600))
	require.NoError(t, os.WriteFile(invalid, []byte("invalid"), 0600))
	t.Setenv("GETH_NODEKEY", "")
	require.NoError(t, os.Unsetenv("GETH_NODEKEY"))

	// StakeHub.getValidatorAuthorizationDigest(operator, validator) at 0x1002 on chain 31337.
	digest := common.HexToHash("0x51ecc798ada3cf5ff895e8be00bf95a826f6cad093a8b23a5087405b29d50958")
	validator := common.HexToAddress("0x7e5f4552091a69125d5dfcb7b8c2659029395bdf")
	t.Run("labeled output by default", func(t *testing.T) {
		geth := runGeth(t, "validator", "authorize", "--nodekey", nodeKey, "--chain-id", "31337", operator)
		output := geth.Output()
		geth.WaitExit()
		require.Zero(t, geth.ExitStatus(), geth.StderrText())
		header := fmt.Sprintf("Chain ID: 31337\nStakeHub: %s\nOperator: %s\nValidator: %s\n", common.HexToAddress("0x1002"), operator, validator)
		assert.Regexp(t, "^"+header+"Authorization: 0x[0-9a-f]{130}\n$", string(output))
	})
	for _, tc := range []struct {
		name, operator, chainArg string
		chainID                  uint64
		matchesDigest            bool
	}{
		{"matching approval", operator, "31337", 31337, true},
		{"hex chain ID", operator, "0x7a69", 31337, true},
		{"other operator", "0x2222222222222222222222222222222222222222", "31337", 31337, false},
		{"other chain", operator, "31338", 31338, false},
		{"default network", operator, "", 612055, false},
		{"mainnet", operator, "cross", 612055, false},
		{"testnet", operator, "zonezero", 612044, false},
		{"crossdev3", operator, "crossdev3", 612088, false},
		{"crossdev", operator, "crossdev", 612066, false},
		{"maximum chain ID", operator, "18446744073709551615", math.MaxUint64, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"validator", "authorize", "--json", "--nodekey", nodeKey}
			if tc.chainArg != "" {
				args = append(args, "--chain-id", tc.chainArg)
			}
			geth := runGeth(t, append(args, tc.operator)...)
			output := geth.Output()
			geth.WaitExit()
			require.Zero(t, geth.ExitStatus(), geth.StderrText())
			var result validatorAuthorization
			require.NoError(t, json.Unmarshal(output, &result))
			assert.Equal(t, tc.chainID, result.ChainID)
			assert.Equal(t, common.HexToAddress("0x1002"), result.StakeHub)
			assert.Equal(t, common.HexToAddress(tc.operator), result.Operator)
			assert.Equal(t, validator, result.Validator)
			sig := result.Authorization
			require.Len(t, sig, crypto.SignatureLength)
			require.Contains(t, []byte{27, 28}, sig[crypto.RecoveryIDOffset])
			sig[crypto.RecoveryIDOffset] -= 27
			recovered, err := crypto.SigToPub(digest[:], sig)
			require.NoError(t, err)
			assert.Equal(t, tc.matchesDigest, crypto.PubkeyToAddress(*recovered) == validator)
		})
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"no key argument", []string{"--chain-id", "1", operator}, "--nodekey"},
		{"missing key file", []string{"--nodekey", missing, "--chain-id", "1", operator}, "load validator node key"},
		{"invalid key file", []string{"--nodekey", invalid, "--chain-id", "1", operator}, "load validator node key"},
		{"zero chain", []string{"--nodekey", nodeKey, "--chain-id", "0", operator}, "--chain-id"},
		{"invalid chain", []string{"--nodekey", nodeKey, "--chain-id", "xyz", operator}, "--chain-id"},
		{"oversized chain", []string{"--nodekey", nodeKey, "--chain-id", "18446744073709551616", operator}, "--chain-id"},
		{"invalid operator", []string{"--nodekey", nodeKey, "--chain-id", "1", "0x12"}, "operator address"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			geth := runGeth(t, append([]string{"validator", "authorize"}, tc.args...)...)
			geth.ExpectExit()
			assert.NotZero(t, geth.ExitStatus())
			assert.Contains(t, geth.StderrText(), tc.want)
		})
	}
	t.Run("global key cannot replace missing local key", func(t *testing.T) {
		t.Setenv("GETH_NODEKEY", nodeKey)
		geth := runGeth(t, "validator", "authorize", "--nodekey", missing, "--chain-id", "1", operator)
		geth.ExpectExit()
		assert.NotZero(t, geth.ExitStatus())
		assert.Contains(t, geth.StderrText(), "conflicting node keys")
	})
	assert.NoFileExists(t, missing)
}
