//go:build xap_plan_chain

package blockchain

import (
	"bytes"
	"maps"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/contract"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

func marketParent(tx *wire.MsgTx) bool {
	return tx.IsNativeXAP() && xwire.MarketCall(tx.TxOut) != 0
}

// A RESULT needs the new CT lock during the sigop pre-scan. No provisional
// output, private change or spend flag may leak into the execution view.
func marketSigops(view *UtxoViewpoint, verified map[*btcutil.Tx]bool, height int32) *UtxoViewpoint {
	check := view
	for tx := range verified {
		if !marketParent(tx.MsgTx()) {
			continue
		}
		if check == view {
			check = &UtxoViewpoint{entries: maps.Clone(view.entries)}
		}
		check.entries[wire.OutPoint{Hash: *tx.Hash()}] = NewUtxoEntry(tx.MsgTx().TxOut[0], height, false)
	}
	return check
}

// Resolve outside the chain lock. Nothing becomes spendable before the
// ordinary contract validator has matched all results and the state root.
func (b *BlockChain) planResult(p *devXAPCombinedBlock, tx *wire.MsgTx) error {
	source := b.plan.XAPPlan
	if b.contractBlockValidator == nil || source == nil || source.M == nil {
		return ErrDevXAPCombinedDisabled
	}
	point, head, err := source.Origin()
	if err != nil || point.Height != uint64(p.height-1) || point.Hash != p.parent || head.Hash == "" || p.btcHead.Hash != "" && p.btcHead != head {
		return chainview.ErrNotReady
	}
	p.btcHead = head
	v, _, err := source.semiView(tx, point, head, nil)
	if err != nil {
		return err
	}
	if p.payouts == nil {
		p.payouts = make(map[wire.OutPoint]*wire.TxOut)
	}
	id := wire.OutPoint{Hash: tx.TxHash()}
	for i, out := range tx.TxOut {
		id.Index = uint32(i)
		coin, _, err := txscript.MarketOutput(v, source.M.Slot(), id, out)
		if err != nil {
			return err
		}
		if coin == nil {
			continue
		}
		if !validNativeOutputKey(id) || coin.SAssets == nil && !validNativeTStoredOutput(coin) || p.payouts[id] != nil {
			return chainview.ErrHistory
		}
		p.payouts[id] = cloneNativeXAPPrevious(coin)
	}
	return nil
}

func (p *devXAPCombinedBlock) payout(id wire.OutPoint) *wire.TxOut {
	if p == nil {
		return nil
	}
	return p.payouts[id]
}

func (p *devXAPCombinedBlock) installPayouts(tx *wire.MsgTx, view *UtxoViewpoint) error {
	if p == nil || len(p.payouts) == 0 || !contract.MarketResult(tx) {
		return nil
	}
	id := wire.OutPoint{Hash: tx.TxHash()}
	for i, out := range tx.TxOut {
		id.Index = uint32(i)
		coin := p.payouts[id]
		if coin == nil {
			continue
		}
		entry := view.LookupEntry(id)
		if entry == nil || entry.IsSpent() || entry.BlockHeight() != p.height || !equalNativeSpendOutput(nativeSpendEntryOutput(entry), out) {
			return chainview.ErrHistory
		}
		entry.replaceOutput(coin, true)
		if coin.SAssets == nil {
			entry.markNativeXAPTransparent()
		}
	}
	return nil
}

// The typed UTXO was materialized from an independently checked result.
// Recheck its branch, signed-invocation beneficiary and public reference;
// the caller also requires the indexer's full projected coin byte for byte.
func (cfg planConfig) marketBirth(tx *wire.MsgTx, id wire.OutPoint, entry *UtxoEntry, ctx wire.NativeXAPContext) bool {
	if cfg.XAPPlan == nil || cfg.XAPPlan.M == nil || !contract.MarketResult(tx) || uint64(id.Index) >= uint64(len(tx.TxOut)) {
		return false
	}
	out := tx.TxOut[id.Index]
	if out == nil || out.SAssets != nil || out.Value != 0 || len(out.Assets) == 0 || xwire.TemplateFunding(out) {
		return false
	}
	lock, route, err := wire.MarketRecipient(out.PkScript)
	if err != nil || !bytes.Equal(entry.PkScript(), lock) || !txscript.IsPayToTaproot(lock) {
		return false
	}
	if len(route) == 0 {
		return entry.IsNativeXAPTransparent() && equalNativeSpendOutput(nativeSpendEntryOutput(entry), out)
	}
	s := entry.SAssets()
	ref := txcore.MarketRef(ctx.Universe, envelope.OutPoint{Hash: envelope.TxID(id.Hash), Index: id.Index})
	if len(out.Assets) != 1 || entry.IsNativeXAPTransparent() || !s.IsSemiReturn() || s.SpendChain != uint32(cfg.XAPPlan.M.Slot()) ||
		!bytes.Equal(ref[:], s.Recovery) || !bytes.Equal(route[1:], s.Disclosure[1:33]) {
		return false
	}
	return route[0] == 'C' && s.NativeTicker() == xwire.XAPCode(out.Assets[0].Name) || route[0] == 'M' && len(s.Disclosure) == 33
}

// Reconcile physical contract UTXOs consumed by a result (including
// same-block funding). The template verifier independently checks the fee
// schedule and the indexer rebuilds the complete result in block order.
func addMarketFees(tx *wire.MsgTx, rows []SpentTxOut, fees *wire.TxAssets, reward *int64) error {
	var left wire.TxAssets
	var sats int64
	for _, r := range rows {
		if r.NativeT || r.IsCoinBase || r.SAssets != nil || !xwire.TemplateFunding(nativeSpendJournalOutput(r)) || left.Merge(r.Assets) != nil {
			return chainview.ErrHistory
		}
		var ok bool
		sats, ok = addNativeXAPSatValue(sats, r.Amount)
		if !ok {
			return chainview.ErrHistory
		}
	}
	for _, o := range tx.TxOut {
		if o == nil || o.Value < 0 || o.Value > sats || o.SAssets != nil || len(o.Assets) > 0 && left.Split(o.Assets) != nil {
			return chainview.ErrHistory
		}
		sats -= o.Value
	}
	var ok bool
	*reward, ok = addNativeXAPSatValue(*reward, sats)
	if !ok || len(left) > 1 || len(left) == 1 && (left[0].Amount.Sign() <= 0 || fees.Merge(left) != nil) {
		return chainview.ErrHistory
	}
	return nil
}
