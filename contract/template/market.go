package template

import (
	"bytes"

	"github.com/sat20-labs/satoshinet/contract"
	fw "github.com/sat20-labs/satoshinet/contract/framework"
	"github.com/sat20-labs/satoshinet/wire"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// Project the executed order before finished items are pruned.
func marketState(item *InvokeItem) string {
	switch {
	case !item.Finished():
		if item.OutAmt != nil && item.OutAmt.Sign() > 0 || item.OutValue > 0 {
			return "marketPartial"
		}
		return "marketOpen"
	case item.Done == ItemStatusRefunded:
		if item.OrderType == OrderTypeRefund {
			return "marketCancel"
		}
		return "marketReturn"
	case item.Done != ItemStatusDealt:
		return "marketFailed"
	case item.OrderType == OrderTypeSell || item.OrderType == OrderTypeBuy:
		return "marketFilled"
	default:
		return "marketDone"
	}
}

func checkMarketParam(asset, action string, param []byte) error {
	if action != InvokeAPISwap && action != InvokeAPIAddLiquidity && action != InvokeAPIRemoveLiquidity {
		return nil
	}
	_, route, err := wire.SplitMarketParam(param)
	if err != nil || len(route) > 0 && !wire.MarketAsset(asset) {
		return wire.ErrMarketRoute
	}
	return nil
}

// The order retains the signed payout through every partial fill. A close
// returns LP balances to their owners, never to the signer of the close.
// LPs can change their forced-close route with a successful new deposit.
func (r *ContractRuntime) finishMarket(state TemplateRuntimeState, plan *SettlementPlan) error {
	name := contractAssetName(r.contract)
	if !wire.MarketAsset(name) {
		return r.saveRuntimeState(state)
	}
	const lpKey = "lp-payout/"
	items := make(map[int64]*InvokeItem, len(state.Items))
	for i := range state.Items {
		items[state.Items[i].ID] = &state.Items[i]
	}
	transfers := make([]SettlementTransfer, 0, len(plan.Transfers))
	for _, t := range plan.Transfers {
		if t.AssetName == name && t.AssetAmt != "" {
			item := items[t.ItemID]
			if item == nil {
				return wire.ErrMarketRoute
			}
			if item.OrderType == OrderTypeClose {
				if state.AMM != nil {
					t.Payout, _ = r.GetState(lpKey + t.To)
					if len(t.Payout) > 0 && !wire.ValidMarketRoute(t.Payout) {
						return wire.ErrMarketRoute
					}
				}
			} else if t.To == item.Address && (item.Action == InvokeAPISwap || item.Action == InvokeAPIAddLiquidity || item.Action == InvokeAPIRemoveLiquidity) {
				_, route, err := wire.SplitMarketParam(item.Param)
				if err != nil {
					return err
				}
				t.Payout = bytes.Clone(route)
			}
			// Native asset payouts and plain sats have independent spend paths.
			if t.SatValue > 0 {
				transfers = append(transfers, SettlementTransfer{ItemID: t.ItemID, To: t.To, SatValue: t.SatValue, Reason: t.Reason, AsFee: t.AsFee})
				t.SatValue = 0
			}
		}
		transfers = append(transfers, t)
	}
	plan.Transfers = transfers
	if state.AMM != nil {
		for _, id := range plan.ItemIDs {
			item := items[id]
			if item == nil || item.Done != ItemStatusDealt || item.OrderType != OrderTypeAddLiquidity && item.OrderType != OrderTypeRemoveLiquidity {
				continue
			}
			key := lpKey + item.Address
			if state.AMM.LPBalances[item.Address] == nil {
				delete(r.base.state, key)
				continue
			}
			if item.OrderType == OrderTypeAddLiquidity {
				_, route, err := wire.SplitMarketParam(item.Param)
				if err != nil {
					return err
				}
				if len(route) == 0 {
					delete(r.base.state, key)
				} else {
					r.SetState(key, route)
				}
			}
		}
		if state.AMM.Closed {
			for k := range r.base.state {
				if len(k) >= len(lpKey) && k[:len(lpKey)] == lpKey {
					delete(r.base.state, k)
				}
			}
		}
	}
	return r.saveRuntimeState(state)
}

// Native markets cannot be funded by ordinary template invocations, nor
// can a native call deposit funds into an unrelated contract.
func marketName(c Contract) string {
	switch a := c.(type) {
	case *AMMContract:
		if wire.MarketAsset(a.AssetName) {
			return a.AssetName
		}
	case *LimitOrderContract:
		if wire.MarketAsset(a.AssetName) {
			return a.AssetName
		}
	}
	return ""
}

func checkMarketTarget(tx *wire.MsgTx, r *ContractRuntime) error {
	if !xwire.NativeCEnabled {
		return nil
	}
	market := r != nil && marketName(r.Contract()) != ""
	native := tx != nil && tx.IsNativeXAP()
	if native != market || native && xwire.MarketCall(tx.TxOut) == 0 {
		return wire.ErrMarketRoute
	}
	return nil
}

// No external requests in consensus. Only authenticated contract coins
// can fund outputs. Their exact precision is carried through settlement.
func marketDecimals(store *RuntimeStore, txs []*wire.MsgTx, other fw.AssetPrecisionResolver) fw.AssetPrecisionResolver {
	if !xwire.NativeCEnabled {
		return other
	}
	decimals := make(map[string]int)
	add := func(assets wire.TxAssets) {
		for _, a := range assets {
			if name := a.Name.String(); wire.MarketAsset(name) {
				decimals[name] = a.Amount.Precision
			}
		}
	}
	for _, r := range store.runtimes {
		if r != nil && marketName(r.Contract()) != "" {
			add(r.base.managed.Assets)
		}
	}
	for _, tx := range txs {
		if tx != nil && tx.IsNativeXAP() && xwire.MarketCall(tx.TxOut) > 0 {
			add(tx.TxOut[0].Assets)
		}
	}
	if len(decimals) == 0 {
		return other
	}
	return func(name string) (int, bool) {
		if wire.MarketAsset(name) {
			p, ok := decimals[name]
			return p, ok
		}
		if other == nil {
			return 0, false
		}
		return other(name)
	}
}

func marketConfig(base GasConfig, c Contract) GasConfig {
	if marketName(c) != "" && wire.MarketGasEnabled() {
		base.GasAssetName = contract.MainnetGasAssetName
	}
	return base
}
