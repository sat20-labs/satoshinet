package txscript

import (
	"bytes"
	"fmt"
	"math/big"

	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// NativeTToFPrevious projects the exact T basket and its authenticated deployments.
func NativeTToFPrevious(ctx envelope.Context, id wire.OutPoint, prev NativeXAPPrevout) (txcore.FullNativePublicInput, error) {
	if prev.Output == nil || !xwire.NativeFEnabled && len(prev.Output.Assets) != 2 {
		return txcore.FullNativePublicInput{}, wire.ErrInvalidNativeXAPFrame
	}
	return nativeTransparentProofInput(ctx, id, prev)
}

func nativeTransparentProofInput(ctx envelope.Context, id wire.OutPoint, prev NativeXAPPrevout) (txcore.FullNativePublicInput, error) {
	var zero txcore.FullNativePublicInput
	out := prev.Output
	if out == nil || out.Value != 0 || out.SAssets != nil || len(out.Assets) == 0 ||
		len(prev.Assets) != len(out.Assets) || !IsPayToTaproot(out.PkScript) {
		return zero, wire.ErrInvalidNativeXAPFrame
	}
	p := txcore.FullNativePublicInput{ID: envelope.OutPoint{Hash: envelope.TxID(id.Hash), Index: id.Index}, Context: ctx,
		Output: txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: ctx.Chain, PublicCondition: bytes.Clone(out.PkScript)}}
	for _, a := range out.Assets {
		d, ok := prev.Assets[a.Name]
		if !ok || !xwire.IssuerChain(d.Deployment.Chain, byte(ctx.Chain)) || a.BindingSat != 0 ||
			a.Amount.Precision != int(d.Precision) || a.Amount.Value == nil {
			return zero, wire.ErrInvalidNativeXAPFrame
		}
		p.Output.PublicAssets = append(p.Output.PublicAssets, txcore.TieredPublicAsset{Ticker: xwire.XAPCode(a.Name), Precision: d.Precision, Amount: new(big.Int).Set(a.Amount.Value)})
		p.Deployments = append(p.Deployments, txcore.NativeDeployment{HostChain: uint32(d.Deployment.Chain[0])<<8 | uint32(d.Deployment.Chain[1]), HostTxID: d.Deployment.HostTxID})
	}
	return p, nil
}

// NativeTFPayment keeps the deployment belonging to the only asset
// removed from the actual T predecessor after local change.
func NativeTFPayment(ctx envelope.Context, id wire.OutPoint, prev NativeXAPPrevout, back *wire.TxOut, fee *big.Int) (txcore.FullNativePublicInput, error) {
	p, err := nativeTransparentProofInput(ctx, id, prev)
	if err != nil {
		return txcore.FullNativePublicInput{}, err
	}
	return p.FPaymentFunding(back, fee)
}

func nativeToFSigning(tx *wire.MsgTx, ctx wire.NativeXAPContext, previous map[wire.OutPoint]NativeXAPPrevout,
	limit int, slot byte) (*nativeXAPTaprootIngredients, error) {
	if !tx.IsNativeXAPFullMove() || len(tx.TxOut) != 1 && !xwire.HasFChange(tx.TxOut) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	out := tx.TxOut[0]
	if dest, _, err := xwire.ParseFullD3Script(out.PkScript); err == nil && xwire.NativeFEnabled {
		// The SDK constructs the D3 from its slot table. Verification
		// checks that same mapping against the enrolled instance.
		if ctx.ExecChain != [2]byte{envelope.SatoshiNet, envelope.PlanNetwork} || byte(dest) != ctx.ExecChain[1] ||
			out.SAssets.SpendChain == uint32(slot) || out.Value != 0 || len(out.Assets) != 0 {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
	} else if _, err := wire.EncodeNativeXAPFullLocalOutput(out, slot, limit); err != nil {
		return nil, err
	}
	id := tx.TxIn[0].PreviousOutPoint
	prev := previous[id]
	if prev.Output == nil || prev.Output.Value != 0 {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	chain := uint32(ctx.ExecChain[0])<<8 | uint32(ctx.ExecChain[1])
	var semi *byte
	if prev.Output.SAssets != nil {
		if prev.Output.SAssets.Mode != wire.PrivacyModeSemi || len(prev.Assets) != 0 {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
		if len(tx.TxOut) == 2 {
			back := tx.TxOut[1]
			if !xwire.HasFSChange(tx.TxOut) || !bytes.Equal(back.PkScript, prev.Output.PkScript) ||
				back.SAssets.SpendChain != uint32(slot) || back.SAssets.IsNativeC() != prev.Output.SAssets.IsNativeC() {
				return nil, wire.ErrInvalidNativeXAPFrame
			}
		}
		semi = &slot
	} else if len(tx.TxOut) == 2 {
		_, data, _ := tx.NativeXAPFields()
		fee, err := txcore.DecodeDevNativeFToFTxData(data)
		if err != nil {
			return nil, err
		}
		if _, err := NativeTFPayment(envelope.Context{Universe: ctx.Universe, Chain: chain}, id, prev, tx.TxOut[1], fee); err != nil {
			return nil, err
		}
	} else if _, err := NativeTToFPrevious(envelope.Context{Universe: ctx.Universe, Chain: chain}, id, prev); err != nil {
		return nil, err
	}
	return prepareNativeTaproot(tx, wire.TxVersion, ctx, previous, limit, semi, true, false)
}

// VerifyNativeTToF verifies both the exact Base signature and its independently pinned creation proof.
func VerifyNativeTToF(raw []byte, ctx wire.NativeXAPContext, id, witness chainhash.Hash, v txcore.View,
	previous NativeXAPPrevout, slots map[byte]uint32, verifier *txcore.FullNativeCreationProof, limit int) (*big.Int, *txcore.DevVerifiedNativeFOutput, error) {
	outpoint, frame, proof, err := verifyNativeCreateSig(raw, ctx, id, witness, v.Context.Chain, previous, slots, limit)
	if err != nil {
		return nil, nil, err
	}
	p, err := nativeTransparentProofInput(v.Context, outpoint, previous)
	if err != nil {
		return nil, nil, err
	}
	return verifier.VerifyNativeTToF(v, p, frame.BaseBytes(), slots, proof)
}

// VerifyNativeMToF checks the signed Base and F creation proof against
// the local M or C commitment or the authenticated external C credit.
func VerifyNativeMToF(raw []byte, ctx wire.NativeXAPContext, id, witness chainhash.Hash, v txcore.View,
	previous NativeXAPPrevout, birth envelope.Context, ordinal uint32, slots map[byte]uint32,
	verifier *txcore.FullNativeCreationProof, limit int) (*big.Int, *txcore.DevVerifiedNativeFOutput, error) {
	outpoint, frame, proof, err := verifyNativeCreateSig(raw, ctx, id, witness, v.Context.Chain, previous, slots, limit)
	if err != nil {
		return nil, nil, err
	}
	point := envelope.OutPoint{Hash: envelope.TxID(outpoint.Hash), Index: outpoint.Index}
	var p txcore.SemiPrevious
	if previous.Output.SAssets.IsProofAnchor() {
		slot, e := xwire.ResolveChainSlot(slots, v.Context.Chain)
		if e != nil || previous.MChain != birth.Chain || previous.MIndex != ordinal || birth.Universe != v.Context.Universe {
			return nil, nil, wire.ErrInvalidNativeXAPFrame
		}
		p, err = previous.Credit.Previous(point, birth, ordinal, slot, previous.Output)
	} else {
		p, err = txcore.NativeSemiPrevious(point, birth, ordinal, v.Context.Chain, slots, previous.Output, limit)
	}
	if err != nil {
		return nil, nil, err
	}
	return verifier.VerifyNativeMToF(v, p, frame.BaseBytes(), slots, proof)
}

func verifyNativeCreateSig(raw []byte, ctx wire.NativeXAPContext, id, witness chainhash.Hash, chain uint32,
	previous NativeXAPPrevout, slots map[byte]uint32, limit int) (wire.OutPoint, *wire.NativeXAPFrame, []byte, error) {
	var zero wire.OutPoint
	tx, frame, err := wire.ParseNativeXAPSpendFull(raw, ctx, wire.TxVersion, limit)
	if err != nil || frame.TxID() != id || frame.WitnessID() != witness || !tx.IsNativeXAPFullMove() ||
		len(tx.TxIn[0].Witness[0]) < 64 || tx.TxIn[0].PreviousOutPoint.Hash == id {
		return zero, nil, nil, wire.ErrInvalidNativeXAPFrame
	}
	slot, err := xwire.ResolveChainSlot(slots, chain)
	if err != nil {
		return zero, nil, nil, err
	}
	in := tx.TxIn[0]
	proof := in.Witness[1]
	in.Witness = in.Witness[:1]
	parts, err := nativeToFSigning(tx, ctx, map[wire.OutPoint]NativeXAPPrevout{in.PreviousOutPoint: previous}, limit, slot)
	if err != nil {
		return zero, nil, nil, err
	}
	if err := verifyNativeXAPTaprootInputs(parts); err != nil {
		tier := "T"
		if previous.Output.SAssets.IsNativeC() {
			tier = "C"
		} else if previous.Output.SAssets != nil {
			tier = "M"
		}
		return zero, nil, nil, fmt.Errorf("native %s-to-F signature: %w", tier, err)
	}
	return in.PreviousOutPoint, frame, proof, nil
}

// SignNativeToF binds the actual P2TR payment key to the reviewed Base and adds the proof.
func SignNativeToF(base []byte, ctx wire.NativeXAPContext, id chainhash.Hash, previous map[wire.OutPoint]NativeXAPPrevout,
	hashType SigHashType, key *btcec.PrivateKey, proof []byte, limit int, slot byte) (*wire.NativeXAPFrame, error) {
	tx, frame, err := wire.ParseNativeXAPSpendBase(base, ctx, wire.TxVersion, limit)
	if err != nil || frame.TxID() != id || hashType != SigHashDefault && hashType != SigHashAll || len(proof) != 128 {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	parts, err := nativeToFSigning(tx, ctx, previous, limit, slot)
	if err != nil {
		return nil, err
	}
	sig, err := signNativeXAPTaprootInput(parts, 0, hashType, key, nil)
	if err != nil {
		return nil, err
	}
	tx.TxIn[0].Witness = wire.TxWitness{sig, proof}
	return wire.EncodeNativeXAPSpendFull(tx, ctx, wire.TxVersion, limit)
}
