//go:build rpctest || xapnative

package txscript

import (
	"bytes"
	"fmt"
	xwire "github.com/sat20-labs/xaplib/wire"

	"github.com/sat20-labs/satoshinet/btcec/schnorr"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
)

// CheckDevNativeXAPMToTSlottedKeyPathSignatures verifies key-path signatures
// against independently authenticated prevouts and the explicit local slot.
func CheckDevNativeXAPMToTSlottedKeyPathSignatures(raw []byte, expected wire.NativeXAPContext,
	expectedVersion int32, baseID, witnessID chainhash.Hash, registration wire.OutPoint,
	previous map[wire.OutPoint]*wire.TxOut, maxBytes int, expectedSpendChainSlot byte) error {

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
	if base.TxID() != baseID {
		return wire.ErrInvalidNativeXAPFrame
	}
	registry, err := devNativeMToTPrevouts(tx, registration, previous, maxBytes, expectedSpendChainSlot)
	if err != nil {
		return err
	}
	return CheckNativeSemiSignatures(full.FullBytes(), expected, expectedVersion,
		baseID, witnessID, registry, maxBytes, expectedSpendChainSlot)
}

// Retain the old test profile's exact registration and basket shape as an
// adapter, not part of the common signature verifier's authorization rule.
func devNativeMToTPrevouts(tx *wire.MsgTx, registration wire.OutPoint, previous map[wire.OutPoint]*wire.TxOut,
	maxBytes int, expectedSpendChainSlot byte) (map[wire.OutPoint]NativeXAPPrevout, error) {

	if tx == nil || registration.Hash == (chainhash.Hash{}) || registration.Index != 0 ||
		len(previous) < 1 || len(previous) > 2 || len(tx.TxIn) != len(previous) ||
		!isDevNativeXAPMToTOutputShape(tx.TxOut) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	if _, _, ok := tx.NativeXAPFields(); !ok {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	registry := make(map[wire.OutPoint]NativeXAPPrevout, len(previous))
	foundM := false
	for i, in := range tx.TxIn {
		if in == nil {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
		ref := in.PreviousOutPoint
		out := previous[ref]
		if out == nil || !IsPayToTaproot(out.PkScript) || out.Value < 0 ||
			out.Value > btcutil.MaxSatoshi || len(out.Assets) != 0 {
			return nil, fmt.Errorf("native M-to-T input %d has no matching P2TR prevout: %w", i, wire.ErrInvalidNativeXAPFrame)
		}
		if ref.Hash == registration.Hash {
			s := out.SAssets
			if ref != registration || foundM || s == nil || s.Mode != wire.PrivacyModeSemi ||
				len(s.Disclosure) > maxBytes || len(s.Recovery) > maxBytes {
				return nil, wire.ErrInvalidNativeXAPFrame
			}
			count, err := wire.ReadVarInt(bytes.NewReader(s.Disclosure), 0)
			if err != nil || count != 2 {
				return nil, wire.ErrInvalidNativeXAPFrame
			}
			if _, err := wire.EncodeDevNativeXAPSemiLocalOutput(out, expectedSpendChainSlot, maxBytes); err != nil {
				return nil, err
			}
			foundM = true
		} else if out.SAssets != nil || out.Value == 0 {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
		registry[ref] = NativeXAPPrevout{Output: out}
	}
	if !foundM {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	return registry, nil
}

// The signer uses exactly the same fixture prevout adapter and ordinary
// native P2TR signature projection as the witnessed Full verifier.
func prepDevNativeMToT(tx *wire.MsgTx, registration wire.OutPoint, previous map[wire.OutPoint]*wire.TxOut,
	stacks []wire.TxWitness, maxBytes int, expectedSpendChainSlot byte) (*nativeXAPTaprootIngredients, error) {

	registry, err := devNativeMToTPrevouts(tx, registration, previous, maxBytes, expectedSpendChainSlot)
	if err != nil {
		return nil, err
	}
	if stacks != nil {
		if len(stacks) != len(tx.TxIn) {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
		for i, in := range tx.TxIn {
			in.Witness = stacks[i]
		}
	}
	ctx, _, _ := tx.NativeXAPFields()
	return prepareNativeXAPTaprootIngredientsWithSemi(tx, tx.Version, ctx, registry, maxBytes, &expectedSpendChainSlot)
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
			(xwire.XAPCode(out.Assets[0].Name) != "gas" && xwire.XAPCode(out.Assets[1].Name) != "gas") {
			return false
		}
		assetOutput = true
	}
	return assetOutput
}
