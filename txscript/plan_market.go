//go:build xap_plan_chain

package txscript

import (
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// MarketOutput is the common local projection for the node, index replay
// and wallet. A contract carry or a sats payment is not an asset receipt.
func MarketOutput(view txcore.View, slot byte, id wire.OutPoint, out *wire.TxOut) (*wire.TxOut, txcore.SemiOpening, error) {
	var z txcore.SemiOpening
	if out == nil || out.SAssets != nil || out.Value < 0 {
		return nil, z, wire.ErrMarketRoute
	}
	lock, route, err := wire.MarketRecipient(out.PkScript)
	if err != nil {
		return nil, z, err
	}
	if len(out.Assets) == 0 {
		if len(route) != 0 {
			return nil, z, wire.ErrMarketRoute
		}
		return nil, z, nil
	}
	for _, a := range out.Assets {
		fact, ok := view.NativeAssets[xwire.XAPCode(a.Name)]
		if !wire.MarketAsset(a.Name.String()) || !ok || a.BindingSat != 0 || a.Amount.Value == nil || a.Amount.Value.Sign() <= 0 || a.Amount.Value.BitLen() > 128 || a.Amount.Precision != int(fact.Precision) {
			return nil, z, wire.ErrMarketRoute
		}
	}
	if xwire.TemplateFunding(out) {
		return nil, z, nil
	}
	if out.Value != 0 || !IsPayToTaproot(lock) {
		return nil, z, wire.ErrMarketRoute
	}
	if len(route) == 0 {
		return out, z, nil
	}
	if len(out.Assets) != 1 {
		return nil, z, wire.ErrMarketRoute
	}
	return txcore.MarketCoin(view, envelope.OutPoint{Hash: envelope.TxID(id.Hash), Index: id.Index}, slot, lock, route, out.Assets[0])
}
