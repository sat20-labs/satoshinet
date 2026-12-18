//go:build xap_plan_chain

package txscript

import (
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
)

// PlanExitChange preserves only the actual local return of a verified
// exit. Never infer spendability from the transaction ID alone.
func PlanExitChange(tx *wire.MsgTx) bool {
	return tx != nil && len(tx.TxOut) == 2 && (NativeTChange(tx) || NativeTPrivateChange(tx) || NativeMChange(tx) || NativeCChange(tx) || nativePrivateExit(tx) || NativeFullD3(tx))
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
