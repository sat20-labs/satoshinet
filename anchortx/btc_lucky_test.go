package anchortx

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	btcscript "github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/btcec/ecdsa"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	common "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/stretchr/testify/require"
)

func TestBTCLuckyPublicSettlementLiveAndReplay(t *testing.T) {
	core, _ := btcec.PrivKeyFromBytes([]byte{41})
	peer, _ := btcec.PrivKeyFromBytes([]byte{42})
	miner, _ := btcec.PrivKeyFromBytes([]byte{43})
	coreKey := core.PubKey().SerializeCompressed()
	bootstrap := GetBootstrapPubKey()
	publicWitness, publicScript, err := GetP2WSHscript(coreKey, bootstrap)
	require.NoError(t, err)
	privateWitness, privateScript, err := GetP2WSHscript(coreKey, peer.PubKey().SerializeCompressed())
	require.NoError(t, err)
	address, err := common.PubKeyBytesToP2TRAddress(miner.PubKey().SerializeCompressed(), &chaincfg.TestNetParams)
	require.NoError(t, err)
	minerScript, err := common.BTCLuckyPaymentScript(address, &chaincfg.TestNetParams)
	require.NoError(t, err)
	meta := common.BTCLuckyMetadata{Version: common.BTCLuckyVersion, BlockHeight: 123, BlockHash: chainhash.Hash{2}}
	marker, err := meta.Script()
	require.NoError(t, err)
	ascending, err := common.NullDataScript(common.CONTENT_TYPE_ASCENDING, []byte("::-0-0-1"))
	require.NoError(t, err)

	const fullValue = int64(2003)
	coinbase := func(tag string, fundingScript []byte) *btcwire.MsgTx {
		var script *btcscript.ScriptBuilder
		script = btcscript.NewScriptBuilder().AddInt64(int64(meta.BlockHeight)).AddData([]byte(tag))
		if tag == "satoshinet" {
			script.AddData(make([]byte, 8)).AddData(minerScript)
		}
		sig, err := script.Script()
		require.NoError(t, err)
		tx := btcwire.NewMsgTx(btcwire.TxVersion)
		tx.AddTxIn(&btcwire.TxIn{PreviousOutPoint: btcwire.OutPoint{Index: ^uint32(0)}, SignatureScript: sig, Sequence: ^uint32(0)})
		tx.AddTxOut(btcwire.NewTxOut(fullValue, fundingScript))
		return tx
	}
	lucky, plain, private := coinbase("satoshinet", publicScript), coinbase("ordinary", publicScript), coinbase("ordinary", privateScript)
	indexed := btcwire.NewMsgTx(btcwire.TxVersion)
	indexed.AddTxIn(&btcwire.TxIn{PreviousOutPoint: btcwire.OutPoint{Hash: [32]byte{77}}})
	indexed.AddTxOut(btcwire.NewTxOut(fullValue, publicScript))
	type evidenceCall struct {
		raw, tx, maturity, utxo int
	}
	var calls evidenceCall
	var mu sync.Mutex
	confirmations, sourceHash, spent := int64(100), meta.BlockHash.String(), false
	sourceHeight := int64(meta.BlockHeight)
	fundingID := indexer.ToUtxoId(int(meta.BlockHeight), 0, 0)
	fundingValue, fundingScript := fullValue, publicScript
	encodeRaw := func(tx *btcwire.MsgTx) string {
		var raw bytes.Buffer
		if err := tx.Serialize(&raw); err != nil {
			t.Error(err)
		}
		return hex.EncodeToString(raw.Bytes())
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		send := func(body any) { assertJSON(t, w, body) }
		switch r.URL.Path {
		case "/testnet/v3/bitcoin/rawtx/batch":
			calls.raw++
			var request indexerwire.BitcoinTxIDsReq
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.TxIDs) != 1 {
				t.Error("invalid raw transaction request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			for _, tx := range []*btcwire.MsgTx{lucky, plain} {
				if tx.TxID() != request.TxIDs[0] {
					continue
				}
				send(indexerwire.BitcoinRawTxResp{Data: []*indexerwire.BitcoinRawTx{{TxID: tx.TxID(), RawTx: encodeRaw(tx)}}})
				return
			}
		case "/testnet/v3/bitcoin/tx/evidence/batch":
			calls.tx++
			var request indexerwire.BitcoinTxIDsReq
			if err := json.NewDecoder(r.Body).Decode(&request); r.Method != http.MethodPost || err != nil || len(request.TxIDs) != 1 || request.TxIDs[0] != lucky.TxID() {
				t.Error("invalid confirmed BTC evidence request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			send(indexerwire.BitcoinTxEvidenceResp{Data: []*indexerwire.BitcoinTxEvidence{{
				BitcoinTxStatus: indexerwire.BitcoinTxStatus{TxID: lucky.TxID(), Exists: true, Confirmed: confirmations > 0,
					Confirmations: confirmations, BlockHeight: sourceHeight, BlockHash: sourceHash},
				RawTx: encodeRaw(lucky),
			}}})
			return
		case "/testnet/btc/lucky/info":
			calls.maturity++
			send(map[string]any{"code": 0, "data": map[string]any{"service": map[string]any{"coinbaseMaturity": 100, "btcNetwork": "testnet4"}}})
			return
		}
		for _, tx := range []*btcwire.MsgTx{lucky, plain, private, indexed} {
			point := tx.TxID() + ":0"
			if r.URL.Path == "/testnet/v3/utxo/info/"+point {
				calls.utxo++
				if spent && tx == lucky {
					send(indexerwire.TxOutputRespV3{BaseResp: indexerwire.BaseResp{Code: -1, Msg: "utxo is spent"}})
					return
				}
				data := &indexer.AssetsInUtxo{
					OutPoint: point, Value: fullValue, PkScript: tx.TxOut[0].PkScript,
				}
				switch tx {
				case lucky:
					data.UtxoId = fundingID
					data.Value, data.PkScript = fundingValue, fundingScript
					// Native sats still settle when the BTC output happens to
					// carry rare sats or other metadata in the asset indexer.
					data.Assets = []*indexer.DisplayAsset{{AssetName: indexer.AssetName{Protocol: "exotic", Type: "f", Ticker: "rare"}, Amount: "1"}}
				case indexed:
					data.UtxoId = indexer.ToUtxoId(int(meta.BlockHeight), 1, 0)
				}
				send(indexerwire.TxOutputRespV3{Data: data})
				return
			}
		}
		t.Errorf("unexpected BTC evidence call: %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	startTestAnchorManager(t, server)
	isCore := func(key []byte) bool { return bytes.Equal(key, coreKey) || bytes.Equal(key, bootstrap) }
	makeAnchor := func(source *btcwire.MsgTx, witness, payTo []byte, reward bool, badFee bool) *wire.MsgTx {
		point := source.TxID() + ":0"
		unsigned, err := common.StandardAnchorScriptWithSig(point, witness, fullValue, nil, nil)
		require.NoError(t, err)
		tx := wire.NewMsgTx(wire.TxVersion)
		tx.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Index: wire.AnchorTxOutIndex}, Sequence: wire.AnchorTxOutIndex, SignatureScript: unsigned})
		if reward {
			outs, err := common.BTCLuckyPayoutOutputs(fullValue, payTo, coreKey, bootstrap, &chaincfg.TestNetParams)
			require.NoError(t, err)
			if badFee {
				outs[1].Value++
				outs[0].Value--
			}
			tx.TxOut = outs
		} else {
			tx.AddTxOut(wire.NewTxOut(fullValue, nil, payTo))
		}
		tx.AddTxOut(wire.NewTxOut(0, nil, ascending))
		if reward {
			tx.AddTxOut(wire.NewTxOut(0, nil, marker))
		}
		invoice, err := common.AnchorInvoice(tx, true)
		require.NoError(t, err)
		tx.TxIn[0].SignatureScript, err = common.StandardAnchorScriptWithSig(point, witness, fullValue, nil, ecdsa.Sign(core, chainhash.HashB(invoice)).Serialize())
		require.NoError(t, err)
		return tx
	}
	check := func(tx *wire.MsgTx, current bool) error {
		_, err := CheckAnchorTxValidWithCoreCheck(tx, current, true, isCore)
		return err
	}
	snapshot := func() evidenceCall {
		mu.Lock()
		defer mu.Unlock()
		return calls
	}
	settlement := makeAnchor(lucky, publicWitness, minerScript, true, false)
	require.ErrorContains(t, check(settlement, true), "maturity is unavailable")
	require.Equal(t, evidenceCall{}, snapshot(), "validation must not start or repeat the maturity lookup")
	select {
	case <-StartBTCLuckyMaturityLookup():
	case <-time.After(5 * time.Second):
		t.Fatal("startup maturity lookup did not finish")
	}
	require.NoError(t, check(settlement, true))
	require.Equal(t, evidenceCall{tx: 1, maturity: 1, utxo: 1}, snapshot())
	require.EqualValues(t, 1703, settlement.TxOut[0].Value)

	mu.Lock()
	confirmations = 99
	mu.Unlock()
	require.ErrorContains(t, check(settlement, true), "not mature")
	mu.Lock()
	confirmations = 0
	mu.Unlock()
	require.ErrorContains(t, check(settlement, true), "does not match its Bitcoin block")
	mu.Lock()
	confirmations = 100
	sourceHash = chainhash.Hash{3}.String()
	mu.Unlock()
	require.ErrorContains(t, check(settlement, true), "does not match its Bitcoin block")
	mu.Lock()
	sourceHash = meta.BlockHash.String()
	sourceHeight++
	mu.Unlock()
	require.ErrorContains(t, check(settlement, true), "does not match its Bitcoin block")
	mu.Lock()
	sourceHeight--
	fundingID = ^uint64(0)
	mu.Unlock()
	rejected := snapshot()
	require.ErrorContains(t, check(settlement, true), "indexed funding output does not match")
	mu.Lock()
	fundingID = indexer.ToUtxoId(int(meta.BlockHeight), 1, 0)
	mu.Unlock()
	require.ErrorContains(t, check(settlement, true), "not coinbase vout zero")
	mu.Lock()
	fundingID = indexer.ToUtxoId(int(meta.BlockHeight), 0, 0)
	fundingValue++
	mu.Unlock()
	require.ErrorContains(t, check(settlement, true), "indexed funding output does not match")
	mu.Lock()
	fundingValue--
	fundingScript = privateScript
	mu.Unlock()
	require.ErrorContains(t, check(settlement, true), "indexed funding output does not match")
	mu.Lock()
	fundingScript = publicScript
	spent = true
	mu.Unlock()
	require.ErrorContains(t, check(settlement, true), "utxo is spent")
	require.Equal(t, rejected.tx, snapshot().tx, "an invalid indexer UTXO must not trigger a further Bitcoin request")
	// Spending/reorg on today's Bitcoin tip is not an input to replaying a
	// SatoshiNet block that already confirmed a valid Core-signed settlement.
	before := snapshot()
	require.NoError(t, check(settlement, false))
	require.Equal(t, before, snapshot())
	require.ErrorContains(t, check(makeAnchor(lucky, publicWitness, minerScript, true, true), false), "incorrect BTC lucky payout")
	require.ErrorContains(t, check(makeAnchor(private, privateWitness, minerScript, true, false), true), "requires the public channel")
	require.Equal(t, before, snapshot())
	mu.Lock()
	spent = false
	mu.Unlock()

	require.ErrorContains(t, check(makeAnchor(lucky, publicWitness, minerScript, false, false), true), "must use the public settlement")
	require.NoError(t, check(makeAnchor(plain, publicWitness, minerScript, false, false), true))
	require.Equal(t, before.raw+2, snapshot().raw)
	before = snapshot()
	require.NoError(t, check(makeAnchor(indexed, publicWitness, minerScript, false, false), true))
	require.Equal(t, before.raw, snapshot().raw, "confirmed non-coinbase funding needs only the ordinary UTXO lookup")
	require.Equal(t, before.utxo+1, snapshot().utxo)
	before = snapshot()
	require.NoError(t, check(makeAnchor(private, privateWitness, minerScript, false, false), true))
	require.Equal(t, before.raw, snapshot().raw, "ordinary private anchors must not scan BTC coinbase ancestry")
	require.Equal(t, before.utxo+1, snapshot().utxo, "ordinary private anchor funding check must remain")
	require.Equal(t, 1, snapshot().maturity, "live admission and replay must never reread the startup threshold")
}

func TestBTCLuckyMaturityOnceIsNonBlockingAndNetworkBound(t *testing.T) {
	for _, tc := range []struct {
		name, network  string
		provided, want uint64
	}{
		{name: "same BTC network alias", network: "testnet4", provided: 17, want: 17},
		{name: "missing network", provided: 17},
		{name: "different network", network: "mainnet", provided: 17},
		{name: "missing maturity", network: "testnet4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int64
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/testnet/btc/lucky/info" {
					t.Error("unexpected maturity request")
					w.WriteHeader(http.StatusNotFound)
					return
				}
				calls.Add(1)
				<-release
				assertJSON(t, w, map[string]any{"code": 0, "data": map[string]any{"service": map[string]any{
					"coinbaseMaturity": tc.provided, "btcNetwork": tc.network,
				}}})
			}))
			t.Cleanup(server.Close)
			var unblock sync.Once
			defer unblock.Do(func() { close(release) })
			startTestAnchorManager(t, server)
			state := anchorManager.luckyMaturity
			started := make(chan (<-chan struct{}), 1)
			go func() { started <- StartBTCLuckyMaturityLookup() }()
			var done <-chan struct{}
			select {
			case done = <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("startup blocked on the remote maturity response")
			}
			require.Zero(t, state.value.Load())
			unblock.Do(func() { close(release) })
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("maturity lookup did not complete")
			}
			require.Equal(t, done, StartBTCLuckyMaturityLookup())
			require.Equal(t, tc.want, state.value.Load())
			require.EqualValues(t, 1, calls.Load())
		})
	}
}

func assertJSON(t *testing.T, w http.ResponseWriter, body any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(body); err != nil {
		t.Error(err)
	}
}

func TestBTCLuckyAnchorRejectsUnsignedAndMalformedMarker(t *testing.T) {
	// A Lucky annotation must never use the invoice format that does not bind
	// outputs. Duplicate/malformed annotations must fail even with a valid Core
	// signature over the ordinary funding invoice.
	for _, mode := range []string{"unbound", "duplicate", "truncated"} {
		t.Run(mode, func(t *testing.T) {
			tx, _ := reviewAnchor(t, nil, 2000)
			payload := make([]byte, 37)
			payload[0] = 1
			payload[1] = 1
			payload[5] = 1
			if mode == "truncated" {
				payload = payload[:2]
			}
			script, err := common.NullDataScript(txscript.OP_DATA_10, payload)
			require.NoError(t, err)
			tx.AddTxOut(wire.NewTxOut(0, nil, script))
			if mode == "duplicate" {
				tx.AddTxOut(wire.NewTxOut(0, nil, script))
			}
			_, err = CheckAnchorTxValid(tx, true, false)
			require.Error(t, err, "Lucky metadata must be validated and covered by the invoice signature")
		})
	}
}
