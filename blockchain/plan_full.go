//go:build xap_plan_chain

package blockchain

import (
	assetcommon "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"

	"github.com/sat20-labs/xaplib/txcore"
)

// Only the parent's validated archive supplies the F lock and recovery
// coordinates. Never accept an opening or predecessor from a candidate.
func (b *BlockChain) planProofSpend(tx *btcutil.Tx, parent *blockNode, view *UtxoViewpoint, ctx wire.NativeXAPContext, snap *nativeXAPParentSnapshot, v txcore.View, raw []byte, origins map[wire.OutPoint]txscript.NativeXAPPrevout) (*nativeXAPPreparedInputs, int64, wire.TxAssets, error) {
	p := b.plan.XAPPlan.M
	msg := tx.MsgTx()
	credit := txscript.NativeCD3(msg)
	if !credit && !p.LocalF(msg) && !txscript.JointPayment(msg, origins) || v.Height != uint64(parent.height)+1 || !isNativeXAPParentSnapshot(parent, snap) {
		return nil, 0, nil, txcore.ErrUnavailable
	}
	inputs, err := prepareNativeXAPInputs(parent, view, ctx, msg.TxIn, snap, b.chainParams, p.Slots())
	if err != nil {
		return nil, 0, nil, err
	}
	previous := make(map[wire.OutPoint]txscript.NativeXAPPrevout, len(inputs.ordered))
	for _, in := range inputs.ordered {
		row := txscript.NativeXAPPrevout{Output: in.previous}
		if in.previous == nil || in.id.Hash == *tx.Hash() {
			return nil, 0, nil, wire.ErrInvalidNativeXAPFrame
		}
		switch {
		case in.previous.SAssets == nil:
			row, err = nativeXAPSignaturePrevout(in.previous, in.deployments)
		case in.previous.IsFAnchor():
			// The parent snapshot has bound R:0 to the archived H:n and P:n
			// registration. Only the verified source view can supply its lock.
			prev, ok := origins[in.id]
			if !ok || prev.Full == nil || prev.ExpandedF == nil {
				return nil, 0, nil, wire.ErrInvalidNativeXAPFrame
			}
			row.Full, row.ExpandedF, row.MChain, row.MIndex = prev.Full, prev.ExpandedF, prev.MChain, prev.MIndex
		case in.previous.SAssets.Mode == wire.PrivacyModeFull:
			birth := snap.previous[in.id].fullBirth
			if birth == nil || birth.TxHash() != in.id.Hash {
				return nil, 0, nil, wire.ErrInvalidNativeXAPFrame
			}
			_, row.Full, err = p.FullReceipt(birth, in.id.Index)
		case in.previous.SAssets.Mode == wire.PrivacyModeSemi:
			if r, ok := origins[in.id]; ok {
				row.MChain, row.MIndex, row.Credit = r.MChain, r.MIndex, r.Credit
			}
		default:
			return nil, 0, nil, wire.ErrInvalidNativeXAPFrame
		}
		if err != nil {
			return nil, 0, nil, err
		}

		previous[in.id] = row
	}
	if credit {
		if _, _, err := p.CheckCExit(v, msg, raw, previous); err != nil {
			return nil, 0, nil, err
		}
		return inputs, 0, nil, nil
	}
	fee, sats, _, err := p.CheckFullPaid(v, msg, raw, previous)
	if err != nil {
		return nil, 0, nil, err
	}
	if txscript.NativeFullD3(msg) || txscript.NativeSemiD3(msg) {
		if fee.Sign() != 0 || sats != 0 {
			return nil, 0, nil, txcore.ErrProfile
		}
		return inputs, 0, nil, nil
	}
	if fee.Sign() == 0 {
		if sats <= 0 {
			return nil, 0, nil, txcore.ErrProfile
		}
		return inputs, sats, nil, nil
	}
	return inputs, sats, wire.TxAssets{{Name: planGasName, Amount: assetcommon.Decimal{Precision: int(p.Gas().Precision), Value: fee}}}, nil
}
