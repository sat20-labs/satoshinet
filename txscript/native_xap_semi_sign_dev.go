//go:build xapnative

package txscript

import (
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/wire"
)

// SignDevNativeMToTInput returns the stock BIP86 key-path stack element for
// one approved native M-to-T input. The caller supplies the exact Base and
// complete prevouts authenticated at the same parent, including the actual
// R:0. This signs neither any other input nor any additional XAP authorization.
// It does not authenticate the view, determine fees, prove assets, or admit
// a transaction. No caller-provided data is mutated.
func SignDevNativeMToTInput(base []byte, expected wire.NativeXAPContext, version int32,
	registration wire.OutPoint, previous map[wire.OutPoint]*wire.TxOut, vin int, hashType SigHashType,
	key *btcec.PrivateKey, maxBytes int) ([]byte, error) {

	return signDevNativeMToTInput(base, expected, version, registration, previous, vin, hashType, key, maxBytes, nil)
}

// SignDevNativeMToTSlottedInput uses the legacy signer's digest rules.
// The caller must supply the actual authenticated R:0 and the slot from
// that same verified instance, not from the prevout bytes. Zero is a real
// slot. The shape check does not authenticate the prevout or admit h35.
func SignDevNativeMToTSlottedInput(base []byte, expected wire.NativeXAPContext, version int32,
	registration wire.OutPoint, previous map[wire.OutPoint]*wire.TxOut, vin int, hashType SigHashType,
	key *btcec.PrivateKey, maxBytes int, expectedSpendChainSlot byte) ([]byte, error) {

	return signDevNativeMToTInput(base, expected, version, registration, previous, vin, hashType, key, maxBytes, &expectedSpendChainSlot)
}

func signDevNativeMToTInput(base []byte, expected wire.NativeXAPContext, version int32,
	registration wire.OutPoint, previous map[wire.OutPoint]*wire.TxOut, vin int, hashType SigHashType,
	key *btcec.PrivateKey, maxBytes int, expectedSpendChainSlot *byte) ([]byte, error) {

	maxBytes = min(maxBytes, wire.MaxBlockPayload)
	if version != wire.TxVersion || maxBytes <= 0 || hashType != SigHashDefault && hashType != SigHashAll {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	tx, _, err := wire.ParseNativeXAPTransparentBase(base, expected, version, maxBytes)
	if err != nil {
		return nil, err
	}
	parts, err := prepDevNativeMToT(tx, registration, previous, nil, maxBytes, expectedSpendChainSlot)
	if err != nil {
		return nil, err
	}
	return signNativeXAPTaprootInput(parts, vin, hashType, key, nil)
}
