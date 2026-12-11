package blockchain

import (
	"bytes"
	"io"
	"math"

	"github.com/sat20-labs/satoshinet/btcec/schnorr"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	xwire "github.com/sat20-labs/xaplib/wire"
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

// Check the exact retained M-to-T occurrence when one exists, even in
// the shared private storage scope. Other T outputs are committed by the
// normal verified UTXO transition, not by this historical route marker.
func checkNativeTStorageOrigin(dbTx database.Tx, m *devBTCNativeMContext, id wire.OutPoint, raw []byte) error {
	if !nativeXAPAllowsTStorage(dbTx, m) {
		return dbCheckDevMToTUTXO(dbTx, id, raw)
	}
	if m.hasDevBTCNativeMStorage() {
		r, err := dbReadDevMToTRecord(dbTx)
		if err != nil {
			return err
		}
		if r != nil && r.spend == id.Hash {
			return dbCheckDevMToTUTXO(dbTx, id, raw)
		}
	}
	return nil
}

func validStoredNativeTKey(id wire.OutPoint) bool {
	return id.Index == 0 && id.Hash != (chainhash.Hash{})
}

// The narrow historical registration/fixture check still requires an
// actual R:0 or the recorded single N:0. General T storage below uses
// the same v3 record and canonical public TxOut, without this geometry.
func serializeStoredNativeT(out *wire.TxOut, height int32, coinbase bool) ([]byte, error) {
	if out == nil || out.Value != 0 {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	return serializeStoredNativeTOutput(out, height, coinbase)
}

func decodeStoredNativeT(serialized []byte) (*wire.TxOut, int32, error) {
	out, height, err := decodeStoredNativeTOutput(serialized)
	if err != nil {
		return nil, 0, err
	}
	if out.Value != 0 {
		return nil, 0, errDeserialize("nonzero sats in native T registration output")
	}
	return out, height, nil
}

// A native output is a physical UTXO of a verified native transaction.
// T/M/F use the same actual vout bound. Exact registration fixture shapes
// are checked by their own admission paths, not by the UTXO key codec.
func validNativeOutputKey(id wire.OutPoint) bool {
	return id.Hash != (chainhash.Hash{}) && uint64(id.Index) < uint64(xwire.MaxTxOutputs)
}

func validNativeTStoredOutput(out *wire.TxOut) bool {
	if out == nil || out.SAssets != nil || len(out.Assets) == 0 ||
		!txscript.IsPayToTaproot(out.PkScript) {
		return false
	}
	if _, ok := addNativeXAPSatValue(0, out.Value); !ok {
		return false
	}
	_, err := schnorr.ParsePubKey(out.PkScript[2:])
	return err == nil
}

func isStoredNativeTRecord(raw []byte) bool {
	n := len(storedNativeMPrefix)
	return len(raw) > n && bytes.HasPrefix(raw, []byte(storedNativeMPrefix)) && raw[n] == storedNativeTVersion
}

// serializeStoredNativeTOutput shares the exact v3 encoding with the
// existing zero-sat inbound record. No separate per-route output body,
// duplicate identifier or precision cache is needed.
func serializeStoredNativeTOutput(out *wire.TxOut, height int32, coinbase bool) ([]byte, error) {
	if height <= 0 || coinbase || !validNativeTStoredOutput(out) {
		return nil, AssertError("invalid native T UTXO")
	}
	var b bytes.Buffer
	b.WriteString(storedNativeMPrefix)
	b.WriteByte(storedNativeTVersion)
	if err := wire.WriteVarInt(&b, 0, uint64(height)); err != nil {
		return nil, err
	}
	if err := xwire.WriteNativeXAPTransparentOutput(&b, out, wire.MaxBlockPayload-b.Len(), make([]byte, 8)); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// The native public output is already length-framed. Return the exact
// consumed prefix for reverse-vin spend journals; UTXO reads additionally
// require that no bytes remain.
func decodeStoredNativeTOutputPrefix(raw []byte) (*wire.TxOut, int32, int, error) {
	if !isStoredNativeTRecord(raw) {
		return nil, 0, 0, errDeserialize("invalid native T record header")
	}
	r := bytes.NewReader(raw[len(storedNativeMPrefix)+1:])
	h, err := wire.ReadVarInt(r, 0)
	if err != nil || h == 0 || h > math.MaxInt32 {
		return nil, 0, 0, errDeserialize("invalid native T output birth")
	}
	off := len(raw) - r.Len()
	limit := &io.LimitedReader{R: r, N: int64(min(r.Len(), wire.MaxBlockPayload-off))}
	start := limit.N
	out, err := xwire.ReadNativeXAPTransparentOutput(limit, make([]byte, 8))
	if err != nil || !validNativeTStoredOutput(out) {
		return nil, 0, 0, errDeserialize("invalid native T public output")
	}
	n := off + int(start-limit.N)
	canonical, err := serializeStoredNativeTOutput(out, int32(h), false)
	if err != nil || !bytes.Equal(canonical, raw[:n]) {
		return nil, 0, 0, errDeserialize("noncanonical native T output")
	}
	return out, int32(h), n, nil
}

func decodeStoredNativeTOutput(raw []byte) (*wire.TxOut, int32, error) {
	out, h, n, err := decodeStoredNativeTOutputPrefix(raw)
	if err != nil {
		return nil, 0, err
	}
	if n != len(raw) {
		return nil, 0, errDeserialize("trailing bytes after native T UTXO")
	}
	return out, h, nil
}

// Both the ordinary T journal and the existing exact-route commit wrappers
// use the same reverse-vin record sequence. Scope/commit authentication
// remains the responsibility of the database callers.
func serializeNativeTSpendJournal(stxos []SpentTxOut) ([]byte, error) {
	return serializeSpendJournalEntryWithNativeOutputs(stxos,
		func(*wire.TxOut, int32, bool) ([]byte, error) {
			return nil, AssertError("private output in native T spend journal")
		}, true)
}

func deserializeNativeTSpendJournal(raw []byte, txns []*wire.MsgTx) ([]SpentTxOut, error) {
	rows, err := deserializeSpendJournalEntryWithNativeOutputs(raw, txns, true,
		func([]byte) (*wire.TxOut, int32, int, error) {
			return nil, 0, 0, errDeserialize("private output in native T spend journal")
		}, true)
	if err != nil {
		return nil, err
	}
	// Existing legacy rows have a canonical complete-assets representation.
	// Re-encode the full vector, including all native flags, before returning.
	exact, err := serializeNativeTSpendJournal(rows)
	if err != nil || !bytes.Equal(exact, raw) {
		return nil, errDeserialize("noncanonical native T spend journal")
	}
	return rows, nil
}
