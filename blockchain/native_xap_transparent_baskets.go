package blockchain

import (
	"bytes"
	"fmt"
	xwire "github.com/sat20-labs/xaplib/wire"
	"math/big"
	"slices"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/amount"
)

// The identity for future arithmetic is the deployment's chain and host H.
// Name and precision are authenticated metadata, not alternate asset keys.
type nativeXAPTransparentBasketEntry struct {
	deployment nativeXAPDeploymentRef
	amount     *big.Int // detached coefficient at deployment.precision
}

type nativeXAPTransparentInputBasket struct {
	previous wire.OutPoint
	entries  []nativeXAPTransparentBasketEntry
}

type nativeXAPTransparentBaskets struct {
	inputs  []nativeXAPTransparentInputBasket   // indexed by original vin
	outputs [][]nativeXAPTransparentBasketEntry // indexed by actual vout, including D3
}

type nativeXAPDeploymentID struct {
	chain [2]byte
	hash  chainhash.Hash
}

// Native XAP assets are deployed only on Bitcoin in the instance's
// network, independently of their MintChain and later spend domain.
// The accepted parent registry must also authenticate the deployment H.
func validNativeXAPDeploymentChain(chain [2]byte, network byte) bool {
	return xwire.IssuerChain(chain, network)
}

func (d nativeXAPDeploymentRef) id() nativeXAPDeploymentID {
	return nativeXAPDeploymentID{chain: d.hostChain, hash: d.hostTxID}
}

// projectNativeXAPTransparentBaskets preserves every actual position. An
// ordinary sats-only slot has no entries; a D3 asset basket appears only at
// its own vout. The caller supplies the checked native transaction/context
// and the ordered inputs already prepared for that same parent and reader.
// Export scripts, witness, conservation, fee, and state effects still need
// separate validation. There are no admission callers.
func projectNativeXAPTransparentBaskets(parent *blockNode, ctx wire.NativeXAPContext, tx *wire.MsgTx,
	prepared *nativeXAPPreparedInputs, accepted nativeXAPParentReader) (nativeXAPTransparentBaskets, error) {
	var zero nativeXAPTransparentBaskets
	notReady := func(err error) (nativeXAPTransparentBaskets, error) {
		return zero, nativeXAPParentNotReady(parent, err)
	}
	if tx == nil || !tx.IsNativeXAP() || len(tx.TxOut) == 0 {
		return zero, wire.ErrInvalidNativeXAPFrame
	}
	if parent == nil || parent.height < 0 || ctx.Universe == ([32]byte{}) || prepared == nil || len(tx.TxIn) == 0 ||
		prepared.parentHash != parent.hash || prepared.parentHeight != parent.height || prepared.context != ctx ||
		len(prepared.ordered) != len(tx.TxIn) || len(prepared.byID) != len(tx.TxIn) {
		return notReady(fmt.Errorf("native XAP basket projection requires all prepared parent inputs"))
	}
	var originalContext bytes.Buffer
	if err := tx.WriteNativeXAPContext(&originalContext); err != nil {
		return zero, err
	}
	if !bytes.Equal(originalContext.Bytes(), append(ctx.Universe[:], ctx.ExecChain[:]...)) {
		return notReady(fmt.Errorf("native XAP basket context does not match the prepared transaction"))
	}
	if accepted != nil && !isNativeXAPParentSnapshot(parent, accepted) {
		return notReady(fmt.Errorf("native XAP basket registry does not match the candidate parent"))
	}

	registered := make(map[wire.AssetName]nativeXAPDeploymentRef)
	names := make(map[nativeXAPDeploymentID]wire.AssetName)
	precisions := make(map[string]uint8)
	remember := func(name wire.AssetName, d nativeXAPDeploymentRef) error {
		if d.name != name || !validNativeXAPDeploymentChain(d.hostChain, ctx.ExecChain[1]) || d.hostTxID == (chainhash.Hash{}) {
			return fmt.Errorf("native XAP asset %s has no matching deployment", name.String())
		}
		key := d.id()
		if old, ok := registered[name]; ok && old != d {
			return fmt.Errorf("native XAP asset %s has conflicting deployments", name.String())
		}
		if old, ok := names[key]; ok && old != name {
			return fmt.Errorf("native XAP deployment %s is aliased", key.hash)
		}
		registered[name], names[key], precisions[xwire.XAPCode(name)] = d, name, d.precision
		return nil
	}
	basket := func(out *wire.TxOut) ([]nativeXAPTransparentBasketEntry, error) {
		if err := wire.CheckNativeXAPTransparentOutput(out, precisions); err != nil {
			return nil, err
		}
		entries := make([]nativeXAPTransparentBasketEntry, len(out.Assets))
		for i, a := range out.Assets {
			if a.BindingSat != 0 {
				return nil, wire.ErrInvalidNativeXAPFrame
			}
			entries[i] = nativeXAPTransparentBasketEntry{deployment: registered[a.Name], amount: new(big.Int).Set(a.Amount.Value)}
		}
		return entries, nil
	}

	result := nativeXAPTransparentBaskets{
		inputs:  make([]nativeXAPTransparentInputBasket, len(tx.TxIn)),
		outputs: make([][]nativeXAPTransparentBasketEntry, len(tx.TxOut)),
	}
	for i, in := range prepared.ordered {
		index, ok := prepared.byID[in.id]
		if !ok || index != i || tx.TxIn[i] == nil || tx.TxIn[i].PreviousOutPoint != in.id || in.previous == nil ||
			in.previous.SAssets != nil || len(in.previous.Assets) != len(in.deployments) {
			return notReady(fmt.Errorf("native XAP basket input %d has incomplete parent facts", i))
		}
		result.inputs[i].previous = in.id
		if len(in.previous.Assets) == 0 {
			if in.original != nil {
				return notReady(fmt.Errorf("native XAP basket input %d lacks its accepted assets", i))
			}
			continue
		}
		if accepted == nil || in.original == nil || in.original.outpoint != in.id || in.original.birth.Universe != ctx.Universe ||
			in.original.spendChain != ctx.ExecChain {
			return notReady(fmt.Errorf("native XAP basket input %d lacks matching parent origin evidence", i))
		}
		// A second reader at the same block hash must also agree about the
		// original output and its consumption state, not only its registry.
		current, err := accepted.lookupNativeXAPPrevious(ctx.Universe, in.id)
		if err != nil {
			return notReady(err)
		}
		if current == nil || current.spent || current.original != *in.original ||
			current.output.SAssets != nil || current.output.Value != in.previous.Value ||
			!bytes.Equal(current.output.PkScript, in.previous.PkScript) ||
			!equalNativeXAPParentAssets(current.output.Assets, in.previous.Assets) ||
			!slices.Equal(current.deployments, in.deployments) {
			return notReady(fmt.Errorf("native XAP basket input %d differs from the accepted predecessor", i))
		}
		for j, d := range in.deployments {
			name := in.previous.Assets[j].Name
			// A prepared basket is not the registry. Bind each distinct
			// input definition to the same accepted parent view before
			// using it for output projection, conservation or fees.
			if _, known := registered[name]; !known {
				current, err := accepted.lookupNativeXAPDeployment(ctx.Universe, name)
				if err != nil {
					return notReady(err)
				}
				if current != d {
					return notReady(fmt.Errorf("native XAP input %d deployment %s differs from the candidate parent", i, name.String()))
				}
			}
			if err := remember(name, d); err != nil {
				return notReady(err)
			}
		}
		entries, err := basket(in.previous)
		if err != nil {
			return notReady(fmt.Errorf("native XAP basket input %d: %w", i, err))
		}
		result.inputs[i].entries = entries
	}

	for i, out := range tx.TxOut {
		if out == nil || out.SAssets != nil {
			return zero, wire.ErrInvalidNativeXAPFrame
		}
		if len(out.Assets) == 0 {
			continue
		}
		for _, a := range out.Assets {
			if _, ok := registered[a.Name]; ok {
				continue
			}
			// All input baskets are complete. A known deployment with no
			// input remains in the outputs; this projection does not judge
			// conservation. Never fill a missing definition from a wire amount.
			if accepted == nil {
				return notReady(fmt.Errorf("native XAP output %d asset %s has no matching input or parent deployment evidence", i, a.Name.String()))
			}
			d, err := accepted.lookupNativeXAPDeployment(ctx.Universe, a.Name)
			if err != nil {
				return notReady(fmt.Errorf("native XAP output %d asset %s has no matching input: %w", i, a.Name.String(), err))
			}
			if err := remember(a.Name, d); err != nil {
				return notReady(err)
			}
		}
		entries, err := basket(out)
		if err != nil {
			return zero, fmt.Errorf("native XAP basket output %d: %w", i, err)
		}
		result.outputs[i] = entries
	}
	if accepted != nil && !isNativeXAPParentSnapshot(parent, accepted) {
		return notReady(fmt.Errorf("native XAP basket registry changed during projection"))
	}
	return result, nil
}

// nativeXAPTransparentTransferGasDelta checks conservation for an ordinary
// native T transfer, not minting or burning. Use complete baskets from
// projectNativeXAPTransparentBaskets, including each D3 output once. The
// caller must supply the fixed Gas deployment already authenticated by the
// instance policy in the same parent view; a name is not sufficient.
// The result is the exact Gas input minus output, not a fee quote or approval.
func nativeXAPTransparentTransferGasDelta(baskets nativeXAPTransparentBaskets, fixedGas nativeXAPDeploymentID) (*big.Int, error) {
	if fixedGas.chain[0] != 0 || fixedGas.hash == (chainhash.Hash{}) {
		return nil, nativeXAPParentNotReady(nil, fmt.Errorf("missing authenticated native XAP Gas deployment"))
	}
	return nativeXAPTransparentDelta(baskets, fixedGas.chain[1], &fixedGas)
}

// checkNativeXAPTransparentConservation checks fee-free transfers, including
// every native DeAnchor. It does not require a GAS input or fee deployment.
func checkNativeXAPTransparentConservation(baskets nativeXAPTransparentBaskets, network byte) error {
	_, err := nativeXAPTransparentDelta(baskets, network, nil)
	return err
}

func nativeXAPTransparentDelta(baskets nativeXAPTransparentBaskets, network byte, feeAsset *nativeXAPDeploymentID) (*big.Int, error) {
	if len(baskets.inputs) == 0 || len(baskets.outputs) == 0 {
		return nil, wire.ErrInvalidNativeXAPFrame
	}

	deployments := make(map[nativeXAPDeploymentID]nativeXAPDeploymentRef)
	sums := make(map[nativeXAPDeploymentID]*big.Int)
	add := func(entries []nativeXAPTransparentBasketEntry, input bool) error {
		for _, entry := range entries {
			id := entry.deployment.id()
			if id.hash == (chainhash.Hash{}) || entry.amount == nil || entry.amount.Sign() <= 0 || entry.amount.BitLen() > 128 {
				return wire.ErrInvalidNativeXAPFrame
			}
			if !validNativeXAPDeploymentChain(id.chain, network) {
				return nativeXAPParentNotReady(nil, fmt.Errorf("native XAP basket deployment is not on the instance Bitcoin network"))
			}
			if d, ok := deployments[id]; ok && d != entry.deployment {
				return wire.ErrInvalidNativeXAPFrame
			}
			deployments[id] = entry.deployment
			amount.AccumulateNet(sums, id, entry.amount, input)
		}
		return nil
	}
	for _, in := range baskets.inputs {
		if err := add(in.entries, true); err != nil {
			return nil, err
		}
	}
	for _, out := range baskets.outputs {
		if err := add(out, false); err != nil {
			return nil, err
		}
	}

	// The zero identity cannot occur in an authenticated basket. With no
	// fee asset (DeAnchor), the same shared check requires every net to be zero.
	var key nativeXAPDeploymentID
	gas := new(big.Int)
	if feeAsset != nil {
		key = *feeAsset
		if net := sums[key]; net != nil {
			gas.Set(net)
		}
	}
	if err := amount.CheckAssetNet(sums, key, gas); err != nil {
		return nil, ruleError(ErrBadFees, err.Error())
	}
	return gas, nil
}
