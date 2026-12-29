package txscript

import (
	"bytes"
	"fmt"
	"math/big"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// NativeBurnScript marks one explicit destruction basket. The signed
// physical output has no destination and can never enter the UTXO set.
func NativeBurnScript() []byte {
	return []byte{OP_RETURN, OP_DATA_1, byte(envelope.Burn)}
}

// NativePrivateBurn classifies an already verified C/M/F destruction.
// Its signed recovery group at vout zero has no spendable successor.
func NativePrivateBurn(tx *wire.MsgTx) bool {
	if !xwire.NativeBurnEnabled || tx == nil || len(tx.TxOut) == 0 || tx.TxOut[0] == nil || tx.TxOut[0].SAssets == nil {
		return false
	}
	ctx, data, native := tx.NativeXAPFields()
	if !native || ctx.ExecChain != [2]byte{xwire.SatoshiNet, xwire.PlanNetwork} {
		return false
	}
	if _, burn := xwire.NativeBurnFee(data); !burn {
		return false
	}
	if tx.TxOut[0].SAssets.Mode == wire.PrivacyModeFull {
		return tx.IsNativeFullMerge()
	}
	return tx.IsNativeXAPSemiSpend() && !tx.IsNativeXAPFConversion() && tx.TxOut[0].SAssets.Mode == wire.PrivacyModeSemi
}

// NativePrivateFee does not extend ordinary transfer or exit decoding.
func NativePrivateFee(tx *wire.MsgTx) (*big.Int, error) {
	if tx == nil {
		return nil, txcore.ErrProfile
	}
	_, data, _ := tx.NativeXAPFields()
	if n, burn := xwire.NativeBurnFee(data); burn {
		if !NativePrivateBurn(tx) {
			return nil, txcore.ErrProfile
		}
		return n, nil
	}
	return txcore.DecodeNativeSemiFee(data)
}

// NativeTBurn recognizes only the local development profile. The balance
// verifier also checks original ownership, positive units, fee and change.
func NativeTBurn(tx *wire.MsgTx) bool {
	if !xwire.NativeBurnEnabled || tx == nil || len(tx.TxIn) == 0 || len(tx.TxOut) == 0 || len(tx.TxOut) > 3 ||
		tx.IsNativeXAPSemiSpend() || tx.IsNativeXAPFullMove() || tx.LockTime != 0 {
		return false
	}
	ctx, _, native := tx.NativeXAPFields()
	o := tx.TxOut[0]
	if !native || ctx.ExecChain != [2]byte{xwire.SatoshiNet, xwire.PlanNetwork} ||
		o == nil || o.Value != 0 || o.SAssets != nil || len(o.Assets) == 0 || !bytes.Equal(o.PkScript, NativeBurnScript()) {
		return false
	}
	// Optional T change followed by optional sat change, never a second
	// destruction, registration or export.
	for i, back := range tx.TxOut[1:] {
		if back == nil || back.SAssets != nil || !IsPayToTaproot(back.PkScript) {
			return false
		}
		if len(back.Assets) > 0 {
			if i != 0 || back.Value != 0 {
				return false
			}
		} else if back.Value <= 0 || i != len(tx.TxOut)-2 {
			return false
		}
	}
	return true
}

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
			if out.SAssets.IsNativeC() {
				return amount.FeeAmountHidden, nil
			}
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
	for i, out := range tx.TxOut {
		t, err := tier(out)
		if err != nil {
			return zero, err
		}
		if IsUnspendable(out.PkScript) && !(i == 0 && NativeTBurn(tx)) {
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

// NativeTChange recognizes one D3 followed by local public returns.
// The balance check accounts for each source script and deployment.
func NativeTChange(tx *wire.MsgTx) bool {
	if !xwire.NativeExitChangeEnabled || tx == nil || len(tx.TxIn) == 0 || tx.TxIn[0] == nil || len(tx.TxOut) < 2 ||
		tx.IsNativeXAPSemiSpend() || tx.IsNativeXAPFullMove() {
		return false
	}
	ctx, _, native := tx.NativeXAPFields()
	if !native || ctx.ExecChain != [2]byte{xwire.SatoshiNet, xwire.PlanNetwork} {
		return false
	}
	if _, _, ok := nativePaymentD3(ctx.ExecChain[1], tx.TxOut[0]); !ok || len(tx.TxOut[0].Assets) != 1 {
		return false
	}
	for _, back := range tx.TxOut[1:] {
		if back == nil || back.Value != 0 || back.SAssets != nil || len(back.Assets) == 0 || !IsPayToTaproot(back.PkScript) {
			return false
		}
	}
	return true
}

// Call only after verifying each asset, amount and precision. The
// full-transaction check independently requires zero net for every ticker.
func validNativeTReturns(inputs, returns []*wire.TxOut) bool {
	type source struct {
		lock string
		name wire.AssetName
	}
	rest := make(map[source]*big.Int)
	for _, o := range inputs {
		if o.Value != 0 || len(o.Assets) == 0 || !IsPayToTaproot(o.PkScript) {
			return false
		}
		for _, a := range o.Assets {
			amount.AccumulateNet(rest, source{string(o.PkScript), a.Name}, a.Amount.Value, true)
		}
	}
	for _, o := range returns {
		for _, a := range o.Assets {
			left := rest[source{string(o.PkScript), a.Name}]
			if left == nil || left.Sub(left, a.Amount.Value).Sign() < 0 {
				return false
			}
		}
	}
	return true
}

// NativeTransparentD3 checks the payment shape. PlanRecipient verifies
// the single external destination before admitting a Plan transaction.
func NativeTransparentD3(tx *wire.MsgTx) bool {
	if tx == nil || len(tx.TxOut) == 0 || tx.IsNativeXAPSemiSpend() || tx.IsNativeXAPFullMove() {
		return false
	}
	ctx, _, native := tx.NativeXAPFields()
	if !native || ctx.ExecChain[0] != xwire.SatoshiNet {
		return false
	}
	if NativeTChange(tx) {
		return true
	}
	for _, out := range tx.TxOut {
		if _, _, ok := nativePaymentD3(ctx.ExecChain[1], out); !ok {
			return false
		}
	}
	return true
}

// nativePrivateD3 is shared by the unsigned base and the signed form.
// A single C or M receipt can be followed only by a local T return.
func nativePrivateD3(tx *wire.MsgTx) bool {
	if !xwire.NativeExitChangeEnabled || tx == nil || len(tx.TxIn) == 0 || tx.TxIn[0] == nil ||
		len(tx.TxOut) < 1 || len(tx.TxOut) > 2 {
		return false
	}
	ctx, _, native := tx.NativeXAPFields()
	pay := tx.TxOut[0]
	if !native || ctx.ExecChain != [2]byte{xwire.SatoshiNet, xwire.PlanNetwork} ||
		pay == nil || pay.Value != 0 || len(pay.Assets) != 0 || pay.SAssets == nil || pay.SAssets.Mode != wire.PrivacyModeSemi {
		return false
	}
	s := pay.SAssets
	parse := xwire.ParseSemiD3Script
	if s.NativeTicker() != "" {
		if len(s.Recovery) != 64 {
			return false
		}
		parse = xwire.ParsePaymentD3Script
	} else if len(s.Disclosure) != 33 || s.Disclosure[0] != 1 {
		return false
	}
	dest, _, err := parse(pay.PkScript)
	if err != nil || byte(dest) != ctx.ExecChain[1] {
		return false
	}
	if len(tx.TxOut) == 1 {
		return true
	}
	back := tx.TxOut[1]
	return back != nil && back.Value == 0 && back.SAssets == nil && len(back.Assets) != 0 && IsPayToTaproot(back.PkScript)
}

// NativeTPrivateChange recognizes a C or M departure with a local T return.
func NativeTPrivateChange(tx *wire.MsgTx) bool {
	return tx != nil && tx.IsNativeXAPSemiSpend() && !tx.IsNativeXAPFConversion() && len(tx.TxOut) == 2 && nativePrivateD3(tx)
}

// NativeTPrivateInput checks the input and return lock for signing and
// journal replay. The proof statement derives the exact net amount.
func NativeTPrivateInput(tx *wire.MsgTx, prev *wire.TxOut) bool {
	if !nativePrivateD3(tx) || prev == nil || prev.SAssets != nil || prev.Value != 0 ||
		len(prev.Assets) == 0 || !IsPayToTaproot(prev.PkScript) {
		return false
	}
	if len(tx.TxOut) == 1 && len(prev.Assets) != 1 ||
		len(tx.TxOut) == 2 && !bytes.Equal(tx.TxOut[1].PkScript, prev.PkScript) {
		return false
	}
	ticker := tx.TxOut[0].SAssets.NativeTicker()
	for _, a := range prev.Assets {
		if ticker == "" || xwire.XAPCode(a.Name) == ticker {
			return true
		}
	}
	return false
}

// NativeMChange recognizes one external M receipt. The authenticated
// projection also checks the local return mode, lock and viewing key.
func NativeMChange(tx *wire.MsgTx) bool {
	if !xwire.NativeExitChangeEnabled || tx == nil || !tx.IsNativeXAPSemiSpend() || tx.IsNativeXAPFConversion() ||
		len(tx.TxIn) == 0 || len(tx.TxOut) != 2 || tx.TxIn[0] == nil {
		return false
	}
	ctx, _, native := tx.NativeXAPFields()
	if !native || ctx.ExecChain != [2]byte{xwire.SatoshiNet, xwire.PlanNetwork} {
		return false
	}
	for i, o := range tx.TxOut {
		if o == nil || o.Value != 0 || len(o.Assets) != 0 || o.SAssets == nil || o.SAssets.Mode != wire.PrivacyModeSemi ||
			o.SAssets.IsProofAnchor() || i == 0 && o.SAssets.NativeTicker() != "" {
			return false
		}
	}
	chain, _, err := xwire.ParseSemiD3Script(tx.TxOut[0].PkScript)
	return err == nil && byte(chain) == ctx.ExecChain[1] && IsPayToTaproot(tx.TxOut[1].PkScript)
}

// NativePrivateToT recognizes a signed C/M/F departure to T. Each
// relation binds the optional private return to the original owner.
func NativePrivateToT(tx *wire.MsgTx) bool {
	return (nativePrivateExit(tx) || tx.IsNativeXAPSemiSpend() && tx.IsJointPaymentExit()) && tx.TxOut[0].SAssets == nil
}

// NativeFToMExit requires the F tag, one private external item and
// optionally one F return. The proof authenticates the actual input.
func NativeFToMExit(tx *wire.MsgTx) bool {
	return nativePrivateExit(tx) && tx.TxOut[0].SAssets != nil
}

func nativePrivateExit(tx *wire.MsgTx) bool {
	if !xwire.NativeExitChangeEnabled || tx == nil || !tx.IsNativeXAPSemiSpend() ||
		len(tx.TxIn) == 0 || tx.TxIn[0] == nil || len(tx.TxOut) < 1 || len(tx.TxOut) > 2 || tx.LockTime != 0 {
		return false
	}
	ctx, data, native := tx.NativeXAPFields()
	if !native || ctx.ExecChain != [2]byte{xwire.SatoshiNet, xwire.PlanNetwork} || !bytes.Equal(data, []byte{0, 0, 0}) {
		return false
	}
	pay := tx.TxOut[0]
	if pay == nil {
		return false
	}
	if pay.SAssets != nil {
		if !tx.IsNativeXAPFConversion() || pay.Value != 0 || len(pay.Assets) != 0 || pay.SAssets.Mode != wire.PrivacyModeSemi ||
			len(pay.SAssets.Disclosure) != 33 || pay.SAssets.Disclosure[0] != 1 {
			return false
		}
		dest, _, err := xwire.ParseSemiD3Script(pay.PkScript)
		if err != nil || byte(dest) != ctx.ExecChain[1] {
			return false
		}
	} else if _, _, ok := nativePaymentD3(ctx.ExecChain[1], pay); !ok || len(pay.Assets) != 1 {
		return false
	}
	if len(tx.TxOut) == 1 {
		return true
	}
	back := tx.TxOut[1]
	if tx.IsNativeXAPFConversion() {
		if !xwire.NativeFEnabled || back == nil || back.Value != 0 || len(back.Assets) != 0 || back.SAssets == nil || back.SAssets.Mode != wire.PrivacyModeFull {
			return false
		}
		_, err := wire.ExtractNativeXAPFullLock(back.PkScript)
		return err == nil
	}
	return back != nil && back.Value == 0 && len(back.Assets) == 0 && back.SAssets != nil &&
		back.SAssets.Mode == wire.PrivacyModeSemi && !back.SAssets.IsProofAnchor() && IsPayToTaproot(back.PkScript)
}

// NativeCChange is the compact C, M or F return of a single C departure.
// CheckCExit binds its physical UTXO to the authenticated input.
func NativeCChange(tx *wire.MsgTx) bool {
	if !xwire.NativeExitChangeEnabled || tx == nil || !tx.IsNativeXAPSemiSpend() ||
		len(tx.TxIn) == 0 || tx.TxIn[0] == nil || len(tx.TxOut) != 2 {
		return false
	}
	pay, back := tx.TxOut[0], tx.TxOut[1]
	if len(tx.TxIn) > 1 {
		if pay == nil || pay.SAssets.NativeTicker() == "" || len(pay.SAssets.Recovery) != 64 || back == nil || back.SAssets == nil || back.Value != 0 || len(back.Assets) != 0 {
			return false
		}
		if tx.IsNativeXAPFConversion() {
			return back.SAssets.Mode == wire.PrivacyModeFull && !back.IsFCExitReturn()
		}
		return back.SAssets.Mode == wire.PrivacyModeSemi && IsPayToTaproot(back.PkScript) && !back.SAssets.IsSemiReturn()
	}
	if pay == nil || pay.Value != 0 || len(pay.Assets) != 0 || pay.SAssets.NativeTicker() == "" || len(pay.SAssets.Recovery) != 64 ||
		back == nil || back.Value != 0 || len(back.Assets) != 0 ||
		tx.IsNativeXAPFConversion() != back.IsFCExitReturn() ||
		!tx.IsNativeXAPFConversion() && (!back.SAssets.IsSemiReturn() || !IsPayToTaproot(back.PkScript)) {
		return false
	}
	ctx, _, native := tx.NativeXAPFields()
	dest, _, err := xwire.ParsePaymentD3Script(pay.PkScript)
	return native && ctx.ExecChain == [2]byte{xwire.SatoshiNet, xwire.PlanNetwork} && err == nil && byte(dest) == ctx.ExecChain[1]
}

// NativeSemiD3 checks the output shape of a native C or M departure.
// An F authorization tag is allowed for a single C, M or T destination.
func NativeSemiD3(tx *wire.MsgTx) bool {
	if tx == nil || !tx.IsNativeXAPSemiSpend() || len(tx.TxOut) == 0 {
		return false
	}
	if tx.IsJointFullExit() {
		return false
	}
	if tx.IsJointCExit() || tx.IsJointPaymentExit() || nativePrivateExit(tx) || NativeCChange(tx) {
		return true
	}
	if tx.IsNativeXAPFConversion() && (!xwire.NativeFEnabled || len(tx.TxIn) == 0 || len(tx.TxOut) != 1 ||
		tx.TxOut[0] == nil || tx.TxOut[0].SAssets.NativeTicker() == "" || len(tx.TxOut[0].SAssets.Recovery) != 64) {
		return false
	}
	ctx, _, native := tx.NativeXAPFields()
	if !native || ctx.ExecChain[0] != xwire.SatoshiNet {
		return false
	}
	if NativeMChange(tx) || NativeTPrivateChange(tx) {
		return true
	}
	semi := false
	for _, out := range tx.TxOut {
		if out == nil || out.Value != 0 {
			return false
		}
		parse := xwire.ParsePaymentD3Script
		// A C sweep has no return but still targets the recipient script.
		// Only an M basket names a physical Bitcoin outpoint.
		if out.SAssets != nil && !out.SAssets.IsNativeC() {
			parse = xwire.ParseSemiD3Script
		}
		dest, _, err := parse(out.PkScript)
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
	for i, in := range tx.TxIn {
		ordered[i] = previous[in.PreviousOutPoint].Output
	}
	if d, convert, err := LocalConversion(tx, ordered); err != nil {
		return 0, nil, err
	} else if convert {
		for _, in := range tx.TxIn {
			p := previous[in.PreviousOutPoint]
			if in.PreviousOutPoint.Hash == tx.TxHash() {
				return fail()
			}
			if xwire.OriginalOutput(p.Output) {
				if len(p.Assets) != 0 {
					return fail()
				}
				continue
			}
			if len(p.Assets) != len(p.Output.Assets) {
				return fail()
			}
			for _, a := range p.Output.Assets {
				f, ok := p.Assets[a.Name]
				if !ok || int(f.Precision) != a.Amount.Precision || xwire.XAPCode(a.Name) == xwire.SatCode && (fixedGas == nil || f != *fixedGas) {
					return fail()
				}
			}
		}
		return d.Sats, d.Fee, ConversionFee(tx, ordered, d, height)
	}
	registered := make(map[wire.AssetName]NativeXAPRegisteredAsset)
	names := make(map[NativeXAPDeployment]wire.AssetName)
	precisions := make(map[string]uint8)
	validFact := func(a NativeXAPRegisteredAsset) bool {
		_, err := a.Deployment.rawHostHash(ctx.ExecChain[1])
		return err == nil && xwire.IssuerChain(a.Deployment.Chain, ctx.ExecChain[1]) && a.Precision <= 38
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
			registered[a.Name], names[fact.Deployment], precisions[xwire.XAPCode(a.Name)] = fact, a.Name, fact.Precision
		}
		var ok bool
		inputTotal, ok = addValue(inputTotal, p.Output.Value)
		if !ok {
			return fail()
		}
	}
	export := NativeTransparentD3(tx)
	burn := NativeTBurn(tx)
	if burn {
		lock := ordered[0].PkScript
		if !IsPayToTaproot(lock) {
			return fail()
		}
		for _, p := range ordered {
			if !bytes.Equal(lock, p.PkScript) || (len(p.Assets) == 0 && p.Value <= 0) || (len(p.Assets) != 0 && p.Value != 0) {
				return fail()
			}
		}
		for _, p := range tx.TxOut[1:] {
			if !bytes.Equal(lock, p.PkScript) {
				return fail()
			}
		}
	}
	sums := make(map[NativeXAPDeployment]*big.Int)
	project := func(out *wire.TxOut, input bool) error {
		if out == nil || out.SAssets != nil {
			return wire.ErrInvalidNativeXAPFrame
		}
		if len(out.Assets) == 0 {
			return nil
		}
		if IsUnspendable(out.PkScript) && (input || !export && !(burn && out == tx.TxOut[0])) {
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
		name := xwire.XAPName("gas")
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
		if gas.Sign() != 0 || inputTotal != outputTotal || NativeTChange(tx) && !validNativeTReturns(ordered, tx.TxOut[1:]) {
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
