package contract_e2e

import (
	"strings"
	"testing"

	indexercommon "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/httpclient"
	"github.com/stretchr/testify/require"
)

func TestFakeL1IndexerReadPublicKey(t *testing.T) {
	const pub = "025fb789035bc2f0c74384503401222e53f72eefdebf0886517ff26ac7985f52ad"
	server := startFakeL1Indexer(t, pub, nil)
	client := httpclient.NewIndexerClient("http", strings.TrimPrefix(server.URL, "http://"), "testnet")
	got, err := client.GetIndexerPubkey("child")
	require.NoError(t, err)
	require.Equal(t, pub, got)
}

func TestFakeL1IndexerParentIdentities(t *testing.T) {
	utxos := map[string]*indexercommon.AssetsInUtxo{
		"shared:0": {OutPoint: "shared:0", Value: 1234},
	}
	for _, parent := range []string{"bootstrap", "core-first", "core-second"} {
		t.Run(parent, func(t *testing.T) {
			server := startFakeL1Indexer(t, parent, utxos)
			client := httpclient.NewIndexerClient("http", strings.TrimPrefix(server.URL, "http://"), "testnet")
			// Both children read their configured server's identity without registering.
			for _, child := range []string{"miner-first", "miner-second"} {
				got, err := client.GetIndexerPubkey(child)
				require.NoError(t, err)
				require.Equal(t, parent, got)
				output, err := client.GetTxUtxoAssets("shared:0")
				require.NoError(t, err)
				require.Equal(t, utxos["shared:0"], output)
			}
		})
	}
}

func TestFakeL1IndexerOnlyConfirmedOrdinaryFundingGetsNonzeroTxIndex(t *testing.T) {
	const first = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const second = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	ordinary := map[string]*indexercommon.AssetsInUtxo{
		first + ":0":  {OutPoint: first + ":0", Value: 17},
		first + ":12": {OutPoint: first + ":12", Value: 29},
		second + ":0": {OutPoint: second + ":0", Value: 53},
	}
	t.Run("confirmed ordinary funding", func(t *testing.T) {
		server := startFakeL1IndexerWithOrdinaryFunding(t, "bootstrap", ordinary)
		client := httpclient.NewIndexerClient("http", strings.TrimPrefix(server.URL, "http://"), "testnet")
		for outpoint, expectedID := range map[string]uint64{
			first + ":0":  indexercommon.ToUtxoId(100, 1, 0),
			first + ":12": indexercommon.ToUtxoId(100, 1, 12),
			second + ":0": indexercommon.ToUtxoId(100, 2, 0),
		} {
			got, err := client.GetTxUtxoAssets(outpoint)
			require.NoError(t, err)
			expected := *ordinary[outpoint]
			require.Zero(t, expected.UtxoId, "do not mutate fixture inputs")
			expected.UtxoId = expectedID
			require.Equal(t, &expected, got)
		}
	})
	t.Run("explicit unknown and coinbase positions", func(t *testing.T) {
		other := map[string]*indexercommon.AssetsInUtxo{
			first + ":0":  {OutPoint: first + ":0", Value: 17},
			first + ":12": {OutPoint: first + ":12", UtxoId: ^uint64(0), Value: 29},
			second + ":0": {OutPoint: second + ":0", UtxoId: indexercommon.ToUtxoId(100, 0, 0), Value: 53},
		}
		server := startFakeL1Indexer(t, "bootstrap", other)
		client := httpclient.NewIndexerClient("http", strings.TrimPrefix(server.URL, "http://"), "testnet")
		for outpoint, expected := range other {
			got, err := client.GetTxUtxoAssets(outpoint)
			require.NoError(t, err)
			require.Equal(t, expected, got)
		}
	})
}
