//go:build xapnative

package blockchain

import (
	"math/big"
	"testing"

	"github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/amount"
)

// Exercise the common Full-frame signature, authenticated-parent validation
// and state transition together. The parent and deployment are synthetic;
// no RPC or fixture block-approval bypass is used by the tested functions.
func TestNativeXAPTransparentSpendFlow(t *testing.T) {
	ctx := wire.NativeXAPContext{Universe: [32]byte{1}, ExecChain: [2]byte{1, 2}}
	birth := &blockNode{height: 7, hash: chainhash.Hash{7}}
	parent := &blockNode{height: 8, hash: chainhash.Hash{8}, parent: birth}
	key, pub := btcec.PrivKeyFromBytes([]byte{1})
	defer key.Zero()
	lock, err := txscript.PayToTaprootScript(txscript.ComputeTaprootKeyNoScript(pub))
	if err != nil {
		t.Fatal(err)
	}
	gas := nativeXAPDeploymentRef{name: wire.AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: "gas"},
		precision: 2, hostChain: [2]byte{0, 2}, hostTxID: chainhash.Hash{1}}
	basket := func(q int64) wire.TxAssets {
		return wire.TxAssets{{Name: gas.name, Amount: common.Decimal{Precision: 2, Value: big.NewInt(q)}}}
	}
	a := wire.OutPoint{Hash: chainhash.Hash{12}, Index: 3}
	b := wire.OutPoint{Hash: chainhash.Hash{13}, Index: 1}
	assetOut := wire.NewTxOut(0, basket(5000), lock)
	satOut := wire.NewTxOut(1000, nil, lock)
	previous := map[wire.OutPoint]txscript.NativeXAPPrevout{
		a: {Output: assetOut, Assets: map[wire.AssetName]txscript.NativeXAPRegisteredAsset{
			gas.name: {Deployment: txscript.NativeXAPDeployment{Chain: gas.hostChain, HostTxID: gas.hostTxID.String()}, Precision: gas.precision},
		}},
		b: {Output: satOut},
	}
	for _, tc := range []struct {
		name string
		sats, delta, declared int64
		tamper, unflagged, wrongParent, wrongRegistry, repeat bool
		wantOK bool
	}{
		{name: "sats-only", sats: 30, wantOK: true},
		{name: "gas-only", delta: 3000, declared: 3000, wantOK: true},
		{name: "mixed", sats: 10, delta: 2000, declared: 2000, wantOK: true},
		{name: "underpay", sats: 10, delta: 1999, declared: 1999},
		{name: "undeclared-gas", sats: 30, delta: 1},
		{name: "bad-signature", sats: 30, tamper: true},
		{name: "legacy-custody", sats: 30, unflagged: true},
		{name: "wrong-parent", sats: 30, wrongParent: true},
		{name: "wrong-deployment", sats: 30, wrongRegistry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := amount.AppendU128(nil, big.NewInt(tc.declared))
			if err != nil { t.Fatal(err) }
			data = append(data, 0, 0)
			base, err := wire.NewNativeXAPTransparentSpendBase(ctx, wire.TxVersion,
				[]*wire.TxIn{wire.NewTxIn(&a, nil, nil), wire.NewTxIn(&b, nil, nil)},
				[]*wire.TxOut{wire.NewTxOut(0, basket(5000-tc.delta), lock), wire.NewTxOut(1000-tc.sats, nil, lock)},
				data, 0, 10000)
			if err != nil { t.Fatal(err) }
			full, err := txscript.SignNativeXAPTransparentBase(base.BaseBytes(), ctx, wire.TxVersion, base.TxID(),
				previous, txscript.SigHashDefault, key, 10000)
			if err != nil { t.Fatal(err) }
			raw, witnessID := full.FullBytes(), full.WitnessID()
			if tc.tamper {
				tx, _, err := wire.ParseNativeXAPTransparentFull(raw, ctx, wire.TxVersion, 10000)
				if err != nil { t.Fatal(err) }
				tx.TxIn[0].Witness[0][0] ^= 1
				changed, err := wire.EncodeNativeXAPTransparentFull(tx, ctx, wire.TxVersion, 10000)
				if err != nil { t.Fatal(err) }
				raw, witnessID = changed.FullBytes(), changed.WitnessID()
			}
			view := NewUtxoViewpoint()
			view.SetBestHash(&parent.hash)
			view.addTxOut(a, assetOut, false, birth.height)
			if !tc.unflagged { view.LookupEntry(a).markNativeXAPTransparent() }
			view.addTxOut(b, satOut, false, birth.height)
			record := &nativeXAPAcceptedPrevious{
				original: nativeXAPOriginal{outpoint: a, birth: ctx, spendChain: ctx.ExecChain,
					hostTxID: a.Hash, height: uint32(birth.height), blockHash: birth.hash},
				output: *cloneNativeXAPPrevious(assetOut), deployments: []nativeXAPDeploymentRef{gas},
			}
			var reader nativeXAPParentReader
			if tc.wrongParent || tc.wrongRegistry {
				bad := &testNativeTParent{parent: parent, universe: ctx.Universe, record: record, deployment: gas}
				if tc.wrongParent { bad.parent = birth }
				if tc.wrongRegistry { bad.deployment.hostTxID[0] ^= 1 }
				reader = bad
			} else {
				reader, err = newNativeXAPParentSnapshot(parent, ctx, []nativeXAPAcceptedPrevious{*record}, []nativeXAPDeploymentRef{gas})
				if err != nil { t.Fatal(err) }
			}
			if tc.wantOK {
				tx, frame, err := wire.ParseNativeXAPTransparentFull(raw, ctx, wire.TxVersion, 10000)
				if err != nil {
					t.Fatal(err)
				}
				prepared, err := prepareNativeXAPTransparentInputs(parent, view, ctx, tx.TxIn, reader, &chaincfg.RegressionNetParams)
				if err != nil {
					t.Fatal(err)
				}
				sats, fees, err := checkPreparedNativeXAPTransparentSpend(tx, frame, ctx, wire.TxVersion, 10000,
					uint64(parent.height)+1, parent, prepared, reader, &gas)
				if err != nil || sats != tc.sats || tc.delta == 0 && len(fees) != 0 ||
					tc.delta != 0 && (len(fees) != 1 || fees[0].Amount.Value.Int64() != tc.delta) {
					t.Fatal("shared prepared validation differs from ordinary validation", sats, fees, err)
				}
				// The isolated all-sats lane must not accept a GAS debit
				// before the corresponding coinbase accounting is enabled.
				_, _, err = checkPreparedNativeXAPTransparentSpend(tx, frame, ctx, wire.TxVersion, 10000,
					uint64(parent.height)+1, parent, prepared, reader, nil)
				if (err == nil) != (tc.delta == 0) {
					t.Fatal("unexpected all-sats validation result", err)
				}
				// A prepared set must not be reusable on a sibling with the
				// same height and same registry, even if the input birth is
				// common to both branches.
				sibling := &blockNode{height: parent.height, hash: chainhash.Hash{99}, parent: birth}
				otherReader, err := newNativeXAPParentSnapshot(sibling, ctx, []nativeXAPAcceptedPrevious{*record}, []nativeXAPDeploymentRef{gas})
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := checkPreparedNativeXAPTransparentSpend(tx, frame, ctx, wire.TxVersion, 10000,
					uint64(sibling.height)+1, sibling, prepared, otherReader, &gas); err == nil {
					t.Fatal("accepted prepared inputs from a sibling parent")
				}
				// An already verified Full must not authorize a different
				// candidate object or a different parent height.
				tx.TxOut[1].Value++
				if _, _, err := checkPreparedNativeXAPTransparentSpend(tx, frame, ctx, wire.TxVersion, 10000,
					uint64(parent.height)+1, parent, prepared, reader, &gas); err == nil {
					t.Fatal("accepted a different candidate than the signed Full")
				}
				tx.TxOut[1].Value--
				if _, _, err := checkPreparedNativeXAPTransparentSpend(tx, frame, ctx, wire.TxVersion, 10000,
					uint64(parent.height)+2, parent, prepared, reader, &gas); err == nil {
					t.Fatal("accepted a different candidate height")
				}
				if view.LookupEntry(a).IsSpent() || view.LookupEntry(b).IsSpent() {
					t.Fatal("read-only validation modified the parent")
				}
			}
			sats, fees, journal, err := checkAndConnectNativeXAPTransparentSpend(raw, ctx, wire.TxVersion, 10000,
				full.TxID(), witnessID, &chaincfg.RegressionNetParams, parent, view, reader, &gas)
			if !tc.wantOK {
				if err == nil || len(journal) != 0 || view.LookupEntry(a).IsSpent() || view.LookupEntry(b).IsSpent() ||
					view.LookupEntry(wire.OutPoint{Hash: full.TxID(), Index: 0}) != nil {
					t.Fatal("invalid transaction changed the UTXO state", err)
				}
				return
			}
			if err != nil { t.Fatal(err) }
			if sats != tc.sats || len(journal) != 2 || !journal[0].NativeT || journal[1].NativeT ||
				!view.LookupEntry(a).IsSpent() || !view.LookupEntry(b).IsSpent() {
				t.Fatal("fee or journal differs from the actual inputs")
			}
			if tc.delta == 0 && len(fees) != 0 || tc.delta != 0 &&
				(len(fees) != 1 || fees[0].Name != gas.name || fees[0].Amount.Value.Int64() != tc.delta) {
				t.Fatal("incorrect independent GAS fee", fees)
			}
			n := view.LookupEntry(wire.OutPoint{Hash: full.TxID(), Index: 0})
			if n == nil || !n.IsNativeXAPTransparent() || n.TxAssets()[0].Amount.Value.Int64() != 5000-tc.delta {
				t.Fatal("missing exact native output")
			}
			if _, _, _, err := checkAndConnectNativeXAPTransparentSpend(raw, ctx, wire.TxVersion, 10000,
				full.TxID(), witnessID, &chaincfg.RegressionNetParams, parent, view, reader, &gas); err == nil {
				t.Fatal("same validated Full was applied twice")
			}
		})
	}
}
