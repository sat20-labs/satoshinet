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
	xwire "github.com/sat20-labs/xaplib/wire"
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

	local := make([]*wire.TxOut, len(prepared.ordered))
	for j, p := range prepared.ordered {
		local[j] = p.previous
	}
	if d, convert, err := txscript.LocalConversion(tx, local); err != nil {
		return 0, err
	} else if convert {
		return d.Sats, nil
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

// nativeXAPNetworkTariff is the single transfer tariff for authenticated
// native predecessors. Inputs are classified from their actual UTXOs, never
// from the candidate outputs or a wallet-supplied tier. This is arithmetic,
// not admission or proof verification. Registration and issuance are handled
// by their own verified operation rules.
func nativeXAPNetworkTariff(tx *wire.MsgTx, previous []*wire.TxOut, height uint64) (amount.TieredFee, error) {
	q, err := txscript.NativeXAPNetworkTariff(tx, previous, height)
	if err != nil {
		return q, ruleError(ErrBadFees, err.Error())
	}
	return q, nil
}

// nativeXAPNetworkQuote returns the whole-GAS (sats-equivalent) tariff.
// The caller has already established the actual predecessor vector.
func nativeXAPNetworkQuote(tx *wire.MsgTx, previous []*wire.TxOut, height uint64) (*big.Int, error) {
	quote, err := nativeXAPNetworkTariff(tx, previous, height)
	if err != nil {
		return nil, err
	}
	return quote.Quote(0, 0, new(big.Int))
}

func nativeXAPJournalPrevouts(stxos []SpentTxOut) []*wire.TxOut {
	previous := make([]*wire.TxOut, len(stxos))
	for i := range stxos {
		previous[i] = nativeSpendJournalOutput(stxos[i])
	}
	return previous
}

// checkNativeXAPSatsNetworkFee checks a verified sats-only transfer against
// the same tariff. The caller must separately verify zero GAS debit and
// the exact input and output baskets or privacy proof.
func checkNativeXAPSatsNetworkFee(tx *wire.MsgTx, previous []*wire.TxOut, height uint64, sats int64) error {
	required, err := nativeXAPNetworkQuote(tx, previous, height)
	if err != nil {
		return err
	}
	if err := amount.CheckNetworkFee(required, sats, new(big.Int), 0); err != nil {
		return ruleError(ErrBadFees, err.Error())
	}
	return nil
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
	previous := make([]*wire.TxOut, len(prepared.ordered))
	for i, p := range prepared.ordered {
		previous[i] = p.previous
		if i >= len(baskets.inputs) || len(baskets.inputs[i].entries) != len(p.deployments) {
			return 0, nil, ruleError(ErrBadFees, "native XAP fee input basket mismatch")
		}
		for j, entry := range baskets.inputs[i].entries {
			if entry.deployment != p.deployments[j] {
				return 0, nil, ruleError(ErrBadFees, "native XAP fee input deployment mismatch")
			}
		}
	}
	return checkNativeXAPTransparentFeeVectors(tx, previous, baskets, fixedGas, height, sats)
}

// Shared arithmetic over independently authenticated predecessor vectors.
// Source lookup, maturity and spend-state checks remain with each caller.
func checkNativeXAPTransparentFeeVectors(tx *wire.MsgTx, previous []*wire.TxOut,
	baskets nativeXAPTransparentBaskets, fixedGas *nativeXAPDeploymentRef, height uint64, sats int64) (int64, *big.Int, error) {
	exports, native, err := sncommon.ClassifyNativeXAPDescends(tx, nil)
	if err != nil {
		return 0, nil, err
	}
	exportT := len(exports) > 0 && txscript.NativeTransparentD3(tx)
	if !native || len(exports) != 0 && !exportT {
		return 0, nil, ruleError(ErrBadFees, "native XAP registration is not an ordinary transfer")
	}
	if len(previous) != len(tx.TxIn) || len(baskets.inputs) != len(tx.TxIn) || len(baskets.outputs) != len(tx.TxOut) {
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
	for i, in := range baskets.inputs {
		if tx.TxIn[i] == nil || in.previous != tx.TxIn[i].PreviousOutPoint ||
			!matches(in.entries, previous[i]) {
			return 0, nil, ruleError(ErrBadFees, "native XAP fee input basket mismatch")
		}
	}
	for i, out := range tx.TxOut {
		if !matches(baskets.outputs[i], out) {
			return 0, nil, ruleError(ErrBadFees, "native XAP fee output basket mismatch")
		}
		if txscript.IsUnspendable(out.PkScript) && !exportT && !(i == 0 && txscript.NativeTBurn(tx)) {
			if len(baskets.outputs[i]) != 0 || len(out.Assets) != 0 || out.SAssets != nil {
				return 0, nil, ruleError(ErrBadFees, "ordinary native XAP transfer cannot export or burn assets")
			}
			continue
		}
	}

	actualSats, gas, err := nativeXAPTransferFeeFacts(tx, previous, baskets, fixedGas, height)
	if err != nil {
		return 0, nil, ruleError(ErrBadFees, err.Error())
	}
	if actualSats != sats {
		return 0, nil, ruleError(ErrBadFees, "native XAP fee vectors changed")
	}
	return sats, gas, nil
}

// checkNativeXAPFullMoveNetworkFee projects the verified debit for the current
// GAS-only F move relation into miner fee assets. The proof and exact prior
// outputs must already be authenticated by the caller. This is not an
// admission check and does not handle mixed sats/F payments or registrations.
func checkNativeXAPFullMoveNetworkFee(tx *wire.MsgTx, previous []*wire.TxOut, height uint64,
	gas nativeXAPDeploymentRef, debit *big.Int) (wire.TxAssets, error) {
	if tx == nil || !tx.IsNativeXAPFullMove() || len(tx.TxIn) == 0 ||
		len(tx.TxOut) == 0 || len(previous) != len(tx.TxIn) {
		return nil, ruleError(ErrBadFees, "incomplete native F fee vectors")
	}
	ctx, data, native := tx.NativeXAPFields()
	if !native || ctx.Universe == ([32]byte{}) || ctx.ExecChain[0] != 1 ||
		gas.hostChain != ([2]byte{0, ctx.ExecChain[1]}) || gas.id().hash == ([32]byte{}) ||
		gas.name != xwire.XAPName(xwire.SatCode) ||
		gas.precision > 38 || debit == nil || debit.Sign() < 0 || debit.BitLen() > 128 {
		return nil, ruleError(ErrBadFees, "invalid authenticated native F GAS debit")
	}
	declared, n, err := amount.ReadU128(data)
	if err != nil || declared.Cmp(debit) != 0 || len(data)-n != 2 ||
		data[n] != 0 || data[n+1] != 0 {
		return nil, ruleError(ErrBadFees, "native F proof debit differs from the signed GAS-only fee body")
	}
	full := func(out *wire.TxOut) bool {
		return out != nil && out.Value == 0 && len(out.Assets) == 0 &&
			out.SAssets != nil && out.SAssets.Mode == wire.PrivacyModeFull &&
			!txscript.IsUnspendable(out.PkScript)
	}
	for i, in := range tx.TxIn {
		if in == nil || !full(previous[i]) {
			return nil, ruleError(ErrBadFees, "native F GAS-only fee input mismatch")
		}
	}
	if tx.TxOut[0] != nil && txscript.IsUnspendable(tx.TxOut[0].PkScript) {
		for _, out := range tx.TxOut {
			if out == nil {
				return nil, ruleError(ErrBadFees, "missing native F output")
			}
			_, _, err := xwire.ParseFullD3Script(out.PkScript)
			if err != nil || debit.Sign() != 0 || out.Value != 0 || len(out.Assets) != 0 || out.SAssets == nil || out.SAssets.Mode != wire.PrivacyModeFull {
				return nil, ruleError(ErrBadFees, "invalid native F cross-chain fee")
			}
		}
		return nil, nil
	}
	for _, out := range tx.TxOut {
		if !full(out) {
			return nil, ruleError(ErrBadFees, "native F GAS-only fee output mismatch")
		}
	}
	q, err := nativeXAPNetworkTariff(tx, previous, height)
	if err != nil {
		return nil, err
	}
	want, err := q.Quote(gas.precision, 0, new(big.Int))
	if err != nil || debit.Cmp(want) != 0 {
		return nil, ruleError(ErrBadFees, "native F proof debit does not match the candidate network tariff")
	}
	return wire.TxAssets{{Name: gas.name, Amount: common.Decimal{
		Precision: int(gas.precision), Value: new(big.Int).Set(debit),
	}}}, nil
}
