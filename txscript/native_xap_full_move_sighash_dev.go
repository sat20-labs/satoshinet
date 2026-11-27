//go:build xapnative

package txscript

import (
	"bytes"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
)

// CalcDevNativeXAPFullMoveSignatureHash projects the existing native DEFAULT
// digest for the sole F input of a detached F-to-F Base. The caller must
// independently authenticate previous as expectedPrevious and pin the slot
// in the same view. It neither produces nor verifies a signature or proof,
// authorizes a spend, nor establishes validity. The caller must not mutate
// the draft or previous output during the call.
func CalcDevNativeXAPFullMoveSignatureHash(base []byte, expected wire.NativeXAPContext,
	expectedPrevious wire.OutPoint, expectedSpendChainSlot byte, previous *wire.TxOut,
	inputIndex int, hashType SigHashType, maxBytes int) ([]byte, error) {

	if inputIndex != 0 {
		return nil, scriptError(ErrInvalidIndex, "detached native F move requires input index zero")
	}
	if hashType != SigHashDefault {
		return nil, scriptError(ErrInvalidSigHashType, "detached native F move requires DEFAULT")
	}
	if previous == nil || previous.SAssets == nil {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	switch previous.SAssets.Mode {
	case wire.PrivacyModeFull:
		return calcDevNativeXAPFullMoveDefault(base, expected, expectedPrevious, expectedSpendChainSlot,
			previous, inputIndex, maxBytes)
	default:
		return nil, wire.ErrInvalidNativeXAPFrame
	}
}

func calcDevNativeXAPFullMoveDefault(base []byte, expected wire.NativeXAPContext,
	expectedPrevious wire.OutPoint, expectedSpendChainSlot byte, previous *wire.TxOut,
	inputIndex int, maxBytes int) ([]byte, error) {

	parsed, err := wire.ParseDevNativeXAPFullMoveDigestParts(base, expected, expectedPrevious,
		expectedSpendChainSlot, maxBytes)
	if err != nil {
		return nil, err
	}
	// Check the real F previous output with the existing typed codec:
	// zero sats, no TxAssets or duplicate commitment, exact lock/C and slot.
	if _, err := wire.EncodeNativeXAPFullLocalOutput(previous, expectedSpendChainSlot, wire.MaxBlockPayload); err != nil {
		return nil, err
	}
	prior := *previous
	prior.PkScript = bytes.Clone(prior.PkScript)
	input := nativeXAPTaprootInput{prevout: parsed.Input.PreviousOutPoint, pkScript: prior.PkScript, value: prior.Value}
	inputs := []nativeXAPTaprootInput{input}
	fetch := NewMultiPrevOutFetcher(map[wire.OutPoint]*wire.TxOut{input.prevout: &prior})

	// These existing midstate helpers read only that decoded vin and its
	// actual typed prior. No stock transaction projection or signer is used.
	vin := &wire.MsgTx{TxIn: []*wire.TxIn{&parsed.Input}}
	parts := &nativeXAPTaprootIngredients{
		version:   parsed.Version,
		lockTime:  parsed.LockTime,
		prevouts:  calcHashPrevOuts(vin),
		sequences: calcHashSequence(vin),
		pkScripts: calcHashInputScripts(vin, fetch),
		outputs:   chainhash.HashH(parsed.OutputVector),
		amounts:   hashNativeXAPInputAmounts(inputs),
		inputs:    inputs,
		context:   parsed.Context,
		txData:    parsed.FramedTxData,
	}
	return calcNativeXAPTaprootSignatureHash(parts, SigHashDefault, inputIndex)
}
