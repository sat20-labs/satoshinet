//go:build xapnative

package blockchain

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/wire"
)

// Real database roundtrip, deliberately not a proof or consensus test.
// The exact same typed output bytes feed the UTXO and reverse-vin journal.
func TestNativeFullPersistenceRoundtrip(t *testing.T) {
	const slot = byte(1)
	ctx := wire.NativeXAPContext{Universe: [32]byte{1}, ExecChain: [2]byte{1,2}}
	m := &devBTCNativeMContext{mode: wire.PrivacyModeFull, scope:chainhash.Hash{2},
		fManifest:&devBTCNativeFVerifiedManifest{spendChainSlot:slot}}
	previous, err := wire.NewNativeXAPFullLocalOutput([32]byte{3},slot,bytes.Repeat([]byte{4},6*32))
	if err != nil { t.Fatal(err) }
	next, err := wire.NewNativeXAPFullLocalOutput([32]byte{5},slot,bytes.Repeat([]byte{6},6*32))
	if err != nil { t.Fatal(err) }
	r := wire.OutPoint{Hash:chainhash.Hash{7}}
	another := wire.OutPoint{Hash:r.Hash, Index:2}
	base, err := wire.NewDevNativeXAPFullMoveBase(ctx,r,slot,next,[]byte{8},wire.MaxBlockPayload)
	if err != nil { t.Fatal(err) }
	full, err := wire.BuildDevNativeXAPFullMove(base.BaseBytes(),ctx,r,slot,
		wire.DevNativeXAPFullMoveWitness{AuthTag:[32]byte{9},Proof:[128]byte{10}},wire.MaxBlockPayload)
	if err != nil { t.Fatal(err) }
	var msg wire.MsgTx
	if err := msg.DeserializeBytes(full.FullBytes()); err != nil { t.Fatal(err) }
	tx := btcutil.NewTx(&msg)
	out := wire.OutPoint{Hash:*tx.Hash()}
	prior, err := wire.EncodeNativeXAPFullLocalOutput(previous,slot,wire.MaxBlockPayload)
	if err != nil { t.Fatal(err) }
	path := filepath.Join(t.TempDir(),"db")
	db,err := database.Create("ffldb",path,wire.RegNet)
	if err != nil { t.Fatal(err) }
	defer func(){if db!=nil {_=db.Close()}}()
	view := NewUtxoViewpoint()
	view.addTxOut(r,previous,false,33)
	view.addTxOut(another,next,false,33)
	err = db.Update(func(d database.Tx) error {
		if _,err:=d.Metadata().CreateBucket(utxoSetBucketName);err!=nil{return err}
		if _,err:=d.Metadata().CreateBucket(spendJournalBucketName);err!=nil{return err}
		b,err:=d.Metadata().CreateBucket(devBTCNativeMReceiptBucket)
		if err!=nil{return err}
		if err=b.Put(devBTCNativeMScopeKey,m.dbScope());err!=nil{return err}
		return dbPutUtxoViewScoped(d,view,m)
	})
	if err != nil {t.Fatal(err)}
	read := func(ids ...wire.OutPoint) *UtxoViewpoint {
		t.Helper()
		v:=NewUtxoViewpoint()
		err:=db.View(func(d database.Tx)error{
			u:=d.Metadata().Bucket(utxoSetBucketName)
			for _,id:=range ids{
				e,err:=dbFetchUtxoEntryForNative(d,u,id,m)
				if err!=nil{return err}
				v.entries[id]=e
			}
			return nil
		})
		if err!=nil{t.Fatal(err)}
		return v
	}
	assert := func(e *UtxoEntry,want *wire.TxOut,h int32){
		t.Helper()
		if e==nil||e.IsSpent()||e.IsCoinBase()||e.BlockHeight()!=h{t.Fatal("missing or incorrect F UTXO")}
		got,err:=wire.EncodeNativeXAPFullLocalOutput(&wire.TxOut{Value:e.Amount(),Assets:e.TxAssets(),PkScript:e.PkScript(),SAssets:e.SAssets()},slot,wire.MaxBlockPayload)
		exact,err2:=wire.EncodeNativeXAPFullLocalOutput(want,slot,wire.MaxBlockPayload)
		if err!=nil||err2!=nil||!bytes.Equal(got,exact){t.Fatal("F UTXO differs",err,err2)}
	}
	view=read(r,out)
	assert(view.LookupEntry(r),previous,33)
	for _,bad:=range [][]byte{[]byte{1},append(bytes.Clone(prior),0)}{
		if _,err:=view.connectCheckedNativeFullSpend(tx,35,slot,bad);err==nil{t.Fatal("accepted wrong predecessor")}
		assert(view.LookupEntry(r),previous,33)
	}
	if _,err:=view.connectCheckedNativeFullSpend(tx,35,slot+1,prior);err==nil{t.Fatal("accepted wrong slot")}
	view.addTxOut(out,next,false,34)
	if _,err:=view.connectCheckedNativeFullSpend(tx,35,slot,prior);err==nil{t.Fatal("overwrote existing output")}
	assert(view.LookupEntry(r),previous,33)
	delete(view.entries,out)
	undo,err:=view.connectCheckedNativeFullSpend(tx,35,slot,prior)
	if err!=nil{t.Fatal(err)}
	if _,err:=view.connectCheckedNativeFullSpend(tx,35,slot,prior);err==nil{t.Fatal("accepted double spend")}
	assert(view.LookupEntry(out),next,35)
	cb:=wire.NewMsgTx(wire.TxVersion)
	cb.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index:wire.MaxPrevOutIndex},[]byte{1,1},nil))
	cb.AddTxOut(wire.NewTxOut(0,nil,[]byte{0x51}))
	block:=btcutil.NewBlock(&wire.MsgBlock{Transactions:[]*wire.MsgTx{cb,&msg}})
	block.SetHeight(35)
	err=db.Update(func(d database.Tx)error{
		if err:=dbPutSpendJournalEntryScoped(d,block.Hash(),undo,m);err!=nil{return err}
		return dbPutUtxoViewScoped(d,view,m)
	})
	if err!=nil{t.Fatal(err)}
	if err=db.Close();err!=nil{t.Fatal(err)}
	db=nil
	db,err=database.Open("ffldb",path,wire.RegNet)
	if err!=nil{t.Fatal(err)}
	view=read(r,out,another)
	assert(view.LookupEntry(another),next,33)
	if view.LookupEntry(r)!=nil{t.Fatal("spent F input remained")}
	assert(view.LookupEntry(out),next,35)
	err=db.View(func(d database.Tx)error{
		rows,err:=dbFetchSpendJournalEntryScoped(d,block,m)
		if err!=nil{return err}
		if len(rows)!=1{t.Fatal("wrong F undo count")}
		undo=rows
		if _,err:=dbFetchSpendJournalEntry(d,block);err==nil{t.Fatal("unscoped F journal accepted")}
		wrong:=*m
		wrong.fManifest=&devBTCNativeFVerifiedManifest{spendChainSlot:slot+1}
		if _,err:=dbFetchSpendJournalEntryScoped(d,block,&wrong);err==nil{t.Fatal("wrong slot F journal accepted")}
		encoded:=d.Metadata().Bucket(spendJournalBucketName).Get(block.Hash()[:])
		if _,_,n,err:=decodeStoredNativeFPrefix(append(bytes.Clone(encoded),42),m.fManifest);err!=nil||n!=len(encoded){t.Fatal("F prefix consumed extra row",err)}
		if _,_,err:=decodeStoredNativeFForManifest(append(bytes.Clone(encoded),42),m.fManifest);err==nil{t.Fatal("F UTXO accepted suffix")}
		return nil
	})
	if err!=nil{t.Fatal(err)}
	// Exercise the ordinary reverse-block dispatcher, not a direct call
	// to the F-specific inverse. The slot must come from the pinned scope.
	if err := view.disconnectTransactions(db, block, undo, nil); err == nil {
		t.Fatal("unscoped block disconnect accepted F")
	}
	assert(view.LookupEntry(out), next, 35)
	wrong := *m
	wrong.fManifest = &devBTCNativeFVerifiedManifest{spendChainSlot: slot+1}
	if err := view.disconnectTransactions(db, block, undo, &wrong); err == nil {
		t.Fatal("block disconnect accepted wrong F slot")
	}
	assert(view.LookupEntry(out), next, 35)
	if view.LookupEntry(r) != nil {
		t.Fatal("rejected F block disconnect restored its input")
	}
	if err := view.disconnectTransactions(db, block, undo, m); err != nil {
		t.Fatal(err)
	}
	// The registration's prior output has been restored only in the rewind
	// view. The durable tip still has no row for it.
	want,err:=serializeStoredNativeFForManifest(previous,33,false,m.fManifest)
	if err!=nil{t.Fatal(err)}
	receipt:=&devBTCNativeMReceipt{mode:wire.PrivacyModeFull,id:r.Hash}
	if err=db.View(func(d database.Tx)error{
		return checkDevNativeDetachOut(d,d.Metadata().Bucket(utxoSetBucketName),receipt.outpoint(),receipt.mode,want,view,m)
	});err!=nil{t.Fatal(err)}
	err=db.Update(func(d database.Tx)error{
		if err:=dbPutUtxoViewScoped(d,view,m);err!=nil{return err}
		return dbRemoveSpendJournalEntry(d,block.Hash())
	})
	if err!=nil{t.Fatal(err)}
	view=read(r,out,another)
	assert(view.LookupEntry(r),previous,33)
	assert(view.LookupEntry(another),next,33)
	if view.LookupEntry(out)!=nil{t.Fatal("F output remained after undo")}
	if err=db.View(func(d database.Tx)error{
		bucket:=d.Metadata().Bucket(utxoSetBucketName)
		bad:=NewUtxoViewpoint()
		bad.entries[r]=nil
		if err:=checkDevNativeDetachOut(d,bucket,receipt.outpoint(),receipt.mode,want,bad,m);err==nil{t.Fatal("known absent F row fell back to durable tip")}
		bad.addTxOut(r,next,false,33)
		if err:=checkDevNativeDetachOut(d,bucket,receipt.outpoint(),receipt.mode,want,bad,m);err==nil{t.Fatal("wrong F row fell back to durable tip")}
		return nil
	});err!=nil{t.Fatal(err)}
}
