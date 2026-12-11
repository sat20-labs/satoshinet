package txscript

import (
	"crypto/sha256"
	"math/big"

	"github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/amount"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// NativeXAPWithdrawSource identifies a canonical withdrawal. Ordinary
// transfer fees can start with the same byte as the withdrawal opcode.
func NativeXAPWithdrawSource(tx *wire.MsgTx) (uint32, bool) {
	if tx == nil {
		return 0, false
	}
	ctx, data, ok := tx.NativeXAPFields()
	if !ok || ctx.ExecChain[0] != xwire.SatoshiNet {
		return 0, false
	}
	w, err := xwire.ParseWithdraw(data)
	return w.Chain, err == nil && byte(w.Chain) == ctx.ExecChain[1]
}

// VerifyNativeXAPWithdraw authenticates the signed Full against independently
// verified previous outputs and the fee claim at the exact candidate parent.
// The caller verifies the claim's source cutoff and predecessor maturity.
func VerifyNativeXAPWithdraw(full []byte, expected wire.NativeXAPContext,
	version int32, baseID, witnessID chainhash.Hash, previous map[wire.OutPoint]NativeXAPPrevout,
	gas *NativeXAPRegisteredAsset, height uint64, maxBytes int, owner [32]byte, payout *big.Int) (int64, *big.Int, error) {
	tx, frame, err := wire.ParseNativeXAPTransparentFull(full, expected, version, maxBytes)
	if err != nil {
		return 0, nil, err
	}
	if frame.TxID() != baseID || frame.WitnessID() != witnessID {
		return 0, nil, wire.ErrInvalidNativeXAPFrame
	}
	sats, fee, err := CheckNativeXAPWithdraw(tx, previous, gas, height, owner, payout)
	if err != nil {
		return 0, nil, err
	}
	if err := CheckNativeXAPTransparentKeyPathSignatures(full, expected, version, baseID, witnessID, previous, maxBytes); err != nil {
		return 0, nil, err
	}
	return sats, fee, nil
}

// CheckNativeXAPWithdraw checks a withdrawal draft or a decoded transaction
// against the supplied claim and deployment before witness verification.
func CheckNativeXAPWithdraw(tx *wire.MsgTx, previous map[wire.OutPoint]NativeXAPPrevout,
	gas *NativeXAPRegisteredAsset, height uint64, owner [32]byte, payout *big.Int) (int64, *big.Int, error) {
	ctx, _, native := tx.NativeXAPFields()
	if !native || gas == nil || gas.Deployment.Chain != ([2]byte{xwire.Bitcoin, ctx.ExecChain[1]}) {
		return 0, nil, wire.ErrInvalidNativeXAPFrame
	}
	if _, err := gas.Deployment.rawHostHash(ctx.ExecChain[1]); err != nil {
		return 0, nil, err
	}
	name := wire.AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: "gas"}
	ordered := make([]*wire.TxOut, len(tx.TxIn))
	prevouts := make(map[wire.OutPoint]*wire.TxOut, len(previous))
	for id, prev := range previous {
		prevouts[id] = prev.Output
	}
	if err := CheckNativeXAPPrevouts(tx, ctx, prevouts); err != nil {
		return 0, nil, err
	}
	baseID := tx.TxHash()
	for i, in := range tx.TxIn {
		p := previous[in.PreviousOutPoint]
		if in.PreviousOutPoint.Hash == baseID || len(p.Assets) != len(p.Output.Assets) ||
			len(p.Assets) != 0 && p.Assets[name] != *gas {
			return 0, nil, wire.ErrInvalidNativeXAPFrame
		}
		ordered[i] = p.Output
	}
	return CheckNativeXAPWithdrawAmounts(tx, ordered, gas.Precision, height, owner, payout)
}

// CheckNativeXAPWithdrawAmounts checks the actual public GAS and sats vectors.
// It does not authenticate the deployment, the fee pool or the witnesses.
func CheckNativeXAPWithdrawAmounts(tx *wire.MsgTx, previous []*wire.TxOut, precision uint8,
	height uint64, owner [32]byte, payout *big.Int) (int64, *big.Int, error) {
	invalid := wire.ErrInvalidNativeXAPFrame
	if tx == nil || owner == ([32]byte{}) || payout == nil || payout.Sign() <= 0 || payout.BitLen() > 128 ||
		precision > 38 || len(previous) == 0 || len(previous) != len(tx.TxIn) || len(tx.TxOut) < 1 || len(tx.TxOut) > 2 {
		return 0, nil, invalid
	}
	ctx, data, native := tx.NativeXAPFields()
	w, err := xwire.ParseWithdraw(data)
	if !native || ctx.ExecChain[0] != xwire.SatoshiNet || err != nil || byte(w.Chain) != ctx.ExecChain[1] {
		return 0, nil, invalid
	}
	name := wire.AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: "gas"}
	gasPrecision := map[string]uint8{name.Ticker: precision}
	gasValue := func(out *wire.TxOut) (*big.Int, error) {
		if out == nil || out.SAssets != nil || !IsPayToTaproot(out.PkScript) || len(out.Assets) > 1 {
			return nil, invalid
		}
		if len(out.Assets) == 0 {
			return new(big.Int), nil
		}
		if out.Assets[0].Name != name {
			return nil, invalid
		}
		if err := wire.CheckNativeXAPTransparentOutput(out, gasPrecision); err != nil {
			return nil, err
		}
		return out.Assets[0].Amount.Value, nil
	}
	inputGas := new(big.Int)
	var inputSats, outputSats int64
	var ownerGas bool
	for i, out := range previous {
		units, err := gasValue(out)
		if err != nil {
			return 0, nil, err
		}
		if out.Value < 0 || out.Value > btcutil.MaxSatoshi-inputSats {
			return 0, nil, invalid
		}
		payer := sha256.Sum256(out.PkScript) == owner
		if !payer && (i == len(previous)-1 || units.Sign() > 0) {
			return 0, nil, invalid
		}
		ownerGas = ownerGas || payer && units.Sign() > 0
		inputGas.Add(inputGas, units)
		inputSats += out.Value
	}
	if !ownerGas || inputGas.Cmp(w.Fee) < 0 {
		return 0, nil, invalid
	}
	change := new(big.Int).Sub(inputGas, w.Fee)
	if (change.Sign() > 0) != (len(tx.TxOut) == 2) {
		return 0, nil, invalid
	}
	for i, out := range tx.TxOut {
		units, err := gasValue(out)
		if err != nil {
			return 0, nil, err
		}
		want := payout
		if i == 1 {
			want = change
		}
		if units.Cmp(want) != 0 || sha256.Sum256(out.PkScript) != owner || out.Value < 0 || out.Value > inputSats-outputSats {
			return 0, nil, invalid
		}
		outputSats += out.Value
	}
	quote, err := NativeXAPNetworkTariff(tx, previous, height)
	if err != nil {
		return 0, nil, err
	}
	required, err := quote.Quote(0, 0, new(big.Int))
	if err != nil {
		return 0, nil, err
	}
	sats := inputSats - outputSats
	if err := amount.CheckNetworkFee(required, sats, w.Fee, precision); err != nil {
		return 0, nil, err
	}
	return sats, w.Fee, nil
}
