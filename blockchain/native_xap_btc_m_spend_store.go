package blockchain

import (
	"bytes"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

const devMToTHeight = devBTCNativeStockPOSV2Height + 3

var devMToTCommitKey = []byte("m-to-t/h35/commit/v1")

// One local record in the already pinned M receipt bucket, never a wire
// format or a second registration. It is written only in the same transaction
// as the verified spend's inputs, outputs, spend journal and canonical block.
type devMToTRecord struct {
	scope, block, parent, host, registration, spend, witness chainhash.Hash
	rawHash, outputHash, journalHash                          chainhash.Hash
}

type devMToTCommit struct {
	record devMToTRecord
	view   *UtxoViewpoint
}

func (c *devMToTCommit) put(dbTx database.Tx, m *devBTCNativeMContext) error {
	bucket := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
	if bucket == nil || !bytes.Equal(bucket.Get(devBTCNativeMScopeKey), c.record.scope[:]) ||
		bucket.Get(devMToTCommitKey) != nil {
		return devBTCNativeMCorruption("native M to T commit scope is absent or already occupied")
	}
	if err := bucket.Put(devMToTCommitKey, c.record.encode()); err != nil {
		return err
	}
	return dbPutUtxoViewScoped(dbTx, c.view, m)
}

func (r devMToTRecord) encode() []byte {
	var raw []byte
	for _, h := range [...]chainhash.Hash{r.scope, r.block, r.parent, r.host, r.registration,
		r.spend, r.witness, r.rawHash, r.outputHash, r.journalHash} {
		raw = append(raw, h[:]...)
	}
	return raw
}

func dbReadDevMToTRecord(dbTx database.Tx) (*devMToTRecord, error) {
	if dbTx == nil {
		return nil, nil
	}
	bucket := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
	if bucket == nil {
		return nil, nil
	}
	raw := bucket.Get(devMToTCommitKey)
	if raw == nil {
		return nil, nil
	}
	var r devMToTRecord
	fields := [...]*chainhash.Hash{&r.scope, &r.block, &r.parent, &r.host,
		&r.registration, &r.spend, &r.witness, &r.rawHash, &r.outputHash, &r.journalHash}
	if len(raw) != len(fields)*chainhash.HashSize {
		return nil, devBTCNativeMCorruption("malformed native M to T commit")
	}
	for i, p := range fields {
		*p = chainhash.Hash(raw[i*chainhash.HashSize : (i+1)*chainhash.HashSize])
		if *p == (chainhash.Hash{}) {
			return nil, devBTCNativeMCorruption("empty native M to T commit field")
		}
	}
	if !bytes.Equal(bucket.Get(devBTCNativeMScopeKey), r.scope[:]) ||
		r.block == r.parent || r.registration == r.spend || r.spend == r.witness {
		return nil, devBTCNativeMCorruption("native M to T commit scope or identities differ")
	}
	return &r, nil
}

func hasDevMToTBlock(block *wire.MsgBlock) bool {
	for _, tx := range block.Transactions {
		if tx.IsNativeXAPSemiSpend() {
			return true
		}
	}
	return false
}

// This is only the fixed developer fixture subset. The proof handoff also
// authenticates R and the asset basket, independently of these wire fields.
func devMToTMember(block *btcutil.Block) (*btcutil.Tx, error) {
	txs := block.Transactions()
	if block.Height() != devMToTHeight || len(txs) != 2 || !IsCoinBase(txs[0]) ||
		txs[0].MsgTx().IsNativeXAP() || !txs[1].MsgTx().IsNativeXAPSemiSpend() {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	msg := txs[1].MsgTx()
	if err := checkDevMToTMemberShape(msg); err != nil {
		return nil, err
	}
	return txs[1], nil
}

func checkDevMToTMemberShape(msg *wire.MsgTx) error {
	if !msg.IsNativeXAPSemiSpend() || msg.Version != wire.TxVersion || len(msg.TxIn) != 2 ||
		len(msg.TxOut) < 1 || len(msg.TxOut) > 2 || msg.TxIn[0].PreviousOutPoint.Index != 0 ||
		msg.TxIn[1].PreviousOutPoint.Index >= wire.AnchorTxOutIndex || len(msg.TxOut[0].Assets) != 2 {
		return wire.ErrInvalidNativeXAPFrame
	}
	if _, err := wire.EncodeNativeXAPBTCInboundTOutput(msg.TxOut[0], wire.MaxBlockPayload); err != nil {
		return err
	}
	if len(msg.TxOut) == 2 {
		change := msg.TxOut[1]
		if change.Value <= 0 || len(change.Assets) != 0 || change.SAssets != nil || !txscript.IsPayToTaproot(change.PkScript) {
			return wire.ErrInvalidNativeXAPFrame
		}
	}
	return nil
}

func devMToTSatFee(tx *wire.MsgTx, funding int64) (int64, error) {
	// The independently checked archived R:0 contributes no native sats.
	// Keep the existing native money bound and count every literal output.
	if _, ok := addNativeXAPSatValue(0, funding); !ok || funding == 0 {
		return 0, ruleError(ErrBadTxOutValue, "invalid ordinary native M to T funding")
	}
	var total int64
	for _, out := range tx.TxOut {
		var ok bool
		total, ok = addNativeXAPSatValue(total, out.Value)
		if !ok {
			return 0, ruleError(ErrBadTxOutValue, "invalid native M to T output value")
		}
	}
	if funding <= total {
		return 0, ruleError(ErrBadFees, "the controlled native M to T spend requires positive real sats fees")
	}
	return funding - total, nil
}

// dbDevMToTOrigin checks the actual ancestor pair and the old, unchanged
// bonded registration before inspecting either a live UTXO or typed STXO.
func (b *BlockChain) dbDevMToTOrigin(dbTx database.Tx, parent *blockNode, host, id chainhash.Hash) (*devBTCNativeMOperation, error) {
	m := b.devBTCNativeM
	bucket := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
	if m == nil || m.mode != wire.PrivacyModeSemi || m.firstHeight != devBTCNativeStockPOSV2Height ||
		m.version != wire.TxVersion || parent == nil || parent.height != devMToTHeight-1 || parent.parent == nil ||
		bucket == nil || !bytes.Equal(bucket.Get(devBTCNativeMScopeKey), m.dbScope()) {
		return nil, errDevBTCNativeMUnavailable
	}
	r, err := dbReadDevBTCNativeMReceipt(bucket, host, wire.PrivacyModeSemi)
	if err != nil {
		return nil, err
	}
	owner := parent.parent
	if r == nil || r.id != id || r.slot != 1 || r.height != owner.height || r.block != owner.hash || !r.onParentBranch(parent) {
		return nil, errDevBTCNativeMUnavailable
	}
	stock, err := dbFetchOwnedDevBTCNativeMBlock(dbTx, &owner.hash)
	if err != nil {
		return nil, err
	}
	stock.SetHeight(owner.height)
	if len(stock.Transactions()) != 2 {
		return nil, errDevBTCNativeMUnavailable
	}
	prepared, err := b.dbCommittedDevBTCNativeM(dbTx, owner, stock, false)
	if err != nil {
		return nil, err
	}
	op := prepared.nativeMAt(int(r.slot))
	if op == nil || op.output == nil || op.receipt.id != id || op.receipt.origin.host != host {
		return nil, devBTCNativeMCorruption("native M to T birth does not match its actual FE slot")
	}
	return op, nil
}

func checkDevMToTUndo(m *devBTCNativeMContext, op *devBTCNativeMOperation, tx *wire.MsgTx, stxos []SpentTxOut, maturity uint16) error {
	if len(stxos) != 2 || stxos[0].SAssets == nil || stxos[1].SAssets != nil || len(stxos[1].Assets) != 0 ||
		stxos[1].Height != devMToTHeight-4 || !txscript.IsPayToTaproot(stxos[1].PkScript) ||
		stxos[1].IsCoinBase && devMToTHeight-stxos[1].Height < int32(maturity) {
		return devBTCNativeMCorruption("native M to T journal does not match the fixed two inputs")
	}
	a := stxos[0]
	got, gotErr := m.encodeStoredNativeM(&wire.TxOut{Value: a.Amount, Assets: a.Assets,
		PkScript: a.PkScript, SAssets: a.SAssets}, a.Height, a.IsCoinBase)
	want, wantErr := m.encodeStoredNativeM(op.output, op.receipt.height, false)
	if gotErr != nil || wantErr != nil || !bytes.Equal(got, want) {
		return devBTCNativeMCorruption("native M to T journal R:0 differs from the archived birth")
	}
	_, err := devMToTSatFee(tx, stxos[1].Amount)
	return err
}

func dbCheckDevMToTUTXO(dbTx database.Tx, id wire.OutPoint, raw []byte) error {
	r, err := dbReadDevMToTRecord(dbTx)
	if err != nil {
		return err
	}
	if r == nil || id.Index != 0 || r.spend != id.Hash || r.outputHash != chainhash.HashH(raw) {
		return devBTCNativeMCorruption("native T UTXO has no matching committed M to T output")
	}
	hash, err := dbFetchHashByHeight(dbTx, devMToTHeight)
	if err != nil || *hash != r.block {
		return devBTCNativeMCorruption("native M to T UTXO is not on the canonical index")
	}
	return nil
}

// dbCheckDevMToTCommit is canonical-only undo/restart evidence. It never
// calls a proof source and never supplies an admission plan for archived FF.
func (b *BlockChain) dbCheckDevMToTCommit(dbTx database.Tx, node *blockNode, block *btcutil.Block,
	detachView *UtxoViewpoint, checkChange bool) error {
	if node == nil || node.parent == nil || !b.bestChain.Contains(node) || node.height != devMToTHeight ||
		*block.Hash() != node.hash || block.MsgBlock().Header.PrevBlock != node.parent.hash {
		return devBTCNativeMCorruption("native M to T block is not its canonical occurrence")
	}
	r, err := dbReadDevMToTRecord(dbTx)
	if err != nil {
		return err
	}
	member, memberErr := devMToTMember(block)
	raw, rawErr := block.Bytes()
	if r == nil || memberErr != nil || rawErr != nil || r.rawHash != chainhash.HashH(raw) ||
		r.block != node.hash || r.parent != node.parent.hash || r.spend != *member.Hash() ||
		r.witness != *member.WitnessHash() || r.registration != member.MsgTx().TxIn[0].PreviousOutPoint.Hash {
		return devBTCNativeMCorruption("canonical native M to T raw bytes and commit do not match")
	}
	ctx, _, native := member.MsgTx().NativeXAPFields()
	if !native || b.devBTCNativeM == nil || b.devBTCNativeM.scope != r.scope || ctx != b.devBTCNativeM.target {
		return devBTCNativeMCorruption("canonical native M to T profile differs")
	}
	op, err := b.dbDevMToTOrigin(dbTx, node.parent, r.host, r.registration)
	if err != nil {
		return err
	}
	m := b.devBTCNativeM
	stxos, err := dbFetchSpendJournalEntryScoped(dbTx, block, m)
	if err != nil {
		return err
	}
	if err := checkDevMToTUndo(m, op, member.MsgTx(), stxos, b.chainParams.CoinbaseMaturity); err != nil {
		return err
	}
	journal, err := serializeSpendJournalEntryWithNativeM(stxos, m.encodeStoredNativeM)
	if err != nil || r.journalHash != chainhash.HashH(journal) {
		return devBTCNativeMCorruption("canonical native M to T journal changed")
	}
	utxos := dbTx.Metadata().Bucket(utxoSetBucketName)
	if utxos == nil {
		return devBTCNativeMCorruption("missing native M to T UTXO bucket")
	}
	for _, in := range member.MsgTx().TxIn {
		key := outpointKey(in.PreviousOutPoint)
		present := utxos.Get(*key) != nil
		recycleOutpointKey(key)
		if present {
			return devBTCNativeMCorruption("canonical native M to T input was not debited")
		}
	}
	asset := wire.OutPoint{Hash: r.spend}
	key := outpointKey(asset)
	want, err := serializeStoredNativeT(member.MsgTx().TxOut[0], node.height, false)
	same := err == nil && bytes.Equal(utxos.Get(*key), want)
	recycleOutpointKey(key)
	if !same || dbCheckDevMToTUTXO(dbTx, asset, want) != nil {
		return devBTCNativeMCorruption("canonical native M to T asset UTXO differs")
	}
	// A later plain spend may have used the change. Verify it only at the
	// actual h35 cut, using the owned undo view before current-block inputs.
	if checkChange && len(member.MsgTx().TxOut) == 2 {
		if detachView != nil && *detachView.BestHash() != node.hash {
			return devBTCNativeMCorruption("native M to T detach view is not at the spend")
		}
		id := wire.OutPoint{Hash: r.spend, Index: 1}
		out := member.MsgTx().TxOut[1]
		want, err := serializeUtxoEntry(NewUtxoEntry(out, node.height, false))
		if err != nil {
			return err
		}
		if detachView != nil {
			if row, ok := detachView.entries[id]; ok {
				if row == nil || row.IsSpent() || row.IsNativeXAPTransparent() || row.sAssets != nil {
					return devBTCNativeMCorruption("native M to T change is missing in the detach view")
				}
				got, err := serializeUtxoEntry(row)
				if err != nil || !bytes.Equal(got, want) {
					return devBTCNativeMCorruption("native M to T change differs in the detach view")
				}
				return nil
			}
		}
		key := outpointKey(id)
		same := bytes.Equal(utxos.Get(*key), want)
		recycleOutpointKey(key)
		if !same {
			return devBTCNativeMCorruption("canonical native M to T change differs")
		}
	}
	return nil
}
