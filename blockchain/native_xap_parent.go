package blockchain

import (
	"bytes"
	"fmt"
	"slices"

	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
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

// Deployment identity is the actual accepted BTC DEPLOY host transaction H.
// Unlike an inclusion locator it must not change if that H moves to a new block.
type nativeXAPDeploymentRef struct {
	name      wire.AssetName
	precision uint8
	hostChain [2]byte
	hostTxID  chainhash.Hash
}

type nativeXAPAcceptedPrevious struct {
	original    nativeXAPOriginal
	output      wire.TxOut               // actual SatoshiNet lock and exact public basket
	deployments []nativeXAPDeploymentRef // exact, in original TxAssets order
	spent       bool                     // known spend in the verified prefix
}

type nativeXAPPreparedInput struct {
	id          wire.OutPoint
	previous    *wire.TxOut
	original    *nativeXAPOriginal // nil only for an ordinary local sats input
	deployments []nativeXAPDeploymentRef
}

// nativeXAPPreparedInputs holds one private, ordered snapshot. The existing
// script interface gets only detached copies; metadata not represented in an
// ordinary TxOut remains alongside it for the future native signature path.
type nativeXAPPreparedInputs struct {
	ordered []nativeXAPPreparedInput
	byID    map[wire.OutPoint]int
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
	return cloneNativeXAPTransparentPrevious(p.ordered[i].previous)
}

func cloneNativeXAPTransparentPrevious(out *wire.TxOut) *wire.TxOut {
	return wire.NewTxOut(out.Value, out.Assets.Clone(), bytes.Clone(out.PkScript))
}

func nativeXAPParentNotReady(parent *blockNode, cause error) error {
	if parent == nil {
		return AssetIndexerNotReadyError{TargetHeight: -1, Cause: cause}
	}
	return AssetIndexerNotReadyError{TargetHeight: int(parent.height), TargetHash: parent.hash, Cause: cause}
}

func isNativeXAPParentSnapshot(parent *blockNode, accepted nativeXAPParentReader) bool {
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

	if parent == nil || parent.height < 0 || utxos == nil || params == nil || *utxos.BestHash() != parent.hash {
		return nil, nativeXAPParentNotReady(parent, fmt.Errorf("native XAP UTXO view does not match candidate parent"))
	}
	if ctx.Universe == ([32]byte{}) || ctx.ExecChain != ([2]byte{1, 2}) || len(inputs) == 0 {
		return nil, ruleError(ErrBadTxInput, "invalid regtest native XAP transparent input context")
	}
	if accepted != nil && !isNativeXAPParentSnapshot(parent, accepted) {
		return nil, nativeXAPParentNotReady(parent, fmt.Errorf("native XAP accepted view does not match candidate parent"))
	}
	p := &nativeXAPPreparedInputs{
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
		prev, err := prepareNativeXAPTransparentInput(parent, ctx, id, local, accepted)
		if err != nil {
			return nil, err
		}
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
	if local.BlockHeight() < 0 || local.BlockHeight() > parent.height || local.Amount() < 0 {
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
	// A native T custody flag is not sufficient to authenticate the
	// asset. Resolve its actual birth and deployments below, then compare
	// the full accepted output with this parent-bound UTXO.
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
		id: id, previous: cloneNativeXAPTransparentPrevious(&record.output), original: &from,
		deployments: slices.Clone(record.deployments),
	}
	return prev, nil
}

func nativeXAPParentContains(parent *blockNode, height int32, hash chainhash.Hash) bool {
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
		if a.BindingSat != 0 || d.name != a.Name || d.hostChain != ([2]byte{0, 2}) || d.hostTxID == (chainhash.Hash{}) {
			return fmt.Errorf("invalid original native XAP asset or BTC deployment reference")
		}
		current, err := accepted.lookupNativeXAPDeployment(universe, a.Name)
		if err != nil {
			return err
		}
		if current != d {
			return fmt.Errorf("actual BTC DEPLOY no longer matches original asset %s", a.Name.String())
		}
		precisions[a.Name.Ticker] = d.precision
	}
	return wire.CheckNativeXAPTransparentOutput(&record.output, precisions)
}
