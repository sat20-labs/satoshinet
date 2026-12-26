package blockchain

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"

	assetcommon "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// checkNativeXAPTransparentSpendAtParent rechecks an ordinary T transfer
// in one exact native transaction slot, including actual network fees.
// The caller owns the original block bytes, pinned block identity and schedule,
// and immutable parent views for this read. It cannot supply a prebuilt
// signature prevout map in place of the actual parent lookup.
//
// A successful result returns the actual sats and authenticated GAS debits
// separately, for the existing coinbase fee accounting. fixedGas must be
// established from the instance policy independently of this transaction;
// its deployment is rechecked at the candidate parent. Finality, earlier
// candidate block spends and state application still belong to the caller.
// This helper does not enable admission or handle issuance/registration.
func checkNativeXAPTransparentSpendAtParent(raw []byte, expected wire.NativeXAPBlockRef, expectedVersion int32, maxBytes int,
	params *chaincfg.Params, txIndex uint32, parent *blockNode, utxos *UtxoViewpoint,
	accepted nativeXAPParentReader, fixedGas *nativeXAPDeploymentRef) (int64, wire.TxAssets, error) {
	if params == nil || parent == nil || parent.height < 0 || expected.ParentHash != parent.hash ||
		int64(expected.Height) != int64(parent.height)+1 || utxos == nil || *utxos.BestHash() != parent.hash {
		return 0, nil, nativeXAPParentNotReady(parent, fmt.Errorf("native XAP block is not pinned to the supplied parent view"))
	}
	block, err := VerifyNativeXAPTransparentBlock(raw, expected, expectedVersion, maxBytes, params)
	if err != nil {
		return 0, nil, err
	}
	if txIndex == 0 || uint64(txIndex) >= uint64(len(block.Transactions)) {
		return 0, nil, ruleError(ErrBadTxInput, "invalid native XAP transaction slot")
	}
	slot := block.Transactions[txIndex]
	start, size := slot.Loc.TxStart, slot.Loc.TxLen
	if !slot.Tx.IsNativeXAP() || slot.TxID == (chainhash.Hash{}) || slot.WitnessID == (chainhash.Hash{}) ||
		start < 0 || start > len(raw) || size <= 0 || size > len(raw)-start {
		return 0, nil, wire.ErrInvalidNativeXAPFrame
	}
	return checkNativeXAPTransparentSpend(raw[start:start+size], expected.Context, expectedVersion, size,
		slot.TxID, slot.WitnessID, uint64(expected.Height), params, parent, utxos, accepted, fixedGas)
}

// checkNativeXAPTransparentSpend is the transaction-level parent-bound
// validator shared by callers with an exact native Full frame. Block callers
// additionally authenticate inclusion and witness commitment. Candidate callers
// must pin both IDs to their own immutable candidate before invoking it.
// No caller-supplied prevout map is accepted and this function does not mutate
// the UTXO view or activate native admission.
func checkNativeXAPTransparentSpend(full []byte, expected wire.NativeXAPContext, expectedVersion int32, maxBytes int,
	baseID, witnessID chainhash.Hash, height uint64, params *chaincfg.Params, parent *blockNode,
	utxos *UtxoViewpoint, accepted nativeXAPParentReader, fixedGas *nativeXAPDeploymentRef) (int64, wire.TxAssets, error) {
	_, _, sats, gas, err := validateNativeXAPTransparentSpend(full, expected, expectedVersion, maxBytes,
		baseID, witnessID, height, params, parent, utxos, accepted, fixedGas)
	return sats, gas, err
}

// checkAndConnectNativeXAPTransparentSpend validates the original Full and
// applies that exact parsed transaction to the caller's private view. It is
// the transaction-level block-building primitive, not a second input decoder.
// The caller must hold the view stable and independently enforce block
// finality, sequence locks, activation, coinbase accounting and persistence.
func checkAndConnectNativeXAPTransparentSpend(full []byte, expected wire.NativeXAPContext, expectedVersion int32, maxBytes int,
	baseID, witnessID chainhash.Hash, params *chaincfg.Params, parent *blockNode, utxos *UtxoViewpoint,
	accepted nativeXAPParentReader, fixedGas *nativeXAPDeploymentRef) (int64, wire.TxAssets, []SpentTxOut, error) {

	if parent == nil || parent.height < 0 || parent.height == 1<<31-1 {
		return 0, nil, nil, nativeXAPParentNotReady(parent, fmt.Errorf("invalid native XAP candidate height"))
	}
	height := parent.height + 1
	full = bytes.Clone(full)
	tx, prepared, sats, gas, err := validateNativeXAPTransparentSpend(full, expected, expectedVersion, maxBytes,
		baseID, witnessID, uint64(height), params, parent, utxos, accepted, fixedGas)
	if err != nil {
		return 0, nil, nil, err
	}
	journal, err := utxos.applyVerifiedNativeXAPSpend(btcutil.NewTx(tx), full, height, nil, prepared, sats, gas, params)
	if err != nil {
		return 0, nil, nil, err
	}
	return sats, gas, journal, nil
}

// Return the canonical decoded transaction only after successful validation.
// The state application caller never has to substitute a separately decoded
// or wallet-supplied transaction for the verified original.
func validateNativeXAPTransparentSpend(full []byte, expected wire.NativeXAPContext, expectedVersion int32, maxBytes int,
	baseID, witnessID chainhash.Hash, height uint64, params *chaincfg.Params, parent *blockNode,
	utxos *UtxoViewpoint, accepted nativeXAPParentReader, fixedGas *nativeXAPDeploymentRef) (*wire.MsgTx, *nativeXAPPreparedInputs, int64, wire.TxAssets, error) {
	if params == nil || parent == nil || parent.height < 0 || parent.height == 1<<31-1 || height != uint64(parent.height)+1 ||
		utxos == nil || *utxos.BestHash() != parent.hash {
		return nil, nil, 0, nil, nativeXAPParentNotReady(parent, fmt.Errorf("native XAP spend is not pinned to the supplied parent view"))
	}
	tx, frame, err := wire.ParseNativeXAPTransparentFull(full, expected, expectedVersion, maxBytes)
	if err != nil {
		return nil, nil, 0, nil, err
	}
	if baseID == (chainhash.Hash{}) || witnessID == (chainhash.Hash{}) ||
		frame.TxID() != baseID || frame.WitnessID() != witnessID {
		return nil, nil, 0, nil, wire.ErrInvalidNativeXAPFrame
	}
	for _, in := range tx.TxIn {
		if in == nil || in.PreviousOutPoint.Hash == baseID {
			return nil, nil, 0, nil, ruleError(ErrBadTxInput, "native XAP spend references its own transaction")
		}
	}
	prepared, err := prepareNativeXAPTransparentInputs(parent, utxos, expected, tx.TxIn, accepted, params)
	if err != nil {
		return nil, nil, 0, nil, err
	}
	sats, gas, err := checkPreparedNativeXAPTransparentSpend(tx, frame, expected, expectedVersion, maxBytes, height, parent, prepared, accepted, fixedGas)
	if err != nil {
		return nil, nil, 0, nil, err
	}
	return tx, prepared, sats, gas, nil
}

// checkPreparedNativeXAPTransparentSpend is the shared authorization and
// conservation rule after the caller has authenticated every predecessor
// against the exact parent. It does not acquire or authorize source facts.
func checkPreparedNativeXAPTransparentSpend(tx *wire.MsgTx, frame *wire.NativeXAPFrame, expected wire.NativeXAPContext,
	expectedVersion int32, maxBytes int, height uint64, parent *blockNode, prepared *nativeXAPPreparedInputs,
	accepted nativeXAPParentReader, fixedGas *nativeXAPDeploymentRef) (int64, wire.TxAssets, error) {
	if parent == nil || parent.height < 0 || parent.height == 1<<31-1 || height != uint64(parent.height)+1 ||
		tx == nil || frame == nil || tx.TxHash() != frame.TxID() || tx.WitnessHash() != frame.WitnessID() {
		return 0, nil, nativeXAPParentNotReady(parent, fmt.Errorf("native XAP prepared spend does not match its frame or parent"))
	}
	if accepted != nil && !isNativeXAPParentSnapshot(parent, accepted) {
		return 0, nil, nativeXAPParentNotReady(parent, fmt.Errorf("native XAP prepared spend registry does not match its parent"))
	}
	baseID, witnessID := frame.TxID(), frame.WitnessID()
	for _, in := range tx.TxIn {
		if in == nil || in.PreviousOutPoint.Hash == baseID {
			return 0, nil, ruleError(ErrBadTxInput, "native XAP spend references its own transaction")
		}
	}
	if prepared == nil || prepared.parentHash != parent.hash || prepared.parentHeight != parent.height ||
		prepared.context != expected || len(prepared.ordered) != len(tx.TxIn) || len(prepared.byID) != len(tx.TxIn) {
		return 0, nil, nativeXAPParentNotReady(parent, fmt.Errorf("native XAP prepared inputs do not match the exact candidate parent and context"))
	}
	previous := make(map[wire.OutPoint]txscript.NativeXAPPrevout, len(prepared.ordered))
	for i, p := range prepared.ordered {
		in := tx.TxIn[i]
		index, found := prepared.byID[p.id]
		if in == nil || p.id != in.PreviousOutPoint || !found || index != i || p.previous == nil ||
			len(p.deployments) != len(p.previous.Assets) && !xwire.OriginalOutput(p.previous) {
			return 0, nil, nativeXAPParentNotReady(parent, fmt.Errorf("native XAP input %d has inconsistent prepared facts", i))
		}
		out, err := nativeXAPSignaturePrevout(p.previous, p.deployments)
		if err != nil {
			return 0, nil, nativeXAPParentNotReady(parent, fmt.Errorf("native XAP input %d signature projection: %w", i, err))
		}
		previous[p.id] = out
	}
	if err := txscript.CheckNativeXAPTransparentKeyPathSignatures(frame.FullBytes(), expected,
		expectedVersion, baseID, witnessID, previous, maxBytes); err != nil {
		var scriptErr txscript.Error
		if errors.As(err, &scriptErr) {
			return 0, nil, ruleError(ErrScriptValidation, fmt.Sprintf("native XAP spend: %v", err))
		}
		return 0, nil, fmt.Errorf("recheck native XAP spend with prepared parent facts: %w", err)
	}
	local := make([]*wire.TxOut, len(prepared.ordered))
	for j, p := range prepared.ordered {
		local[j] = p.previous
	}
	if d, convert, e := txscript.LocalConversion(tx, local); e != nil {
		return 0, nil, e
	} else if convert {
		var fixed *txscript.NativeXAPRegisteredAsset
		if fixedGas != nil {
			fixed = &txscript.NativeXAPRegisteredAsset{Precision: fixedGas.precision, Deployment: txscript.NativeXAPDeployment{Chain: fixedGas.hostChain, HostTxID: fixedGas.hostTxID.String()}}
		}
		if _, _, e := txscript.CheckNativeXAPTransparentTransferBalance(tx, previous, fixed, height); e != nil {
			return 0, nil, e
		}
		if d.Fee.Sign() == 0 {
			return d.Sats, nil, nil
		}
		return d.Sats, wire.TxAssets{{Name: xwire.XAPName(xwire.SatCode), Amount: assetcommon.Decimal{Value: d.Fee}}}, nil
	}
	baskets, err := projectNativeXAPTransparentBaskets(parent, expected, tx, prepared, accepted)
	if err != nil {
		return 0, nil, err
	}
	if fixedGas != nil {
		if accepted == nil {
			return 0, nil, nativeXAPParentNotReady(parent, fmt.Errorf("missing authenticated GAS registry"))
		}
		current, err := accepted.lookupNativeXAPDeployment(expected.Universe, fixedGas.name)
		if err != nil {
			return 0, nil, nativeXAPParentNotReady(parent, err)
		}
		if current != *fixedGas || !isNativeXAPParentSnapshot(parent, accepted) {
			return 0, nil, nativeXAPParentNotReady(parent, fmt.Errorf("GAS deployment differs from the candidate parent"))
		}
	}
	sats, gas, err := checkNativeXAPTransparentNetworkFee(tx, prepared, baskets, fixedGas, height)
	if err != nil {
		return 0, nil, err
	}
	if gas.Sign() == 0 {
		return sats, nil, nil
	}
	return sats, wire.TxAssets{{Name: fixedGas.name, Amount: assetcommon.Decimal{Precision: int(fixedGas.precision), Value: gas}}}, nil
}

// nativeXAPCheckedSpend is the short-lived result of a complete native
// authorization/conservation/fee check. It is private to the candidate UTXO
// view: never populate it from an RPC, wire hint, wallet or cached verdict.
// The proof verifier must have authenticated the exact Full and predecessor
// vector before the caller installs this result. No new ledger is involved.
type nativeXAPCheckedSpend struct {
	parent      chainhash.Hash
	height      int32
	id, witness chainhash.Hash
	full        []byte
	inputs      *nativeXAPPreparedInputs
	rows        []SpentTxOut
	slots       map[byte]uint32
	sats        int64
	assets      wire.TxAssets
}

// checkNativeXAPCheckedSpend binds the verified result to the actual working
// view. Earlier spends in the same candidate cannot reuse the result.
func (view *UtxoViewpoint) checkNativeXAPCheckedSpend(tx *btcutil.Tx, height int32, checked *nativeXAPCheckedSpend) error {
	if view == nil || tx == nil || tx.MsgTx() == nil || checked == nil || checked.inputs == nil ||
		height <= 0 || height != checked.height || checked.parent != *view.BestHash() ||
		checked.inputs.parentHash != checked.parent || checked.inputs.parentHeight != height-1 {
		return ruleError(ErrBadTxOutValue, wire.ErrNativeXAPWireDisabled.Error())
	}
	if _, err := checkNativeSpendShape(tx, checked.slots); err != nil {
		return err
	}
	msg := tx.MsgTx()
	ctx, _, native := msg.NativeXAPFields()
	if !native || ctx != checked.inputs.context || msg.TxHash() != checked.id ||
		msg.WitnessHash() != checked.witness || *tx.Hash() != checked.id || *tx.WitnessHash() != checked.witness {
		return wire.ErrInvalidNativeXAPFrame
	}
	if _, mint := txscript.NativeXAPPublicMintTicker(msg); mint {
		return ruleError(ErrBadTxOutValue, nativeMintDisabled)
	}
	var full bytes.Buffer
	if err := msg.Serialize(&full); err != nil || !bytes.Equal(full.Bytes(), checked.full) {
		return wire.ErrInvalidNativeXAPFrame
	}
	if len(checked.rows) != len(msg.TxIn) || len(checked.inputs.ordered) != len(msg.TxIn) ||
		len(checked.inputs.byID) != len(msg.TxIn) {
		return wire.ErrInvalidNativeXAPFrame
	}
	for i, in := range msg.TxIn {
		input := checked.inputs.ordered[i]
		row := checked.rows[i]
		index, found := checked.inputs.byID[input.id]
		if in == nil || in.PreviousOutPoint != input.id || !found || index != i {
			return wire.ErrInvalidNativeXAPFrame
		}
		entry := view.LookupEntry(input.id)
		if !matchesNativeXAPPreparedInput(input, entry) || entry.BlockHeight() != row.Height ||
			entry.BlockHeight() <= 0 || entry.BlockHeight() >= height ||
			entry.IsCoinBase() != row.IsCoinBase || entry.IsNativeXAPTransparent() != row.NativeT ||
			!equalNativeSpendOutput(nativeSpendEntryOutput(entry), nativeSpendJournalOutput(row)) {
			return ruleError(ErrMissingTxOut, "verified native spend predecessor changed")
		}
	}
	return nil
}

// prepareVerifiedNativeXAPSpend is called only after complete validation,
// and after the caller has rebound any unlocked source observation to this
// exact parent. It captures the current physical input rows, not a second
// set of transaction declarations. Preparation cannot grant wire admission.
func (view *UtxoViewpoint) prepareVerifiedNativeXAPSpend(tx *btcutil.Tx, verifiedFull []byte, height int32,
	slots map[byte]uint32, inputs *nativeXAPPreparedInputs, sats int64, assets wire.TxAssets) (*nativeXAPCheckedSpend, error) {
	if view == nil || tx == nil || tx.MsgTx() == nil || inputs == nil || height <= 0 {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	if _, ok := addNativeXAPSatValue(0, sats); !ok {
		return nil, ruleError(ErrBadFees, "verified native spend fee is out of range")
	}
	msg := tx.MsgTx()
	// Reject mismatched prepared vectors before indexing or cloning any row.
	// The final binding below still rechecks each physical predecessor.
	if inputs.parentHash != *view.BestHash() || inputs.parentHeight != height-1 ||
		len(inputs.ordered) != len(msg.TxIn) || len(inputs.byID) != len(msg.TxIn) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	if _, err := checkNativeSpendShape(tx, slots); err != nil {
		return nil, err
	}
	// The verified fee result is not a substitute for the physical value
	// delta. Bind it to the same inputs even for private proof callers.
	actualSats, err := nativeXAPSatDelta(msg, inputs)
	if err != nil {
		return nil, err
	}
	if actualSats != sats {
		return nil, ruleError(ErrBadFees, "verified native spend sats fee differs from actual inputs and outputs")
	}
	var full bytes.Buffer
	if err := msg.Serialize(&full); err != nil {
		return nil, err
	}
	// Bind the executed transaction to the immutable bytes actually
	// authenticated by the proof/signature verifier, not merely to a
	// transaction pointer or a newly calculated hash at execution time.
	if len(verifiedFull) == 0 || !bytes.Equal(full.Bytes(), verifiedFull) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	owned := *inputs
	owned.ordered = append([]nativeXAPPreparedInput(nil), inputs.ordered...)
	owned.byID = make(map[wire.OutPoint]int, len(inputs.byID))
	for id, index := range inputs.byID {
		owned.byID[id] = index
	}
	for i := range owned.ordered {
		in := &owned.ordered[i]
		if in.previous == nil {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
		in.previous = cloneNativeXAPPrevious(in.previous)
		if in.original != nil {
			original := *in.original
			in.original = &original
		}
		in.deployments = append([]nativeXAPDeploymentRef(nil), in.deployments...)
	}
	checked := &nativeXAPCheckedSpend{
		parent: *view.BestHash(), height: height, id: msg.TxHash(), witness: msg.WitnessHash(),
		full: full.Bytes(), inputs: &owned, rows: make([]SpentTxOut, len(msg.TxIn)),
		sats: sats, assets: assets.Clone(),
	}
	if slots != nil {
		checked.slots = make(map[byte]uint32, len(slots))
		for slot, chain := range slots {
			checked.slots[slot] = chain
		}
	}
	for i, in := range msg.TxIn {
		entry := view.LookupEntry(in.PreviousOutPoint)
		if !matchesNativeXAPPreparedInput(owned.ordered[i], entry) {
			return nil, ruleError(ErrMissingTxOut, "verified native spend predecessor unavailable or changed")
		}
		checked.rows[i] = entry.spentOutput()
		checked.rows[i].PkScript = bytes.Clone(checked.rows[i].PkScript)
	}
	if err := view.checkNativeXAPCheckedSpend(tx, height, checked); err != nil {
		return nil, err
	}
	return checked, nil
}

// Install the same owned result on a fresh candidate view only after
// rechecking the exact parent, Full and each physical UTXO. No caller
// may replace the original journal rows or fee projection.
func (view *UtxoViewpoint) installCheckedNativeXAPSpend(tx *btcutil.Tx, height int32, checked *nativeXAPCheckedSpend) error {
	if err := view.checkNativeXAPCheckedSpend(tx, height, checked); err != nil {
		return err
	}
	if view.nativeSpends == nil {
		view.nativeSpends = make(map[chainhash.Hash]*nativeXAPCheckedSpend)
	}
	if _, exists := view.nativeSpends[checked.id]; exists {
		return ruleError(ErrOverwriteTx, "duplicate verified native spend")
	}
	view.nativeSpends[checked.id] = checked
	return nil
}

func (view *UtxoViewpoint) installVerifiedNativeXAPSpend(tx *btcutil.Tx, verifiedFull []byte, height int32,
	slots map[byte]uint32, inputs *nativeXAPPreparedInputs, sats int64, assets wire.TxAssets) error {
	checked, err := view.prepareVerifiedNativeXAPSpend(tx, verifiedFull, height, slots, inputs, sats, assets)
	if err != nil {
		return err
	}
	return view.installCheckedNativeXAPSpend(tx, height, checked)
}

// Use the same input/fee and state-transition entry points as the ordinary
// block validator. The current isolated source profiles call this only
// after their complete proof checks; unprepared native transactions still
// fail closed at both entry points. The installed result is single-use.
func (view *UtxoViewpoint) applyVerifiedNativeXAPSpend(tx *btcutil.Tx, verifiedFull []byte, height int32,
	slots map[byte]uint32, inputs *nativeXAPPreparedInputs, sats int64, assets wire.TxAssets,
	params *chaincfg.Params) ([]SpentTxOut, error) {
	if err := view.installVerifiedNativeXAPSpend(tx, verifiedFull, height, slots, inputs, sats, assets); err != nil {
		return nil, err
	}
	return view.applyInstalledNativeXAPSpend(tx, height, params)
}

// Execute only the installed, parent-bound result. Both the single-transaction
// preflight and the block execution use the fee and input checks for the exact
// Full; callers cannot supply a second fee projection after installation.
func (view *UtxoViewpoint) applyInstalledNativeXAPSpend(tx *btcutil.Tx, height int32,
	params *chaincfg.Params) ([]SpentTxOut, error) {
	if view == nil || tx == nil || tx.MsgTx() == nil {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	checked := view.nativeSpends[*tx.Hash()]
	if err := view.checkNativeXAPCheckedSpend(tx, height, checked); err != nil {
		return nil, err
	}
	defer delete(view.nativeSpends, *tx.Hash())
	sats, assets := checked.sats, checked.assets
	actualSats, actualAssets, err := CheckTransactionInputs(tx, false, height, view, params)
	if err != nil {
		return nil, err
	}
	if actualSats != sats || !equalNativeXAPParentAssets(actualAssets, assets) {
		return nil, ruleError(ErrBadFees, "verified native spend fees changed")
	}
	var journal []SpentTxOut
	if err := view.connectTransaction(tx, height, &journal); err != nil {
		return nil, err
	}
	return journal, nil
}

// nativeFullOpening is an owned projection of an authenticated birth, not
// a wallet statement or a second ledger. Rebind it to the actual prevout.
type nativeFullOpening struct {
	commitment, rho [32]byte
	recovery        []byte
	entries         int
}

func validateIndexedFConversion(raw []byte, tx *btcutil.Tx, ctx wire.NativeXAPContext,
	parent *blockNode, view *UtxoViewpoint, params *chaincfg.Params, accepted nativeXAPParentReader,
	slots map[byte]uint32, opening nativeFullOpening, gas *nativeXAPDeploymentRef,
	proofView txcore.View, verifier *txcore.NativeFConversion) (*nativeXAPPreparedInputs, wire.TxAssets, error) {
	if gas == nil || !isNativeXAPParentSnapshot(parent, accepted) {
		return nil, nil, nativeXAPParentNotReady(parent, txcore.ErrUnavailable)
	}
	msg := tx.MsgTx()
	vin, ok := msg.NativeXAPFTagVin()
	if !ok {
		return nil, nil, wire.ErrInvalidNativeXAPFrame
	}
	id := msg.TxIn[vin].PreviousOutPoint
	inputs, err := prepareNativeXAPInputs(parent, view, ctx, msg.TxIn, accepted, params, slots)
	if err != nil {
		return nil, nil, err
	}
	previous := inputs.FetchPrevOutput(id)
	if previous == nil || previous.SAssets == nil || !bytes.Equal(previous.SAssets.Recovery, opening.recovery) {
		return nil, nil, wire.ErrInvalidNativeXAPFrame
	}
	lock, err := wire.ExtractNativeXAPFullLock(previous.PkScript)
	if err != nil || lock != opening.commitment {
		return nil, nil, wire.ErrInvalidNativeXAPFrame
	}
	current, err := accepted.lookupNativeXAPDeployment(ctx.Universe, gas.name)
	if err != nil || current != *gas {
		return nil, nil, nativeXAPParentNotReady(parent, txcore.ErrUnavailable)
	}
	physical := make([]*wire.TxOut, len(inputs.ordered))
	facts := make(map[wire.OutPoint]txscript.NativeXAPPrevout, len(inputs.ordered))
	for i, p := range inputs.ordered {
		physical[i] = p.previous
		if i == vin {
			facts[p.id] = txscript.NativeXAPPrevout{Output: p.previous}
			continue
		}
		fact, err := nativeXAPSignaturePrevout(p.previous, p.deployments)
		if err != nil {
			return nil, nil, err
		}
		facts[p.id] = fact
	}
	fee, err := txscript.VerifyNativeFConversion(raw, msg, ctx, facts, opening.rho, opening.entries, slots, proofView, verifier)
	if err != nil {
		return nil, nil, err
	}
	quote, err := nativeXAPNetworkTariff(msg, physical, proofView.Height)
	if err != nil {
		return nil, nil, err
	}
	want, err := quote.Quote(gas.precision, 0, new(big.Int))
	if err != nil || want.Cmp(fee) != 0 {
		return nil, nil, ruleError(ErrBadFees, "native F conversion fee differs from the network tariff")
	}
	return inputs, wire.TxAssets{{Name: gas.name, Amount: assetcommon.Decimal{
		Precision: int(gas.precision), Value: new(big.Int).Set(fee),
	}}}, nil
}

func validateIndexedNativeFullSpend(raw []byte, tx *btcutil.Tx, ctx wire.NativeXAPContext,
	parent *blockNode, view *UtxoViewpoint, params *chaincfg.Params, accepted nativeXAPParentReader,
	slots map[byte]uint32, opening nativeFullOpening, fixedGas *nativeXAPDeploymentRef,
	verifier *txcore.DevNativeFToFParameters, budget txcore.Budget) (*nativeXAPPreparedInputs, int64, wire.TxAssets, error) {
	if tx == nil || tx.MsgTx() == nil || parent == nil || parent.height < 0 || parent.height == 1<<31-1 ||
		!isNativeXAPParentSnapshot(parent, accepted) || fixedGas == nil || verifier == nil ||
		verifier.Budget() != budget || opening.entries != verifier.Entries() {
		return nil, 0, nil, nativeXAPParentNotReady(parent, txcore.ErrUnavailable)
	}
	msg := tx.MsgTx()
	if !msg.IsNativeXAPFullMove() || len(msg.TxIn) != 1 || msg.TxIn[0] == nil {
		return nil, 0, nil, wire.ErrInvalidNativeXAPFrame
	}
	chain := uint32(ctx.ExecChain[0])<<8 | uint32(ctx.ExecChain[1])
	slot, err := xwire.ResolveChainSlot(slots, chain)
	if err != nil {
		return nil, 0, nil, err
	}
	id := msg.TxIn[0].PreviousOutPoint
	decoded, frame, err := wire.ParseNativeXAPSpendFull(raw, ctx, wire.TxVersion, budget.Bytes)
	if err != nil {
		return nil, 0, nil, err
	}
	if frame.TxID() != *tx.Hash() || frame.WitnessID() != *tx.WitnessHash() ||
		id.Hash == frame.TxID() || !decoded.IsNativeXAPFullMove() || decoded.TxIn[0].PreviousOutPoint != id {
		return nil, 0, nil, wire.ErrInvalidNativeXAPFrame
	}
	inputs, err := prepareNativeXAPInputs(parent, view, ctx, msg.TxIn, accepted, params, slots)
	if err != nil {
		return nil, 0, nil, err
	}
	previous := inputs.FetchPrevOutput(id)
	if previous == nil || previous.SAssets == nil || previous.SAssets.Mode != wire.PrivacyModeFull ||
		!bytes.Equal(previous.SAssets.Recovery, opening.recovery) {
		return nil, 0, nil, wire.ErrInvalidNativeXAPFrame
	}
	lock, err := wire.ExtractNativeXAPFullLock(previous.PkScript)
	if err != nil || lock != opening.commitment {
		return nil, 0, nil, wire.ErrInvalidNativeXAPFrame
	}
	outCtx := envelope.Context{Universe: ctx.Universe, Chain: chain}
	outs, err := txcore.NativeFOutputs(outCtx, slots, decoded.TxOut)
	if err != nil {
		return nil, 0, nil, err
	}
	digest, err := txscript.CalcDevNativeXAPFullMoveSignatureHash(frame.BaseBytes(), ctx, id, slot,
		previous, 0, txscript.SigHashDefault, budget.Bytes)
	if err != nil || len(digest) != 32 {
		return nil, 0, nil, wire.ErrInvalidNativeXAPFrame
	}
	current, err := accepted.lookupNativeXAPDeployment(ctx.Universe, fixedGas.name)
	if err != nil || current != *fixedGas {
		return nil, 0, nil, nativeXAPParentNotReady(parent, txcore.ErrUnavailable)
	}
	height := uint64(parent.height) + 1
	_, data, _ := decoded.NativeXAPFields()
	stack := decoded.TxIn[0].Witness
	if len(stack[0]) != 32 {
		return nil, 0, nil, wire.ErrInvalidNativeXAPFrame
	}
	fee, err := verifier.VerifyResolvedOutputs(outCtx, height,
		envelope.OutPoint{Hash: envelope.TxID(id.Hash), Index: id.Index}, lock, opening.rho,
		txcore.NativeDeployment{HostChain: uint32(fixedGas.hostChain[0])<<8 | uint32(fixedGas.hostChain[1]), HostTxID: fixedGas.hostTxID.String()},
		fixedGas.precision, outs, data, [32]byte(digest), txcore.DevNativeFToFWitness{AuthTag: [32]byte(stack[0]), Proof: [128]byte(stack[1])})
	if err != nil {
		return nil, 0, nil, err
	}
	assets, err := checkNativeXAPFullMoveNetworkFee(msg, []*wire.TxOut{previous}, height, *fixedGas, fee)
	if err != nil {
		return nil, 0, nil, err
	}
	return inputs, 0, assets, nil
}

func validateIndexedFCreate(raw []byte, tx *btcutil.Tx, ctx wire.NativeXAPContext, parent *blockNode,
	view *UtxoViewpoint, params *chaincfg.Params, accepted nativeXAPParentReader, slots map[byte]uint32,
	arrivals map[wire.OutPoint]devBTCNativeMReceipt, proofView txcore.View, gas *nativeXAPDeploymentRef, verifier *txcore.FullNativeCreationProof, limit int) (*nativeXAPPreparedInputs, wire.TxAssets, error) {
	if gas == nil || verifier == nil || !isNativeXAPParentSnapshot(parent, accepted) {
		return nil, nil, nativeXAPParentNotReady(parent, txcore.ErrUnavailable)
	}
	inputs, err := prepareNativeXAPInputs(parent, view, ctx, tx.MsgTx().TxIn, accepted, params, slots)
	if err != nil {
		return nil, nil, err
	}
	if len(inputs.ordered) != 1 {
		return nil, nil, wire.ErrInvalidNativeXAPFrame
	}
	p := inputs.ordered[0]
	var fee *big.Int
	if p.previous.SAssets == nil {
		previous, e := nativeXAPSignaturePrevout(p.previous, p.deployments)
		if e != nil {
			return nil, nil, e
		}
		fee, _, err = txscript.VerifyNativeTToF(raw, ctx, *tx.Hash(), *tx.WitnessHash(), proofView, previous, slots, verifier, limit)
	} else {
		if p.original == nil || p.previous.SAssets.Mode != wire.PrivacyModeSemi || len(p.deployments) != 0 {
			return nil, nil, wire.ErrInvalidNativeXAPFrame
		}
		birth, ordinal := nativeSemiBirth(proofView.Context, p.id, arrivals)
		fee, _, err = txscript.VerifyNativeMToF(raw, ctx, *tx.Hash(), *tx.WitnessHash(), proofView,
			txscript.NativeXAPPrevout{Output: p.previous}, birth, ordinal, slots, verifier, limit)
	}
	if err != nil {
		return nil, nil, err
	}
	return inputs, wire.TxAssets{{Name: gas.name, Amount: assetcommon.Decimal{
		Precision: int(gas.precision), Value: fee,
	}}}, nil
}
