package main

import (
	"testing"

	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/chaincfg"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/stretchr/testify/require"
)

func TestBTCLuckyMinerUsesOnlyItsReceivingAddress(t *testing.T) {
	original := cfg
	t.Cleanup(func() { cfg = original })
	cfg = &config{
		BTCLuckyMining:     true,
		BTCLuckyMiningJobs: "1",
		MiningPubKey:       "not-a-Lucky-identity",
	}
	_, err := resolveBTCLuckyMinerConfig(&chaincfg.TestNetParams)
	require.ErrorContains(t, err, "requires btcluckyrewardaddr")

	key, _ := btcec.PrivKeyFromBytes([]byte{49})
	pubkey := key.PubKey().SerializeCompressed()
	cfg.BTCLuckyRewardAddr, err = sindexer.PubKeyBytesToP2TRAddress(pubkey, &chaincfg.MainNetParams)
	require.NoError(t, err)
	_, err = resolveBTCLuckyMinerConfig(&chaincfg.TestNetParams)
	require.ErrorContains(t, err, "invalid BTC lucky SatoshiNet receiving address")

	cfg.MiningPubKey = ""
	cfg.BTCLuckyRewardAddr, err = sindexer.PubKeyBytesToP2TRAddress(pubkey, &chaincfg.TestNetParams)
	require.NoError(t, err)
	want, err := sindexer.BTCLuckyPaymentScript(cfg.BTCLuckyRewardAddr, &chaincfg.TestNetParams)
	require.NoError(t, err)
	got, err := resolveBTCLuckyMinerConfig(&chaincfg.TestNetParams)
	require.NoError(t, err)
	require.True(t, got.Enabled)
	require.Equal(t, "testnet4", got.Network)
	require.Equal(t, cfg.BTCLuckyRewardAddr, got.RewardAddr)
	require.Equal(t, cfg.BTCLuckyRewardAddr, got.MinerID)
	require.Equal(t, want, got.RewardScript)
}
