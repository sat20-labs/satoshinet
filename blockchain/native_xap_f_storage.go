package blockchain

import (
	"bytes"
	"fmt"
	"math"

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

	if f != nil {
		return wire.ParseNativeXAPBTCFullLocalBase(raw, target, version, f.spendChainSlot, maxBytes)
	}
	return wire.ParseNativeXAPBTCFullBase(raw, target, version, maxBytes)
}

func encodeDevNativeFOutput(out *wire.TxOut, f *devBTCNativeFVerifiedManifest, maxBytes int) ([]byte, error) {
	if f != nil {
		return wire.EncodeNativeXAPFullLocalOutput(out, f.spendChainSlot, maxBytes)
	}
	return wire.EncodeNativeXAPBTCFullOutput(out, maxBytes)
}

func (m *devBTCNativeMContext) requireDevBTCNativeFManifestStorage(dbTx database.Tx) error {
	if dbTx == nil || m == nil || m.fManifest == nil || m.mode != wire.PrivacyModeFull {
		return devBTCNativeMCorruption("manifest-bound native F UTXO has no matching pinned profile")
	}
	return m.requireDevBTCNativeRawScope(dbTx)
}

func validStoredNativeFKey(outpoint wire.OutPoint) bool {
	return outpoint.Index == 0 && outpoint.Hash != zeroHash
}

func serializeStoredNativeF(out *wire.TxOut, height int32, coinbase bool) ([]byte, error) {
	return serializeStoredNativeFForManifest(out, height, coinbase, nil)
}

func serializeStoredNativeFForManifest(out *wire.TxOut, height int32, coinbase bool,
	f *devBTCNativeFVerifiedManifest) ([]byte, error) {

	if height <= 0 || coinbase {
		return nil, AssertError("invalid native F output birth")
	}
	payload, err := encodeDevNativeFOutput(out, f, wire.MaxBlockPayload)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.Grow(len(storedNativeMPrefix) + 1 + wire.VarIntSerializeSize(uint64(height)) + len(payload))
	b.WriteString(storedNativeMPrefix)
	b.WriteByte(storedNativeFVersion)
	if err := wire.WriteVarInt(&b, 0, uint64(height)); err != nil {
		return nil, err
	}
	b.Write(payload)
	return b.Bytes(), nil
}

func decodeStoredNativeF(serialized []byte) (*wire.TxOut, int32, error) {
	return decodeStoredNativeFForManifest(serialized, nil)
}

func decodeStoredNativeFForManifest(serialized []byte, f *devBTCNativeFVerifiedManifest) (*wire.TxOut, int32, error) {
	offset := len(storedNativeMPrefix)
	if len(serialized) <= offset || !bytes.HasPrefix(serialized, []byte(storedNativeMPrefix)) ||
		serialized[offset] != storedNativeFVersion {
		return nil, 0, errDeserialize("unknown or truncated native F output storage prefix/version")
	}
	r := bytes.NewReader(serialized[offset+1:])
	h, err := wire.ReadVarInt(r, 0)
	if err != nil || h == 0 || h > math.MaxInt32 {
		return nil, 0, errDeserialize("invalid native F output birth")
	}
	offset = len(serialized) - r.Len()
	if f != nil {
		// The local decoder checks the entire remaining payload.
		out, err := wire.DecodeNativeXAPFullLocalOutput(serialized[offset:], f.spendChainSlot, wire.MaxBlockPayload)
		if err != nil {
			return nil, 0, errDeserialize(fmt.Sprintf("invalid native F output: %v", err))
		}
		return out, int32(h), nil
	}
	out, n, err := wire.DecodeNativeXAPBTCFullOutput(serialized[offset:], wire.MaxBlockPayload)
	if err != nil {
		return nil, 0, errDeserialize(fmt.Sprintf("invalid native F output: %v", err))
	}
	if n != len(serialized)-offset {
		return nil, 0, errDeserialize("trailing bytes after native F output")
	}
	return out, int32(h), nil
}
