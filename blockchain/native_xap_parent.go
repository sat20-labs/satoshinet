package blockchain

import (
	"bytes"
	"fmt"
	xwire "github.com/sat20-labs/xaplib/wire"
	"slices"

	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
)

// nativeXAPParentReader is an optional immutable, local snapshot at the exact
// candidate parent, like the read side of the branch asset view. Its rows must
// come from a verified prefix of the specified instance, not a signing packet,
// a live service, an observed carrier, or a wallet claim. There is deliberately
// no provider, activation or consensus caller for this interface here.
type nativeXAPParentReader interface {
	GetInternalTip() (int, chainhash.Hash, bool)
	lookupNativeXAPPrevious(universe [32]byte, id wire.OutPoint) (*nativeXAPAcceptedPrevious, error)
	lookupNativeXAPDeployment(universe [32]byte, name wire.AssetName) (nativeXAPDeploymentRef, error)
}

// nativeXAPOriginal preserves the verified hosted identity and effective
// spend domain. For a foreign output the provider must already have derived
// outpoint from the actual source host H and canonical XAP action (P:n), at
// the verified original position, and checked its source maturity obligations.
// For a native output hostTxID is its actual SatoshiNet TxID (N:vout).
type nativeXAPOriginal struct {
	outpoint   wire.OutPoint
	birth      wire.NativeXAPContext
	spendChain [2]byte
	hostTxID   chainhash.Hash
	height     uint32
	blockHash  chainhash.Hash
}

// Deployment identity is the actual accepted DEPLOY host chain and transaction H.
// Unlike an inclusion locator it must not change if that H moves to a new block.
type nativeXAPDeploymentRef struct {
	name      wire.AssetName
	precision uint8
	hostChain [2]byte
	hostTxID  chainhash.Hash
}

type nativeXAPAcceptedPrevious struct {
	fullBirth   *wire.MsgTx // in-memory reference to the verified archived F parent
	planKey     string      // Only for a source-verified P:n on this native parent.
	original    nativeXAPOriginal
	output      wire.TxOut               // complete actual T/M/F SatoshiNet output
	deployments []nativeXAPDeploymentRef // exact public basket order; private identities are proven, not exposed
	spent       bool                     // known spend in the verified prefix
}

type nativeXAPPreparedInput struct {
	id          wire.OutPoint
	previous    *wire.TxOut
	original    *nativeXAPOriginal // nil only for an ordinary local sats input
	deployments []nativeXAPDeploymentRef
	height      int32 // physical UTXO birth, including ordinary sats
	coinbase    bool  // must not change after maturity was checked
	nativeT     bool
}

// nativeXAPPreparedInputs holds one private, ordered snapshot. The existing
// script interface gets only detached copies; metadata not represented in an
// ordinary TxOut remains alongside it for the future native signature path.
type nativeXAPPreparedInputs struct {
	parentHash   chainhash.Hash
	parentHeight int32
	context      wire.NativeXAPContext
	ordered      []nativeXAPPreparedInput
	byID         map[wire.OutPoint]int
}

var _ txscript.PrevOutputFetcher = (*nativeXAPPreparedInputs)(nil)

func (p *nativeXAPPreparedInputs) FetchPrevOutput(id wire.OutPoint) *wire.TxOut {
	if p == nil {
		return nil
	}
	i, ok := p.byID[id]
	if !ok {
		return nil
	}
	return cloneNativeXAPPrevious(p.ordered[i].previous)
}

// nativeXAPSignaturePrevout projects an authenticated, ordered transparent
// predecessor into the common signature input. The caller owns the original
// output and must keep it and its deployment facts stable during signing.
func nativeXAPSignaturePrevout(out *wire.TxOut, deployments []nativeXAPDeploymentRef) (txscript.NativeXAPPrevout, error) {
	var zero txscript.NativeXAPPrevout
	if xwire.OriginalOutput(out) && len(deployments) == 0 {
		return txscript.NativeXAPPrevout{Output: out}, nil
	}
	if out == nil || out.SAssets != nil || len(out.Assets) != len(deployments) {
		return zero, wire.ErrInvalidNativeXAPFrame
	}
	prev := txscript.NativeXAPPrevout{Output: out}
	if len(deployments) != 0 {
		prev.Assets = make(map[wire.AssetName]txscript.NativeXAPRegisteredAsset, len(deployments))
	}
	for i, d := range deployments {
		if d.name != out.Assets[i].Name || d.hostTxID == (chainhash.Hash{}) {
			return zero, wire.ErrInvalidNativeXAPFrame
		}
		if _, duplicate := prev.Assets[d.name]; duplicate {
			return zero, wire.ErrInvalidNativeXAPFrame
		}
		prev.Assets[d.name] = txscript.NativeXAPRegisteredAsset{
			Deployment: txscript.NativeXAPDeployment{Chain: d.hostChain, HostTxID: d.hostTxID.String()},
			Precision:  d.precision,
		}
	}
	return prev, nil
}

func cloneNativeXAPPrevious(out *wire.TxOut) *wire.TxOut {
	if out == nil {
		return nil
	}
	return &wire.TxOut{Value: out.Value, Assets: out.Assets.Clone(),
		PkScript: bytes.Clone(out.PkScript), SAssets: out.SAssets.Clone()}
}

func nativeXAPParentNotReady(parent *blockNode, cause error) error {
	if parent == nil {
		return AssetIndexerNotReadyError{TargetHeight: -1, Cause: cause}
	}
	return AssetIndexerNotReadyError{TargetHeight: int(parent.height), TargetHash: parent.hash, Cause: cause}
}

func isNativeXAPParentSnapshot(parent *blockNode, accepted nativeXAPParentReader) bool {
	if parent == nil || accepted == nil {
		return false
	}
	height, hash, known := accepted.GetInternalTip()
	return known && height == int(parent.height) && hash == parent.hash
}

// prepareNativeXAPTransparentInputs resolves actual local T/P2TR UTXOs
// before any spend is applied. An inbound Anchor creates a local R:vout;
// its foreign P:n is never an alternative spend reference. Missing branch
// or deployment evidence is not permanent invalidity.
// The caller owns the UTXO view and must hold it stable during this read.
func prepareNativeXAPTransparentInputs(parent *blockNode, utxos *UtxoViewpoint,
	ctx wire.NativeXAPContext, inputs []*wire.TxIn, accepted nativeXAPParentReader, params *chaincfg.Params) (*nativeXAPPreparedInputs, error) {
	return prepareNativeXAPInputs(parent, utxos, ctx, inputs, accepted, params, nil)
}

// prepareNativeXAPInputs resolves a single ordered actual predecessor vector
// for all tiers. Private slots must come from the authenticated instance,
// not the transaction or the shape of the payment script. With nil slots
// the existing transparent callers remain T-only.
func prepareNativeXAPInputs(parent *blockNode, utxos *UtxoViewpoint,
	ctx wire.NativeXAPContext, inputs []*wire.TxIn, accepted nativeXAPParentReader,
	params *chaincfg.Params, slots map[byte]uint32) (*nativeXAPPreparedInputs, error) {

	if parent == nil || parent.height < 0 || utxos == nil || params == nil || *utxos.BestHash() != parent.hash {
		return nil, nativeXAPParentNotReady(parent, fmt.Errorf("native XAP UTXO view does not match candidate parent"))
	}
	if ctx.Universe == ([32]byte{}) || ctx.ExecChain != ([2]byte{envelope.SatoshiNet, envelope.PlanNetwork}) || len(inputs) == 0 {
		return nil, ruleError(ErrBadTxInput, "invalid native XAP input context")
	}
	if accepted != nil && !isNativeXAPParentSnapshot(parent, accepted) {
		return nil, nativeXAPParentNotReady(parent, fmt.Errorf("native XAP accepted view does not match candidate parent"))
	}
	p := &nativeXAPPreparedInputs{
		parentHash: parent.hash, parentHeight: parent.height, context: ctx,
		ordered: make([]nativeXAPPreparedInput, 0, len(inputs)),
		byID:    make(map[wire.OutPoint]int, len(inputs)),
	}
	for _, in := range inputs {
		if in == nil || in.PreviousOutPoint.Hash == (chainhash.Hash{}) || len(in.SignatureScript) != 0 {
			return nil, ruleError(ErrBadTxInput, "invalid native XAP transparent input reference")
		}
		id := in.PreviousOutPoint
		if _, found := p.byID[id]; found {
			return nil, ruleError(ErrDuplicateTxInputs, fmt.Sprintf("duplicate native XAP input %s", id))
		}
		local := utxos.LookupEntry(id)
		if local != nil && !local.IsSpent() && local.IsCoinBase() &&
			int64(parent.height)+1-int64(local.BlockHeight()) < int64(params.CoinbaseMaturity) {
			return nil, ruleError(ErrImmatureSpend, fmt.Sprintf("native XAP input %s spends immature coinbase", id))
		}
		var prev nativeXAPPreparedInput
		var err error
		if local != nil && local.sAssets != nil {
			prev, err = prepareNativeXAPPrivateInput(parent, ctx, id, local, accepted, slots)
		} else {
			prev, err = prepareNativeXAPTransparentInput(parent, ctx, id, local, accepted)
		}
		if err != nil {
			return nil, err
		}
		// Pin the complete physical UTXO metadata as well as its bytes.
		// Ordinary sats inputs also have a birth and coinbase maturity;
		// those must not be reacquired from a changed view at execution.
		prev.height = local.BlockHeight()
		prev.coinbase = local.IsCoinBase()
		prev.nativeT = local.IsNativeXAPTransparent()
		p.byID[id] = len(p.ordered)
		p.ordered = append(p.ordered, prev)
	}
	if accepted != nil && !isNativeXAPParentSnapshot(parent, accepted) {
		return nil, nativeXAPParentNotReady(parent, fmt.Errorf("native XAP accepted view changed while resolving inputs"))
	}
	return p, nil
}

func prepareNativeXAPTransparentInput(parent *blockNode, ctx wire.NativeXAPContext,
	id wire.OutPoint, local *UtxoEntry, accepted nativeXAPParentReader) (nativeXAPPreparedInput, error) {

	var zero nativeXAPPreparedInput
	notReady := func(cause error) (nativeXAPPreparedInput, error) {
		return zero, nativeXAPParentNotReady(parent, fmt.Errorf("native XAP input %s: %w", id, cause))
	}
	spent := func() (nativeXAPPreparedInput, error) {
		return zero, ruleError(ErrMissingTxOut, fmt.Sprintf("native XAP input %s is already spent", id))
	}
	if local == nil {
		return zero, ruleError(ErrMissingTxOut, fmt.Sprintf("missing actual native XAP UTXO %s", id))
	}
	if local.sAssets != nil {
		return zero, ruleError(ErrBadTxInput, "native XAP transparent preflight does not spend M/F outputs")
	}
	if local.BlockHeight() <= 0 || local.BlockHeight() > parent.height || local.Amount() < 0 {
		return notReady(fmt.Errorf("local UTXO is not in the candidate parent prefix"))
	}
	if local.IsSpent() {
		return spent()
	}
	if !txscript.IsPayToTaproot(local.PkScript()) {
		return zero, ruleError(ErrBadTxInput, "native XAP transparent preflight requires an original Taproot lock")
	}
	if len(local.TxAssets()) == 0 {
		if local.IsNativeXAPTransparent() {
			return notReady(fmt.Errorf("native T predecessor lacks its original asset basket"))
		}
		return nativeXAPPreparedInput{id: id, previous: wire.NewTxOut(local.Amount(), nil, bytes.Clone(local.PkScript()))}, nil
	}
	if !local.IsNativeXAPTransparent() && !local.IsCoinBase() && xwire.OriginalOutput(nativeSpendEntryOutput(local)) {
		return nativeXAPPreparedInput{id: id, previous: cloneNativeXAPPrevious(nativeSpendEntryOutput(local))}, nil
	}
	if !local.IsNativeXAPTransparent() {
		return zero, ruleError(ErrBadTxInput, "native XAP asset input lacks the actual native custody flag")
	}
	// The custody flag is necessary but not sufficient: resolve the
	// actual birth and deployments from the same accepted parent.
	if accepted == nil || !isNativeXAPParentSnapshot(parent, accepted) {
		return notReady(fmt.Errorf("verified native XAP predecessor view is unavailable at the candidate parent"))
	}
	record, err := accepted.lookupNativeXAPPrevious(ctx.Universe, id)
	if err != nil {
		return notReady(err)
	}
	if record == nil {
		return notReady(fmt.Errorf("verified native XAP predecessor is unavailable"))
	}
	if record.output.SAssets != nil {
		return zero, ruleError(ErrBadTxInput, "native XAP transparent preflight does not spend a typed predecessor")
	}
	from := record.original
	if from.outpoint != id || from.birth.Universe != ctx.Universe || from.spendChain != ctx.ExecChain ||
		from.hostTxID == (chainhash.Hash{}) || from.blockHash == (chainhash.Hash{}) || from.height == 0 ||
		record.output.Value < 0 || !txscript.IsPayToTaproot(record.output.PkScript) {
		return notReady(fmt.Errorf("verified original reference or spend lock does not match"))
	}

	// The physical local birth is authoritative, including the actual
	// AnchorTx vout for an inbound asset. Foreign P:n is only provenance.
	if from.birth.ExecChain != ctx.ExecChain || from.hostTxID != id.Hash ||
		from.height > uint32(parent.height) || !nativeXAPParentContains(parent, int32(from.height), from.blockHash) {
		return notReady(fmt.Errorf("verified native birth is not on the candidate parent branch"))
	}
	if record.spent || uint32(local.BlockHeight()) != from.height || local.Amount() != record.output.Value ||
		!bytes.Equal(local.PkScript(), record.output.PkScript) || !equalNativeXAPParentAssets(local.TxAssets(), record.output.Assets) {
		return notReady(fmt.Errorf("verified native birth or spend state differs from the actual UTXO"))
	}
	if err := checkNativeXAPParentDeployments(ctx.Universe, record, accepted); err != nil {
		return notReady(err)
	}
	if !isNativeXAPParentSnapshot(parent, accepted) {
		return notReady(fmt.Errorf("verified native XAP predecessor view changed during lookup"))
	}
	prev := nativeXAPPreparedInput{
		id: id, previous: cloneNativeXAPPrevious(&record.output), original: &from,
		deployments: slices.Clone(record.deployments),
	}
	return prev, nil
}

// prepareNativeXAPPrivateInput binds a typed local predecessor to the
// already authenticated parent facts. It neither decrypts the private basket
// nor replaces the proof verifier; that verifier must establish authorization,
// exact asset identities and conservation before a state transition.
func prepareNativeXAPPrivateInput(parent *blockNode, ctx wire.NativeXAPContext,
	id wire.OutPoint, local *UtxoEntry, accepted nativeXAPParentReader,
	slots map[byte]uint32) (nativeXAPPreparedInput, error) {
	var zero nativeXAPPreparedInput
	if len(slots) == 0 {
		return zero, ruleError(ErrBadTxInput, "private native XAP predecessor requires an authenticated instance slot")
	}
	if local == nil || local.IsSpent() {
		return zero, ruleError(ErrMissingTxOut, "private native XAP predecessor is not unspent")
	}
	if local.BlockHeight() <= 0 || local.BlockHeight() > parent.height ||
		!validNativeSpendLocalOutput(ctx, slots, id, nativeSpendEntryOutput(local), local.IsNativeXAPTransparent(), local.IsCoinBase()) {
		return zero, nativeXAPParentNotReady(parent, fmt.Errorf("invalid local private native XAP predecessor %s", id))
	}
	if accepted == nil || !isNativeXAPParentSnapshot(parent, accepted) {
		return zero, nativeXAPParentNotReady(parent, fmt.Errorf("private native XAP predecessor facts are unavailable"))
	}
	record, err := accepted.lookupNativeXAPPrevious(ctx.Universe, id)
	if err != nil {
		return zero, nativeXAPParentNotReady(parent, err)
	}
	if record == nil || record.spent || record.output.SAssets == nil ||
		len(record.deployments) != 0 || len(record.output.Assets) != 0 ||
		!equalNativeSpendOutput(nativeSpendEntryOutput(local), &record.output) {
		return zero, nativeXAPParentNotReady(parent, fmt.Errorf("private native XAP predecessor differs from authenticated output"))
	}
	from := record.original
	if from.outpoint != id || from.birth != ctx || from.spendChain != ctx.ExecChain ||
		from.hostTxID != id.Hash || from.height != uint32(local.BlockHeight()) ||
		!nativeXAPParentContains(parent, local.BlockHeight(), from.blockHash) ||
		!isNativeXAPParentSnapshot(parent, accepted) {
		return zero, nativeXAPParentNotReady(parent, fmt.Errorf("private native XAP predecessor is not on the authenticated parent"))
	}
	return nativeXAPPreparedInput{id: id, previous: cloneNativeXAPPrevious(&record.output), original: &from}, nil
}

func nativeXAPParentContains(parent *blockNode, height int32, hash chainhash.Hash) bool {
	if parent == nil || height < 0 || height > parent.height {
		return false
	}
	ancestor := parent.Ancestor(height)
	return ancestor != nil && hash != (chainhash.Hash{}) && ancestor.hash == hash
}

func equalNativeXAPParentAssets(a, b wire.TxAssets) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := &a[i], &b[i]
		// Numeric equality alone is insufficient: the prior asset's precision
		// is part of its canonical representation and of the signature inputs.
		if x.Name != y.Name || x.BindingSat != y.BindingSat || x.Amount.Precision != y.Amount.Precision ||
			x.Amount.Validate() != nil || y.Amount.Validate() != nil || x.Amount.Value.Cmp(y.Amount.Value) != 0 {
			return false
		}
	}
	return true
}

func checkNativeXAPParentDeployments(universe [32]byte, record *nativeXAPAcceptedPrevious, accepted nativeXAPParentReader) error {
	assets := record.output.Assets
	if len(assets) == 0 || len(record.deployments) != len(assets) {
		return fmt.Errorf("missing native XAP predecessor basket or deployment references")
	}
	precisions := make(map[string]uint8, len(assets))
	for i := range assets {
		a, d := &assets[i], record.deployments[i]
		if a.BindingSat != 0 || d.name != a.Name || !validNativeXAPDeploymentChain(d.hostChain, record.original.spendChain[1]) || d.hostTxID == (chainhash.Hash{}) {
			return fmt.Errorf("invalid original native XAP asset or deployment reference")
		}
		current, err := accepted.lookupNativeXAPDeployment(universe, a.Name)
		if err != nil {
			return err
		}
		if current != d {
			return fmt.Errorf("actual DEPLOY no longer matches original asset %s", a.Name.String())
		}
		precisions[xwire.XAPCode(a.Name)] = d.precision
	}
	return wire.CheckNativeXAPTransparentOutput(&record.output, precisions)
}
