package blockchain

import (
	"bytes"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

// nativeXAPParentUTXOReader is an owned-read boundary for native transaction
// preparation and commit. Construct it inside a database read transaction
// while holding the chain lock for the exact parent. Never retain the reader
// beyond that transaction. It neither fills the live cache nor performs I/O
// to an external indexer. The selected storage codec is instance-scoped.
type nativeXAPParentUTXOReader struct {
	cache   *utxoCache
	dbTx    database.Tx
	bucket  database.Bucket
	storage *devBTCNativeMContext
}

func (b *BlockChain) nativeXAPParentUTXOs(dbTx database.Tx, storage *devBTCNativeMContext) (*nativeXAPParentUTXOReader, error) {
	if b == nil || b.utxoCache == nil || dbTx == nil {
		return nil, AssertError("missing native XAP parent UTXO context")
	}
	bucket := dbTx.Metadata().Bucket(utxoSetBucketName)
	if bucket == nil {
		return nil, AssertError("missing native XAP parent UTXO bucket")
	}
	return &nativeXAPParentUTXOReader{cache: b.utxoCache, dbTx: dbTx, bucket: bucket, storage: storage}, nil
}

func (r *nativeXAPParentUTXOReader) read(id wire.OutPoint) (*UtxoEntry, error) {
	// A known nil or spent cache row is authoritative. Never fall back
	// to the database over a cached tombstone.
	entry, found := r.cache.cachedEntries.get(id)
	if !found {
		var err error
		entry, err = dbFetchUtxoEntryForNative(r.dbTx, r.bucket, id, r.storage)
		if err != nil {
			return nil, err
		}
	}
	if entry == nil {
		return nil, nil
	}
	owned := entry.Clone()
	// Legacy Clone shares ordinary scripts. The native preparation must
	// own ALL predecessor bytes, including the ordinary fee inputs.
	owned.pkScript = bytes.Clone(owned.pkScript)
	return owned, nil
}

// loadInputs loads the actual ordered prevouts into the candidate view.
// Tier-specific authentication, maturity, proof and fees are not performed
// here. Callers must still establish those facts before connecting any spend.
func (r *nativeXAPParentUTXOReader) loadInputs(view *UtxoViewpoint, tx *wire.MsgTx, height int32) ([]SpentTxOut, error) {
	if view == nil || tx == nil || height <= 0 || len(tx.TxIn) == 0 {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	for _, in := range tx.TxIn {
		if in == nil {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
	}
	for _, out := range tx.TxOut {
		if out == nil {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
	}
	rows := make([]SpentTxOut, len(tx.TxIn))
	entries := make(map[wire.OutPoint]*UtxoEntry, len(tx.TxIn))
	id := tx.TxHash()
	for i, in := range tx.TxIn {
		if in.PreviousOutPoint.Hash == id {
			return nil, ruleError(ErrBadTxInput, "invalid native XAP predecessor")
		}
		outpoint := in.PreviousOutPoint
		if _, duplicate := entries[outpoint]; duplicate {
			return nil, ruleError(ErrDuplicateTxInputs, "duplicate native XAP predecessor")
		}
		// The working view is authoritative once a candidate has touched
		// an outpoint. In particular, never restore a spent or nil row from
		// the durable parent while preparing another transaction in the block.
		entry, known := view.entries[outpoint]
		if !known {
			var err error
			entry, err = r.read(outpoint)
			if err != nil {
				return nil, err
			}
		}
		if entry == nil || entry.IsSpent() || entry.BlockHeight() < 0 || entry.BlockHeight() >= height {
			return nil, ruleError(ErrMissingTxOut, "native XAP predecessor unavailable at candidate parent")
		}
		entries[outpoint] = entry
		rows[i] = entry.spentOutput()
		rows[i].PkScript = bytes.Clone(rows[i].PkScript)
	}
	// Publish only after every predecessor has been loaded successfully.
	for outpoint, entry := range entries {
		view.entries[outpoint] = entry
	}
	return rows, nil
}

// checkOutputs prevents overwriting live UTXOs. Check native output IDs
// even for unspendable D3 exports: they are real vouts but must never have
// a live source-chain row. Ordinary OP_RETURN outputs remain omitted.
func (r *nativeXAPParentUTXOReader) checkOutputs(tx *btcutil.Tx) error {
	if tx == nil || tx.MsgTx() == nil {
		return wire.ErrInvalidNativeXAPFrame
	}
	msg := tx.MsgTx()
	for i, out := range msg.TxOut {
		if out == nil {
			return wire.ErrInvalidNativeXAPFrame
		}
		if !msg.IsNativeXAP() && txscript.IsUnspendable(out.PkScript) {
			continue
		}
		entry, err := r.read(wire.OutPoint{Hash: *tx.Hash(), Index: uint32(i)})
		if err != nil {
			return err
		}
		if entry != nil && !entry.IsSpent() {
			return ruleError(ErrOverwriteTx, "native XAP candidate would overwrite a live output")
		}
	}
	return nil
}

// connectVerifiedNativeXAPBlock applies an entire checked native spend vector
// through the existing input, fee and UTXO APIs. The caller owns the scratch
// view and has authenticated the original block, exact Fulls and parent
// registry before calling. No source query or proof bypass is performed here.
// This currently serves the controlled native-only spend blocks; the normal
// block validator must still perform its own admission and branch checks.
func (b *BlockChain) connectVerifiedNativeXAPBlock(node *blockNode, block *btcutil.Block,
	view *UtxoViewpoint, spends []*nativeXAPCheckedSpend) ([]SpentTxOut, error) {
	if node == nil || node.parent == nil || block == nil || view == nil ||
		block.Height() != node.height || *block.Hash() != node.hash || *view.BestHash() != node.parent.hash ||
		block.MsgBlock().Header.PrevBlock != node.parent.hash {
		return nil, AssertError("native XAP spend block is not bound to its parent")
	}
	txs := block.Transactions()
	if len(spends) == 0 || len(txs) != len(spends)+1 || txs[0] == nil || !IsCoinBase(txs[0]) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	if err := CheckTransactionSanity(txs[0]); err != nil {
		return nil, err
	}
	seenTx := make(map[chainhash.Hash]struct{}, len(txs))
	for _, tx := range txs {
		if tx == nil || tx.MsgTx() == nil {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
		id := *tx.Hash()
		if _, duplicate := seenTx[id]; duplicate {
			return nil, ruleError(ErrOverwriteTx, "duplicate native block transaction")
		}
		seenTx[id] = struct{}{}
		for i := range tx.MsgTx().TxOut {
			if row := view.LookupEntry(wire.OutPoint{Hash: id, Index: uint32(i)}); row != nil && !row.IsSpent() {
				return nil, ruleError(ErrOverwriteTx, "native block would overwrite a live output")
			}
		}
	}
	// All current native relations consume mature parent outputs, not
	// outputs created by another transaction in this candidate.
	// Install and check the complete vector before changing any UTXO.
	installed := make([]chainhash.Hash, 0, len(spends))
	defer func() {
		for _, id := range installed {
			delete(view.nativeSpends, id)
		}
	}()
	for i, spend := range spends {
		member := txs[i+1]
		if member == nil {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
		if err := view.installCheckedNativeXAPSpend(member, node.height, spend); err != nil {
			return nil, err
		}
		installed = append(installed, *member.Hash())
	}
	if b.chainParams.ContractsActive(node.height) {
		if err := b.validateContractBlockFor(block, view, false); err != nil {
			return nil, err
		}
	}
	var journal []SpentTxOut
	// Reuse the normal block's fee, sigop, script and state execution
	// after the controlled caller has independently authenticated admission.
	if err := b.checkConnectBlockTransactions(node, block, view, &journal, nil); err != nil {
		return nil, err
	}
	return journal, nil
}

func (b *BlockChain) nativeXAPLiveParentLocked(height int32, hash chainhash.Hash) (*blockNode, error) {
	if b.posDurabilityErr != nil {
		return nil, b.posDurabilityErr
	}
	tip, best := b.bestChain.Tip(), b.BestSnapshot()
	if tip == nil || best == nil || tip.height != height || tip.hash != hash ||
		best.Height != height || best.Hash != hash {
		return nil, nativeXAPParentNotReady(tip, errDevBTCNativeMUnavailable)
	}
	return tip, nil
}

func checkNativeXAPDurableParent(dbTx database.Tx, parent *blockNode) error {
	if dbTx == nil || parent == nil || parent.height < 0 {
		return AssertError("missing native XAP durable parent")
	}
	best, err := deserializeBestChainState(dbTx.Metadata().Get(chainStateKeyName))
	if err != nil {
		return err
	}
	if best.hash != parent.hash || best.height != uint32(parent.height) ||
		!bytes.Equal(dbFetchUtxoStateConsistency(dbTx), parent.hash[:]) {
		return nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
	}
	return nil
}

// readNativeXAPSpendView takes an isolated canonical-parent snapshot without
// hydrating or modifying the UTXO cache. The proof caller may use this for
// scratch application, but must not interpret it as an admission verdict.
func (b *BlockChain) readNativeXAPSpendView(parentHeight int32, parentHash chainhash.Hash,
	best *BestState, tx *btcutil.Tx, storage *devBTCNativeMContext, ctx wire.NativeXAPContext,
	registrations []nativeXAPAcceptedPrevious, deployments []nativeXAPDeploymentRef,
	slots map[byte]uint32) (*UtxoViewpoint, *blockNode, *nativeXAPParentSnapshot, error) {
	if b == nil || best == nil || tx == nil || parentHeight == 1<<31-1 {
		return nil, nil, nil, errDevBTCNativeMUnavailable
	}
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()
	parent, err := b.nativeXAPLiveParentLocked(parentHeight, parentHash)
	if err != nil {
		return nil, nil, nil, err
	}
	if b.BestSnapshot() != best {
		return nil, nil, nil, nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
	}
	view := NewUtxoViewpoint()
	view.SetBestHash(&parent.hash)
	var accepted *nativeXAPParentSnapshot
	err = b.db.View(func(dbTx database.Tx) error {
		if err := checkNativeXAPDurableParent(dbTx, parent); err != nil {
			return err
		}
		reader, err := b.nativeXAPParentUTXOs(dbTx, storage)
		if err != nil {
			return err
		}
		if _, err := reader.loadInputs(view, tx.MsgTx(), parent.height+1); err != nil {
			return err
		}
		if err := reader.checkOutputs(tx); err != nil {
			return err
		}
		accepted, err = b.nativeXAPParentSnapshotFromView(dbTx, parent, ctx, view, tx.MsgTx().TxIn,
			registrations, deployments, slots)
		return err
	})
	if err != nil {
		return nil, nil, nil, err
	}
	return view, parent, accepted, nil
}
