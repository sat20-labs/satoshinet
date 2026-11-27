//go:build rpctest || xapnative

package txscript

import (
	"bytes"
	"crypto/sha256"
	"fmt"

	"github.com/sat20-labs/satoshinet/btcec/schnorr"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
)

// CheckDevNativeXAPMToTKeyPathSignatures checks the original stacks of one
// exact native M-to-T Full against a complete, independently authenticated
// prevout snapshot. The caller pins the version, context, both transaction
// IDs and actual registration R:0, and keeps the snapshot immutable during
// the read. This isolated regtest leaf does not authenticate those facts,
// verify the proof, determine the fees or maturity, or authorize admission.
func CheckDevNativeXAPMToTKeyPathSignatures(raw []byte, expected wire.NativeXAPContext,
	expectedVersion int32, baseID, witnessID chainhash.Hash, registration wire.OutPoint,
	previous map[wire.OutPoint]*wire.TxOut, maxBytes int) error {

	return checkDevNativeXAPMToTKeyPathSignatures(raw, expected, expectedVersion, baseID, witnessID,
		registration, previous, maxBytes, nil)
}

// CheckDevNativeXAPMToTSlottedKeyPathSignatures uses the same key-path
// verification with an explicit predecessor grammar. The caller must
// authenticate the expected slot independently of the prevout bytes and
// authenticate the exact R:0 as in the legacy entry. Zero is a real slot.
func CheckDevNativeXAPMToTSlottedKeyPathSignatures(raw []byte, expected wire.NativeXAPContext,
	expectedVersion int32, baseID, witnessID chainhash.Hash, registration wire.OutPoint,
	previous map[wire.OutPoint]*wire.TxOut, maxBytes int, expectedSpendChainSlot byte) error {

	return checkDevNativeXAPMToTKeyPathSignatures(raw, expected, expectedVersion, baseID, witnessID,
		registration, previous, maxBytes, &expectedSpendChainSlot)
}

func checkDevNativeXAPMToTKeyPathSignatures(raw []byte, expected wire.NativeXAPContext,
	expectedVersion int32, baseID, witnessID chainhash.Hash, registration wire.OutPoint,
	previous map[wire.OutPoint]*wire.TxOut, maxBytes int, expectedSpendChainSlot *byte) error {

	maxBytes = min(maxBytes, wire.MaxBlockPayload)
	var zero chainhash.Hash
	if maxBytes <= 0 || expectedVersion < 1 || baseID == zero || witnessID == zero {
		return wire.ErrInvalidNativeXAPFrame
	}
	full, err := wire.ParseNativeXAPSemiSpendFull(raw, expected, expectedVersion, maxBytes)
	if err != nil {
		return err
	}
	if full.TxID() != baseID || full.WitnessID() != witnessID {
		return wire.ErrInvalidNativeXAPFrame
	}
	// The only Base and signatures used below come from this same owned
	// Full. The internal unsigned projection is never returned or admitted.
	tx, base, err := wire.ParseNativeXAPTransparentBase(full.BaseBytes(), expected, expectedVersion, maxBytes)
	if err != nil {
		return err
	}
	stacks := full.InputWitnesses()
	if base.TxID() != baseID || len(stacks) != len(tx.TxIn) {
		return wire.ErrInvalidNativeXAPFrame
	}
	parts, err := prepDevNativeMToT(tx, registration, previous, stacks, maxBytes, expectedSpendChainSlot)
	if err != nil {
		return err
	}
	return verifyNativeXAPTaprootInputs(parts)
}

// Share the exact M prevout projection between the checker of a witnessed
// Full and the signer of an unsigned Base. Only the latter supplies nil
// stacks; shape and prevout checks are otherwise identical.
func prepDevNativeMToT(tx *wire.MsgTx, registration wire.OutPoint, previous map[wire.OutPoint]*wire.TxOut,
	stacks []wire.TxWitness, maxBytes int, expectedSpendChainSlot *byte) (*nativeXAPTaprootIngredients, error) {

	if registration.Hash == (chainhash.Hash{}) || registration.Index != 0 || len(previous) < 1 || len(previous) > 2 ||
		len(tx.TxIn) != len(previous) || stacks != nil && len(stacks) != len(tx.TxIn) ||
		!isDevNativeXAPMToTOutputShape(tx.TxOut) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	var context, data, amounts bytes.Buffer
	if err := tx.WriteNativeXAPContext(&context); err != nil {
		return nil, err
	}
	if err := tx.WriteNativeXAPTxData(&data, maxBytes-context.Len()); err != nil {
		return nil, err
	}
	outputs := sha256.New()
	if err := tx.WriteNativeXAPOutputs(outputs, maxBytes-context.Len()-data.Len()); err != nil {
		return nil, err
	}

	inputs := make([]nativeXAPTaprootInput, len(tx.TxIn))
	scripts := make(map[wire.OutPoint]*wire.TxOut, len(tx.TxIn))
	foundM := false
	for i, in := range tx.TxIn {
		ref := in.PreviousOutPoint
		out := previous[ref]
		if out == nil || !IsPayToTaproot(out.PkScript) || out.Value < 0 ||
			out.Value > btcutil.MaxSatoshi || len(out.Assets) != 0 {
			return nil, fmt.Errorf("native M-to-T input %d has no matching P2TR prevout: %w", i, wire.ErrInvalidNativeXAPFrame)
		}
		input := nativeXAPTaprootInput{prevout: ref, pkScript: bytes.Clone(out.PkScript), value: out.Value}
		if stacks != nil {
			sig, err := nativeXAPKeyPathSignature(stacks[i])
			if err != nil {
				return nil, err
			}
			input.signature = sig
		}
		if ref.Hash == registration.Hash {
			s := out.SAssets
			if ref != registration || foundM || s == nil || s.Mode != wire.PrivacyModeSemi ||
				len(s.Disclosure) > maxBytes || len(s.Recovery) > maxBytes {
				return nil, wire.ErrInvalidNativeXAPFrame
			}
			typed := s.Clone()
			// This detached leaf covers the one M2-to-T2 layout only.
			count, err := wire.ReadVarInt(bytes.NewReader(typed.Disclosure), 0)
			if err != nil || count != 2 {
				return nil, wire.ErrInvalidNativeXAPFrame
			}
			pinned := &wire.TxOut{
				Value: input.value, PkScript: input.pkScript, SAssets: typed,
			}
			// Check only the exact R:0 shape. These bytes are not added
			// to the signing hash, and a bad explicit slot is never
			// passed through the legacy encoder.
			if expectedSpendChainSlot == nil {
				_, err = wire.EncodeNativeXAPBTCInboundMOutput(pinned, maxBytes)
			} else {
				_, err = wire.EncodeDevNativeXAPSemiLocalOutput(pinned, *expectedSpendChainSlot, maxBytes)
			}
			if err != nil {
				return nil, err
			}
			foundM = true
		} else if out.SAssets != nil || input.value == 0 {
			return nil, wire.ErrInvalidNativeXAPFrame // only ordinary sats funding
		}
		// Both alternatives have no public TxAssets. The signed R:0
		// already binds the canonical M output; do not repeat its SAssets.
		writeTaprootInputAmount(&amounts, input.value, 0)
		inputs[i] = input
		scripts[ref] = &wire.TxOut{PkScript: input.pkScript}
	}
	if !foundM {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	parts := &nativeXAPTaprootIngredients{
		version: tx.Version, lockTime: tx.LockTime, prevouts: calcHashPrevOuts(tx),
		sequences: calcHashSequence(tx), pkScripts: calcHashInputScripts(tx, NewMultiPrevOutFetcher(scripts)),
		amounts: chainhash.HashH(amounts.Bytes()), inputs: inputs, context: context.Bytes(), txData: data.Bytes(),
	}
	copy(parts.outputs[:], outputs.Sum(nil))
	return parts, nil
}

// The Base codec already checks the canonical T basket, including amounts,
// ticker ordering and BindingSat. This chooses only the isolated P2TR shape;
// deployment precision, balance and exact XAP Fee belong to the proof layer.
func isDevNativeXAPMToTOutputShape(outputs []*wire.TxOut) bool {
	if len(outputs) < 1 || len(outputs) > 2 {
		return false
	}
	assetOutput := false
	for _, out := range outputs {
		if out == nil || out.SAssets != nil || out.Value < 0 || out.Value > btcutil.MaxSatoshi ||
			!IsPayToTaproot(out.PkScript) {
			return false
		}
		if _, err := schnorr.ParsePubKey(out.PkScript[2:]); err != nil {
			return false
		}
		if len(out.Assets) == 0 && out.Value > 0 {
			continue // possible plain change; no fee or balance verdict
		}
		if assetOutput || len(out.Assets) != 2 ||
			(out.Assets[0].Name.Ticker != "gas" && out.Assets[1].Name.Ticker != "gas") {
			return false
		}
		assetOutput = true
	}
	return assetOutput
}
