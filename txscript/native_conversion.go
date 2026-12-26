package txscript

import (
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/amount"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// A conversion is identified by the two sides, never by an untrusted
// flag. No D3, claim, burn, contract or concealed output is a local leg.
func LocalConversion(tx *wire.MsgTx, inputs []*wire.TxOut) (xwire.NativeDelta, bool, error) {
	var z xwire.NativeDelta
	if !xwire.NativeCEnabled || tx == nil || !tx.IsNativeXAP() || tx.IsNativeXAPSemiSpend() || tx.IsNativeXAPFullMove() || NativeTransparentD3(tx) || xwire.MarketCall(tx.TxOut) != 0 || NativeTBurn(tx) {
		return z, false, nil
	}
	if _, ok := NativeXAPWithdrawSource(tx); ok {
		return z, false, nil
	}
	hasEn, hasX := false, false
	for _, list := range [][]*wire.TxOut{inputs, tx.TxOut} {
		for _, o := range list {
			if o == nil || o.SAssets != nil {
				return z, false, nil
			}
			hasEn = hasEn || xwire.OriginalOutput(o)
			hasX = hasX || len(o.Assets) > 0 && !xwire.OriginalOutput(o)
		}
	}
	if !hasX {
		return z, false, wire.ErrInvalidNativeXAPFrame
	}
	d, err := xwire.LocalDelta(inputs, tx.TxOut)
	if err != nil {
		if hasEn {
			return z, false, err
		}
		return z, false, nil // ordinary T validation still checks all legs
	}
	if len(d.Changes) == 0 {
		if hasEn {
			return z, false, wire.ErrInvalidNativeXAPFrame
		}
		return z, false, nil
	}
	return d, true, nil
}

func ConversionFee(tx *wire.MsgTx, inputs []*wire.TxOut, d xwire.NativeDelta, height uint64) error {
	_, data, _ := tx.NativeXAPFields()
	fee, n, err := amount.ReadU128(data)
	if err != nil || fee.Cmp(d.Fee) != 0 {
		return wire.ErrInvalidNativeXAPFrame
	}
	extra, m, err := amount.ReadU128(data[n:])
	if err != nil || extra.Cmp(fee) > 0 || n+m+1 != len(data) || data[n+m] != 0 {
		return wire.ErrInvalidNativeXAPFrame
	}
	q, err := NativeXAPNetworkTariff(tx, inputs, height)
	if err != nil {
		return err
	}
	minimum, err := q.Quote(0, 0, extra)
	if err != nil {
		return err
	}
	return amount.CheckNetworkFee(minimum, d.Sats, d.Fee, 0)
}
