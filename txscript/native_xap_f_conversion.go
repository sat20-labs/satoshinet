package txscript

import (
	"fmt"
	"math/big"

	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// NativeFConversionKind identifies the output shape. Admission must also
// establish exactly one actual F predecessor at the F authorization vin.
func NativeFConversionKind(tx *wire.MsgTx) txcore.EthereumLocalFullProofKind {
	if _, back, ok := fundedSplitWidths(tx); ok {
		if len(tx.TxIn) == 2 && len(tx.TxOut) == 2 && tx.TxOut[1].SAssets == nil && len(tx.TxOut[1].Assets) == 1 && tx.TxOut[1].Assets[0].Name.Ticker == "gas" {
			// The actual GAS input distinguishes a refund from a payment.
			return txcore.FundedFKind(back)
		}
		if tx.TxOut[1].SAssets == nil {
			return txcore.NativeFPayT
		}
		if tx.TxOut[1].SAssets.Mode == wire.PrivacyModeSemi {
			if tx.TxOut[1].SAssets.NativeTicker() != "" {
				return txcore.NativeFPayC
			}
			return txcore.NativeFPayM
		}
		return txcore.NativeFSplit
	}
	exact := xwire.NativeFEnabled && tx != nil && len(tx.TxIn) == 2 && len(tx.TxOut) == 1
	if tx == nil || !exact && len(tx.TxIn) != len(tx.TxOut) || len(tx.TxOut) < 1 || len(tx.TxOut) > 2 {
		return 0
	}
	if len(tx.TxOut) == 2 && tx.TxOut[0] != nil && tx.TxOut[0].SAssets != nil &&
		tx.TxOut[0].SAssets.Mode == wire.PrivacyModeFull {
		out, change := tx.TxOut[0], tx.TxOut[1]
		if change == nil || change.SAssets != nil || out.Value != 0 || change.Value != 0 || !IsPayToTaproot(change.PkScript) {
			return 0
		}
		if _, err := wire.ExtractNativeXAPFullLock(out.PkScript); err != nil {
			return 0
		}
		_, ct, _, err := xwire.UnpackNativeXAPFullRecovery(out.SAssets.Recovery, wire.MaxBlockPayload)
		if err != nil {
			return 0
		}
		n, _ := xwire.NativeXAPFRecoveryEntries(len(ct))
		return txcore.FundedFKind(n)
	}
	semi := 0
	for _, out := range tx.TxOut {
		if out == nil || out.Value != 0 || !IsPayToTaproot(out.PkScript) {
			return 0
		}
		if out.SAssets != nil {
			if out.SAssets.Mode != wire.PrivacyModeSemi {
				return 0
			}
			semi++
		}
	}
	switch {
	case (len(tx.TxOut) == 2 || exact) && semi == 1:
		if xwire.NativeFEnabled && tx.TxOut[0].SAssets.NativeTicker() != "" {
			return txcore.NativeFToC
		}
		return txcore.SatoshiNetLocalFTToMT
	case len(tx.TxOut) == 1 && semi == 1:
		if tx.TxOut[0].SAssets.NativeTicker() == "gas" {
			return txcore.NativeFToC
		}
		return txcore.SatoshiNetLocalFToM
	case semi == 0 && (len(tx.TxOut) == 1 || xwire.NativeFEnabled):
		return txcore.SatoshiNetLocalFToT
	default:
		return 0
	}
}

// Use actual public entries or the canonical recovery length. The verifier
// also uses the actual parent width and checks the fee input separately.
func fundedSplitWidths(tx *wire.MsgTx) (int, int, bool) {
	if !xwire.NativeFEnabled || tx == nil || len(tx.TxIn) < 1 || len(tx.TxIn) > 2 || len(tx.TxOut) != 2 && len(tx.TxOut) != len(tx.TxIn)+1 {
		return 0, 0, false
	}
	if len(tx.TxOut) == 3 {
		change := tx.TxOut[2]
		if change == nil || change.Value != 0 || change.SAssets != nil || len(change.Assets) != 1 || change.Assets[0].Name.Ticker != "gas" || !IsPayToTaproot(change.PkScript) {
			return 0, 0, false
		}
	} else if tx.TxOut[1] == nil || tx.TxOut[1].SAssets != nil && tx.TxOut[1].SAssets.Mode != wire.PrivacyModeSemi {
		return 0, 0, false
	}
	var widths [2]int
	for i, out := range tx.TxOut[:2] {
		if i == 1 && out != nil && out.SAssets != nil && out.SAssets.Mode == wire.PrivacyModeSemi {
			s := out.SAssets
			if out.Value != 0 || len(out.Assets) != 0 || !IsPayToTaproot(out.PkScript) || s.IsProofAnchor() ||
				len(s.Disclosure) != 33+len(s.NativeTicker()) || s.Disclosure[0] < 1 || s.Disclosure[0] > 2 {
				return 0, 0, false
			}
			return int(s.Disclosure[0]), widths[0], true
		}
		if i == 1 && out != nil && out.SAssets == nil && out.Value == 0 &&
			len(out.Assets) > 0 && len(out.Assets) <= 2 && IsPayToTaproot(out.PkScript) {
			return len(out.Assets), widths[0], true
		}
		if out == nil || out.Value != 0 || len(out.Assets) != 0 || out.SAssets == nil || out.SAssets.Mode != wire.PrivacyModeFull {
			return 0, 0, false
		}
		if _, err := wire.ExtractNativeXAPFullLock(out.PkScript); err != nil {
			return 0, 0, false
		}
		_, ct, _, err := xwire.UnpackNativeXAPFullRecovery(out.SAssets.Recovery, wire.MaxBlockPayload)
		if err != nil {
			return 0, 0, false
		}
		n, ok := xwire.NativeXAPFRecoveryEntries(len(ct))
		if !ok || n < 1 || n > 2 {
			return 0, 0, false
		}
		widths[i] = n
	}
	return widths[0], widths[1], true
}

// An F and a T GAS output can be a full transfer with a fee refund,
// or an F return plus a payment. Derive the relation from the actual
// fee prevout and declared fee, never from a caller-selected key.
func nativeFSpendKind(tx *wire.MsgTx, prev map[wire.OutPoint]NativeXAPPrevout) txcore.EthereumLocalFullProofKind {
	kind := NativeFConversionKind(tx)
	if (kind != txcore.LocalFundedF1 && kind != txcore.LocalFundedF2) || !tx.IsNativeXAPFConversion() || len(tx.TxIn) != 2 || tx.TxIn[1] == nil || len(tx.TxOut) != 2 {
		return kind
	}
	payer := prev[tx.TxIn[1].PreviousOutPoint].Output
	if payer == nil || len(payer.Assets) != 1 || payer.Assets[0].Name.Ticker != "gas" || payer.Assets[0].Amount.Value == nil {
		return 0
	}
	_, data, _ := tx.NativeXAPFields()
	fee, err := txcore.DecodeNativeSemiFee(data)
	if err != nil {
		return 0
	}
	if fee.Cmp(payer.Assets[0].Amount.Value) == 0 {
		return txcore.NativeFPayT
	}
	return kind
}

func nativeFConvertParts(tx *wire.MsgTx, ctx wire.NativeXAPContext, prev map[wire.OutPoint]NativeXAPPrevout,
	slot byte, limit int) (*nativeXAPTaprootIngredients, int, error) {
	kind := NativeFConversionKind(tx)
	if kind == 0 {
		return nil, 0, wire.ErrInvalidNativeXAPFrame
	}
	fullOut := kind == txcore.LocalFundedF1 || kind == txcore.LocalFundedF2 || kind == txcore.NativeFSplit || kind.IsFPayment()
	parts, err := prepareNativeTaproot(tx, wire.TxVersion, ctx, prev, limit, &slot, fullOut, true)
	if err != nil {
		return nil, 0, err
	}
	vin := -1
	for i, in := range tx.TxIn {
		p := prev[in.PreviousOutPoint].Output
		if p.SAssets != nil {
			if vin != -1 {
				return nil, 0, wire.ErrInvalidNativeXAPFrame
			}
			vin = i
		} else if p.Value != 0 || len(p.Assets) == 0 {
			return nil, 0, wire.ErrInvalidNativeXAPFrame
		}
	}
	if vin == -1 {
		return nil, 0, wire.ErrInvalidNativeXAPFrame
	}
	return parts, vin, nil
}

func nativeFConvertInputs(tx *wire.MsgTx, ctx wire.NativeXAPContext, prev map[wire.OutPoint]NativeXAPPrevout,
	parts *nativeXAPTaprootIngredients, vin int, source txcore.NativeFSource) (txcore.NativeFConvertInputs, error) {
	var zero txcore.NativeFConvertInputs
	id := tx.TxIn[vin].PreviousOutPoint
	p := prev[id].Output
	commitment, err := wire.ExtractNativeXAPFullLock(p.PkScript)
	if err != nil || source.ID != (envelope.OutPoint{Hash: envelope.TxID(id.Hash), Index: id.Index}) ||
		source.Commitment != commitment {
		return zero, wire.ErrInvalidNativeXAPFrame
	}
	raw, err := calcNativeXAPTaprootSignatureHash(parts, SigHashDefault, vin)
	if err != nil || len(raw) != 32 {
		return zero, wire.ErrInvalidNativeXAPFrame
	}
	result := txcore.NativeFConvertInputs{Source: source, Digest: [32]byte(raw)}
	xctx := envelope.Context{Universe: ctx.Universe, Chain: uint32(ctx.ExecChain[0])<<8 | uint32(ctx.ExecChain[1])}
	for i, in := range tx.TxIn {
		if i == vin {
			continue
		}
		s, err := nativeTransparentProofInput(xctx, in.PreviousOutPoint, prev[in.PreviousOutPoint])
		if err != nil {
			return zero, err
		}
		result.Transparent = append(result.Transparent, s)
	}
	return result, nil
}

// PrepNativeFConvertInputs derives the wallet's statement from its verified
// parent facts and exact approved Base.
func PrepNativeFConvertInputs(base []byte, ctx wire.NativeXAPContext, prev map[wire.OutPoint]NativeXAPPrevout,
	source txcore.NativeFSource, slot byte, limit int) (txcore.NativeFConvertInputs, error) {
	tx, _, err := wire.ParseNativeXAPSpendBase(base, ctx, wire.TxVersion, limit)
	if err != nil {
		return txcore.NativeFConvertInputs{}, err
	}
	parts, vin, err := nativeFConvertParts(tx, ctx, prev, slot, limit)
	if err != nil {
		return txcore.NativeFConvertInputs{}, err
	}
	return nativeFConvertInputs(tx, ctx, prev, parts, vin, source)
}

func SignNativeFConvertBase(base []byte, ctx wire.NativeXAPContext, id chainhash.Hash,
	prev map[wire.OutPoint]NativeXAPPrevout, hashType SigHashType, key *btcec.PrivateKey,
	tag [32]byte, proof []byte, slot byte, limit int) (*wire.NativeXAPSemiSpendFull, error) {
	if hashType != SigHashDefault && hashType != SigHashAll {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	tx, frame, err := wire.ParseNativeXAPSpendBase(base, ctx, wire.TxVersion, limit)
	if err != nil || frame.TxID() != id || len(tx.TxIn) != 2 {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	parts, vin, err := nativeFConvertParts(tx, ctx, prev, slot, limit)
	if err != nil {
		return nil, err
	}
	sig, err := signNativeXAPTaprootInput(parts, 1-vin, hashType, key, nil)
	if err != nil {
		return nil, err
	}
	stacks := make([]wire.TxWitness, len(tx.TxIn))
	stacks[vin], stacks[1-vin] = wire.TxWitness{tag[:]}, wire.TxWitness{sig}
	return wire.EncodeNativeXAPSemiSpendFull(base, stacks, proof, ctx, wire.TxVersion, limit)
}

func VerifyNativeFConversion(raw []byte, tx *wire.MsgTx, ctx wire.NativeXAPContext,
	prev map[wire.OutPoint]NativeXAPPrevout, rho [32]byte, entries int, slots map[byte]uint32,
	v txcore.View, verifier *txcore.NativeFConversion) (*big.Int, error) {
	fee, _, err := checkFConversion(raw, tx, ctx, prev, rho, entries, slots, v, verifier)
	return fee, err
}

func checkFConversion(raw []byte, tx *wire.MsgTx, ctx wire.NativeXAPContext,
	prev map[wire.OutPoint]NativeXAPPrevout, rho [32]byte, entries int, slots map[byte]uint32,
	v txcore.View, verifier *txcore.NativeFConversion) (*big.Int, []txcore.DevVerifiedNativeFOutput, error) {
	kind := nativeFSpendKind(tx, prev)
	option, ok := kind.NativeFOption(entries)
	if kind == txcore.NativeFSplit {
		pay, back, _ := fundedSplitWidths(tx)
		option, ok = txcore.NativeFSplitOption(entries, pay, back)
	} else if kind.IsFPayment() {
		pay, back, _ := fundedSplitWidths(tx)
		if len(tx.TxIn) == 2 && len(tx.TxOut) == 2 {
			option, ok = kind.ExactFPayment(entries, pay, back)
		} else {
			option, ok = kind.FPaymentOption(entries, pay, back, len(tx.TxIn) == 2)
		}
	}
	if xwire.NativeFEnabled && (kind == txcore.SatoshiNetLocalFToT || kind == txcore.SatoshiNetLocalFTToMT || kind == txcore.NativeFToC) && len(tx.TxOut) == 2 && len(tx.TxOut[1].Assets) == 1 {
		option, ok = kind.FundedOption(entries)
	} else if len(tx.TxIn) == 2 && len(tx.TxOut) == 1 {
		option, ok = kind.ExactFunded(entries)
	}
	if !ok || verifier == nil || verifier.Relation() != option.Relation {
		return nil, nil, wire.ErrInvalidNativeXAPFrame
	}
	limit := verifier.Budget().Bytes
	decoded, err := wire.ParseNativeXAPSemiSpendFull(raw, ctx, wire.TxVersion, limit)
	if err != nil || decoded.TxID() != tx.TxHash() || decoded.WitnessID() != tx.WitnessHash() {
		return nil, nil, wire.ErrInvalidNativeXAPFrame
	}
	slot, err := xwire.ResolveChainSlot(slots, v.Context.Chain)
	if err != nil {
		return nil, nil, err
	}
	parts, vin, err := nativeFConvertParts(tx, ctx, prev, slot, limit)
	if err != nil {
		return nil, nil, err
	}
	tag, ok := tx.NativeXAPFTagVin()
	if !ok || tag != vin {
		return nil, nil, wire.ErrInvalidNativeXAPFrame
	}
	for i, in := range tx.TxIn {
		if in.PreviousOutPoint.Hash == decoded.TxID() {
			return nil, nil, wire.ErrInvalidNativeXAPFrame
		}
		if i != vin {
			if err := verifyNativeXAPTaprootInput(parts, i); err != nil {
				return nil, nil, fmt.Errorf("native F conversion input %d: %w", i, err)
			}
		}
	}
	id := tx.TxIn[vin].PreviousOutPoint
	commitment, err := wire.ExtractNativeXAPFullLock(prev[id].Output.PkScript)
	if err != nil {
		return nil, nil, err
	}
	source := txcore.NativeFSource{ID: envelope.OutPoint{Hash: envelope.TxID(id.Hash), Index: id.Index},
		Commitment: commitment, Rho: rho, Entries: entries}
	inputs, err := nativeFConvertInputs(tx, ctx, prev, parts, vin, source)
	if err != nil {
		return nil, nil, err
	}
	w := txcore.DevNativeFToFWitness{AuthTag: [32]byte(tx.TxIn[vin].Witness[0]), Proof: [128]byte(decoded.ProofBytes())}
	return verifier.VerifyFOutputs(v, inputs, decoded.BaseBytes(), slots, w)
}
