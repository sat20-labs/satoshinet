package blockchain

import (
	"bytes"
	"math/big"
	"path/filepath"
	"testing"

	"github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

// Exercise actual ffldb UTXO persistence and the shared reverse-vin undo
// codec. Only the local test database is enrolled; no network or consensus
// admission is enabled by this storage test.
func TestNativeTransparentPersistenceRoundtrip(t *testing.T) {
	key, pub := btcec.PrivKeyFromBytes([]byte{1})
	defer key.Zero()
	lock, err := txscript.PayToTaprootScript(txscript.ComputeTaprootKeyNoScript(pub))
	if err != nil {
		t.Fatal(err)
	}
	name := wire.AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: "gas"}
	basket := func(v int64) wire.TxAssets {
		return wire.TxAssets{{Name: name, Amount: common.Decimal{Precision: 2, Value: big.NewInt(v)}}}
	}
	zero := wire.NewTxOut(0, basket(70), lock)
	old, err := serializeStoredNativeT(zero, 5, false)
	if err != nil { t.Fatal(err) }
	current, err := serializeStoredNativeTOutput(zero, 5, false)
	if err != nil || !bytes.Equal(old, current) {
		t.Fatal("changed existing canonical T storage bytes", err)
	}
	// Compare against the original wire payload as well: the two storage
	// entry points now share an encoder, so equality alone is insufficient.
	payload, err := wire.EncodeNativeXAPBTCInboundTOutput(zero, wire.MaxBlockPayload)
	if err != nil {
		t.Fatal(err)
	}
	var expected bytes.Buffer
	expected.WriteString(storedNativeMPrefix)
	expected.WriteByte(storedNativeTVersion)
	if err := wire.WriteVarInt(&expected, 0, 5); err != nil {
		t.Fatal(err)
	}
	expected.Write(payload)
	if !bytes.Equal(current, expected.Bytes()) {
		t.Fatal("canonical native T payload changed")
	}
	decoded, height, err := decodeStoredNativeT(current)
	if err != nil || height != 5 || decoded.Value != 0 ||
		!equalNativeXAPParentAssets(decoded.Assets, zero.Assets) ||
		!bytes.Equal(decoded.PkScript, zero.PkScript) {
		t.Fatal("zero-sat registration record did not roundtrip", err)
	}
	nonzero := wire.NewTxOut(1, basket(70), lock)
	if _, err := serializeStoredNativeT(nonzero, 5, false); err == nil {
		t.Fatal("registration serializer accepted nonzero sats")
	}
	rawNonzero, err := serializeStoredNativeTOutput(nonzero, 5, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := decodeStoredNativeT(rawNonzero); err == nil {
		t.Fatal("registration decoder accepted nonzero sats")
	}
	a := wire.OutPoint{Hash: chainhash.Hash{1}, Index: 3}
	b := wire.OutPoint{Hash: chainhash.Hash{2}, Index: 9}
	sat := wire.OutPoint{Hash: chainhash.Hash{3}, Index: 5}
	initial := []*wire.TxOut{wire.NewTxOut(17, basket(7000), lock),
		wire.NewTxOut(23, basket(3000), lock), wire.NewTxOut(1000, nil, lock)}
	ids := []wire.OutPoint{a, b, sat}
	path := filepath.Join(t.TempDir(), "db")
	db, err := database.Create("ffldb", path, wire.RegNet)
	if err != nil { t.Fatal(err) }
	defer func(){ if db != nil { _ = db.Close() } }()
	view := NewUtxoViewpoint()
	for i, id := range ids {
		view.addTxOut(id, initial[i], false, 5)
		if i < 2 { view.LookupEntry(id).markNativeXAPTransparent() }
	}
	if _, err := serializeUtxoEntry(view.LookupEntry(a)); err == nil {
		t.Fatal("unscoped database accepted native T")
	}
	err = db.Update(func(tx database.Tx) error {
		if _, err := tx.Metadata().CreateBucket(utxoSetBucketName); err != nil { return err }
		scope, err := tx.Metadata().CreateBucket(devBTCNativeMReceiptBucket)
		if err != nil { return err }
		if err := scope.Put(devBTCNativeMScopeKey, append([]byte{devBTCNativeTProfileTag}, bytes.Repeat([]byte{1}, 32)...)); err != nil {
			return err
		}
		return dbPutUtxoView(tx, view)
	})
	if err != nil { t.Fatal(err) }

	read := func(ids []wire.OutPoint) *UtxoViewpoint {
		t.Helper()
		out := NewUtxoViewpoint()
		err := db.View(func(tx database.Tx) error {
			u := tx.Metadata().Bucket(utxoSetBucketName)
			for _, id := range ids {
				e, err := dbFetchUtxoEntry(tx, u, id)
				if err != nil { return err }
				out.entries[id] = e
			}
			return nil
		})
		if err != nil { t.Fatal(err) }
		return out
	}
	assert := func(got *UtxoEntry, want *wire.TxOut, h int32) {
		t.Helper()
		if got == nil || got.IsSpent() || got.IsCoinBase() || got.BlockHeight() != h ||
			got.IsNativeXAPTransparent() != (len(want.Assets) != 0) ||
			got.Amount() != want.Value || !bytes.Equal(got.PkScript(), want.PkScript) ||
			!equalNativeXAPParentAssets(got.TxAssets(), want.Assets) {
			t.Fatal("UTXO roundtrip differs")
		}
	}
	view = read(ids)
	for i, id := range ids { assert(view.LookupEntry(id), initial[i], 5) }
	err = db.View(func(tx database.Tx) error {
		got, err := dbFetchUtxoEntryByHash(tx, &a.Hash)
		if err != nil { return err }
		assert(got, initial[0], 5)
		return nil
	})
	if err != nil { t.Fatal(err) }
	ctx := wire.NativeXAPContext{Universe: [32]byte{1}, ExecChain: [2]byte{1,2}}
	outputs := []*wire.TxOut{wire.NewTxOut(12,basket(5000),lock), wire.NewTxOut(28,basket(5000),lock), wire.NewTxOut(970,nil,lock)}
	ins := make([]*wire.TxIn, len(ids))
	for i := range ids { ins[i] = wire.NewTxIn(&ids[i],nil,nil) }
	base, err := wire.NewNativeXAPTransparentSpendBase(ctx,wire.TxVersion,ins,outputs,[]byte{0,0,0},0,10000)
	if err != nil { t.Fatal(err) }
	msg, _, err := wire.ParseNativeXAPTransparentBase(base.BaseBytes(),ctx,wire.TxVersion,10000)
	if err != nil { t.Fatal(err) }
	tx := btcutil.NewTx(msg)
	stxos, err := view.connectCheckedNativeTransparentSpend(tx,6)
	if err != nil { t.Fatal(err) }
	raw, err := serializeNativeTSpendJournal(stxos)
	if err != nil { t.Fatal(err) }
	if _, err := serializeSpendJournalEntryChecked(stxos); err == nil {
		t.Fatal("unscoped legacy journal accepted typed entries")
	}
	err = db.Update(func(d database.Tx) error {
		return dbPutUtxoView(d,view)
	})
	if err != nil { t.Fatal(err) }
	// Close/reopen the actual UTXO database, not only an in-memory copy.
	if err := db.Close(); err != nil { t.Fatal(err) }
	db = nil
	db, err = database.Open("ffldb",path,wire.RegNet)
	if err != nil { t.Fatal(err) }
	all := append([]wire.OutPoint(nil),ids...)
	for i := range outputs {
		all = append(all, wire.OutPoint{Hash:*tx.Hash(),Index:uint32(i)})
	}
	view = read(all)
	for _, id := range ids {
		if view.LookupEntry(id) != nil { t.Fatal("consumed input survived database commit") }
	}
	for i,out := range outputs {
		assert(view.LookupEntry(all[len(ids)+i]),out,6)
	}
	rows, err := deserializeNativeTSpendJournal(raw,[]*wire.MsgTx{msg})
	if err != nil || len(rows) != 3 || !rows[0].NativeT || !rows[1].NativeT || rows[2].NativeT {
		t.Fatal("native journal lost custody or order",err)
	}
	for _, bad := range [][]byte{raw[:len(raw)-1], append(bytes.Clone(raw),0)} {
		if _, err := deserializeNativeTSpendJournal(bad,[]*wire.MsgTx{msg}); err == nil {
			t.Fatal("invalid journal accepted")
		}
	}
	legacy := wire.NewMsgTx(wire.TxVersion)
	legacy.TxIn = msg.TxIn
	if _, err := deserializeNativeTSpendJournal(raw,[]*wire.MsgTx{legacy}); err == nil {
		t.Fatal("native custody attached to legacy transaction")
	}
	if err := view.disconnectCheckedNativeTransparentSpend(tx,6,rows); err != nil {
		t.Fatal(err)
	}
	// The detach preflight must use restored inputs and authoritative
	// tombstones in the rewound view before any durable mutation.
	err = db.View(func(d database.Tx) error {
		u := d.Metadata().Bucket(utxoSetBucketName)
		for i, id := range ids {
			durable, err := nativeXAPRawUTXOAtCut(d, u, id, nil, nil)
			if err != nil || durable != nil {
				t.Fatal("consumed input unexpectedly present at durable tip", err)
			}
			got, err := nativeXAPRawUTXOAtCut(d, u, id, view, nil)
			if err != nil {
				return err
			}
			entry, err := deserializeUtxoEntryScoped(d, got)
			if err != nil {
				return err
			}
			assert(entry, initial[i], 5)
		}
		for _, id := range all[len(ids):] {
			durable, err := nativeXAPRawUTXOAtCut(d, u, id, nil, nil)
			if err != nil || durable == nil {
				t.Fatal("durable tip unexpectedly lost output", err)
			}
			got, err := nativeXAPRawUTXOAtCut(d, u, id, view, nil)
			if err != nil || got != nil {
				t.Fatal("detach tombstone fell back to durable output", err)
			}
			shadow := NewUtxoViewpoint()
			got, err = nativeXAPRawUTXOAtCut(d, u, id, shadow, nil)
			if err != nil || !bytes.Equal(got, durable) {
				t.Fatal("untouched key did not read durable output", err)
			}
			shadow.entries[id] = nil
			got, err = nativeXAPRawUTXOAtCut(d, u, id, shadow, nil)
			if err != nil || got != nil {
				t.Fatal("known nil entry fell back to durable output", err)
			}
		}
		return nil
	})
	if err != nil { t.Fatal(err) }
	err = db.Update(func(d database.Tx) error { return dbPutUtxoView(d,view) })
	if err != nil { t.Fatal(err) }
	view = read(all)
	for i,id := range ids { assert(view.LookupEntry(id),initial[i],5) }
	for _,id := range all[len(ids):] {
		if view.LookupEntry(id) != nil { t.Fatal("disconnected output survived rollback") }
	}
}
