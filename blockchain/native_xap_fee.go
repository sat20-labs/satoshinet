package blockchain

import (
	"fmt"
	"math/big"

	"github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/btcutil"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/amount"
)

// nativeXAPSatDelta reconciles only native SatoshiNet Value. It consumes the
// ordered, parent-bound predecessors from transparent input preparation, not
// wallet amounts or a generic prevout fetcher whose view could omit provenance.
// No input/asset authorization, export classification or fee exemption follows
// from this arithmetic. There are deliberately no admission callers.
func nativeXAPSatDelta(tx *wire.MsgTx, prepared *nativeXAPPreparedInputs) (int64, error) {
	if tx == nil {
		return 0, ruleError(ErrBadTxInput, "nil native XAP transaction")
	}
	ctx, _, native := tx.NativeXAPFields()
	if !native || prepared == nil || len(tx.TxIn) == 0 ||
		len(prepared.ordered) != len(tx.TxIn) || len(prepared.byID) != len(tx.TxIn) {
		return 0, ruleError(ErrBadTxInput, "native XAP sats require a matching prepared input snapshot")
	}
	if len(tx.TxOut) == 0 {
		return 0, ruleError(ErrNoTxOutputs, "native XAP transaction has no outputs")
	}

	var inputTotal int64
	for i, in := range tx.TxIn {
		p := &prepared.ordered[i]
		index, found := prepared.byID[p.id]
		if in == nil || p.id != in.PreviousOutPoint || !found || index != i {
			return 0, ruleError(ErrBadTxInput, fmt.Sprintf("native XAP input %d does not match the prepared outpoint", i))
		}
		if p.previous == nil {
			return 0, ruleError(ErrMissingTxOut, fmt.Sprintf("native XAP input %d lacks its prepared original value", i))
		}
		if p.original == nil {
			// Only a prepared, ordinary local sats UTXO has no XAP origin.
			if len(p.previous.Assets) != 0 || p.previous.SAssets != nil || len(p.deployments) != 0 {
				return 0, ruleError(ErrBadTxInput, fmt.Sprintf("native XAP input %d lacks its asset provenance", i))
			}
		} else {
			original := p.original
			if original.outpoint != p.id || original.birth.Universe != ctx.Universe || original.spendChain != ctx.ExecChain {
				return 0, ruleError(ErrBadTxInput, fmt.Sprintf("native XAP input %d has inconsistent prepared provenance", i))
			}
			if original.birth.ExecChain != ctx.ExecChain || original.hostTxID != p.id.Hash {
				return 0, ruleError(ErrBadTxInput, fmt.Sprintf("native XAP input %d is not an actual local UTXO", i))
			}
		}
		var ok bool
		inputTotal, ok = addNativeXAPSatValue(inputTotal, p.previous.Value)
		if !ok {
			return 0, ruleError(ErrBadTxOutValue, fmt.Sprintf("native XAP input %d value or input total is out of range", i))
		}
	}

	var outputTotal int64
	for i, out := range tx.TxOut {
		if out == nil {
			return 0, ruleError(ErrBadTxOutValue, fmt.Sprintf("nil native XAP output %d", i))
		}
		// Every actual TxOut counts, even when its script is unspendable.
		var ok bool
		outputTotal, ok = addNativeXAPSatValue(outputTotal, out.Value)
		if !ok {
			return 0, ruleError(ErrBadTxOutValue, fmt.Sprintf("native XAP output %d value or output total is out of range", i))
		}
	}
	if outputTotal > inputTotal {
		return 0, ruleError(ErrSpendTooHigh, fmt.Sprintf("native XAP spends %d sats with only %d native sats in its inputs", outputTotal, inputTotal))
	}
	return inputTotal - outputTotal, nil
}

func addNativeXAPSatValue(total, value int64) (int64, bool) {
	// Check the monetary bound before adding, not by relying on overflow.
	if total < 0 || total > btcutil.MaxSatoshi || value < 0 || value > btcutil.MaxSatoshi-total {
		return 0, false
	}
	return total + value, true
}

// checkNativeXAPTransparentNetworkFee checks an ordinary native T transfer,
// using the actual prepared inputs and the complete projected baskets. The
// caller must have verified the transfer kind, scripts, signatures, and the
// parent view. fixedGas is the authenticated deployment for this instance,
// not a ticker lookup or a fee claimed by the transaction. A nil fixedGas
// permits only sats payment and exact conservation of every asset.
// It returns the separate actual sats and GAS deltas for fee accounting.
// Anchor/DeAnchor, issuance and contract execution have separate validation
// rules and must not call this ordinary-transfer check.
func checkNativeXAPTransparentNetworkFee(tx *wire.MsgTx, prepared *nativeXAPPreparedInputs,
	baskets nativeXAPTransparentBaskets, fixedGas *nativeXAPDeploymentRef, height uint64) (int64, *big.Int, error) {
	sats, err := nativeXAPSatDelta(tx, prepared)
	if err != nil {
		return 0, nil, err
	}
	exports, native, err := sncommon.ClassifyNativeXAPDescends(tx)
	if err != nil {
		return 0, nil, err
	}
	if !native || len(exports) != 0 {
		return 0, nil, ruleError(ErrBadFees, "native XAP registration is not an ordinary transfer")
	}
	ctx, _, _ := tx.NativeXAPFields()
	if len(baskets.inputs) != len(tx.TxIn) || len(baskets.outputs) != len(tx.TxOut) {
		return 0, nil, ruleError(ErrBadFees, "incomplete native XAP fee baskets")
	}
	// Bind the arithmetic to the actual T vectors, not just their lengths.
	matches := func(entries []nativeXAPTransparentBasketEntry, out *wire.TxOut) bool {
		if out == nil || out.SAssets != nil || len(entries) != len(out.Assets) {
			return false
		}
		for i, entry := range entries {
			asset := out.Assets[i]
			if entry.deployment.name != asset.Name || int(entry.deployment.precision) != asset.Amount.Precision ||
				asset.BindingSat != 0 || asset.Amount.Value == nil || entry.amount == nil ||
				entry.amount.Cmp(asset.Amount.Value) != 0 {
				return false
			}
		}
		return true
	}
	chainTag := uint32(ctx.ExecChain[0])<<8 | uint32(ctx.ExecChain[1])
	rates, err := amount.FeeRatesAt(chainTag, height)
	if err != nil {
		return 0, nil, err
	}
	quote := rates.NewFee()
	for i, in := range baskets.inputs {
		p := &prepared.ordered[i]
		if in.previous != tx.TxIn[i].PreviousOutPoint ||
			!matches(in.entries, p.previous) || len(in.entries) != len(p.deployments) {
			return 0, nil, ruleError(ErrBadFees, "native XAP fee input basket mismatch")
		}
		for j, entry := range in.entries {
			if entry.deployment != p.deployments[j] {
				return 0, nil, ruleError(ErrBadFees, "native XAP fee input deployment mismatch")
			}
		}
		if err := quote.Add(amount.FeeTransparent, true); err != nil {
			return 0, nil, err
		}
	}
	for i, out := range tx.TxOut {
		if !matches(baskets.outputs[i], out) {
			return 0, nil, ruleError(ErrBadFees, "native XAP fee output basket mismatch")
		}
		if txscript.IsUnspendable(out.PkScript) {
			if len(baskets.outputs[i]) != 0 || len(out.Assets) != 0 || out.SAssets != nil {
				return 0, nil, ruleError(ErrBadFees, "ordinary native XAP transfer cannot export or burn assets")
			}
			continue
		}
		if err := quote.Add(amount.FeeTransparent, false); err != nil {
			return 0, nil, err
		}
	}

	chain := [2]byte{0, ctx.ExecChain[1]}
	var gasID *nativeXAPDeploymentID
	var precision uint8
	if fixedGas != nil {
		id := fixedGas.id()
		if id.chain != chain || id.hash == ([32]byte{}) || fixedGas.precision > 38 ||
			fixedGas.name != (wire.AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: "gas"}) {
			return 0, nil, ruleError(ErrBadFees, "invalid authenticated GAS deployment")
		}
		gasID, precision = &id, fixedGas.precision
		checkRef := func(entries []nativeXAPTransparentBasketEntry) bool {
			for _, entry := range entries {
				if entry.deployment.id() == id && entry.deployment != *fixedGas {
					return false
				}
			}
			return true
		}
		for _, in := range baskets.inputs {
			if !checkRef(in.entries) {
				return 0, nil, ruleError(ErrBadFees, "GAS input deployment metadata mismatch")
			}
		}
		for _, out := range baskets.outputs {
			if !checkRef(out) {
				return 0, nil, ruleError(ErrBadFees, "GAS output deployment metadata mismatch")
			}
		}
	}
	gas, err := nativeXAPTransparentDelta(baskets, chain, gasID)
	if err != nil {
		return 0, nil, err
	}
	// The signed transfer body declares the actual GAS debit, not its
	// sats-equivalent quote. A pure-sats transfer therefore declares zero.
	// T-only transfers have no recovery groups. ExtraFee, if present,
	// is a portion of the actual GAS debit, never a second protocol charge.
	_, data, _ := tx.NativeXAPFields()
	declared, n, err := amount.ReadU128(data)
	if err != nil || declared.Cmp(gas) != 0 {
		return 0, nil, ruleError(ErrBadFees, "native XAP signed GAS fee differs from the actual asset debit")
	}
	extra, m, err := amount.ReadU128(data[n:])
	if err != nil || extra.Cmp(declared) > 0 || len(data)-n-m != 1 || data[n+m] != 0 {
		return 0, nil, ruleError(ErrBadFees, "invalid native transparent transfer fee body")
	}
	required, err := quote.Quote(0, 0, new(big.Int))
	if err != nil {
		return 0, nil, err
	}
	if err := amount.CheckNetworkFee(required, sats, gas, precision); err != nil {
		return 0, nil, ruleError(ErrBadFees, err.Error())
	}
	return sats, gas, nil
}
