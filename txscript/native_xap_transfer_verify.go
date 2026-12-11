package txscript

import (
	"fmt"
	"math/big"

	"github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/asset"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// NativeXAPNetworkTariff classifies the actual input and output vectors.
// Source authentication and operation-specific fee exceptions stay with
// the caller. The same tariff is used by consensus and index replay.
func NativeXAPNetworkTariff(tx *wire.MsgTx, previous []*wire.TxOut, height uint64) (amount.TieredFee, error) {
	var zero amount.TieredFee
	if tx == nil || len(tx.TxIn) == 0 || len(previous) != len(tx.TxIn) || len(tx.TxOut) == 0 {
		return zero, fmt.Errorf("incomplete native XAP transfer vectors")
	}
	ctx, _, native := tx.NativeXAPFields()
	if !native || ctx.ExecChain[0] != 1 {
		return zero, fmt.Errorf("not a SatoshiNet native XAP transfer")
	}
	rates, err := amount.FeeRatesAt(uint32(ctx.ExecChain[0])<<8|uint32(ctx.ExecChain[1]), height)
	if err != nil {
		return zero, err
	}
	quote := rates.NewFee()
	tier := func(out *wire.TxOut) (amount.FeeTier, error) {
		if out == nil {
			return 0, fmt.Errorf("missing native XAP output")
		}
		if out.SAssets == nil {
			return amount.FeeTransparent, nil
		}
		if len(out.Assets) != 0 {
			return 0, fmt.Errorf("ambiguous native XAP output tier")
		}
		switch out.SAssets.Mode {
		case wire.PrivacyModeSemi:
			return amount.FeeAssetHidden, nil
		case wire.PrivacyModeFull:
			return amount.FeeFullyHidden, nil
		default:
			return 0, fmt.Errorf("unknown native XAP output tier")
		}
	}
	for i, in := range tx.TxIn {
		if in == nil {
			return zero, fmt.Errorf("nil native XAP transfer input")
		}
		t, err := tier(previous[i])
		if err != nil {
			return zero, err
		}
		if err := quote.Add(t, true); err != nil {
			return zero, err
		}
	}
	for _, out := range tx.TxOut {
		t, err := tier(out)
		if err != nil {
			return zero, err
		}
		if IsUnspendable(out.PkScript) {
			if len(out.Assets) != 0 || out.SAssets != nil {
				return zero, fmt.Errorf("ordinary native XAP transfer cannot export or burn assets")
			}
			continue
		}
		if err := quote.Add(t, false); err != nil {
			return zero, err
		}
	}
	return quote, nil
}

// VerifyNativeXAPTransparentTransfer validates authorization and balance
// of an ordinary native T transfer. The caller independently establishes
// inclusion, canonical predecessors, maturity and unspent status.
func VerifyNativeXAPTransparentTransfer(full []byte, expected wire.NativeXAPContext,
	version int32, baseID, witnessID chainhash.Hash, previous map[wire.OutPoint]NativeXAPPrevout,
	fixedGas *NativeXAPRegisteredAsset, height uint64, maxBytes int) (int64, *big.Int, error) {
	tx, frame, err := wire.ParseNativeXAPTransparentFull(full, expected, version, maxBytes)
	if err != nil {
		return 0, nil, err
	}
	if frame.TxID() != baseID || frame.WitnessID() != witnessID {
		return 0, nil, wire.ErrInvalidNativeXAPFrame
	}
	if err := CheckNativeXAPTransparentKeyPathSignatures(full, expected, version, baseID, witnessID, previous, maxBytes); err != nil {
		return 0, nil, err
	}
	return CheckNativeXAPTransparentTransferBalance(tx, previous, fixedGas, height)
}

// NativeXAPPublicMintTicker recognizes the canonical ordinary MINT ticker
// body shared by the external-chain paid MINT implementations. This is
// syntax only, never evidence of issuance authorization.
func NativeXAPPublicMintTicker(tx *wire.MsgTx) (string, bool) {
	if tx == nil {
		return "", false
	}
	ctx, data, native := tx.NativeXAPFields()
	ticker := string(data)
	return ticker, native && ctx.ExecChain[0] == 1 && ticker != "gas" && asset.ValidateTicker(ticker) == nil
}

func nativePaymentD3(network byte, out *wire.TxOut) (uint32, []byte, bool) {
	if out == nil || out.SAssets != nil || out.Value != 0 || len(out.Assets) == 0 {
		return 0, nil, false
	}
	chain, body, err := xwire.ParsePaymentD3Script(out.PkScript)
	return chain, body, err == nil && byte(chain) == network
}

func NativeETHExportLock(network byte, out *wire.TxOut) ([]byte, bool) {
	chain, body, ok := nativePaymentD3(network, out)
	if !ok || chain>>8 != uint32(xwire.Ethereum) {
		return nil, false
	}
	return body, true
}

func NativeBTCExportTarget(network byte, out *wire.TxOut) (xwire.OutPoint, bool) {
	chain, body, ok := nativePaymentD3(network, out)
	if !ok || chain>>8 != uint32(xwire.Bitcoin) {
		return xwire.OutPoint{}, false
	}
	id, err := xwire.ParseOutPointBytes(body)
	return id, err == nil
}

// NativeTransparentD3 reports whether every output is a transparent D3
// payment. Each output carries its own destination. This checks shape only.
func NativeTransparentD3(tx *wire.MsgTx) bool {
	if tx == nil || len(tx.TxOut) == 0 || tx.IsNativeXAPSemiSpend() || tx.IsNativeXAPFullMove() {
		return false
	}
	ctx, _, native := tx.NativeXAPFields()
	if !native || ctx.ExecChain[0] != xwire.SatoshiNet {
		return false
	}
	for _, out := range tx.TxOut {
		if _, _, ok := nativePaymentD3(ctx.ExecChain[1], out); !ok {
			return false
		}
	}
	return true
}

// NativeSemiD3 checks the output shape of a native M departure.
func NativeSemiD3(tx *wire.MsgTx) bool {
	if tx == nil || !tx.IsNativeXAPSemiSpend() || tx.IsNativeXAPFConversion() || len(tx.TxOut) == 0 {
		return false
	}
	ctx, _, native := tx.NativeXAPFields()
	if !native || ctx.ExecChain[0] != xwire.SatoshiNet {
		return false
	}
	semi := false
	for _, out := range tx.TxOut {
		if out == nil || out.Value != 0 {
			return false
		}
		dest, _, err := xwire.ParsePaymentD3Script(out.PkScript)
		if err != nil || byte(dest) != ctx.ExecChain[1] {
			return false
		}
		private := out.SAssets != nil
		if private && (out.SAssets.Mode != wire.PrivacyModeSemi || len(out.Assets) != 0) || !private && len(out.Assets) == 0 {
			return false
		}
		semi = semi || private
	}
	return semi
}

// CheckNativeXAPTransparentTransferBalance is the shared ordinary-transfer
// arithmetic. It must never be used as a substitute for signature, parent,
// maturity or operation validation.
func CheckNativeXAPTransparentTransferBalance(tx *wire.MsgTx, previous map[wire.OutPoint]NativeXAPPrevout,
	fixedGas *NativeXAPRegisteredAsset, height uint64) (int64, *big.Int, error) {
	fail := func() (int64, *big.Int, error) { return 0, nil, wire.ErrInvalidNativeXAPFrame }
	if tx == nil || len(tx.TxOut) == 0 {
		return fail()
	}
	ctx, data, native := tx.NativeXAPFields()
	if !native || ctx.ExecChain[0] != 1 {
		return fail()
	}
	ordered := make([]*wire.TxOut, len(tx.TxIn))
	prevouts := make(map[wire.OutPoint]*wire.TxOut, len(previous))
	for id, prev := range previous {
		prevouts[id] = prev.Output
	}
	if err := CheckNativeXAPPrevouts(tx, ctx, prevouts); err != nil {
		return 0, nil, err
	}
	registered := make(map[wire.AssetName]NativeXAPRegisteredAsset)
	names := make(map[NativeXAPDeployment]wire.AssetName)
	precisions := make(map[string]uint8)
	validFact := func(a NativeXAPRegisteredAsset) bool {
		_, err := a.Deployment.rawHostHash(ctx.ExecChain[1])
		return err == nil && a.Deployment.Chain == ([2]byte{0, ctx.ExecChain[1]}) && a.Precision <= 38
	}
	addValue := func(total, value int64) (int64, bool) {
		if total < 0 || total > btcutil.MaxSatoshi || value < 0 || value > btcutil.MaxSatoshi-total {
			return 0, false
		}
		return total + value, true
	}
	var inputTotal, outputTotal int64
	id := tx.TxHash()
	for i, in := range tx.TxIn {
		if in.PreviousOutPoint.Hash == id {
			return fail()
		}
		p := previous[in.PreviousOutPoint]
		if p.Output == nil || len(p.Assets) != len(p.Output.Assets) {
			return fail()
		}
		ordered[i] = p.Output
		for _, a := range p.Output.Assets {
			fact, ok := p.Assets[a.Name]
			if !ok || !validFact(fact) {
				return fail()
			}
			if old, exists := registered[a.Name]; exists && old != fact {
				return fail()
			}
			if old, exists := names[fact.Deployment]; exists && old != a.Name {
				return fail()
			}
			registered[a.Name], names[fact.Deployment], precisions[a.Name.Ticker] = fact, a.Name, fact.Precision
		}
		var ok bool
		inputTotal, ok = addValue(inputTotal, p.Output.Value)
		if !ok {
			return fail()
		}
	}
	export := NativeTransparentD3(tx)
	sums := make(map[NativeXAPDeployment]*big.Int)
	project := func(out *wire.TxOut, input bool) error {
		if out == nil || out.SAssets != nil {
			return wire.ErrInvalidNativeXAPFrame
		}
		if len(out.Assets) == 0 {
			return nil
		}
		if IsUnspendable(out.PkScript) && (input || !export) {
			return wire.ErrInvalidNativeXAPFrame
		}
		if err := wire.CheckNativeXAPTransparentOutput(out, precisions); err != nil {
			return err
		}
		for _, a := range out.Assets {
			d, ok := registered[a.Name]
			if !ok {
				return wire.ErrInvalidNativeXAPFrame
			}
			amount.AccumulateNet(sums, d.Deployment, a.Amount.Value, input)
		}
		return nil
	}
	for _, p := range ordered {
		if err := project(p, true); err != nil {
			return 0, nil, err
		}
	}
	for _, out := range tx.TxOut {
		if out == nil {
			return fail()
		}
		var ok bool
		outputTotal, ok = addValue(outputTotal, out.Value)
		if !ok {
			return fail()
		}
		if err := project(out, false); err != nil {
			return 0, nil, err
		}
	}
	if outputTotal > inputTotal {
		return fail()
	}
	var gasKey NativeXAPDeployment
	var precision uint8
	if fixedGas != nil {
		name := wire.AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: "gas"}
		if !validFact(*fixedGas) {
			return fail()
		}
		if prior, exists := registered[name]; exists && prior != *fixedGas {
			return fail()
		}
		if prior, exists := names[fixedGas.Deployment]; exists && prior != name {
			return fail()
		}
		gasKey, precision = fixedGas.Deployment, fixedGas.Precision
	}
	gas := new(big.Int)
	if net := sums[gasKey]; net != nil {
		gas.Set(net)
	}
	if err := amount.CheckAssetNet(sums, gasKey, gas); err != nil {
		return 0, nil, err
	}
	declared, n, err := amount.ReadU128(data)
	if err != nil || declared.Cmp(gas) != 0 {
		return fail()
	}
	extra, m, err := amount.ReadU128(data[n:])
	if err != nil || extra.Cmp(declared) > 0 || len(data)-n-m != 1 || data[n+m] != 0 {
		return fail()
	}
	if export {
		// Exact conservation already checked each registered asset above.
		// Declared GAS, extra GAS and the sats delta must all be zero.
		if gas.Sign() != 0 || inputTotal != outputTotal {
			return fail()
		}
		return 0, gas, nil
	}
	q, err := NativeXAPNetworkTariff(tx, ordered, height)
	if err != nil {
		return 0, nil, err
	}
	required, err := q.Quote(0, 0, new(big.Int))
	if err != nil {
		return 0, nil, err
	}
	sats := inputTotal - outputTotal
	if err := amount.CheckNetworkFee(required, sats, gas, precision); err != nil {
		return 0, nil, err
	}
	return sats, gas, nil
}
