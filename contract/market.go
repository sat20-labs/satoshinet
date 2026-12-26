package contract

import (
	"github.com/sat20-labs/satoshinet/wire"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// A RESULT tag only classifies candidates. Only an exact result of the
// parent-bound template execution may create the corresponding payouts.
func ResultTag(tx *wire.MsgTx) bool {
	if !xwire.NativeCEnabled || tx == nil || tx.IsNativeXAP() || len(tx.TxIn) == 0 || len(tx.TxOut) == 0 {
		return false
	}
	last := tx.TxOut[len(tx.TxOut)-1]
	if last == nil || last.Value != 0 || len(last.Assets) != 0 || last.SAssets != nil {
		return false
	}
	_, err := ReadResultNullDataScript(last.PkScript)
	return err == nil
}

func MarketResult(tx *wire.MsgTx) bool {
	if !ResultTag(tx) {
		return false
	}
	for _, o := range tx.TxOut {
		if o == nil {
			continue
		}
		for _, a := range o.Assets {
			if wire.MarketAsset(a.Name.String()) {
				return true
			}
		}
	}
	return false
}
