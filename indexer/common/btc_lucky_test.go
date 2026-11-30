package common

import (
	"encoding/binary"
	"testing"

	btcwire "github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/stretchr/testify/require"
)

func TestBTCLuckyCoinbaseRewardRequiresExpectedPublicChannel(t *testing.T) {
	payment := append([]byte{txscript.OP_0, txscript.OP_DATA_20}, make([]byte, 20)...)
	publicChannel := append([]byte{txscript.OP_0, txscript.OP_DATA_32, 1}, make([]byte, 31)...)
	otherPublicChannel := append([]byte{txscript.OP_0, txscript.OP_DATA_32, 2}, make([]byte, 31)...)
	const value = int64(900)
	coinbase := btcwire.NewMsgTx(1)
	sig, err := txscript.NewScriptBuilder().AddInt64(1).AddData([]byte("satoshinet")).AddData(make([]byte, 8)).AddData(payment).Script()
	require.NoError(t, err)
	coinbase.AddTxIn(&btcwire.TxIn{PreviousOutPoint: btcwire.OutPoint{Index: ^uint32(0)}, SignatureScript: sig})
	coinbase.AddTxOut(btcwire.NewTxOut(value, publicChannel))

	script, amount, err := BTCLuckyCoinbaseReward(coinbase, publicChannel)
	require.NoError(t, err)
	require.Equal(t, payment, script)
	require.Equal(t, value, amount)
	script, amount, err = BTCLuckyCoinbaseReward(coinbase, otherPublicChannel)
	require.ErrorContains(t, err, "expected public channel")
	require.Nil(t, script)
	require.Zero(t, amount)
}

func TestBTCLuckyPayoutRoundingOrderAndMerging(t *testing.T) {
	params := &chaincfg.TestNetParams
	key := func(i byte) []byte {
		priv, _ := btcec.PrivKeyFromBytes([]byte{i})
		return priv.PubKey().SerializeCompressed()
	}
	payment := func(pub []byte) []byte {
		address, err := PubKeyBytesToP2TRAddress(pub, params)
		require.NoError(t, err)
		script, err := BTCLuckyPaymentScript(address, params)
		require.NoError(t, err)
		return script
	}
	core, bootstrap := key(51), key(52)
	minerScript, coreScript, bootstrapScript := payment(key(53)), payment(core), payment(bootstrap)
	for _, tc := range []struct {
		name    string
		miner   []byte
		amount  int64
		amounts []int64
		scripts [][]byte
	}{
		{"distinct", minerScript, 2003, []int64{1703, 200, 100}, [][]byte{minerScript, coreScript, bootstrapScript}},
		{"miner is Core", coreScript, 2003, []int64{1903, 100}, [][]byte{coreScript, bootstrapScript}},
		{"miner is Bootstrap", bootstrapScript, 2003, []int64{1803, 200}, [][]byte{bootstrapScript, coreScript}},
		{"service fees round to zero", minerScript, 9, []int64{9}, [][]byte{minerScript}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outputs, err := BTCLuckyPayoutOutputs(tc.amount, tc.miner, core, bootstrap, params)
			require.NoError(t, err)
			require.Len(t, outputs, len(tc.amounts))
			var total int64
			for i, out := range outputs {
				require.Equal(t, tc.amounts[i], out.Value)
				require.Equal(t, tc.scripts[i], out.PkScript)
				require.Empty(t, out.Assets)
				total += out.Value
			}
			require.Equal(t, tc.amount, total)
		})
	}
}

func TestBTCLuckyMetadataCanonicalEncoding(t *testing.T) {
	m := BTCLuckyMetadata{Version: 1, BlockHeight: 0x01020304, BlockHash: chainhash.Hash{1, 2, 3}}
	script, err := m.Script()
	require.NoError(t, err)
	kind, payload, err := ReadDataFromNullDataScript(script)
	require.NoError(t, err)
	require.EqualValues(t, CONTENT_TYPE_BTC_LUCKY, kind)
	require.Len(t, payload, 37)
	require.EqualValues(t, 0x01020304, binary.LittleEndian.Uint32(payload[1:5]))
	require.Equal(t, m.BlockHash[:], payload[5:])
	parsed, err := BTCLuckyMetadataFromOutputs([]*wire.TxOut{wire.NewTxOut(0, nil, script)})
	require.NoError(t, err)
	require.Equal(t, &m, parsed)
	for _, mode := range []string{"version", "height", "hash", "short", "trailing", "nonminimal", "value", "assets", "duplicate", "missing-push"} {
		t.Run(mode, func(t *testing.T) {
			data := append([]byte(nil), payload...)
			switch mode {
			case "version":
				data[0] = 2
			case "height":
				clear(data[1:5])
			case "hash":
				clear(data[5:])
			case "short":
				data = data[:36]
			}
			bad, err := NullDataScript(CONTENT_TYPE_BTC_LUCKY, data)
			require.NoError(t, err)
			if mode == "trailing" {
				bad = append(bad, txscript.OP_0)
			}
			if mode == "nonminimal" {
				bad = append(append([]byte(nil), bad[:3]...), append([]byte{txscript.OP_PUSHDATA1, 37}, data...)...)
			}
			if mode == "missing-push" {
				bad = bad[:3]
			}
			out := wire.NewTxOut(0, nil, bad)
			if mode == "value" {
				out.Value = 1
			}
			if mode == "assets" {
				out.Assets = wire.TxAssets{{}}
			}
			outputs := []*wire.TxOut{out}
			if mode == "duplicate" {
				outputs = append(outputs, out)
			}
			_, err = BTCLuckyMetadataFromOutputs(outputs)
			require.Error(t, err)
		})
	}
	ordinary, err := BTCLuckyMetadataFromOutputs([]*wire.TxOut{wire.NewTxOut(10, nil, []byte{txscript.OP_TRUE})})
	require.NoError(t, err)
	require.Nil(t, ordinary)
}
