//go:build xapnative

package txscript

import (
	"bytes"
	xwire "github.com/sat20-labs/xaplib/wire"

	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/wire"
)

// SignDevNativeTBTC signs only the selected actual R:0 of the isolated
// native transparent Gas D3 draft, with the stock no-script BIP86 tweak.
// Its prevout and registered Gas ID come from the caller's verified cut.
// This does not approve admission or authenticate the destination output.
func SignDevNativeTBTC(base []byte, expected wire.NativeXAPContext,
	registration wire.OutPoint, previous NativeXAPPrevout, hashType SigHashType,
	key *btcec.PrivateKey, maxBytes int) ([]byte, error) {

	maxBytes = min(maxBytes, wire.MaxBlockPayload)
	if registration.Index != 0 || registration.Hash == ([32]byte{}) || previous.Output == nil ||
		previous.Output.Value != 0 || previous.Output.SAssets != nil || len(previous.Output.Assets) != 1 ||
		xwire.XAPCode(previous.Output.Assets[0].Name) != "gas" || len(previous.Assets) != 1 ||
		hashType != SigHashDefault && hashType != SigHashAll {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	tx, _, err := wire.ParseNativeXAPTransparentBase(base, expected, wire.TxVersion, maxBytes)
	if err != nil {
		return nil, err
	}
	_, data, _ := tx.NativeXAPFields()
	if len(tx.TxIn) != 1 || tx.TxIn[0].PreviousOutPoint != registration || tx.LockTime != 0 ||
		len(tx.TxOut) != 1 || tx.TxOut[0].Value != 0 || tx.TxOut[0].SAssets != nil ||
		len(tx.TxOut[0].Assets) != 1 || xwire.XAPCode(tx.TxOut[0].Assets[0].Name) != "gas" ||
		!IsUnspendable(tx.TxOut[0].PkScript) || !bytes.Equal(data, []byte{0, 0, 0}) ||
		!tx.TxOut[0].Assets.Equal(previous.Output.Assets) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	parts, err := prepareNativeXAPTaprootIngredients(tx, wire.TxVersion, expected,
		map[wire.OutPoint]NativeXAPPrevout{registration: previous}, maxBytes)
	if err != nil {
		return nil, err
	}
	return signNativeXAPTaprootInput(parts, 0, hashType, key, nil)
}

// SignDevNativeTExactBaseInput is a signing primitive for a prevalidated,
// single-input transparent draft. The caller must validate the intent's
// route and assets and authenticate the actual registration prevout. This
// compares the request to the independently constructed unsigned intent and
// signs only those bytes; it does not validate D3 or admit the transaction.
func SignDevNativeTExactBaseInput(base []byte, intent *wire.NativeXAPFrame, expected wire.NativeXAPContext,
	registration wire.OutPoint, previous NativeXAPPrevout, hashType SigHashType,
	key *btcec.PrivateKey, maxBytes int) ([]byte, error) {

	maxBytes = min(maxBytes, wire.MaxBlockPayload)
	if intent == nil || len(base) > maxBytes || registration.Index != 0 || registration.Hash == ([32]byte{}) ||
		hashType != SigHashDefault && hashType != SigHashAll || len(intent.WitnessBytes()) != 0 {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	want := intent.BaseBytes()
	if !bytes.Equal(base, want) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	tx, _, err := wire.ParseNativeXAPTransparentBase(want, expected, wire.TxVersion, maxBytes)
	if err != nil {
		return nil, err
	}
	if len(tx.TxIn) != 1 || tx.TxIn[0].PreviousOutPoint != registration {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	parts, err := prepareNativeXAPTaprootIngredients(tx, wire.TxVersion, expected,
		map[wire.OutPoint]NativeXAPPrevout{registration: previous}, maxBytes)
	if err != nil {
		return nil, err
	}
	return signNativeXAPTaprootInput(parts, 0, hashType, key, nil)
}
