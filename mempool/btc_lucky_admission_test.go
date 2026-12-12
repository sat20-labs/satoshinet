package mempool

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	btcscript "github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	idx "github.com/sat20-labs/indexer/common"
	idxwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/satoshinet/anchortx"
	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcec/ecdsa"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/btcutil/hdkeychain"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/stretchr/testify/require"
	"github.com/tyler-smith/go-bip39"
)

func TestMempoolLuckyEvidenceDoesNotHoldAdmissionLock(t *testing.T) {
	old := idx.ENABLE_TESTING
	idx.ENABLE_TESTING = true
	t.Cleanup(func() { idx.ENABLE_TESTING = old })
	params := chaincfg.TestNetParams
	params.POSV2Height = 2
	coreSeed := bip39.NewSeed("uniform bulb body vital later special era tourist build chief devote annual", "")
	master, err := hdkeychain.NewMaster(coreSeed, &params)
	require.NoError(t, err)
	for _, child := range []uint32{hdkeychain.HardenedKeyStart + 86, hdkeychain.HardenedKeyStart, hdkeychain.HardenedKeyStart, 0, 0} {
		master, err = master.Derive(child)
		require.NoError(t, err)
	}
	core, err := master.ECPrivKey()
	require.NoError(t, err)
	corePub := core.PubKey().SerializeCompressed()
	require.Equal(t, idx.GetCoreNodePubKey(), hex.EncodeToString(corePub))
	bootstrap := anchortx.GetBootstrapPubKey()
	witness, publicScript, err := anchortx.GetP2WSHscript(corePub, bootstrap)
	require.NoError(t, err)
	recipientAddress, err := common.PubKeyBytesToP2TRAddress(bootstrap, &params)
	require.NoError(t, err)
	recipient, err := common.BTCLuckyPaymentScript(recipientAddress, &params)
	require.NoError(t, err)
	meta := common.BTCLuckyMetadata{Version: common.BTCLuckyVersion, BlockHeight: 123, BlockHash: chainhash.Hash{2}}
	marker, err := meta.Script()
	require.NoError(t, err)
	const amount = int64(21001)
	script, err := btcscript.NewScriptBuilder().AddInt64(int64(meta.BlockHeight)).AddData([]byte("satoshinet")).
		AddData(make([]byte, 8)).AddData(recipient).Script()
	require.NoError(t, err)
	source := btcwire.NewMsgTx(btcwire.TxVersion)
	source.AddTxIn(&btcwire.TxIn{PreviousOutPoint: btcwire.OutPoint{Index: ^uint32(0)}, SignatureScript: script, Sequence: ^uint32(0)})
	source.AddTxOut(btcwire.NewTxOut(amount, publicScript))
	var raw bytes.Buffer
	require.NoError(t, source.Serialize(&raw))
	funding := source.TxID() + ":0"
	note, err := common.NullDataScript(common.CONTENT_TYPE_ASCENDING, []byte("::-0-0-1"))
	require.NoError(t, err)
	unsigned, err := common.StandardAnchorScriptWithSig(funding, witness, amount, nil, nil)
	require.NoError(t, err)
	anchor := wire.NewMsgTx(wire.TxVersion)
	anchor.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Index: wire.AnchorTxOutIndex}, Sequence: wire.AnchorTxOutIndex, SignatureScript: unsigned})
	anchor.TxOut, err = common.BTCLuckyPayoutOutputs(amount, recipient, corePub, bootstrap, &params)
	require.NoError(t, err)
	anchor.AddTxOut(wire.NewTxOut(0, nil, note))
	anchor.AddTxOut(wire.NewTxOut(0, nil, marker))
	invoice, err := common.AnchorInvoice(anchor, true)
	require.NoError(t, err)
	anchor.TxIn[0].SignatureScript, err = common.StandardAnchorScriptWithSig(funding, witness, amount, nil,
		ecdsa.Sign(core, chainhash.HashB(invoice)).Serialize())
	require.NoError(t, err)

	for _, mode := range []string{"normal admission", "reinsert after disconnect", "dry run", "activation changes after evidence"} {
		t.Run(mode, func(t *testing.T) {
			pool, outputs, err := newPoolHarness(&params)
			require.NoError(t, err)
			var alreadyAnchored atomic.Bool
			pool.txPool.cfg.FetchAnchorTx = func(point string) (*blockchain.AnchorTxInfo, error) {
				if point == funding && alreadyAnchored.Load() {
					return &blockchain.AnchorTxInfo{}, nil
				}
				return nil, nil
			}
			entered, release := make(chan struct{}, 1), make(chan struct{})
			var unblock sync.Once
			defer unblock.Do(func() { close(release) })
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body any
				switch r.URL.Path {
				case "/testnet/btc/lucky/info":
					body = map[string]any{"code": 0, "data": map[string]any{"service": map[string]any{"btcNetwork": "testnet4", "coinbaseMaturity": 100}}}
				case "/testnet/v3/utxo/info/" + funding:
					body = idxwire.TxOutputRespV3{Data: &idx.AssetsInUtxo{OutPoint: funding, Value: amount,
						PkScript: publicScript, UtxoId: idx.ToUtxoId(int(meta.BlockHeight), 0, 0)}}
				case "/testnet/v3/bitcoin/tx/evidence/batch":
					entered <- struct{}{}
					<-release
					body = idxwire.BitcoinTxEvidenceResp{Data: []*idxwire.BitcoinTxEvidence{{
						BitcoinTxStatus: idxwire.BitcoinTxStatus{TxID: source.TxID(), Exists: true, Confirmed: true,
							BlockHeight: int64(meta.BlockHeight), BlockHash: meta.BlockHash.String(), Confirmations: 100},
						RawTx: hex.EncodeToString(raw.Bytes()),
					}}}
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if err := json.NewEncoder(w).Encode(body); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(server.Close)
			require.True(t, anchortx.StartAnchorManager(&anchortx.AnchorConfig{ChainParams: &params, IndexerScheme: "http",
				IndexerHost: strings.TrimPrefix(server.URL, "http://"), IndexerProxy: "testnet"}))
			t.Cleanup(anchortx.Stop)
			select {
			case <-anchortx.StartBTCLuckyMaturityLookup():
			case <-time.After(5 * time.Second):
				t.Fatal("maturity startup did not complete")
			}
			admitted := make(chan error, 1)
			go func() {
				tx := btcutil.NewTx(anchor.Copy())
				var err error
				switch mode {
				case "normal admission", "activation changes after evidence":
					_, err = pool.txPool.ProcessTransaction(tx, false, false, 0)
				case "reinsert after disconnect":
					_, _, err = pool.txPool.MaybeAcceptTransaction(tx, false, false)
				case "dry run":
					_, err = pool.txPool.CheckMempoolAcceptance(tx)
				}
				admitted <- err
			}()
			select {
			case <-entered:
			case err := <-admitted:
				t.Fatalf("Lucky admission finished before reading confirmed evidence: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("admission did not reach confirmed BTC evidence")
			}
			ordinary, err := pool.CreateSignedTx(outputs, 1, 1000, false)
			require.NoError(t, err)
			progress := make(chan error, 1)
			go func() {
				_, err := pool.txPool.ProcessTransaction(ordinary, false, false, 0)
				progress <- err
			}()
			select {
			case err := <-progress:
				require.NoError(t, err, "ordinary writable admission must finish while Lucky evidence is blocked")
			case <-time.After(5 * time.Second):
				t.Fatal("Lucky evidence blocked unrelated ordinary mempool admission")
			}
			if mode == "dry run" {
				alreadyAnchored.Store(true)
			}
			if mode == "activation changes after evidence" {
				pool.chain.SetHeight(params.POSV2Height - 2)
			}
			unblock.Do(func() { close(release) })
			select {
			case err := <-admitted:
				switch mode {
				case "dry run":
					require.ErrorContains(t, err, "anchored already", "locked admission rechecks funding after evidence completes")
					require.Equal(t, 1, pool.txPool.Count())
				case "activation changes after evidence":
					require.ErrorContains(t, err, "admission context changed; retry", "locked admission rechecks activation after evidence completes")
					require.Equal(t, 1, pool.txPool.Count())
				default:
					require.NoError(t, err)
					require.Equal(t, 2, pool.txPool.Count())
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Lucky admission did not finish after releasing evidence")
			}
		})
	}
}
