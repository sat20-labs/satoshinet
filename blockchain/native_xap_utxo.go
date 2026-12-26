package blockchain

import (
	"bytes"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// nativeSpendShape describes the local effects of an already verified
// transaction. The caller supplies the independently resolved ChainSlots.
// A nil slot map is sufficient for transparent-only transactions.
type nativeSpendShape struct {
	local []bool // actual vout positions; exports and ordinary OP_RETURN are omitted
}

// checkNativeSpendShape is shared by all checked state transitions. It
// classifies local versus foreign outputs without selecting a proof relation,
// validating signatures, setting fees, or granting admission.
func checkNativeSpendShape(tx *btcutil.Tx, slots map[byte]uint32) (nativeSpendShape, error) {
	var shape nativeSpendShape
	if tx == nil || tx.MsgTx() == nil || !tx.MsgTx().IsNativeXAP() ||
		len(tx.MsgTx().TxIn) == 0 ||
		len(tx.MsgTx().TxOut) == 0 {
		return shape, wire.ErrInvalidNativeXAPFrame
	}
	msg := tx.MsgTx()
	for _, in := range msg.TxIn {
		if in == nil {
			return shape, wire.ErrInvalidNativeXAPFrame
		}
	}
	for _, out := range msg.TxOut {
		if out == nil {
			return shape, wire.ErrInvalidNativeXAPFrame
		}
	}
	if IsCoinBase(tx) || IsAnchorTx(msg) || msg.TxHash() != *tx.Hash() || *tx.Hash() == (chainhash.Hash{}) {
		return shape, wire.ErrInvalidNativeXAPFrame
	}
	ctx, _, _ := msg.NativeXAPFields()
	exports, native, err := sindexer.ClassifyNativeXAPDescends(msg, slots)
	if err != nil || !native {
		return shape, wire.ErrInvalidNativeXAPFrame
	}
	foreign := make(map[uint32]bool, len(exports))
	for _, out := range exports {
		foreign[out.Vout] = true
	}
	shape.local = make([]bool, len(msg.TxOut))
	call := xwire.MarketCall(msg.TxOut)
	for i, out := range msg.TxOut {
		if out == nil {
			return nativeSpendShape{}, wire.ErrInvalidNativeXAPFrame
		}
		// Its script is the authenticated recovery lock, not a UTXO.
		if i == 0 && txscript.NativePrivateBurn(msg) {
			continue
		}
		if foreign[uint32(i)] || i == 0 && txscript.NativeTBurn(msg) {
			if !txscript.IsUnspendable(out.PkScript) {
				return nativeSpendShape{}, wire.ErrInvalidNativeXAPFrame
			}
			continue
		}
		if txscript.IsUnspendable(out.PkScript) {
			if len(out.Assets) != 0 || out.SAssets != nil {
				return nativeSpendShape{}, wire.ErrInvalidNativeXAPFrame
			}
			continue
		}
		id := wire.OutPoint{Hash: *tx.Hash(), Index: uint32(i)}
		if !(call != 0 && i == 0) && !validNativeSpendLocalOutput(ctx, slots, id, out, len(out.Assets) != 0 && !xwire.OriginalOutput(out), false) {
			return nativeSpendShape{}, wire.ErrInvalidNativeXAPFrame
		}
		shape.local[i] = true
	}
	return shape, nil
}

// All local asset outputs have one physical outpoint, irrespective of tier.
// Do not derive ownership from PkScript: the typed SAssets or the checked
// transparent provenance determines the representation.
func validNativeSpendLocalOutput(ctx wire.NativeXAPContext, slots map[byte]uint32,
	id wire.OutPoint, out *wire.TxOut, nativeT, coinbase bool) bool {
	if out == nil || id.Hash == (chainhash.Hash{}) || txscript.IsUnspendable(out.PkScript) {
		return false
	}
	if _, ok := addNativeXAPSatValue(0, out.Value); !ok {
		return false
	}
	if out.SAssets == nil {
		if xwire.OriginalOutput(out) {
			_, err := xwire.FreeSats(out)
			return !nativeT && !coinbase && err == nil && txscript.IsPayToTaproot(out.PkScript)
		}
		if nativeT != (len(out.Assets) != 0) {
			return false
		}
		return !nativeT || !coinbase && validNativeOutputKey(id) && validNativeTStoredOutput(out)
	}
	if nativeT || coinbase || !validNativeOutputKey(id) || out.Value != 0 || len(out.Assets) != 0 ||
		out.SAssets.SpendChain > 255 {
		return false
	}
	chain, found := slots[byte(out.SAssets.SpendChain)]
	if !found || chain != uint32(ctx.ExecChain[0])<<8|uint32(ctx.ExecChain[1]) {
		return false
	}
	if out.SAssets.Mode == wire.PrivacyModeSemi && !txscript.IsPayToTaproot(out.PkScript) {
		return false
	}
	var raw bytes.Buffer
	return xwire.WriteTxOutput(&raw, out, wire.MaxBlockPayload) == nil
}

func nativeSpendEntryOutput(entry *UtxoEntry) *wire.TxOut {
	return &wire.TxOut{Value: entry.Amount(), Assets: entry.TxAssets(),
		PkScript: entry.PkScript(), SAssets: entry.SAssets()}
}

// matchesNativeXAPPreparedInput verifies the exact physical predecessor
// that the authorization and maturity checks used, not just equal assets.
func matchesNativeXAPPreparedInput(p nativeXAPPreparedInput, e *UtxoEntry) bool {
	return p.previous != nil && e != nil && !e.IsSpent() && e.BlockHeight() == p.height &&
		e.IsCoinBase() == p.coinbase && e.IsNativeXAPTransparent() == p.nativeT &&
		equalNativeSpendOutput(nativeSpendEntryOutput(e), p.previous) &&
		p.nativeT == (p.original != nil && p.previous.SAssets == nil) &&
		(p.original == nil || uint32(p.height) == p.original.height)
}

func nativeSpendJournalOutput(row SpentTxOut) *wire.TxOut {
	return &wire.TxOut{Value: row.Amount, Assets: row.Assets, PkScript: row.PkScript, SAssets: row.SAssets}
}

func equalNativeSpendOutput(a, b *wire.TxOut) bool {
	if a == nil || b == nil || a.Value != b.Value || !bytes.Equal(a.PkScript, b.PkScript) ||
		!equalNativeXAPParentAssets(a.Assets, b.Assets) {
		return false
	}
	if a.SAssets == nil || b.SAssets == nil {
		return a.SAssets == nil && b.SAssets == nil
	}
	x, y := a.SAssets, b.SAssets
	return x.Mode == y.Mode && x.SpendChain == y.SpendChain && x.Commitment == y.Commitment &&
		bytes.Equal(x.Disclosure, y.Disclosure) && bytes.Equal(x.Recovery, y.Recovery)
}

// nativeXAPBlockEffects is private to the successfully executed block view.
// Retain the actual verifier-selected output shapes after nativeSpends has
// been consumed. It is neither a source-proof cache nor a persisted ledger.
type nativeXAPBlockEffects struct {
	block, parent  chainhash.Hash
	height         int32
	ids, witnesses []chainhash.Hash
	shapes         map[chainhash.Hash]nativeSpendShape
	journal        []SpentTxOut
}

func checkedNativeXAPBlockEffects(block *btcutil.Block, shapes map[chainhash.Hash]nativeSpendShape, journal []SpentTxOut) *nativeXAPBlockEffects {
	e := &nativeXAPBlockEffects{
		block: *block.Hash(), parent: block.MsgBlock().Header.PrevBlock, height: block.Height(),
		shapes: shapes, journal: journal,
	}
	for _, tx := range block.Transactions() {
		e.ids = append(e.ids, *tx.Hash())
		e.witnesses = append(e.witnesses, tx.MsgTx().WitnessHash())
	}
	return e
}

// checkNativeXAPSpendCommitView rebinds the actual successful execution to
// the block about to become durable. A controlled POS proposal may acquire
// its coinbase approval witness between execution and commit; its caller
// independently verifies that approval and the unchanged proposal.
func checkNativeXAPSpendCommitView(block *btcutil.Block, view *UtxoViewpoint,
	journal []SpentTxOut, xap *devXAPCombinedBlock) error {

	if block == nil || view == nil || view.nativeBlock == nil {
		return AssertError("missing verified native spend block effects")
	}
	e := view.nativeBlock
	if e.block != *block.Hash() || e.parent != block.MsgBlock().Header.PrevBlock ||
		e.height != block.Height() || len(e.ids) != len(block.Transactions()) ||
		len(e.witnesses) != len(e.ids) || (len(e.shapes) == 0 && !xap.hasNativeM()) {
		return AssertError("native spend commit differs from verified block")
	}
	for i, tx := range block.Transactions() {
		if tx == nil || tx.MsgTx() == nil || tx.MsgTx().TxHash() != e.ids[i] ||
			*tx.Hash() != e.ids[i] ||
			(i != 0 || xap.hasNativeM()) && (tx.MsgTx().WitnessHash() != e.witnesses[i] || *tx.WitnessHash() != e.witnesses[i]) {
			return AssertError("native spend commit differs from verified member")
		}
	}
	return checkNativeXAPBlockEffects(block, view, journal, e.shapes, xap)
}

// checkNativeXAPBlockEffects binds the final private view to the complete
// ordered block journal and the output shapes selected by its actual native
// verifiers. Ordinary same-block spends are accounted for in transaction
// order. Registration creates only its authenticated local output; exports
// never create a source-chain UTXO. No proof or admission is inferred here.
func checkNativeXAPBlockEffects(block *btcutil.Block, view *UtxoViewpoint,
	journal []SpentTxOut, shapes map[chainhash.Hash]nativeSpendShape, xap *devXAPCombinedBlock) error {

	if block == nil || view == nil || block.Height() <= 0 ||
		*view.BestHash() != *block.Hash() {
		return AssertError("native spend commit view is not bound to its block")
	}
	if err := checkNativeXAPRegistrationMembers(block, xap); err != nil {
		return err
	}
	type effect struct {
		out                      *wire.TxOut
		height                   int32
		coinbase, nativeT, spent bool
	}
	expected := make(map[wire.OutPoint]effect)
	omitted := make(map[wire.OutPoint]struct{})
	seen := make(map[chainhash.Hash]struct{})
	used := 0
	vin := 0
	for i, tx := range block.Transactions() {
		if tx == nil || tx.MsgTx() == nil {
			return wire.ErrInvalidNativeXAPFrame
		}
		msg, hash := tx.MsgTx(), *tx.Hash()
		if _, duplicate := seen[hash]; duplicate {
			return AssertError("duplicate transaction in native spend commit")
		}
		seen[hash] = struct{}{}
		coinbase := i == 0
		if coinbase != IsCoinBase(tx) {
			return wire.ErrInvalidNativeXAPFrame
		}
		shape, checked := shapes[hash]
		arrival := xap.nativeMAt(i)
		skip := xap.contains(i) && arrival == nil
		if checked {
			if coinbase || arrival != nil || skip || !msg.IsNativeXAP() ||
				len(shape.local) != len(msg.TxOut) {
				return AssertError("invalid checked native spend membership")
			}
			used++
		} else if msg.IsNativeXAP() && arrival == nil && !skip {
			return AssertError("native spend commit lacks checked output shape")
		}
		if !skip && arrival == nil && transactionConsumesSpendJournal(msg, coinbase) {
			for _, in := range msg.TxIn {
				if in == nil || vin >= len(journal) {
					return AssertError("native spend commit missing undo row")
				}
				id := in.PreviousOutPoint
				row := journal[vin]
				vin++
				if _, absent := omitted[id]; absent {
					return AssertError("native spend commit consumes a nonlocal output")
				}
				if row.Height < 0 || row.Height > block.Height() ||
					checked && (row.Height <= 0 || row.Height >= block.Height()) {
					return AssertError("native spend commit undo has invalid birth height")
				}
				out := nativeSpendJournalOutput(row)
				if previous, exists := expected[id]; exists {
					if previous.spent || previous.height != block.Height() ||
						row.Height != previous.height || row.IsCoinBase != previous.coinbase ||
						row.NativeT != previous.nativeT || !equalNativeSpendOutput(previous.out, out) {
						return AssertError("native spend commit has inconsistent same-block undo")
					}
				} else if row.Height == block.Height() {
					return AssertError("native spend commit has unknown same-block predecessor")
				}
				expected[id] = effect{out, row.Height, row.IsCoinBase, row.NativeT, true}
			}
		}
		for j, out := range msg.TxOut {
			if out == nil {
				return wire.ErrInvalidNativeXAPFrame
			}
			id := wire.OutPoint{Hash: hash, Index: uint32(j)}
			local := !skip && !txscript.IsUnspendable(out.PkScript)
			nativeT := false
			if coin := xap.payout(id); coin != nil {
				out = coin
				nativeT = coin.SAssets == nil
			} else if checked {
				local = shape.local[j]
				nativeT = len(out.Assets) != 0 && !xwire.OriginalOutput(out) && !xwire.TemplateFunding(out)
			} else if arrival != nil {
				local = j < len(arrival.outputs)
				nativeT = local && isDevNativeTArrival(nativeArrivalUTXOMode(arrival.receipt.mode, out))
				if local && !equalNativeSpendOutput(out, arrival.outputs[j]) {
					return AssertError("native arrival output differs from authenticated registration")
				}
			}
			if _, exists := expected[id]; exists {
				return AssertError("duplicate native spend commit effect")
			}
			if !local {
				omitted[id] = struct{}{}
				continue
			}
			expected[id] = effect{out, block.Height(), coinbase, nativeT, false}
		}
	}
	if vin != len(journal) || used != len(shapes) {
		return AssertError("native spend commit has extra undo rows or checked shapes")
	}
	for id, want := range expected {
		row := view.LookupEntry(id)
		if row == nil || !row.isModified() || row.IsSpent() != want.spent ||
			row.BlockHeight() != want.height || row.IsCoinBase() != want.coinbase ||
			row.IsNativeXAPTransparent() != want.nativeT ||
			!equalNativeSpendOutput(nativeSpendEntryOutput(row), want.out) {
			return AssertError("native spend commit view differs from block or undo")
		}
	}
	for id := range omitted {
		if row := view.LookupEntry(id); row != nil && !row.IsSpent() {
			return AssertError("native spend commit contains a live nonlocal output")
		}
	}
	for id, row := range view.entries {
		if row != nil && row.isModified() {
			if _, ok := expected[id]; !ok {
				return AssertError("unexpected modified UTXO in native spend commit")
			}
		}
	}
	return nil
}

// connectCheckedNativeSpend is the common state transition for T/M/F,
// conversion and mixed local/export outputs. Its input gate is supplied by
// the caller that has authenticated the complete transaction at the parent.
// It checks all local effects before modifying anything; the returned undo
// rows stay in literal vin order. No proof/fee/source work belongs here.
func (view *UtxoViewpoint) connectCheckedNativeSpend(tx *btcutil.Tx, height int32,
	slots map[byte]uint32, checkPrevious func(int, *UtxoEntry) error) ([]SpentTxOut, error) {
	if view == nil || height <= 0 || checkPrevious == nil {
		return nil, AssertError("missing checked native spend context")
	}
	shape, err := checkNativeSpendShape(tx, slots)
	if err != nil {
		return nil, err
	}
	msg, hash := tx.MsgTx(), *tx.Hash()
	ctx, _, _ := msg.NativeXAPFields()
	seen := make(map[wire.OutPoint]struct{}, len(msg.TxIn))
	spends := make([]*UtxoEntry, len(msg.TxIn))
	undo := make([]SpentTxOut, len(msg.TxIn))
	for i, in := range msg.TxIn {
		if in == nil || in.PreviousOutPoint.Hash == (chainhash.Hash{}) || in.PreviousOutPoint.Hash == hash {
			return nil, ruleError(ErrBadTxInput, "invalid native spend input")
		}
		id := in.PreviousOutPoint
		if _, duplicate := seen[id]; duplicate {
			return nil, ruleError(ErrDuplicateTxInputs, "duplicate native spend input")
		}
		seen[id] = struct{}{}
		entry := view.LookupEntry(id)
		if entry == nil || entry.IsSpent() || entry.BlockHeight() <= 0 || entry.BlockHeight() >= height ||
			!validNativeSpendLocalOutput(ctx, slots, id, nativeSpendEntryOutput(entry), entry.IsNativeXAPTransparent(), entry.IsCoinBase()) {
			return nil, ruleError(ErrMissingTxOut, "native spend input unavailable at checked parent")
		}
		if err := checkPrevious(i, entry); err != nil {
			return nil, err
		}
		spends[i], undo[i] = entry, entry.spentOutput()
		undo[i].PkScript = bytes.Clone(undo[i].PkScript)
	}
	// Every native vout is part of the transaction identity. Export and
	// unspendable positions must not silently retain an older live row.
	for i := range shape.local {
		if old := view.LookupEntry(wire.OutPoint{Hash: hash, Index: uint32(i)}); old != nil && !old.IsSpent() {
			return nil, ruleError(ErrOverwriteTx, "native spend would overwrite a live output")
		}
	}
	for _, entry := range spends {
		entry.Spend()
	}
	for i, local := range shape.local {
		if local {
			id := wire.OutPoint{Hash: hash, Index: uint32(i)}
			out := *msg.TxOut[i]
			out.PkScript = bytes.Clone(out.PkScript)
			view.addTxOut(id, &out, false, height)
			if len(msg.TxOut[i].Assets) != 0 && !xwire.OriginalOutput(msg.TxOut[i]) && !xwire.TemplateFunding(msg.TxOut[i]) {
				view.LookupEntry(id).markNativeXAPTransparent()
			}
		}
	}
	return undo, nil
}

// connectPreparedNativeXAPSpend applies a fully authorized native spend using
// the exact ordered parent inputs checked by the verifier. No proof, script,
// fee or source verification is skipped by this state transition. The caller
// must have completed those checks against this same transaction and view.
func (view *UtxoViewpoint) connectPreparedNativeXAPSpend(tx *btcutil.Tx, height int32,
	slots map[byte]uint32, prepared *nativeXAPPreparedInputs) ([]SpentTxOut, error) {
	if view == nil || tx == nil || tx.MsgTx() == nil || prepared == nil || height <= 0 ||
		prepared.parentHeight != height-1 || prepared.parentHash != *view.BestHash() ||
		len(prepared.ordered) != len(tx.MsgTx().TxIn) || len(prepared.byID) != len(prepared.ordered) {
		return nil, AssertError("native spend does not match the prepared parent view")
	}
	ctx, _, native := tx.MsgTx().NativeXAPFields()
	if !native || ctx != prepared.context {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	return view.connectCheckedNativeSpend(tx, height, slots, func(i int, entry *UtxoEntry) error {
		p := prepared.ordered[i]
		in := tx.MsgTx().TxIn[i]
		index, found := prepared.byID[p.id]
		if in == nil || in.PreviousOutPoint != p.id || !found || index != i ||
			!matchesNativeXAPPreparedInput(p, entry) {
			return AssertError("native spend input differs from the authenticated predecessor")
		}
		return nil
	})
}

// disconnectCheckedNativeSpend reverses exactly the same output
// classification and validates all undo rows before changing the view.
func (view *UtxoViewpoint) disconnectCheckedNativeSpend(tx *btcutil.Tx, height int32,
	slots map[byte]uint32, journal []SpentTxOut, checkPrevious func(int, SpentTxOut) error) error {
	if view == nil || height <= 0 || checkPrevious == nil {
		return AssertError("missing native spend rollback context")
	}
	shape, err := checkNativeSpendShape(tx, slots)
	if err != nil {
		return err
	}
	msg, hash := tx.MsgTx(), *tx.Hash()
	ctx, _, _ := msg.NativeXAPFields()
	if len(journal) != len(msg.TxIn) {
		return AssertError("incomplete native spend undo")
	}
	matches := func(e *UtxoEntry, out *wire.TxOut, birth int32, cb, nativeT bool) bool {
		return e.BlockHeight() == birth && e.IsCoinBase() == cb && e.IsNativeXAPTransparent() == nativeT &&
			equalNativeSpendOutput(nativeSpendEntryOutput(e), out)
	}
	seen := make(map[wire.OutPoint]struct{}, len(journal))
	for i, row := range journal {
		in := msg.TxIn[i]
		if in == nil || in.PreviousOutPoint.Hash == (chainhash.Hash{}) || in.PreviousOutPoint.Hash == hash {
			return AssertError("invalid native rollback input")
		}
		id := in.PreviousOutPoint
		if _, duplicate := seen[id]; duplicate {
			return AssertError("duplicate native rollback input")
		}
		seen[id] = struct{}{}
		out := nativeSpendJournalOutput(row)
		if row.Height <= 0 || row.Height >= height ||
			!validNativeSpendLocalOutput(ctx, slots, id, out, row.NativeT, row.IsCoinBase) {
			return AssertError("invalid native rollback journal row")
		}
		if err := checkPrevious(i, row); err != nil {
			return err
		}
		if current := view.LookupEntry(id); current != nil &&
			(!current.IsSpent() || !matches(current, out, row.Height, row.IsCoinBase, row.NativeT)) {
			return AssertError("native rollback would replace a different or live input")
		}
	}
	for i, local := range shape.local {
		id := wire.OutPoint{Hash: hash, Index: uint32(i)}
		if !local {
			if current := view.LookupEntry(id); current != nil && !current.IsSpent() {
				return AssertError("native rollback found a live nonlocal output")
			}
			continue
		}
		out := msg.TxOut[i]
		if current := view.LookupEntry(id); current != nil &&
			(current.IsSpent() || !matches(current, out, height, false, len(out.Assets) != 0 && !xwire.OriginalOutput(out) && !xwire.TemplateFunding(out))) {
			return AssertError("native rollback output differs from canonical transaction")
		}
	}
	for i, local := range shape.local {
		if !local {
			continue
		}
		id := wire.OutPoint{Hash: hash, Index: uint32(i)}
		if view.LookupEntry(id) == nil {
			out := *msg.TxOut[i]
			out.PkScript = bytes.Clone(out.PkScript)
			view.addTxOut(id, &out, false, height)
			if len(msg.TxOut[i].Assets) != 0 && !xwire.OriginalOutput(msg.TxOut[i]) && !xwire.TemplateFunding(msg.TxOut[i]) {
				view.LookupEntry(id).markNativeXAPTransparent()
			}
		}
		view.LookupEntry(id).Spend()
	}
	for i, row := range journal {
		id := msg.TxIn[i].PreviousOutPoint
		out := nativeSpendJournalOutput(row)
		out.PkScript = bytes.Clone(out.PkScript)
		view.addTxOut(id, out, row.IsCoinBase, row.Height)
		e := view.LookupEntry(id)
		e.packedFlags &^= tfFresh
		if row.NativeT {
			e.markNativeXAPTransparent()
		}
	}
	return nil
}

// Keep the existing checked T entry points. Their validators and fee
// semantics remain unchanged, and no new tier is admitted through them.
func (view *UtxoViewpoint) connectCheckedNativeTransparentSpend(tx *btcutil.Tx, height int32) ([]SpentTxOut, error) {
	if tx == nil || tx.MsgTx() == nil || tx.MsgTx().IsNativeXAPSemiSpend() || tx.MsgTx().IsNativeXAPFullMove() {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	for _, out := range tx.MsgTx().TxOut {
		if out == nil || out.SAssets != nil {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
	}
	return view.connectCheckedNativeSpend(tx, height, nil, func(_ int, e *UtxoEntry) error {
		if e.sAssets != nil {
			return wire.ErrInvalidNativeXAPFrame
		}
		return nil
	})
}

func (view *UtxoViewpoint) disconnectCheckedNativeTransparentSpend(tx *btcutil.Tx, height int32, journal []SpentTxOut) error {
	if tx == nil || tx.MsgTx() == nil || tx.MsgTx().IsNativeXAPSemiSpend() || tx.MsgTx().IsNativeXAPFullMove() {
		return wire.ErrInvalidNativeXAPFrame
	}
	for _, out := range tx.MsgTx().TxOut {
		if out == nil || out.SAssets != nil {
			return wire.ErrInvalidNativeXAPFrame
		}
	}
	return view.disconnectCheckedNativeSpend(tx, height, nil, journal, func(_ int, row SpentTxOut) error {
		if row.SAssets != nil || !txscript.IsPayToTaproot(row.PkScript) {
			return AssertError("invalid native T rollback payment output")
		}
		return nil
	})
}

func nativeSpendLocalSlots(tx *wire.MsgTx, slot byte) map[byte]uint32 {
	ctx, _, _ := tx.NativeXAPFields()
	return map[byte]uint32{slot: uint32(ctx.ExecChain[0])<<8 | uint32(ctx.ExecChain[1])}
}

// checkedNativeFullMoveOutputs matches the currently supported F->F
// transfer shape. The slot is selected by the verified instance. This is
// a local structural check, not a proof or fee verdict.
func checkedNativeFullMoveOutputs(tx *btcutil.Tx, slot byte) (wire.OutPoint, wire.OutPoint, []byte, error) {
	if tx == nil || tx.MsgTx() == nil {
		return wire.OutPoint{}, wire.OutPoint{}, nil, wire.ErrInvalidNativeXAPFrame
	}
	msg := tx.MsgTx()
	if !msg.IsNativeXAPFullMove() || IsAnchorTx(msg) || IsCoinBase(tx) ||
		msg.Version != wire.TxVersion || msg.LockTime != 0 || len(msg.TxIn) != 1 || len(msg.TxOut) != 1 ||
		msg.TxIn[0] == nil || msg.TxOut[0] == nil || msg.TxIn[0].Sequence != wire.MaxTxInSequenceNum ||
		len(msg.TxIn[0].SignatureScript) != 0 || len(msg.TxIn[0].Witness) != 2 ||
		len(msg.TxIn[0].Witness[0]) != 32 || len(msg.TxIn[0].Witness[1]) != 128 {
		return wire.OutPoint{}, wire.OutPoint{}, nil, wire.ErrInvalidNativeXAPFrame
	}
	in := msg.TxIn[0].PreviousOutPoint
	out := wire.OutPoint{Hash: *tx.Hash()}
	if !validNativeOutputKey(in) || !validNativeOutputKey(out) || msg.TxHash() != out.Hash || in.Hash == out.Hash || txscript.IsUnspendable(msg.TxOut[0].PkScript) {
		return wire.OutPoint{}, wire.OutPoint{}, nil, wire.ErrInvalidNativeXAPFrame
	}
	raw, err := wire.EncodeNativeXAPFullLocalOutput(msg.TxOut[0], slot, wire.MaxBlockPayload)
	return in, out, raw, err
}

// F retains its existing proof-bound exact previous bytes and current
// 1-in/1-out relation. Only the common state transition is shared.
func (view *UtxoViewpoint) connectCheckedNativeFullSpend(tx *btcutil.Tx, height int32,
	slot byte, prior []byte) ([]SpentTxOut, error) {
	if len(prior) == 0 {
		return nil, AssertError("missing checked native F previous output")
	}
	if _, _, _, err := checkedNativeFullMoveOutputs(tx, slot); err != nil {
		return nil, err
	}
	return view.connectCheckedNativeSpend(tx, height, nativeSpendLocalSlots(tx.MsgTx(), slot),
		func(_ int, e *UtxoEntry) error {
			raw, err := wire.EncodeNativeXAPFullLocalOutput(nativeSpendEntryOutput(e), slot, wire.MaxBlockPayload)
			if err != nil || !bytes.Equal(raw, prior) {
				return AssertError("native F input differs from proof-bound previous output")
			}
			return nil
		})
}

func (view *UtxoViewpoint) disconnectCheckedNativeFullSpend(tx *btcutil.Tx, height int32,
	slot byte, journal []SpentTxOut) error {
	if _, _, _, err := checkedNativeFullMoveOutputs(tx, slot); err != nil {
		return err
	}
	return view.disconnectCheckedNativeSpend(tx, height, nativeSpendLocalSlots(tx.MsgTx(), slot), journal,
		func(_ int, row SpentTxOut) error {
			if row.SAssets == nil || row.SAssets.Mode != wire.PrivacyModeFull {
				return AssertError("native F rollback requires its typed predecessor")
			}
			return nil
		})
}
