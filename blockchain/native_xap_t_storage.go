package blockchain

import (
	"bytes"
	"fmt"
	"math"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/wire"
)

// This is a local UTXO version, not a wire output tag or a journal version.
const (
	storedNativeTVersion    = 3
	devBTCNativeTProfileTag = 2
)

// The full profile is checked when opening the chain. This only selects the
// local UTXO value format from an already pinned scope; it confers no admission.
func dbDevBTCNativeTStorage(dbTx database.Tx) bool {
	if dbTx == nil {
		return false
	}
	bucket := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
	if bucket == nil {
		return false
	}
	scope := bucket.Get(devBTCNativeMScopeKey)
	return len(scope) == 1+chainhash.HashSize && scope[0] == devBTCNativeTProfileTag &&
		([chainhash.HashSize]byte)(scope[1:]) != ([chainhash.HashSize]byte{})
}

func dbDevMToTStorage(dbTx database.Tx, serialized []byte) bool {
	if !bytes.HasPrefix(serialized, []byte(storedNativeMPrefix)) || len(serialized) <= len(storedNativeMPrefix) ||
		serialized[len(storedNativeMPrefix)] != storedNativeTVersion {
		return false
	}
	r, err := dbReadDevMToTRecord(dbTx)
	return err == nil && r != nil
}

func validStoredNativeTKey(id wire.OutPoint) bool {
	return id.Index == 0 && id.Hash != (chainhash.Hash{})
}

// The old reserved/poisoned header rules out an ordinary UTXO projection.
// Keep this version out of the spend journal until a native T spend exists.
func serializeStoredNativeT(out *wire.TxOut, height int32, coinbase bool) ([]byte, error) {
	if height <= 0 || coinbase {
		return nil, AssertError("invalid native T output birth")
	}
	payload, err := wire.EncodeNativeXAPBTCInboundTOutput(out, wire.MaxBlockPayload)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.Grow(len(storedNativeMPrefix) + 1 + wire.VarIntSerializeSize(uint64(height)) + len(payload))
	b.WriteString(storedNativeMPrefix)
	b.WriteByte(storedNativeTVersion)
	if err := wire.WriteVarInt(&b, 0, uint64(height)); err != nil {
		return nil, err
	}
	b.Write(payload)
	return b.Bytes(), nil
}

func decodeStoredNativeT(serialized []byte) (*wire.TxOut, int32, error) {
	offset := len(storedNativeMPrefix)
	if len(serialized) <= offset || !bytes.HasPrefix(serialized, []byte(storedNativeMPrefix)) ||
		serialized[offset] != storedNativeTVersion {
		return nil, 0, errDeserialize("unknown or truncated native T output storage prefix/version")
	}
	r := bytes.NewReader(serialized[offset+1:])
	h, err := wire.ReadVarInt(r, 0)
	if err != nil || h == 0 || h > math.MaxInt32 {
		return nil, 0, errDeserialize("invalid native T output birth")
	}
	offset = len(serialized) - r.Len()
	out, n, err := wire.DecodeNativeXAPBTCInboundTOutput(serialized[offset:], wire.MaxBlockPayload)
	if err != nil {
		return nil, 0, errDeserialize(fmt.Sprintf("invalid native T output: %v", err))
	}
	if n != len(serialized)-offset {
		return nil, 0, errDeserialize("trailing bytes after native T output")
	}
	return out, int32(h), nil
}
