// Copyright (c) 2015-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"bytes"
	"fmt"
	"unsafe"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

// txoFlags is a bitmask defining additional information and state for a
// transaction output in a utxo view.
type txoFlags uint8

const (
	// tfCoinBase indicates that a txout was contained in a coinbase tx.
	tfCoinBase txoFlags = 1 << iota

	// tfSpent indicates that a txout is spent.
	tfSpent

	// tfModified indicates that a txout has been modified since it was
	// loaded.
	tfModified

	// tfFresh indicates that the entry is fresh.  This means that the parent
	// view never saw this entry.  Note that tfFresh is a performance
	// optimization with which we can erase entries that are fully spent if we
	// know we do not need to commit them.  It is always safe to not mark
	// tfFresh if that condition is not guaranteed.
	tfFresh

	// tfNativeXAPTransparent identifies a native T birth. The public assets
	// themselves have no such flag or distinguishing shape.
	tfNativeXAPTransparent
)

// UtxoEntry houses details about an individual transaction output in a utxo
// view such as whether or not it was contained in a coinbase tx, the height of
// the block that contains the tx, whether or not it is spent, its public key
// script, and how much it pays.
type UtxoEntry struct {
	// NOTE: Additions, deletions, or modifications to the order of the
	// definitions in this struct should not be changed without considering
	// how it affects alignment on 64-bit platforms.  The current order is
	// specifically crafted to result in minimal padding.  There will be a
	// lot of these in memory, so a few extra bytes of padding adds up.

	amount      int64
	txAssets    wire.TxAssets
	pkScript    []byte // The public key script for the output.
	sAssets     *wire.SOutput
	blockHeight int32 // Height of block containing tx.

	// packedFlags contains additional info about output such as whether it
	// is a coinbase, whether it is spent, and whether it has been modified
	// since it was loaded.  This approach is used in order to reduce memory
	// usage since there will be a lot of these in memory.
	packedFlags txoFlags
}

// isModified returns whether or not the output has been modified since it was
// loaded.
func (entry *UtxoEntry) isModified() bool {
	return entry.packedFlags&tfModified == tfModified
}

// isFresh returns whether or not it's certain the output has never previously
// been stored in the database.
func (entry *UtxoEntry) isFresh() bool {
	return entry.packedFlags&tfFresh == tfFresh
}

// memoryUsage returns the memory usage in bytes of for the utxo entry.
// It returns 0 for a nil entry.
func (entry *UtxoEntry) memoryUsage() uint64 {
	if entry == nil {
		return 0
	}

	size := baseEntrySize + uint64(cap(entry.pkScript))
	if s := entry.sAssets; s != nil {
		size += uint64(unsafe.Sizeof(*s)) + uint64(cap(s.Disclosure)) + uint64(cap(s.Recovery))
	}
	return size
}

// IsCoinBase returns whether or not the output was contained in a coinbase
// transaction.
func (entry *UtxoEntry) IsCoinBase() bool {
	return entry.packedFlags&tfCoinBase == tfCoinBase
}

// BlockHeight returns the height of the block containing the output.
func (entry *UtxoEntry) BlockHeight() int32 {
	return entry.blockHeight
}

// IsSpent returns whether or not the output has been spent based upon the
// current state of the unspent transaction output view it was obtained from.
func (entry *UtxoEntry) IsSpent() bool {
	return entry.packedFlags&tfSpent == tfSpent
}

// Spend marks the output as spent.  Spending an output that is already spent
// has no effect.
func (entry *UtxoEntry) Spend() {
	// Nothing to do if the output is already spent.
	if entry.IsSpent() {
		return
	}

	// Mark the output as spent and modified.
	entry.packedFlags |= tfSpent | tfModified
}

// Amount returns the amount of the output.
func (entry *UtxoEntry) Amount() int64 {
	return entry.amount
}

func (entry *UtxoEntry) TxAssets() wire.TxAssets {
	if entry.IsNativeXAPTransparent() {
		return entry.txAssets.Clone()
	}
	return entry.txAssets
}

// IsNativeXAPTransparent reports local native T provenance, not a script,
// ticker or spendability judgment.
func (entry *UtxoEntry) IsNativeXAPTransparent() bool {
	return entry != nil && entry.packedFlags&tfNativeXAPTransparent != 0
}

// markNativeXAPTransparent is reserved for a checked native birth, not a
// generic TxOut or asset projection.
func (entry *UtxoEntry) markNativeXAPTransparent() {
	entry.pkScript = bytes.Clone(entry.pkScript)
	entry.packedFlags |= tfNativeXAPTransparent
}

// SAssets returns the native typed payload, or nil for ordinary outputs.
// A caller does not own the UTXO entry's original storage.
func (entry *UtxoEntry) SAssets() *wire.SOutput {
	return entry.sAssets.Clone()
}

// PkScript returns the public key script for the output.
func (entry *UtxoEntry) PkScript() []byte {
	if entry.sAssets != nil || entry.IsNativeXAPTransparent() {
		return bytes.Clone(entry.pkScript)
	}
	return entry.pkScript
}

// Clone preserves the ordinary script-sharing behavior and owns the typed
// native output data, including the script that binds the actual output.
func (entry *UtxoEntry) Clone() *UtxoEntry {
	if entry == nil {
		return nil
	}

	copyOf := *entry
	copyOf.txAssets = entry.txAssets.Clone()
	copyOf.sAssets = entry.sAssets.Clone()
	copyOf.pkScript = entry.PkScript()
	return &copyOf
}

// replaceOutput updates both alternatives. An ordinary replacement cannot
// retain the previous output's native provenance or payload.
func (entry *UtxoEntry) replaceOutput(out *wire.TxOut, ownScript bool) {
	entry.packedFlags &^= tfNativeXAPTransparent
	entry.amount = out.Value
	entry.txAssets = out.Assets.Clone()
	entry.sAssets = out.SAssets.Clone()
	entry.pkScript = out.PkScript
	if ownScript {
		// Preserve the cache's exact-capacity script copy and accounting.
		entry.pkScript = make([]byte, len(out.PkScript))
		copy(entry.pkScript, out.PkScript)
	} else if entry.sAssets != nil {
		entry.pkScript = bytes.Clone(entry.pkScript)
	}
}

func (entry *UtxoEntry) spentOutput() SpentTxOut {
	return SpentTxOut{Amount: entry.amount, Assets: entry.txAssets.Clone(), SAssets: entry.sAssets.Clone(),
		PkScript: entry.PkScript(), Height: entry.blockHeight, IsCoinBase: entry.IsCoinBase(),
		NativeT: entry.IsNativeXAPTransparent()}
}

func rejectLegacyNativeMInput(entry *UtxoEntry) error {
	if entry != nil && (entry.sAssets != nil || entry.IsNativeXAPTransparent()) {
		return ruleError(ErrBadTxInput, "native XAP typed output cannot be spent by legacy validation")
	}
	return nil
}

// NewUtxoEntry returns a new UtxoEntry built from the arguments.
func NewUtxoEntry(
	txOut *wire.TxOut, blockHeight int32, isCoinbase bool) *UtxoEntry {
	var cbFlag txoFlags
	if isCoinbase {
		cbFlag |= tfCoinBase
	}

	entry := &UtxoEntry{blockHeight: blockHeight, packedFlags: cbFlag}
	entry.replaceOutput(txOut, false)
	return entry
}

// UtxoViewpoint represents a view into the set of unspent transaction outputs
// from a specific point of view in the chain.  For example, it could be for
// the end of the main chain, some point in the history of the main chain, or
// down a side chain.
//
// The unspent outputs are needed by other transactions for things such as
// script validation and double spend prevention.
type UtxoViewpoint struct {
	// Node-local tariff context for relay and mining, never serialized.
	plan     planConfig
	entries  map[wire.OutPoint]*UtxoEntry
	bestHash chainhash.Hash
	// Ephemeral verified native spends for this exact candidate parent.
	nativeSpends map[chainhash.Hash]*nativeXAPCheckedSpend
	// Verified effects survive execution only until the next parent change.
	nativeBlock *nativeXAPBlockEffects
}

// BestHash returns the hash of the best block in the chain the view currently
// represents.
func (view *UtxoViewpoint) BestHash() *chainhash.Hash {
	return &view.bestHash
}

// SetBestHash sets the hash of the best block in the chain the view currently
// represents.
func (view *UtxoViewpoint) SetBestHash(hash *chainhash.Hash) {
	if view.bestHash != *hash {
		view.nativeSpends = nil
		view.nativeBlock = nil
	}
	view.bestHash = *hash
}

// LookupEntry returns information about a given transaction output according to
// the current state of the view.  It will return nil if the passed output does
// not exist in the view or is otherwise not available such as when it has been
// disconnected during a reorg.
func (view *UtxoViewpoint) LookupEntry(outpoint wire.OutPoint) *UtxoEntry {
	return view.entries[outpoint]
}

// FetchPrevOutput fetches the previous output referenced by the passed
// outpoint. This is identical to the LookupEntry method, but it returns a
// wire.TxOut instead.
//
// NOTE: This is an implementation of the txscript.PrevOutputFetcher interface.
func (view *UtxoViewpoint) FetchPrevOutput(op wire.OutPoint) *wire.TxOut {
	prevOut := view.entries[op]
	if prevOut == nil {
		return nil
	}

	return &wire.TxOut{
		Value:    prevOut.amount,
		Assets:   prevOut.TxAssets(),
		PkScript: prevOut.PkScript(),
		SAssets:  prevOut.sAssets.Clone(),
	}
}

// addTxOut adds the specified output to the view if it is not provably
// unspendable.  When the view already has an entry for the output, it will be
// marked unspent.  All fields will be updated for existing entries since it's
// possible it has changed during a reorg.
func (view *UtxoViewpoint) addTxOut(outpoint wire.OutPoint, txOut *wire.TxOut, isCoinBase bool, blockHeight int32) {
	// Don't add provably unspendable outputs.
	if txscript.IsUnspendable(txOut.PkScript) {
		return
	}

	// Update existing entries.  All fields are updated because it's
	// possible (although extremely unlikely) that the existing entry is
	// being replaced by a different transaction with the same hash.  This
	// is allowed so long as the previous transaction is fully spent.
	entry := view.LookupEntry(outpoint)
	if entry == nil {
		entry = new(UtxoEntry)
		view.entries[outpoint] = entry
	}

	entry.replaceOutput(txOut, false)
	entry.blockHeight = blockHeight
	entry.packedFlags = tfFresh | tfModified
	if isCoinBase {
		entry.packedFlags |= tfCoinBase
	}
}

// AddTxOut adds the specified output of the passed transaction to the view if
// it exists and is not provably unspendable.  When the view already has an
// entry for the output, it will be marked unspent.  All fields will be updated
// for existing entries since it's possible it has changed during a reorg.
func (view *UtxoViewpoint) AddTxOut(tx *btcutil.Tx, txOutIdx uint32, blockHeight int32) {
	// Can't add an output for an out of bounds index.
	if txOutIdx >= uint32(len(tx.MsgTx().TxOut)) {
		return
	}

	// Update existing entries.  All fields are updated because it's
	// possible (although extremely unlikely) that the existing entry is
	// being replaced by a different transaction with the same hash.  This
	// is allowed so long as the previous transaction is fully spent.
	prevOut := wire.OutPoint{Hash: *tx.Hash(), Index: txOutIdx}
	txOut := tx.MsgTx().TxOut[txOutIdx]
	view.addTxOut(prevOut, txOut, IsCoinBase(tx), blockHeight)
}

// AddTxOuts adds all outputs in the passed transaction which are not provably
// unspendable to the view.  When the view already has entries for any of the
// outputs, they are simply marked unspent.  All fields will be updated for
// existing entries since it's possible it has changed during a reorg.
func (view *UtxoViewpoint) AddTxOuts(tx *btcutil.Tx, blockHeight int32) {
	// Loop all of the transaction outputs and add those which are not
	// provably unspendable.
	isCoinBase := IsCoinBase(tx)
	prevOut := wire.OutPoint{Hash: *tx.Hash()}
	for txOutIdx, txOut := range tx.MsgTx().TxOut {
		// Update existing entries.  All fields are updated because it's
		// possible (although extremely unlikely) that the existing
		// entry is being replaced by a different transaction with the
		// same hash.  This is allowed so long as the previous
		// transaction is fully spent.
		prevOut.Index = uint32(txOutIdx)
		view.addTxOut(prevOut, txOut, isCoinBase, blockHeight)
	}
}

// connectTransaction updates the view by adding all new utxos created by the
// passed transaction and marking all utxos that the transactions spend as
// spent.  In addition, when the 'stxos' argument is not nil, it will be updated
// to append an entry for each spent txout.  An error will be returned if the
// view does not contain the required utxos.
func (view *UtxoViewpoint) connectTransaction(tx *btcutil.Tx, blockHeight int32, stxos *[]SpentTxOut) error {
	if tx.MsgTx().IsNativeXAP() {
		checked := view.nativeSpends[*tx.Hash()]
		if err := view.checkNativeXAPCheckedSpend(tx, blockHeight, checked); err != nil {
			return err
		}
		rows, err := view.connectPreparedNativeXAPSpend(tx, blockHeight, checked.slots, checked.inputs)
		if err != nil {
			return err
		}
		if stxos != nil {
			*stxos = append(*stxos, rows...)
		}
		delete(view.nativeSpends, *tx.Hash())
		return nil
	}
	if tx.MsgTx().HasSUTXOOutputs() {
		return ruleError(ErrBadTxOutValue, wire.ErrUnencodedSUTXOOutput.Error())
	}
	// Coinbase and SatoshiNet anchor transactions create outputs without
	// consuming entries from the local UTXO set.
	if !transactionConsumesSpendJournal(tx.MsgTx(), IsCoinBase(tx)) {
		view.AddTxOuts(tx, blockHeight)
		return nil
	}

	// Spend the referenced utxos by marking them spent in the view and,
	// if a slice was provided for the spent txout details, append an entry
	// to it.
	for _, txIn := range tx.MsgTx().TxIn {
		// Ensure the referenced utxo exists in the view.  This should
		// never happen unless there is a bug is introduced in the code.
		entry := view.entries[txIn.PreviousOutPoint]
		if entry == nil {
			return AssertError(fmt.Sprintf("view missing input %v",
				txIn.PreviousOutPoint))
		}
		if err := rejectLegacyNativeMInput(entry); err != nil {
			return err
		}

		// Only create the stxo details if requested.
		if stxos != nil {
			// Populate the stxo details using the utxo entry.
			*stxos = append(*stxos, entry.spentOutput())
		}

		// Mark the entry as spent.  This is not done until after the
		// relevant details have been accessed since spending it might
		// clear the fields from memory in the future.
		entry.Spend()
	}

	// Add the transaction's outputs as available utxos.
	view.AddTxOuts(tx, blockHeight)
	return nil
}

// connectTransactions updates the view by adding all new utxos created by all
// of the transactions in the passed block, marking all utxos the transactions
// spend as spent, and setting the best hash for the view to the passed block.
// In addition, when the 'stxos' argument is not nil, it will be updated to
// append an entry for each spent txout.
func (view *UtxoViewpoint) connectTransactions(block *btcutil.Block, stxos *[]SpentTxOut) error {
	for _, tx := range block.Transactions() {
		err := view.connectTransaction(tx, block.Height(), stxos)
		if err != nil {
			return err
		}
	}

	// Update the best hash for view to include this block since all of its
	// transactions have been connected.
	view.SetBestHash(block.Hash())
	return nil
}

// fetchEntryByHash attempts to find any available utxo for the given hash by
// searching the entire set of possible outputs for the given hash.  It checks
// the view first and then falls back to the database if needed.
func (view *UtxoViewpoint) fetchEntryByHash(db database.DB, hash *chainhash.Hash) (*UtxoEntry, error) {
	// First attempt to find a utxo with the provided hash in the view.
	prevOut := wire.OutPoint{Hash: *hash}
	for idx := uint32(0); idx < MaxOutputsPerBlock; idx++ {
		prevOut.Index = idx
		entry := view.LookupEntry(prevOut)
		if entry != nil {
			return entry, nil
		}
	}

	// Check the database since it doesn't exist in the view.  This will
	// often by the case since only specifically referenced utxos are loaded
	// into the view.
	var entry *UtxoEntry
	err := db.View(func(dbTx database.Tx) error {
		var err error
		entry, err = dbFetchUtxoEntryByHash(dbTx, hash)
		return err
	})
	return entry, err
}

// disconnectTransactions updates the view by removing all of the transactions
// created by the passed block, restoring all utxos the transactions spent by
// using the provided spent txo information, and setting the best hash for the
// view to the block before the passed block.
func (view *UtxoViewpoint) disconnectTransactions(db database.DB, block *btcutil.Block, stxos []SpentTxOut, native *devBTCNativeMContext) error {
	// Sanity check the correct number of stxos are provided.
	if len(stxos) != countSpentOutputs(block) {
		return AssertError("disconnectTransactions called with bad " +
			"spent transaction out information")
	}

	// Loop backwards through all transactions so everything is unspent in
	// reverse order.  This is necessary since transactions later in a block
	// can spend from previous ones.
	stxoIdx := len(stxos) - 1
	transactions := block.Transactions()
	for txIdx := len(transactions) - 1; txIdx > -1; txIdx-- {
		tx := transactions[txIdx]

		isCoinBase := txIdx == 0

		// Mark all of the spendable outputs originally created by the
		// transaction as spent.  It is instructive to note that while
		// the outputs aren't actually being spent here, rather they no
		// longer exist, since a pruned utxo set is used, there is no
		// practical difference between a utxo that does not exist and
		// one that has been spent.
		//
		// When the utxo does not already exist in the view, add an
		// entry for it and then mark it spent.  This is done because
		// the code relies on its existence in the view in order to
		// signal modifications have happened.
		// The scoped journal reader already authenticated the durable
		// commit. Retain the exact named route constraints at this
		// boundary; the actual UTXO inverse is shared by both routes.
		// F undo uses the same verified instance slot that decoded the durable
		// journal. Do not infer the slot from the candidate or route it through
		// the transparent D3 undo path. Admission/receipt gates are unchanged.
		if tx.MsgTx().IsNativeXAPSemiSpend() {
			if native == nil {
				return AssertError("native M rollback lacks its verified instance")
			}
			var slot byte
			switch {
			case native.mode == wire.PrivacyModeSemi && native.hasDevBTCNativeMStorage():
				slot = native.mStorage.spendChainSlot
			case native.indexedETHInbound() && native.semiVerifiers != nil && native.fManifest != nil:
				slot = native.fManifest.spendChainSlot
			default:
				return AssertError("native M rollback lacks its verified instance")
			}
			n := len(tx.MsgTx().TxIn)
			if n == 0 || stxoIdx+1 < n {
				return AssertError("incomplete native M rollback journal")
			}
			if native.semiVerifiers == nil {
				if err := checkDevMToTMemberShape(tx.MsgTx()); err != nil {
					return err
				}
			}
			rows := stxos[stxoIdx+1-n : stxoIdx+1]
			slots := nativeSpendLocalSlots(tx.MsgTx(), slot)
			if native.indexedETHInbound() && txscript.NativeSemiD3(tx.MsgTx()) {
				slots = native.fManifest.slots
			}
			err := view.disconnectCheckedNativeSpend(tx, block.Height(), slots, rows,
				func(i int, row SpentTxOut) error {
					if tagVin, conversion := tx.MsgTx().NativeXAPFTagVin(); conversion {
						if i != tagVin {
							if !row.NativeT || row.SAssets != nil || row.IsCoinBase || row.Amount != 0 ||
								len(row.Assets) == 0 || !txscript.IsPayToTaproot(row.PkScript) {
								return AssertError("native F conversion rollback requires its transparent predecessor")
							}
							return nil
						}
						if row.SAssets == nil || row.SAssets.Mode != wire.PrivacyModeFull ||
							row.NativeT || row.IsCoinBase || row.Amount != 0 || len(row.Assets) != 0 {
							return AssertError("native F conversion rollback requires its typed predecessor")
						}
						_, err := wire.ExtractNativeXAPFullLock(row.PkScript)
						return err
					}
					if native.semiVerifiers != nil {
						if !txscript.IsPayToTaproot(row.PkScript) || row.SAssets != nil && (row.SAssets.Mode != wire.PrivacyModeSemi || row.NativeT || row.IsCoinBase || row.Amount != 0 || len(row.Assets) != 0) {
							return AssertError("invalid indexed native M rollback journal")
						}
						return nil
					}
					if row.NativeT || i == 0 && (row.SAssets == nil || row.SAssets.Mode != wire.PrivacyModeSemi) ||
						i != 0 && row.SAssets != nil || !txscript.IsPayToTaproot(row.PkScript) {
						return AssertError("invalid native M rollback journal")
					}
					return nil
				})
			if err != nil {
				return err
			}
			stxoIdx -= n
			continue
		}
		if tx.MsgTx().IsNativeXAPFullMove() {
			if native == nil || native.fManifest == nil ||
				native.mode != wire.PrivacyModeFull && !(native.indexedETHInbound() && native.fullMoveVerifier != nil) {
				return AssertError("native F rollback lacks its verified instance")
			}
			n := len(tx.MsgTx().TxIn)
			if n == 0 || stxoIdx+1 < n {
				return AssertError("incomplete native F rollback journal")
			}
			rows := stxos[stxoIdx+1-n : stxoIdx+1]
			err := view.disconnectCheckedNativeSpend(tx, block.Height(), native.fManifest.slots, rows,
				func(i int, row SpentTxOut) error {
					msg := tx.MsgTx()
					stack := msg.TxIn[i].Witness
					if len(stack) != 2 || len(stack[1]) != 128 {
						return AssertError("invalid native F rollback witness")
					}
					if row.NativeT {
						if native.fullCreate == nil || row.SAssets != nil || row.Amount != 0 || len(row.Assets) != 2 ||
							len(msg.TxOut) != 1 || (len(stack[0]) != 64 && len(stack[0]) != 65) {
							return AssertError("invalid native T-to-F rollback predecessor")
						}
						return nil
					}
					if row.SAssets != nil && row.SAssets.Mode == wire.PrivacyModeSemi {
						if native.fullCreateM == nil || row.Amount != 0 || len(row.Assets) != 0 ||
							!txscript.IsPayToTaproot(row.PkScript) || len(msg.TxOut) != 1 || (len(stack[0]) != 64 && len(stack[0]) != 65) {
							return AssertError("invalid native M-to-F rollback predecessor")
						}
						return nil
					}
					if row.SAssets == nil || row.SAssets.Mode != wire.PrivacyModeFull || len(stack[0]) != 32 {
						return AssertError("native F rollback requires its typed predecessor")
					}
					_, err := wire.ExtractNativeXAPFullLock(row.PkScript)
					return err
				})
			if err != nil {
				return err
			}
			stxoIdx -= n
			continue
		}
		if tx.MsgTx().IsNativeXAP() && !tx.MsgTx().IsNativeXAPSemiSpend() && !IsAnchorTx(tx.MsgTx()) {
			n := len(tx.MsgTx().TxIn)
			if n == 0 || stxoIdx+1 < n {
				return AssertError("incomplete native T rollback journal")
			}
			rows := stxos[stxoIdx+1-n : stxoIdx+1]
			if native != nil && native.mode == devETHNativeTMode && !native.indexedETHInbound() && devETHNativeTLocalBlockSlot(block) {
				member, err := devETHNativeTLocalMember(block)
				if err != nil || txIdx != 1 || *member.Hash() != *tx.Hash() {
					return AssertError("native ETH T local undo does not match its exact member")
				}
				if _, err := encodeDevETHNativeTLocalUndo(rows); err != nil {
					return err
				}
			} else if native.hasDevTD3Block(block) {
				member, err := devTD3Member(block)
				if err != nil || txIdx != 1 || *member.Hash() != *tx.Hash() || len(rows) != 1 {
					return AssertError("native T undo does not match its exact D3 member")
				}
				if _, err := encodeDevTD3Undo(rows[0]); err != nil {
					return err
				}
			} else if native == nil || !isDevNativeTArrival(native.mode) && native.semiVerifiers == nil {
				return AssertError("native T rollback lacks its configured instance")
			}
			if err := view.disconnectCheckedNativeTransparentSpend(tx, block.Height(), rows); err != nil {
				return err
			}
			stxoIdx -= n
			continue
		}

		txHash := tx.Hash()
		prevOut := wire.OutPoint{Hash: *txHash}
		for txOutIdx, txOut := range tx.MsgTx().TxOut {
			if txscript.IsUnspendable(txOut.PkScript) {
				continue
			}

			prevOut.Index = uint32(txOutIdx)
			entry := view.entries[prevOut]
			if entry == nil {
				entry = NewUtxoEntry(txOut, block.Height(), isCoinBase)

				view.entries[prevOut] = entry
			}

			entry.Spend()
		}

		// Loop backwards through all of the transaction inputs (except
		// for the coinbase which has no inputs) and unspend the
		// referenced txos.  This is necessary to match the order of the
		// spent txout entries.
		if !transactionConsumesSpendJournal(tx.MsgTx(), isCoinBase) {
			continue
		}
		for txInIdx := len(tx.MsgTx().TxIn) - 1; txInIdx > -1; txInIdx-- {
			// Ensure the spent txout index is decremented to stay
			// in sync with the transaction input.
			stxo := &stxos[stxoIdx]
			stxoIdx--
			if stxo.SAssets != nil && (stxo.Height <= 0 || stxo.IsCoinBase || stxo.Amount != 0 || len(stxo.Assets) != 0) {
				return AssertError("invalid native M spent output metadata")
			}
			if stxo.NativeT {
				return AssertError("native T undo requires an authenticated native transparent spend")
			}

			// When there is not already an entry for the referenced
			// output in the view, it means it was previously spent,
			// so create a new utxo entry in order to resurrect it.
			originOut := &tx.MsgTx().TxIn[txInIdx].PreviousOutPoint
			entry := view.entries[*originOut]
			if entry == nil {
				entry = new(UtxoEntry)
				view.entries[*originOut] = entry
			}

			// The legacy v1 spend journal format only stored the
			// coinbase flag and height when the output was the last
			// unspent output of the transaction.  As a result, when
			// the information is missing, search for it by scanning
			// all possible outputs of the transaction since it must
			// be in one of them.
			//
			// It should be noted that this is quite inefficient,
			// but it realistically will almost never run since all
			// new entries include the information for all outputs
			// and thus the only way this will be hit is if a long
			// enough reorg happens such that a block with the old
			// spend data is being disconnected.  The probability of
			// that in practice is extremely low to begin with and
			// becomes vanishingly small the more new blocks are
			// connected.  In the case of a fresh database that has
			// only ever run with the new v2 format, this code path
			// will never run.
			if stxo.Height == 0 {
				utxo, err := view.fetchEntryByHash(db, txHash)
				if err != nil {
					return err
				}
				if utxo == nil {
					return AssertError(fmt.Sprintf("unable "+
						"to resurrect legacy stxo %v",
						*originOut))
				}

				stxo.Height = utxo.BlockHeight()
				stxo.IsCoinBase = utxo.IsCoinBase()
			}

			// Restore the utxo using the stxo data from the spend
			// journal and mark it as modified.
			entry.replaceOutput(&wire.TxOut{Value: stxo.Amount, Assets: stxo.Assets,
				PkScript: stxo.PkScript, SAssets: stxo.SAssets}, false)
			entry.blockHeight = stxo.Height
			entry.packedFlags = tfModified
			if stxo.IsCoinBase {
				entry.packedFlags |= tfCoinBase
			}
			if stxo.NativeT {
				entry.markNativeXAPTransparent()
			}
		}
	}

	// Update the best hash for view to the previous block since all of the
	// transactions for the current block have been disconnected.
	view.SetBestHash(&block.MsgBlock().Header.PrevBlock)
	return nil
}

// RemoveEntry removes the given transaction output from the current state of
// the view.  It will have no effect if the passed output does not exist in the
// view.
func (view *UtxoViewpoint) RemoveEntry(outpoint wire.OutPoint) {
	delete(view.entries, outpoint)
}

// Entries returns the underlying map that stores of all the utxo entries.
func (view *UtxoViewpoint) Entries() map[wire.OutPoint]*UtxoEntry {
	return view.entries
}

// commit prunes all entries marked modified that are now fully spent and marks
// all entries as unmodified.
func (view *UtxoViewpoint) commit() {
	for outpoint, entry := range view.entries {
		if entry == nil || (entry.isModified() && entry.IsSpent()) {
			delete(view.entries, outpoint)
			continue
		}

		entry.packedFlags ^= tfModified
	}
}

// fetchUtxosFromCache fetches unspent transaction output data about the provided
// set of outpoints from the point of view of the end of the main chain at the
// time of the call.  It attempts to fetch them from the cache and whatever entries
// that were not in the cache will be attempted to be fetched from the database and
// it'll be cached.
//
// Upon completion of this function, the view will contain an entry for each
// requested outpoint.  Spent outputs, or those which otherwise don't exist,
// will result in a nil entry in the view.
func (view *UtxoViewpoint) fetchUtxosFromCache(cache *utxoCache, outpoints []wire.OutPoint) error {
	// Nothing to do if there are no requested outputs.
	if len(outpoints) == 0 {
		return nil
	}

	// Load the requested set of unspent transaction outputs from the point
	// of view of the end of the main chain.  Any missing entries will be
	// fetched from the database and be cached.
	//
	// NOTE: Missing entries are not considered an error here and instead
	// will result in nil entries in the view.  This is intentionally done
	// so other code can use the presence of an entry in the store as a way
	// to unnecessarily avoid attempting to reload it from the database.
	entries, err := cache.fetchEntries(outpoints)
	if err != nil {
		return err
	}
	for i, entry := range entries {
		view.entries[outpoints[i]] = entry.Clone()
	}
	return nil
}

// fetchUtxos loads the unspent transaction outputs for the provided set of
// outputs into the view from the database as needed unless they already exist
// in the view in which case they are ignored.
func (view *UtxoViewpoint) fetchUtxos(cache *utxoCache, outpoints []wire.OutPoint) error {
	// Nothing to do if there are no requested outputs.
	if len(outpoints) == 0 {
		return nil
	}

	// Filter entries that are already in the view.
	needed := make([]wire.OutPoint, 0, len(outpoints))
	for i := range outpoints {
		// Already loaded into the current view.
		if _, ok := view.entries[outpoints[i]]; ok {
			continue
		}

		needed = append(needed, outpoints[i])
	}

	// Request the input utxos from the database.
	return view.fetchUtxosFromCache(cache, needed)
}

// findInputsToFetch goes through all the blocks and returns all the outpoints of
// the entries that need to be fetched in order to validate the block.  Outpoints
// for the entries that are already in the block are not included in the returned
// outpoints.
func (view *UtxoViewpoint) findInputsToFetch(block *btcutil.Block) []wire.OutPoint {
	// Build a map of in-flight transactions because some of the inputs in
	// this block could be referencing other transactions earlier in this
	// block which are not yet in the chain.
	txInFlight := map[chainhash.Hash]int{}
	transactions := block.Transactions()
	for i, tx := range transactions {
		txInFlight[*tx.Hash()] = i
	}
	// Loading a parent refreshes all its outputs. Repeated references in this
	// scan need the same entries, not another copy of every output's assets.
	loadedParents := make([]bool, len(transactions))

	// Loop through all of the transaction inputs (except for the coinbase
	// which has no inputs) collecting them into sets of what is needed and
	// what is already known (in-flight).
	needed := make([]wire.OutPoint, 0, len(transactions))
	for i, tx := range transactions[1:] {
		if !transactionConsumesSpendJournal(tx.MsgTx(), false) {
			continue
		}
		for _, txIn := range tx.MsgTx().TxIn {
			// It is acceptable for a transaction input to reference
			// the output of another transaction in this block only
			// if the referenced transaction comes before the
			// current one in this block.  Add the outputs of the
			// referenced transaction as available utxos when this
			// is the case.  Otherwise, the utxo details are still
			// needed.
			//
			// NOTE: The >= is correct here because i is one less
			// than the actual position of the transaction within
			// the block due to skipping the coinbase.
			originHash := &txIn.PreviousOutPoint.Hash
			if inFlightIndex, ok := txInFlight[*originHash]; ok &&
				i >= inFlightIndex {

				if !loadedParents[inFlightIndex] {
					originTx := transactions[inFlightIndex]
					loadedParents[inFlightIndex] = true
					if marketParent(originTx.MsgTx()) {
						// Its RESULT references CT:0 in the same block. Keep
						// the actual parent rows for the native overwrite check.
						op := wire.OutPoint{Hash: *originHash}
						for vout := range originTx.MsgTx().TxOut {
							op.Index = uint32(vout)
							if _, known := view.entries[op]; !known {
								needed = append(needed, op)
							}
						}
						continue
					}
					view.AddTxOuts(originTx, block.Height())
				}
				continue
			}

			// Don't request entries that are already in the view
			// from the database.
			if _, ok := view.entries[txIn.PreviousOutPoint]; ok {
				continue
			}

			needed = append(needed, txIn.PreviousOutPoint)
		}
	}

	return needed
}

// fetchInputUtxos loads the unspent transaction outputs for the inputs
// referenced by the transactions in the given block into the view from the
// cache as needed.  In particular, referenced entries that are earlier in
// the block are added to the view and entries that are already in the view
// are not modified.
func (view *UtxoViewpoint) fetchInputUtxos(cache *utxoCache, block *btcutil.Block) error {
	return view.fetchUtxosFromCache(cache, view.findInputsToFetch(block))
}

// NewUtxoViewpoint returns a new empty unspent transaction output view.
func NewUtxoViewpoint() *UtxoViewpoint {
	return &UtxoViewpoint{
		entries: make(map[wire.OutPoint]*UtxoEntry),
	}
}

// FetchUtxoView loads unspent transaction outputs for the inputs referenced by
// the passed transaction from the point of view of the end of the main chain.
// It also attempts to fetch the utxos for the outputs of the transaction itself
// so the returned view can be examined for duplicate transactions.
//
// This function is safe for concurrent access however the returned view is NOT.
func (b *BlockChain) FetchUtxoView(tx *btcutil.Tx) (*UtxoViewpoint, error) {
	// Create a set of needed outputs based on those referenced by the
	// inputs of the passed transaction and the outputs of the transaction
	// itself.
	neededLen := len(tx.MsgTx().TxOut)
	if !IsCoinBase(tx) && !IsAnchorTx(tx.MsgTx()) {
		neededLen += len(tx.MsgTx().TxIn)
	}
	needed := make([]wire.OutPoint, 0, neededLen)
	prevOut := wire.OutPoint{Hash: *tx.Hash()}
	for txOutIdx := range tx.MsgTx().TxOut {
		prevOut.Index = uint32(txOutIdx)
		needed = append(needed, prevOut)
	}
	if !IsCoinBase(tx) && !IsAnchorTx(tx.MsgTx()) {
		for _, txIn := range tx.MsgTx().TxIn {
			needed = append(needed, txIn.PreviousOutPoint)
		}
	}

	// Request the utxos from the point of view of the end of the main
	// chain.
	view := NewUtxoViewpoint()
	view.plan = b.plan
	b.chainLock.RLock()
	err := view.fetchUtxosFromCache(b.utxoCache, needed)
	if err == nil {
		// Bind the fetched inputs to the same canonical parent under the
		// chain lock. Native input validation must not guess this parent.
		if tip := b.bestChain.Tip(); tip != nil {
			view.SetBestHash(&tip.hash)
		}
	}
	b.chainLock.RUnlock()
	return view, err
}

// FetchUtxoEntry loads and returns the requested unspent transaction output
// from the point of view of the end of the main chain.
//
// NOTE: Requesting an output for which there is no data will NOT return an
// error.  Instead both the entry and the error will be nil.  This is done to
// allow pruning of spent transaction outputs.  In practice this means the
// caller must check if the returned entry is nil before invoking methods on it.
//
// This function is safe for concurrent access however the returned entry (if
// any) is NOT.
func (b *BlockChain) FetchUtxoEntry(outpoint wire.OutPoint) (*UtxoEntry, error) {
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()

	entries, err := b.utxoCache.fetchEntries([]wire.OutPoint{outpoint})
	if err != nil {
		return nil, err
	}

	return entries[0], nil
}

// FetchUtxoEntrySnapshot returns an owned current UTXO entry and the matching
// immutable best state. The confirmed gettxout path uses this to inspect the
// provenance and spent flag without retaining a mutable cache pointer.
func (b *BlockChain) FetchUtxoEntrySnapshot(outpoint wire.OutPoint) (*UtxoEntry, *BestState, error) {
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()

	entries, err := b.utxoCache.fetchEntries([]wire.OutPoint{outpoint})
	if err != nil {
		return nil, nil, err
	}
	entry := entries[0]
	best := b.BestSnapshot()
	if entry == nil || entry.IsSpent() {
		return nil, best, nil
	}
	snapshot := entry.Clone()
	if entry.sAssets == nil && !entry.IsNativeXAPTransparent() {
		// Generic Clone intentionally shares ordinary scripts.
		snapshot.pkScript = bytes.Clone(snapshot.pkScript)
	}
	return snapshot, best, nil
}
