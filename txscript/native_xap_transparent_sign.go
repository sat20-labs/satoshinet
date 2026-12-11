package txscript

import (
	"bytes"
	"fmt"

	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
)

// SignNativeXAPTransparentBase signs a reviewed, complete native transparent
// Base using the selected account's existing BIP86 payment key. All inputs
// must belong to that key. The caller supplies authenticated prevouts and
// deployment facts and approves the exact Base ID, including fees and routes.
// This is local authorization, not a consensus admission or source proof.
func SignNativeXAPTransparentBase(base []byte, expected wire.NativeXAPContext,
	expectedVersion int32, approvedID chainhash.Hash, previous map[wire.OutPoint]NativeXAPPrevout,
	hashType SigHashType, key *btcec.PrivateKey, maxBytes int) (*wire.NativeXAPFrame, error) {

	maxBytes = min(maxBytes, wire.MaxBlockPayload)
	if approvedID == (chainhash.Hash{}) || maxBytes <= 0 || len(base) > maxBytes ||
		(hashType != SigHashDefault && hashType != SigHashAll) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	tx, frame, err := wire.ParseNativeXAPTransparentBase(base, expected, expectedVersion, maxBytes)
	if err != nil {
		return nil, err
	}
	if frame.TxID() != approvedID || !bytes.Equal(frame.BaseBytes(), base) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	parts, err := prepareNativeXAPTaprootIngredients(tx, expectedVersion, expected, previous, maxBytes)
	if err != nil {
		return nil, err
	}
	for i, in := range tx.TxIn {
		if len(in.Witness) != 0 {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
		sig, err := signNativeXAPTaprootInput(parts, i, hashType, key, nil)
		if err != nil {
			return nil, fmt.Errorf("native XAP input %d: %w", i, err)
		}
		in.Witness = wire.TxWitness{sig}
	}
	full, err := wire.EncodeNativeXAPTransparentFull(tx, expected, expectedVersion, maxBytes)
	if err != nil {
		return nil, err
	}
	if full.TxID() != approvedID || full.WitnessID() == approvedID ||
		!bytes.Equal(full.BaseBytes(), base) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	if err := CheckNativeXAPTransparentKeyPathSignatures(full.FullBytes(), expected,
		expectedVersion, approvedID, full.WitnessID(), previous, maxBytes); err != nil {
		return nil, err
	}
	return full, nil
}
