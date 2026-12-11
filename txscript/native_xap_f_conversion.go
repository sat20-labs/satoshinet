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
	if tx == nil || len(tx.TxIn) != len(tx.TxOut) || len(tx.TxOut) < 1 || len(tx.TxOut) > 2 {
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
	case len(tx.TxOut) == 2 && semi == 1:
		return txcore.SatoshiNetLocalFTToMT
	case len(tx.TxOut) == 1 && semi == 1:
		return txcore.SatoshiNetLocalFToM
	case len(tx.TxOut) == 1 && semi == 0:
		return txcore.SatoshiNetLocalFToT
	default:
		return 0
	}
}

func nativeFConvertParts(tx *wire.MsgTx, ctx wire.NativeXAPContext, prev map[wire.OutPoint]NativeXAPPrevout,
	slot byte, limit int) (*nativeXAPTaprootIngredients, int, error) {
	kind := NativeFConversionKind(tx)
	if kind == 0 {
		return nil, 0, wire.ErrInvalidNativeXAPFrame
	}
	fullOut := kind == txcore.LocalFundedF1 || kind == txcore.LocalFundedF2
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
	kind := NativeFConversionKind(tx)
	option, ok := kind.Option()
	if !ok || verifier == nil || verifier.Relation() != option.Relation {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	limit := verifier.Budget().Bytes
	decoded, err := wire.ParseNativeXAPSemiSpendFull(raw, ctx, wire.TxVersion, limit)
	if err != nil || decoded.TxID() != tx.TxHash() || decoded.WitnessID() != tx.WitnessHash() {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	slot, err := xwire.ResolveChainSlot(slots, v.Context.Chain)
	if err != nil {
		return nil, err
	}
	parts, vin, err := nativeFConvertParts(tx, ctx, prev, slot, limit)
	if err != nil {
		return nil, err
	}
	tag, ok := tx.NativeXAPFTagVin()
	if !ok || tag != vin {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	for i, in := range tx.TxIn {
		if in.PreviousOutPoint.Hash == decoded.TxID() {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
		if i != vin {
			if err := verifyNativeXAPTaprootInput(parts, i); err != nil {
				return nil, fmt.Errorf("native F conversion input %d: %w", i, err)
			}
		}
	}
	id := tx.TxIn[vin].PreviousOutPoint
	commitment, err := wire.ExtractNativeXAPFullLock(prev[id].Output.PkScript)
	if err != nil {
		return nil, err
	}
	source := txcore.NativeFSource{ID: envelope.OutPoint{Hash: envelope.TxID(id.Hash), Index: id.Index},
		Commitment: commitment, Rho: rho, Entries: entries}
	inputs, err := nativeFConvertInputs(tx, ctx, prev, parts, vin, source)
	if err != nil {
		return nil, err
	}
	w := txcore.DevNativeFToFWitness{AuthTag: [32]byte(tx.TxIn[vin].Witness[0]), Proof: [128]byte(decoded.ProofBytes())}
	return verifier.VerifyNativeFConversion(v, inputs, decoded.BaseBytes(), slots, w)
}
