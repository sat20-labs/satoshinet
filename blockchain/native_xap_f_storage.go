package blockchain

import (
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/wire"
)

// Reuse the reserved header and poisoned legacy prefix, not the M value
// format. Its existing v1 decoder rejects this distinct F value version.
const storedNativeFVersion = 2

// A verified manifest selects the local lock grammar. Neither an FE nor an
// output row can supply the expected slot or opt into the other grammar.
func parseDevBTCNativeFBase(raw []byte, target wire.NativeXAPContext, version int32,
	f *devBTCNativeFVerifiedManifest, maxBytes int) (wire.NativeXAPBTCFullAnchor, *wire.NativeXAPFrame, error) {

	if f == nil {
		return wire.NativeXAPBTCFullAnchor{}, nil, errDevBTCNativeMUnavailable
	}
	return wire.ParseNativeXAPBTCFullLocalBase(raw, target, version, f.spendChainSlot, maxBytes)
}

func encodeDevNativeFOutput(out *wire.TxOut, f *devBTCNativeFVerifiedManifest, maxBytes int) ([]byte, error) {
	if f == nil {
		return nil, AssertError("native F output requires its verified slot profile")
	}
	return wire.EncodeNativeXAPFullLocalOutput(out, f.spendChainSlot, maxBytes)
}

func (m *devBTCNativeMContext) requireNativePrivateStorage(dbTx database.Tx) error {
	if dbTx == nil || m == nil || m.fManifest == nil || m.mode != wire.PrivacyModeFull && !m.indexedETHInbound() {
		return devBTCNativeMCorruption("native private UTXO has no matching pinned profile")
	}
	return m.requireDevBTCNativeRawScope(dbTx)
}

func serializeStoredNativeFForManifest(out *wire.TxOut, height int32, coinbase bool,
	f *devBTCNativeFVerifiedManifest) ([]byte, error) {

	if f == nil || out == nil || out.SAssets == nil || out.SAssets.Mode != wire.PrivacyModeFull {
		return nil, AssertError("native F output requires its verified slot profile and F body")
	}
	return encodeStoredNativePrivateForSlot(out, height, coinbase, f.spendChainSlot)
}

// The common TxOut codec is length-framed. Read one exact row for a
// reverse-vin journal; the UTXO decoder additionally rejects any suffix.
func decodeStoredNativeFForManifest(serialized []byte, f *devBTCNativeFVerifiedManifest) (*wire.TxOut, int32, error) {
	out, height, n, err := decodeStoredNativeFPrefix(serialized, f)
	if err != nil {
		return nil, 0, err
	}
	if n != len(serialized) {
		return nil, 0, errDeserialize("trailing bytes after native F UTXO")
	}
	return out, height, nil
}

func decodeStoredNativeFPrefix(serialized []byte, f *devBTCNativeFVerifiedManifest) (*wire.TxOut, int32, int, error) {
	if f == nil {
		return nil, 0, 0, errDeserialize("native F output requires its verified slot profile")
	}
	out, height, n, err := decodeStoredNativePrivateForSlot(serialized, f.spendChainSlot)
	if err != nil {
		return nil, 0, 0, err
	}
	if out.SAssets.Mode != wire.PrivacyModeFull {
		return nil, 0, 0, errDeserialize("non-F output in exact native F record")
	}
	return out, height, n, nil
}

func (m *devBTCNativeMContext) encodeStoredNativeFInDB(dbTx database.Tx, out *wire.TxOut, height int32, coinbase bool) ([]byte, error) {
	if err := m.requireNativePrivateStorage(dbTx); err != nil {
		return nil, err
	}
	return serializeStoredNativeFForManifest(out, height, coinbase, m.fManifest)
}
