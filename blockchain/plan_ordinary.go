//go:build xap_plan_chain

package blockchain

import (
	"bytes"
	"math/big"

	"github.com/sat20-labs/satoshinet/anchortx"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/contract"
	contractengine "github.com/sat20-labs/satoshinet/contract/engine"
	common "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// PlanTemplateView pins the same local rules as FetchUtxoView without
// reading a second copy of every input when the miner merges views.
func (b *BlockChain) PlanTemplateView() *UtxoViewpoint {
	v := NewUtxoViewpoint()
	v.plan = b.plan
	return v
}

// These are pre-existing enUTXOs. Only the authenticated anchor or a
// conserving ordinary spend can introduce them into the replay inventory.
func originalAssets(a wire.TxAssets) bool {
	for _, v := range a {
		if xwire.OriginalCode(v.Name) == "" {
			return false
		}
	}
	return true
}

func plainOutputs(tx *wire.MsgTx, height int32, params *chaincfg.Params) bool {
	if tx.IsNativeXAP() || tx.HasSUTXOOutputs() || IsAnchorTx(tx) || IsDeAnchorTx(tx) {
		return false
	}
	for _, out := range tx.TxOut {
		if !originalAssets(out.Assets) || out.SAssets != nil {
			return false
		}
		switch txscript.GetScriptClass(out.PkScript) {
		case txscript.PubKeyTy, txscript.PubKeyHashTy, txscript.ScriptHashTy,
			txscript.WitnessV0PubKeyHashTy, txscript.WitnessV0ScriptHashTy, txscript.WitnessV1TaprootTy:
		default:
			return false
		}
	}
	if params.ContractsActive(height) {
		if _, found, err := contractengine.ClassifyTxForBlockOrder(tx, params); err != nil || found {
			return false
		}
	}
	return true
}

func checkPlainFee(tx *wire.MsgTx, height int32, paid int64) error {
	chain, err := envelope.ChainTag(envelope.SatoshiNet, envelope.PlanNetwork)
	if err != nil {
		return err
	}
	rates, err := amount.FeeRatesAt(chain, uint64(height))
	if err != nil {
		return err
	}
	fee := rates.NewFee()
	for range tx.TxIn {
		if err := fee.Add(amount.FeeTransparent, true); err != nil {
			return err
		}
	}
	for range tx.TxOut {
		if err := fee.Add(amount.FeeTransparent, false); err != nil {
			return err
		}
	}
	required, err := fee.Quote(0, 0, new(big.Int))
	if err != nil {
		return err
	}
	return amount.CheckNetworkFee(required, paid, new(big.Int), 0)
}

// Inputs and their amounts have already been checked on this exact view.
// Only block execution accumulates the actual payment, including any tip.
func (p planConfig) ordinaryFee(tx *wire.MsgTx, height int32, view *UtxoViewpoint,
	params *chaincfg.Params, paid int64, subtotal *int64) error {
	if !p.active(height) || !plainOutputs(tx, height, params) {
		return nil
	}
	for _, in := range tx.TxIn {
		prev := view.LookupEntry(in.PreviousOutPoint)
		if prev.IsNativeXAPTransparent() || prev.SAssets() != nil || !originalAssets(prev.TxAssets()) {
			return nil
		}
	}
	if err := checkPlainFee(tx, height, paid); err != nil {
		return ruleError(ErrBadFees, "ordinary SatoshiNet fee: "+err.Error())
	}
	if subtotal != nil {
		v, ok := addNativeXAPSatValue(*subtotal, paid)
		if !ok {
			return ruleError(ErrBadFees, "ordinary SatoshiNet fee overflow")
		}
		*subtotal = v
	}
	return nil
}

// Existing L1 enUTXO funding has no local input. Authenticate the
// original again against the accepted archive. XAP
// registrations must go through their own source and deployment checks.
func (b *BlockChain) historicalSats(tx *wire.MsgTx, height int32) bool {
	if tx.IsNativeXAP() || tx.HasSUTXOOutputs() || !IsAnchorTx(tx) || common.HasXAPDescendD3Hint(tx) || common.HasDevXAPCombinedHint(tx) {
		return false
	}
	for _, out := range tx.TxOut {
		if out == nil || !originalAssets(out.Assets) || out.SAssets != nil {
			return false
		}
	}
	info, err := anchortx.CheckAnchorTxValid(tx, false, b.chainParams.POSV2Active(height))
	return err == nil && info != nil && info.Value > 0 && originalAssets(info.TxAssets)
}

// Older ordinary sat payments can carry a zero-value data output.
// Include every such output in the fee count. This replay check never
// classifies an asset, withdrawal or registration as an ordinary spend.
func historicalPlain(tx *wire.MsgTx, height int32, params *chaincfg.Params) bool {
	if plainOutputs(tx, height, params) {
		return true
	}
	if params.POSV2Active(height) || tx.IsNativeXAP() || IsAnchorTx(tx) || IsDeAnchorTx(tx) || tx.HasSUTXOOutputs() {
		return false
	}
	pay := false
	for _, out := range tx.TxOut {
		if out.SAssets != nil || len(out.Assets) != 0 {
			return false
		}
		if out.Value == 0 && txscript.IsNullData(out.PkScript) {
			continue
		}
		if !txscript.PlanSat(out) {
			return false
		}
		pay = true
	}
	return pay
}

// PlanOrdinary reads the accepted spend journal, in transaction and input
// order. The caller pins the block on the canonical branch before and after
// replay. Only ordinary enUTXO movements whose fees are accounted for here can
// advance without a separate asset, registration or withdrawal verifier.
func (b *BlockChain) PlanOrdinary(block *btcutil.Block) (bool, error) {
	if b.plan.XAPPlan == nil || block == nil || block.Height() < 1 {
		return false, nil
	}
	txs := block.MsgBlock().Transactions
	if len(txs) < 2 || txs[0] == nil || !IsCoinBaseTx(txs[0]) || txs[0].IsNativeXAP() || txs[0].HasSUTXOOutputs() {
		return false, nil
	}
	for i, tx := range txs {
		if _, ok := common.PlanLocator(tx); ok && i != 0 {
			// Source verification is separate. This member charges no fee
			// and consumes no local input or journal entry.
			continue
		}
		if tx == nil {
			return false, nil
		}
		if i != 0 && (b.plan.pays(tx) || contract.ResultTag(tx) && b.contractBlockValidator != nil) {
			continue
		}
		for _, out := range tx.TxOut {
			if out == nil || i != 0 && !originalAssets(out.Assets) || out.SAssets != nil {
				return false, nil
			}
		}
		if i != 0 && !historicalPlain(tx, block.Height(), b.chainParams) && !b.historicalSats(tx, block.Height()) {
			return false, nil
		}
	}
	journal, err := b.FetchSpendJournal(block)
	if err != nil {
		return false, err
	}
	reward := CalcBlockSubsidy(block.Height(), b.chainParams)
	var assetFees wire.TxAssets
	for _, tx := range txs[1:] {
		// All anchor members passed the classification above. Neither
		// kind consumes a local journal row.
		if _, ok := common.PlanLocator(tx); ok || IsAnchorTx(tx) {
			continue
		}
		if len(tx.TxIn) == 0 || len(tx.TxIn) > len(journal) || len(tx.TxOut) == 0 {
			return false, nil
		}
		rows := journal[:len(tx.TxIn)]
		journal = journal[len(tx.TxIn):]
		if contract.ResultTag(tx) {
			if err := addMarketFees(tx, rows, &assetFees, &reward); err != nil {
				return false, err
			}
			continue
		}
		if b.plan.pays(tx) {
			if txscript.NativeSemiD3(tx) || txscript.NativeFullD3(tx) {
				if _, err := b.plan.XAPPlan.M.ExitChain(tx); err != nil || len(rows) == 0 {
					return false, chainview.ErrHistory
				}
				if tx.IsJointExit() {
					full := make([]bool, len(rows))
					for j, r := range rows {
						if r.Amount != 0 || r.IsCoinBase {
							return false, chainview.ErrHistory
						}
						if r.SAssets == nil {
							if !r.NativeT || len(r.Assets) == 0 || !txscript.IsPayToTaproot(r.PkScript) {
								return false, chainview.ErrHistory
							}
						} else {
							full[j] = r.SAssets.Mode == wire.PrivacyModeFull
							if r.NativeT || len(r.Assets) != 0 || !full[j] && (r.SAssets.Mode != wire.PrivacyModeSemi || !txscript.IsPayToTaproot(r.PkScript)) {
								return false, chainview.ErrHistory
							}
						}
					}
					if _, err := tx.JointExitTags(full); err != nil {
						return false, chainview.ErrHistory
					}
					continue
				}
				mode := wire.PrivacyModeSemi
				fullD3 := txscript.NativeFullD3(tx)
				if fullD3 && !tx.IsJointFullExit() {
					// Only F -> F uses a tag. A T, C or M input signs
					// D3 and any local return with its P2TR key.
					stack := tx.TxIn[0].Witness
					if len(stack) != 2 {
						return false, chainview.ErrHistory
					}
					switch len(stack[0]) {
					case 32:
						mode = wire.PrivacyModeFull
					case 64, 65:
						if len(tx.TxOut) != 1 && !xwire.HasFChange(tx.TxOut) {
							return false, chainview.ErrHistory
						}
					default:
						return false, chainview.ErrHistory
					}
				} else if tx.IsNativeXAPFConversion() {
					mode = wire.PrivacyModeFull
				}
				for _, r := range rows {
					if r.Amount != 0 || r.IsCoinBase || (r.SAssets == nil) != (rows[0].SAssets == nil) || mode != wire.PrivacyModeFull && !bytes.Equal(r.PkScript, rows[0].PkScript) {
						return false, chainview.ErrHistory
					}
					if r.SAssets == nil {
						valid := len(r.Assets) == 1 && txscript.IsPayToTaproot(r.PkScript)
						if fullD3 && xwire.HasFTChange(tx.TxOut) {
							valid = len(r.Assets) > 0 && bytes.Equal(tx.TxOut[1].PkScript, r.PkScript)
						} else if !fullD3 {
							valid = txscript.NativeTPrivateInput(tx, wire.NewTxOut(r.Amount, r.Assets, r.PkScript))
						}
						if xwire.HasFSChange(tx.TxOut) || mode == wire.PrivacyModeFull || !r.NativeT || !valid {
							return false, chainview.ErrHistory
						}
					} else if txscript.NativeTPrivateChange(tx) || xwire.HasFTChange(tx.TxOut) ||
						xwire.HasFSChange(tx.TxOut) && (!bytes.Equal(tx.TxOut[1].PkScript, r.PkScript) || tx.TxOut[1].SAssets.IsNativeC() != r.SAssets.IsNativeC()) || r.NativeT || len(r.Assets) != 0 || r.SAssets.Mode != mode {
						return false, chainview.ErrHistory
					}
				}
				continue
			}
			if txscript.PlanLocalM(tx) || b.plan.XAPPlan.M.LocalF(tx) {
				if err := b.addSemiGas(tx, rows, uint64(block.Height()), &assetFees, &reward); err != nil {
					return false, err
				}
				continue
			}
			if err := addPlanGas(tx, rows, &assetFees, &reward); err != nil {
				return false, err
			}
			continue
		}
		var paid int64
		var from, to wire.TxAssets
		for _, prev := range rows {
			if prev.NativeT || prev.SAssets != nil || !originalAssets(prev.Assets) || from.Merge(prev.Assets) != nil {
				return false, nil
			}
			value, ok := addNativeXAPSatValue(paid, prev.Amount)
			if !ok {
				return false, nil
			}
			paid = value
		}
		for _, out := range tx.TxOut {
			if out.Value < 0 || out.Value > paid || to.Merge(out.Assets) != nil {
				return false, nil
			}
			paid -= out.Value
		}
		if !from.Equal(to) {
			return false, chainview.ErrHistory
		}
		if b.plan.active(block.Height()) {
			if err := checkPlainFee(tx, block.Height(), paid); err != nil {
				return false, chainview.ErrHistory
			}
		}
		var ok bool
		reward, ok = addNativeXAPSatValue(reward, paid)
		if !ok {
			return false, nil
		}
	}
	if len(journal) != 0 || !planReward(txs[0], assetFees, reward) {
		return false, chainview.ErrHistory
	}
	return true, nil
}
