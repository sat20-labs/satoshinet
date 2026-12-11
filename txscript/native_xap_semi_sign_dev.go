//go:build xapnative

package txscript

import (
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/wire"
)

// SignDevNativeMToTSlottedInput signs one BIP86 key-path input using the
// independently authenticated prevout snapshot and local chain slot.
// Zero is a valid slot, not a request for an implicit encoding.
func SignDevNativeMToTSlottedInput(base []byte, expected wire.NativeXAPContext, version int32,
	registration wire.OutPoint, previous map[wire.OutPoint]*wire.TxOut, vin int, hashType SigHashType,
	key *btcec.PrivateKey, maxBytes int, expectedSpendChainSlot byte) ([]byte, error) {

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
