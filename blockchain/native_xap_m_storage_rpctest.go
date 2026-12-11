//go:build rpctest && (darwin || linux)

package blockchain

import (
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
)

// The binder owns a profile projection. It does not write a scope: the
// first approved raw registration does that under the chain's existing
// scoped writer. The distinct domain cannot repin a legacy M database.
func (m *DevVerifiedRPCTestNativeMManifest) nativeMStorageCodec() (*devBTCNativeMStorage, error) {
	if m == nil {
		return nil, errDevBTCNativeMManifest
	}
	// Keep these method values bound to the very same snapshot as the
	// seal, even if the original caller later replaces its token.
	owned := *m
	slot, ok := owned.SpendChainSlot()
	if !ok {
		return nil, errDevBTCNativeMManifest
	}
	scope := []byte("native-btc-m-slotted-storage/v1:" + owned.instance + owned.btcGenesis)
	scope = append(scope, owned.universe[:]...)
	scope = append(scope, owned.snGenesis[:]...)
	return &devBTCNativeMStorage{
		scope: chainhash.HashH(scope), instance: owned.instance, btcGenesis: owned.btcGenesis, universe: owned.universe,
		snGenesis: owned.snGenesis, spendChainSlot: slot,
		frames: devBTCSemiSlottedFrameCodec(slot),
		encode: owned.serializeStoredNativeM, decodeUTXO: owned.decodeStoredNativeMUTXO, decodeSTXO: owned.decodeStoredNativeMSTXO,
	}, nil
}

// serializeStoredNativeM writes the same record for a live UTXO and an
// undo entry, but pins the output's slot to this verified development
// instance. A future DB caller still must check the matching database scope.
func (m *DevVerifiedRPCTestNativeMManifest) serializeStoredNativeM(out *wire.TxOut, height int32, coinbase bool) ([]byte, error) {
	slot, ok := m.SpendChainSlot()
	if !ok {
		return nil, AssertError("missing verified native M storage manifest")
	}
	if out == nil || out.SAssets == nil || out.SAssets.Mode != wire.PrivacyModeSemi {
		return nil, AssertError("non-M output in exact native M record")
	}
	return encodeStoredNativePrivateForSlot(out, height, coinbase, slot)
}

// decodeStoredNativeMUTXO consumes exactly one stored UTXO value.
func (m *DevVerifiedRPCTestNativeMManifest) decodeStoredNativeMUTXO(serialized []byte) (*wire.TxOut, int32, error) {
	out, height, consumed, err := m.decodeStoredNativeMSTXO(serialized)
	if err != nil {
		return nil, 0, err
	}
	if consumed != len(serialized) {
		return nil, 0, errDeserialize("trailing bytes after native M utxo")
	}
	return out, height, nil
}

// decodeStoredNativeMSTXO consumes one entry from an undo journal. Its
// enclosing decoder owns the remaining bytes and enforces the journal end.
// The already verified manifest, never the row, selects the expected slot.
func (m *DevVerifiedRPCTestNativeMManifest) decodeStoredNativeMSTXO(serialized []byte) (*wire.TxOut, int32, int, error) {
	slot, ok := m.SpendChainSlot()
	if !ok {
		return nil, 0, 0, errDeserialize("missing verified native M storage manifest")
	}
	out, height, n, err := decodeStoredNativePrivateForSlot(serialized, slot)
	if err != nil {
		return nil, 0, 0, err
	}
	if out.SAssets.Mode != wire.PrivacyModeSemi {
		return nil, 0, 0, errDeserialize("non-M output in exact native M record")
	}
	return out, height, n, nil
}
