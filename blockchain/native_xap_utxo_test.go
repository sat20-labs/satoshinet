package blockchain

import (
	"math/big"
	"testing"

	"github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/btcec/schnorr"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
)

func TestConnectCheckedNativeTransparentSpend(t *testing.T) {
	ctx := wire.NativeXAPContext{Universe: [32]byte{1}, ExecChain: [2]byte{1, 2}}
	_, pub := btcec.PrivKeyFromBytes([]byte{1})
	script := append([]byte{0x51, 0x20}, schnorr.SerializePubKey(pub)...)
	name := wire.AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: "gas"}
	assets := func(n int64) wire.TxAssets {
		return wire.TxAssets{{Name: name, Amount: common.Decimal{Precision: 0, Value: big.NewInt(n)}}}
	}
	a := wire.OutPoint{Hash: chainhash.Hash{1}, Index: 2}
	b := wire.OutPoint{Hash: chainhash.Hash{2}, Index: 3}
	view := NewUtxoViewpoint()
	view.addTxOut(a, wire.NewTxOut(0, assets(100), script), false, 5)
	view.LookupEntry(a).markNativeXAPTransparent()
	view.addTxOut(b, wire.NewTxOut(1000, nil, script), false, 5)
	makeTx := func(ids []wire.OutPoint, outs []*wire.TxOut) *btcutil.Tx {
		t.Helper()
		var ins []*wire.TxIn
		for i := range ids {
			ins = append(ins, wire.NewTxIn(&ids[i], nil, nil))
		}
		base, err := wire.NewNativeXAPTransparentSpendBase(ctx, wire.TxVersion, ins, outs, []byte{0, 0, 0}, 0, 10000)
		if err != nil {
			t.Fatal(err)
		}
		tx, _, err := wire.ParseNativeXAPTransparentBase(base.BaseBytes(), ctx, wire.TxVersion, 10000)
		if err != nil {
			t.Fatal(err)
		}
		// This test exercises state application after validation. Signatures
		// and economics are checked by their separate consensus tests.
		return btcutil.NewTx(tx)
	}
	tx := makeTx([]wire.OutPoint{a, b}, []*wire.TxOut{
		wire.NewTxOut(0, assets(70), script), wire.NewTxOut(0, assets(30), script),
		wire.NewTxOut(900, nil, script),
	})
	id := wire.OutPoint{Hash: *tx.Hash(), Index: 0}
	view.addTxOut(id, wire.NewTxOut(1, nil, script), false, 5)
	if _, err := view.connectCheckedNativeTransparentSpend(tx, 6); err == nil {
		t.Fatal("overwriting a live output was accepted")
	}
	if view.LookupEntry(a).IsSpent() || view.LookupEntry(b).IsSpent() {
		t.Fatal("rejected transaction partially spent its inputs")
	}
	delete(view.entries, id)
	// Do not apply modified transaction contents under a cached TxID.
	tx.MsgTx().TxOut[2].Value++
	if _, err := view.connectCheckedNativeTransparentSpend(tx, 6); err == nil {
		t.Fatal("accepted modified transaction under cached TxID")
	}
	if view.LookupEntry(a).IsSpent() || view.LookupEntry(b).IsSpent() || view.LookupEntry(id) != nil {
		t.Fatal("modified transaction partially changed the view")
	}
	tx.MsgTx().TxOut[2].Value--
	// A parent-bound spend cannot consume a same-block or future output.
	for _, height := range []int32{0, 6, 7} {
		view.LookupEntry(b).blockHeight = height
		if _, err := view.connectCheckedNativeTransparentSpend(tx, 6); err == nil {
			t.Fatalf("accepted input birth height %d at candidate 6", height)
		}
		if view.LookupEntry(a).IsSpent() || view.LookupEntry(b).IsSpent() || view.LookupEntry(id) != nil {
			t.Fatal("invalid birth partially modified the view")
		}
	}
	view.LookupEntry(b).blockHeight = 5
	stxos, err := view.connectCheckedNativeTransparentSpend(tx, 6)
	if err != nil {
		t.Fatal(err)
	}
	if len(stxos) != 2 || !stxos[0].NativeT || stxos[1].NativeT ||
		!view.LookupEntry(a).IsSpent() || !view.LookupEntry(b).IsSpent() {
		t.Fatal("wrong spend journal or missing input debit")
	}
	for i, want := range []int64{70, 30} {
		out := view.LookupEntry(wire.OutPoint{Hash: *tx.Hash(), Index: uint32(i)})
		if out == nil || out.IsSpent() || !out.IsNativeXAPTransparent() ||
			out.TxAssets()[0].Amount.Value.Int64() != want {
			t.Fatal("missing exact native output", i)
		}
	}
	change := view.LookupEntry(wire.OutPoint{Hash: *tx.Hash(), Index: 2})
	if change == nil || change.IsNativeXAPTransparent() || change.Amount() != 900 {
		t.Fatal("ordinary sats change was treated as a native asset")
	}
	if _, err := view.connectCheckedNativeTransparentSpend(tx, 6); err == nil {
		t.Fatal("double-spend was accepted")
	}
	next := makeTx([]wire.OutPoint{id}, []*wire.TxOut{wire.NewTxOut(0, assets(70), script)})
	nextJournal, err := view.connectCheckedNativeTransparentSpend(next, 7)
	if err != nil {
		t.Fatal("native output could not be spent again:", err)
	}
	nextID := wire.OutPoint{Hash: *next.Hash()}
	if !view.LookupEntry(id).IsSpent() || !view.LookupEntry(nextID).IsNativeXAPTransparent() {
		t.Fatal("native follow-up spend lost its custody flag")
	}
	// Disconnect in reverse block order; a rejected journal must leave the
	// actual spent and created outputs untouched.
	badJournal := append([]SpentTxOut(nil), nextJournal...)
	badJournal[0].NativeT = false
	if err := view.disconnectCheckedNativeTransparentSpend(next, 7, badJournal); err == nil {
		t.Fatal("rollback accepted a journal with a wrong native custody flag")
	}
	if !view.LookupEntry(id).IsSpent() || view.LookupEntry(nextID).IsSpent() {
		t.Fatal("rejected rollback partially modified the view")
	}
	badJournal = append([]SpentTxOut(nil), nextJournal...)
	badJournal[0].Assets = assets(69)
	if err := view.disconnectCheckedNativeTransparentSpend(next, 7, badJournal); err == nil {
		t.Fatal("rollback accepted a valid-looking but incorrect retained input basket")
	}
	if !view.LookupEntry(id).IsSpent() || view.LookupEntry(nextID).IsSpent() {
		t.Fatal("basket mismatch partially modified the view")
	}
	canonicalNext := view.LookupEntry(nextID)
	conflictingNext := canonicalNext.Clone()
	conflictingNext.txAssets = assets(69)
	conflictingNext.Spend()
	view.entries[nextID] = conflictingNext
	if err := view.disconnectCheckedNativeTransparentSpend(next, 7, nextJournal); err == nil {
		t.Fatal("rollback ignored different metadata in a spent created output")
	}
	if !view.LookupEntry(id).IsSpent() || view.LookupEntry(nextID) != conflictingNext {
		t.Fatal("output mismatch partially modified the view")
	}
	view.entries[nextID] = canonicalNext
	// The reverse path must enforce the same local/export boundary even
	// when the created entry has already been pruned from the view.
	originalScript := next.MsgTx().TxOut[0].PkScript
	next.MsgTx().TxOut[0].PkScript = []byte{0x6a} // unrelated OP_RETURN, not D3
	delete(view.entries, nextID)
	if err := view.disconnectCheckedNativeTransparentSpend(next, 7, nextJournal); err == nil {
		t.Fatal("rollback accepted an unclassified asset burn")
	}
	if !view.LookupEntry(id).IsSpent() || view.LookupEntry(nextID) != nil {
		t.Fatal("invalid export rollback partially modified the view")
	}
	next.MsgTx().TxOut[0].PkScript = originalScript
	view.entries[nextID] = canonicalNext
	if err := view.disconnectCheckedNativeTransparentSpend(next, 7, nextJournal); err != nil {
		t.Fatal("disconnect follow-up:", err)
	}
	if view.LookupEntry(id).IsSpent() || !view.LookupEntry(id).IsNativeXAPTransparent() ||
		!view.LookupEntry(nextID).IsSpent() {
		t.Fatal("follow-up rollback did not restore the actual predecessor")
	}
	if err := view.disconnectCheckedNativeTransparentSpend(tx, 6, stxos); err != nil {
		t.Fatal("disconnect parent:", err)
	}
	if view.LookupEntry(a).IsSpent() || !view.LookupEntry(a).IsNativeXAPTransparent() ||
		view.LookupEntry(a).TxAssets()[0].Amount.Value.Int64() != 100 ||
		view.LookupEntry(b).IsSpent() || view.LookupEntry(b).Amount() != 1000 ||
		view.LookupEntry(b).IsNativeXAPTransparent() {
		t.Fatal("rollback lost the original asset or sats input")
	}
	for i := range tx.MsgTx().TxOut {
		if !view.LookupEntry(wire.OutPoint{Hash: *tx.Hash(), Index: uint32(i)}).IsSpent() {
			t.Fatal("rollback left a created output spendable", i)
		}
	}
	if _, err := view.connectCheckedNativeTransparentSpend(tx, 6); err != nil {
		t.Fatal("reconnect after rollback:", err)
	}
	// Cold detach may not have any spent entries in the pruned UTXO set.
	delete(view.entries, a)
	delete(view.entries, b)
	badJournal = append([]SpentTxOut(nil), stxos...)
	badJournal[1].Height = 6
	if err := view.disconnectCheckedNativeTransparentSpend(tx, 6, badJournal); err == nil {
		t.Fatal("cold rollback accepted a same-block input birth")
	}
	if view.LookupEntry(a) != nil || view.LookupEntry(b) != nil || view.LookupEntry(id).IsSpent() {
		t.Fatal("invalid cold rollback partially modified the view")
	}
	if err := view.disconnectCheckedNativeTransparentSpend(tx, 6, stxos); err != nil {
		t.Fatal("disconnect with pruned inputs:", err)
	}
	if view.LookupEntry(a).IsSpent() || !view.LookupEntry(a).IsNativeXAPTransparent() ||
		view.LookupEntry(a).TxAssets()[0].Amount.Value.Int64() != 100 ||
		view.LookupEntry(b).IsSpent() || view.LookupEntry(b).Amount() != 1000 {
		t.Fatal("cold disconnect did not restore canonical inputs")
	}
}
