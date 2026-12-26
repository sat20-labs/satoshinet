package blockchain

import (
	"errors"
	"fmt"

	assetcommon "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// validateIndexedNativeSemiSpend uses the same parent inputs and checked
// transition as ordinary T. The proof view and verifier set must be obtained
// independently of the candidate from the pinned instance. An Anchor's
// commitment birth coordinates come from its authenticated source receipt,
// not the physical SatoshiNet outpoint.
func validateIndexedNativeSemiSpend(raw []byte, tx *btcutil.Tx, ctx wire.NativeXAPContext,
	version int32, parent *blockNode, view *UtxoViewpoint, params *chaincfg.Params,
	accepted nativeXAPParentReader, slots map[byte]uint32, birthAt func(envelope.Context, wire.OutPoint) (envelope.Context, uint32),
	credits map[wire.OutPoint]txcore.NativeCInput, proofView txcore.View, fixedGas *nativeXAPDeploymentRef, verifiers *txcore.SemiVerifiers,
	budget txcore.Budget) (*nativeXAPPreparedInputs, int64, wire.TxAssets, error) {

	if tx == nil || tx.MsgTx() == nil || parent == nil || parent.height < 0 || parent.height == 1<<31-1 ||
		!isNativeXAPParentSnapshot(parent, accepted) || fixedGas == nil ||
		verifiers == nil || verifiers.Budget() != budget {
		return nil, 0, nil, nativeXAPParentNotReady(parent, txcore.ErrUnavailable)
	}
	msg := tx.MsgTx()
	full, err := wire.ParseNativeXAPSemiSpendFull(raw, ctx, version, budget.Bytes)
	if err != nil {
		return nil, 0, nil, err
	}
	if full.TxID() != *tx.Hash() || full.WitnessID() != *tx.WitnessHash() ||
		msg.TxHash() != full.TxID() || msg.WitnessHash() != full.WitnessID() {
		return nil, 0, nil, wire.ErrInvalidNativeXAPFrame
	}
	chain := uint32(ctx.ExecChain[0])<<8 | uint32(ctx.ExecChain[1])
	if proofView.Context != (envelope.Context{Universe: ctx.Universe, Chain: chain}) ||
		proofView.Height != uint64(parent.height)+1 {
		return nil, 0, nil, nativeXAPParentNotReady(parent, txcore.ErrUnavailable)
	}
	slot, err := xwire.ResolveChainSlot(slots, chain)
	if err != nil {
		return nil, 0, nil, err
	}
	prepared, err := prepareNativeXAPInputs(parent, view, ctx, msg.TxIn, accepted, params, slots)
	if err != nil {
		return nil, 0, nil, err
	}
	previous := make([]*txcore.SemiPrevious, len(prepared.ordered))
	signatures := make(map[wire.OutPoint]txscript.NativeXAPPrevout, len(prepared.ordered))
	physical := make([]*wire.TxOut, len(prepared.ordered))
	for i, p := range prepared.ordered {
		if p.id.Hash == full.TxID() || p.previous == nil {
			return nil, 0, nil, wire.ErrInvalidNativeXAPFrame
		}
		out := p.previous
		physical[i] = out
		id := envelope.OutPoint{Hash: envelope.TxID(p.id.Hash), Index: p.id.Index}
		birth, num := birthAt(proofView.Context, p.id)
		if out.SAssets != nil {
			if p.original == nil || out.SAssets.Mode != wire.PrivacyModeSemi || len(p.deployments) != 0 {
				return nil, 0, nil, wire.ErrInvalidNativeXAPFrame
			}
			var prior txcore.SemiPrevious
			if out.SAssets.IsProofAnchor() {
				prior, err = credits[p.id].Previous(id, birth, num, slot, out)
			} else {
				prior, err = txcore.NativeSemiPrevious(id, birth, num, chain, slots, out, budget.Bytes)
			}
			if err != nil {
				return nil, 0, nil, err
			}
			previous[i] = &prior
			signatures[p.id] = txscript.NativeXAPPrevout{Output: out}
			continue
		}
		sig, err := nativeXAPSignaturePrevout(out, p.deployments)
		if err != nil {
			return nil, 0, nil, err
		}
		signatures[p.id] = sig
		if len(out.Assets) == 0 {
			continue // authenticated sats-only input, not an unknown basket
		}
		basket := make([]txcore.TieredPublicAsset, len(out.Assets))
		for j, a := range out.Assets {
			if a.Amount.Value == nil || a.Amount.Value.Sign() <= 0 || a.BindingSat != 0 {
				return nil, 0, nil, wire.ErrInvalidNativeXAPFrame
			}
			basket[j] = txcore.TieredPublicAsset{Ticker: xwire.XAPCode(a.Name), Amount: a.Amount.Value, Precision: p.deployments[j].precision}
		}
		previous[i] = &txcore.SemiPrevious{ID: id, Context: proofView.Context, Num: p.id.Index,
			Output: txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: chain,
				PublicCondition: out.PkScript, PublicAssets: basket}}
	}
	if err := txscript.CheckNativeSemiSignatures(raw, ctx, version,
		full.TxID(), full.WitnessID(), signatures, budget.Bytes, slot); err != nil {
		var scriptErr txscript.Error
		if errors.As(err, &scriptErr) {
			return nil, 0, nil, ruleError(ErrScriptValidation, fmt.Sprintf("native XAP semi spend: %v", err))
		}
		return nil, 0, nil, err
	}
	statement, err := txcore.PrepareNativeSemiStatement(proofView, previous, full.BaseBytes(), slots, budget)
	if err != nil {
		return nil, 0, nil, err
	}
	if err := verifiers.CheckNativeMToTProof(statement, full.ProofBytes()); err != nil {
		return nil, 0, nil, err
	}
	sats, err := nativeXAPSatDelta(msg, prepared)
	if err != nil {
		return nil, 0, nil, err
	}
	if statement.IsExit() {
		if sats != 0 || !txscript.NativeSemiD3(msg) {
			return nil, 0, nil, wire.ErrInvalidNativeXAPFrame
		}
		return prepared, 0, nil, nil
	}
	debit, err := txscript.NativePrivateFee(msg)
	if err != nil {
		return nil, 0, nil, err
	}
	required, err := nativeXAPNetworkQuote(msg, physical, proofView.Height)
	if err != nil {
		return nil, 0, nil, err
	}
	if err := amount.CheckNetworkFee(required, sats, debit, fixedGas.precision); err != nil {
		return nil, 0, nil, ruleError(ErrBadFees, err.Error())
	}
	if debit.Sign() == 0 {
		return prepared, sats, nil, nil
	}
	return prepared, sats, wire.TxAssets{{Name: fixedGas.name,
		Amount: assetcommon.Decimal{Precision: int(fixedGas.precision), Value: debit}}}, nil
}

type semiReceipts map[wire.OutPoint]devBTCNativeMReceipt

func (m semiReceipts) birthAt(ctx envelope.Context, id wire.OutPoint) (envelope.Context, uint32) {
	return nativeSemiBirth(ctx, id, m)
}

func nativeSemiBirth(ctx envelope.Context, id wire.OutPoint, arrivals map[wire.OutPoint]devBTCNativeMReceipt) (envelope.Context, uint32) {
	r, ok := arrivals[id]
	if !ok {
		return ctx, id.Index
	}
	ctx.Chain = uint32(byte(ctx.Chain))
	if r.origin.eth != nil {
		ctx.Chain |= uint32(envelope.Ethereum) << 8
	}
	return ctx, r.origin.point.Index
}
