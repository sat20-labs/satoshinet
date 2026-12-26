//go:build xap_plan_chain

package txscript

import (
	"bytes"
	xwire "github.com/sat20-labs/xaplib/wire"

	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
)

// PlanSat selects an actual local, non-asset P2TR output. The UTXO
// verifier still owns spendability, maturity and signature checks.
func PlanSat(out *wire.TxOut) bool {
	return out != nil && out.Value > 0 && out.SAssets == nil && len(out.Assets) == 0 && IsPayToTaproot(out.PkScript)
}

// Plain P2TR funding belongs only to local payments. D3 and withdrawal
// keep their own input and output rules.
func PlanLocalPay(tx *wire.MsgTx) bool {
	return PlanLocalT(tx) || PlanLocalM(tx) || tx != nil && (tx.IsNativeFullMerge() || tx.IsNativeXAPSemiSpend() && tx.IsNativeFAllocation()) && PlanLocalF(tx)
}

func PlanLocalT(tx *wire.MsgTx) bool {
	if tx == nil || !tx.IsNativeXAP() || tx.IsNativeXAPSemiSpend() || tx.IsNativeXAPFullMove() || NativeTransparentD3(tx) {
		return false
	}
	_, claim := NativeXAPWithdrawSource(tx)
	return !claim
}

func PlanTOutputs(tx *wire.MsgTx) bool {
	if tx == nil || tx.IsNativeXAPSemiSpend() || tx.IsNativeFullMerge() {
		return false
	}
	local := PlanLocalT(tx)
	assets := false
	call := xwire.MarketCall(tx.TxOut)
	for i, out := range tx.TxOut {
		if call != 0 && (i == 0 || i >= call) {
			assets = true
			continue
		}
		if local && (PlanSat(out) || xwire.OriginalOutput(out)) {
			continue
		}
		if out == nil || out.Value != 0 || out.SAssets != nil || len(out.Assets) == 0 {
			return false
		}
		assets = true
	}
	return assets || local && xwire.NativeCEnabled && len(tx.TxOut) != 0
}

// SignPlanTInputs signs only the requested positions of one reviewed local
// T payment. All prevouts and outputs enter each DEFAULT signature.
func SignPlanTInputs(base []byte, ctx wire.NativeXAPContext, approved chainhash.Hash,
	prev map[wire.OutPoint]NativeXAPPrevout, positions []int, key *btcec.PrivateKey, limit int) ([]wire.TxWitness, error) {
	limit = min(limit, wire.MaxBlockPayload)
	if ctx.ExecChain != ([2]byte{envelope.SatoshiNet, envelope.PlanNetwork}) || approved == (chainhash.Hash{}) || limit <= 0 || len(base) > limit || len(positions) == 0 {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	tx, frame, err := wire.ParseNativeXAPTransparentBase(base, ctx, wire.TxVersion, limit)
	if err != nil {
		return nil, err
	}
	if frame.TxID() != approved || !bytes.Equal(frame.BaseBytes(), base) || !PlanLocalT(tx) || NativeTBurn(tx) || !PlanTOutputs(tx) || len(positions) >= len(tx.TxIn) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	parts, err := prepareNativeXAPTaprootIngredients(tx, wire.TxVersion, ctx, prev, limit)
	if err != nil {
		return nil, err
	}
	witness := make([]wire.TxWitness, len(positions))
	for j, i := range positions {
		if i < 0 || i >= len(tx.TxIn) || j > 0 && i <= positions[j-1] || len(tx.TxIn[i].Witness) != 0 {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
		sig, e := signNativeXAPTaprootInput(parts, i, SigHashDefault, key, nil)
		if e != nil {
			return nil, e
		}
		witness[j] = wire.TxWitness{sig}
	}
	return witness, nil
}
