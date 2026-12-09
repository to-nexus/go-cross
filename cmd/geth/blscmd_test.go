package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/blskeystore"
	"github.com/ethereum/go-ethereum/accounts/keystore"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/bls"
	"github.com/stretchr/testify/require"
)

func TestBLS_GenerateProof(t *testing.T) {
	dir := t.TempDir()
	passwordFile := filepath.Join(dir, "password")
	require.NoError(t, os.WriteFile(passwordFile, []byte("test"), 0600))
	key, err := bls.RandKey()
	require.NoError(t, err)
	_, _, err = blskeystore.StoreKey(dir, key, "test", keystore.LightScryptN, keystore.LightScryptP)
	require.NoError(t, err)

	operator := common.HexToAddress("0xabcd")
	publicKey := key.PublicKey().Marshal()
	prefix := hexutil.Encode(publicKey[:4])
	digest := crypto.Keccak256(operator.Bytes(), publicKey, common.LeftPadBytes([]byte{1}, 32))
	proof := key.Sign(digest).Marshal()

	t.Run("labeled output", func(t *testing.T) {
		geth := runGeth(t, "bls", "generate-proof", "--bls.keystore", dir, "--password", passwordFile, "--chain-id", "1", operator.Hex(), prefix)
		output := geth.Output()
		geth.WaitExit()
		require.Zero(t, geth.ExitStatus(), geth.StderrText())
		want := fmt.Sprintf("Chain ID: 1\nOperator: %s\nBLS public key: 0x%x\nProof: 0x%x\n", operator, publicKey, proof)
		require.Equal(t, want, string(output))
	})
	t.Run("JSON with password prompt", func(t *testing.T) {
		geth := runGeth(t, "bls", "pop", "--json", "--bls.keystore", dir, "--chain-id", "1", operator.Hex(), prefix)
		geth.InputLine("test")
		output := geth.Output()
		geth.WaitExit()
		require.Zero(t, geth.ExitStatus(), geth.StderrText())
		require.Contains(t, geth.StderrText(), "Password for BLS key")
		want := fmt.Sprintf(`{"chainId":1,"operator":"%#x","publicKey":"0x%x","proof":"0x%x"}`, operator, publicKey, proof)
		require.JSONEq(t, want, string(output))
	})
}
