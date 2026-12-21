//go:build xap_plan_chain

package txscript

import (
	"bytes"

	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
)

// PlanExitChange preserves only the actual local return of a verified
// exit. Never infer spendability from the transaction ID alone.
func PlanExitChange(tx *wire.MsgTx) bool {
	return tx != nil && len(tx.TxOut) >= 2 && (tx.IsNativeXAPSemiSpend() && tx.IsJointExit() || NativeTChange(tx) || NativeTPrivateChange(tx) || NativeMChange(tx) || NativeCChange(tx) || nativePrivateExit(tx) || NativeFullD3(tx))
}

// PlanRecipient returns the destination account identity in ledger order.
// Input authorization and conservation are checked against the actual UTXOs.
func PlanRecipient(tx *wire.MsgTx) (uint32, []byte, bool) {
	if !NativePrivateToT(tx) && (tx == nil || len(tx.TxIn) == 0 || len(tx.TxOut) != 1 && !NativeTChange(tx) ||
		tx.TxOut[0] == nil || len(tx.TxOut[0].Assets) != 1 || !NativeTransparentD3(tx)) {
		return 0, nil, false
	}
	chain, lock, ok := nativePaymentD3(envelope.Regtest, tx.TxOut[0])
	if !ok {
		return 0, nil, false
	}
	if chain == uint32(envelope.Regtest) {
		return chain, lock, true
	}
	to, err := txcore.DecodeEthereumEOACondition(accounteth.Chain, txcore.TieredTransferOutput{
		Tier: txcore.TierTransparent, SpendChain: chain, PublicCondition: lock,
	})
	return chain, to[:], chain == accounteth.Chain && err == nil
}

// JointPayment selects the basket verifier before checking any proof.
// Keep the existing relation for one lock, mode and viewing key with
// at most one return. F spends always use baskets.
func JointPayment(tx *wire.MsgTx, prev map[wire.OutPoint]NativeXAPPrevout) bool {
	if !tx.IsNativeXAPSemiSpend() || !tx.IsJointPaymentExit() {
		return false
	}
	if len(tx.TxOut) > 2 {
		return true
	}
	var first *wire.TxOut
	var firstTicker string
	var firstView [32]byte
	for _, in := range tx.TxIn {
		if in == nil {
			return true
		}
		row := prev[in.PreviousOutPoint]
		o := row.Output
		if o == nil || row.Full != nil || o.SAssets != nil && o.SAssets.Mode == wire.PrivacyModeFull {
			return true
		}
		var ticker string
		var view [32]byte
		if s := o.SAssets; s != nil {
			if s.IsProofAnchor() {
				view = row.Credit.View
				if s.IsCAnchor() {
					ticker = row.Credit.Ticker
				}
			} else {
				// CompactSize entry count followed by the view and optional C ticker.
				ticker = s.NativeTicker()
				end := len(s.Disclosure) - len(ticker)
				if end <= len(view) {
					return true
				}
				copy(view[:], s.Disclosure[end-len(view):end])
			}
		}
		if first == nil {
			first, firstTicker, firstView = o, ticker, view
			continue
		}
		if !bytes.Equal(first.PkScript, o.PkScript) || (o.SAssets == nil) != (first.SAssets == nil) ||
			ticker != firstTicker || view != firstView {
			return true
		}
	}
	return false
}
