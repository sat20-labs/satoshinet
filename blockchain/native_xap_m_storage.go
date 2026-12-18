package blockchain

import (
	"bytes"
	"fmt"
	"io"
	"math"

	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/wire"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// Only the verified manifest binder can construct a private-output codec.
// A nil facet supplies no private-output storage authority.
type devBTCNativeMStorage struct {
	scope                chainhash.Hash
	instance, btcGenesis string
	universe             [32]byte
	snGenesis            chainhash.Hash
	spendChainSlot       byte
	frames               devBTCSemiFrameCodec
	encode               func(*wire.TxOut, int32, bool) ([]byte, error)
	decodeUTXO           func([]byte) (*wire.TxOut, int32, error)
	decodeSTXO           func([]byte) (*wire.TxOut, int32, int, error)
}

func (s *devBTCNativeMStorage) matchesConfig(cfg *DevBTCNativeMConfig) bool {
	return s != nil && cfg != nil && cfg.ArrivalMode == DevBTCNativeArrivalM && cfg.fManifest == nil &&
		cfg.EthereumGenesis == "" && cfg.EthereumSourceGenesis == "" &&
		cfg.Instance == s.instance && cfg.BitcoinGenesis == s.btcGenesis && cfg.Universe == s.universe &&
		cfg.TxVersion == wire.TxVersion && cfg.FirstHeight == devBTCNativeStockPOSV2Height
}

func (s *devBTCNativeMStorage) matchesStockChain(params *chaincfg.Params) bool {
	stock := chaincfg.RegressionNetParams
	return s != nil && params != nil && params.Name == stock.Name && params.Net == wire.RegNet &&
		params.POSV2Height == devBTCNativeStockPOSV2Height &&
		stock.GenesisHash != nil && params.GenesisHash != nil && params.GenesisBlock != nil &&
		s.snGenesis == *stock.GenesisHash && *params.GenesisHash == s.snGenesis &&
		params.GenesisBlock.BlockHash() == s.snGenesis
}

// PreflightDevBTCNativeMIndexer checks the verified explicit-slot profile
// before the node starts its internal asset indexer. No other profile opens
// a database snapshot here. The chain rechecks the same scope at startup.
func (cfg *DevBTCNativeMConfig) PreflightDevBTCNativeMIndexer(db database.DB, params *chaincfg.Params) (bool, error) {
	if cfg == nil || cfg.mStorage == nil {
		return false, nil
	}
	s := cfg.mStorage
	if db == nil || !s.matchesConfig(cfg) || !s.matchesStockChain(params) {
		return true, devBTCNativeMCorruption("native M explicit-slot indexer does not match the actual stock node")
	}
	return true, db.View(s.checkStartupDBScope)
}

// Candidate and source reconstruction share the same wire grammar as each
// other. The development binder also ties these to the stored-output codec.
type devBTCSemiFrameCodec struct {
	slot    byte
	parse   func([]byte, wire.NativeXAPContext, int32, int) (*wire.MsgTx, *wire.NativeXAPFrame, error)
	rebuild func(wire.NativeXAPContext, int32, []byte, []byte, wire.NativeXAPBTCInboundMOutput, int) (*wire.MsgTx, *wire.NativeXAPFrame, error)
	encode  devBTCSemiFrameEncoder
}

type devBTCSemiFrameEncoder func(*wire.MsgTx, wire.NativeXAPContext, int32, int) (*wire.NativeXAPFrame, error)

func (c devBTCSemiFrameCodec) valid() bool {
	return c.parse != nil && c.rebuild != nil && c.encode != nil
}

func (m *devBTCNativeMContext) hasDevBTCNativeMStorage() bool {
	return m != nil && m.mStorage != nil
}

func (m *devBTCNativeMContext) nativeMStorageCodec() (*devBTCNativeMStorage, error) {
	if !m.hasDevBTCNativeMStorage() {
		return nil, nil
	}
	s := m.mStorage
	if m.mode != wire.PrivacyModeSemi || m.fManifest != nil || s.scope == (chainhash.Hash{}) || m.scope != s.scope ||
		m.instance != s.instance || m.btcGenesis != s.btcGenesis || m.target.Universe != s.universe ||
		m.target.ExecChain != ([2]byte{1, 2}) || m.version != wire.TxVersion ||
		m.firstHeight != devBTCNativeStockPOSV2Height || !s.frames.valid() ||
		s.encode == nil || s.decodeUTXO == nil || s.decodeSTXO == nil {
		return nil, devBTCNativeMCorruption("native M output codec does not match its verified profile")
	}
	return s, nil
}

func (m *devBTCNativeMContext) nativeMStorageForDB(dbTx database.Tx) (*devBTCNativeMStorage, error) {
	s, err := m.nativeMStorageCodec()
	if err != nil || s == nil {
		return s, err
	}
	if dbTx != nil {
		bucket := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
		// This checks the exact 32-byte instance seal, not an output or
		// per-spend commit marker. The journal remains readable after
		// disconnect has removed the spend's commit but not the journal.
		if bucket != nil && bytes.Equal(bucket.Get(devBTCNativeMScopeKey), s.scope[:]) {
			return s, nil
		}
	}
	return nil, devBTCNativeMCorruption("native M output has no matching verified database scope")
}

// This projection is also used when hashing proposed, uncommitted undo
// data. Actual database writes additionally require the durable scope.
func (m *devBTCNativeMContext) encodeStoredNativeM(out *wire.TxOut, height int32, coinbase bool) ([]byte, error) {
	s, err := m.nativeMStorageCodec()
	if err != nil {
		return nil, err
	}
	if s == nil {
		return nil, AssertError("native M output requires its verified slot profile")
	}
	return s.encode(out, height, coinbase)
}

func (m *devBTCNativeMContext) encodeStoredNativeMInDB(dbTx database.Tx, out *wire.TxOut, height int32, coinbase bool) ([]byte, error) {
	s, err := m.nativeMStorageForDB(dbTx)
	if err != nil {
		return nil, err
	}
	if s == nil {
		return nil, AssertError("native M output requires its verified slot profile")
	}
	return s.encode(out, height, coinbase)
}

const (
	storedNativeMCode    = 1 << 32
	storedNativeMVersion = 1
	storedNativeMHeader  = "\x8e\xfe\xfe\xff\x00"
	// The first five bytes are the canonical legacy MSB-VLQ of 1<<32.
	// No non-negative int32 height/coinbase header can encode that value.
	// Both legacy decoders cast it to MinInt32 (so STXO skips its optional
	// reserved byte) and then read amount 0, one asset with empty protocol,
	// type, ticker and decimal, and BindingSat 0. The empty decimal forces
	// a decode error before any script or following STXO can be read.
	storedNativeMPrefix = storedNativeMHeader + "\x00\x01\x00\x00\x00\x00\x00"
)

// Terminate and bound the common legacy header before any narrowing cast.
// The one reserved code dispatches to typed storage, never to a T fallback.
func decodeStoredOutputHeader(serialized []byte) (uint64, int, error) {
	limit := min(len(serialized), 5)
	for i := 0; i < limit; i++ {
		if serialized[i]&0x80 != 0 {
			continue
		}
		code, n := deserializeVLQ(serialized[:i+1])
		if code > storedNativeMCode {
			return 0, n, errDeserialize("unknown stored output header")
		}
		return code, n, nil
	}
	return 0, limit, errDeserialize("truncated or oversized stored output header")
}

// The unscoped journal/UTXO codec must reject private outputs. Scoped
// UTXO and spent-output readers use the same local versioned value below.
func serializeStoredNativeM(out *wire.TxOut, height int32, coinbase bool) ([]byte, error) {
	return nil, AssertError("native M output requires its verified slot profile")
}

func decodeStoredNativeM(serialized []byte) (*wire.TxOut, int32, int, error) {
	return nil, 0, 0, errDeserialize("native M output requires its verified slot profile")
}

// nativeXAPStorageSlot is resolved from the already verified instance and
// exact durable scope. A stored output cannot select or change that slot.
func (m *devBTCNativeMContext) privateStorage(dbTx database.Tx) bool {
	if m != nil {
		return m.hasDevBTCNativeMStorage() || m.fManifest != nil
	}
	_, ok := planMSlot(dbTx)
	return ok
}

func (m *devBTCNativeMContext) nativeXAPStorageSlot(dbTx database.Tx) (byte, error) {
	if m == nil {
		if slot, ok := planMSlot(dbTx); ok {
			return slot, nil
		}
	}
	if m.hasDevBTCNativeMStorage() {
		store, err := m.nativeMStorageForDB(dbTx)
		if err != nil {
			return 0, err
		}
		return store.spendChainSlot, nil
	}
	if m != nil && m.fManifest != nil {
		if err := m.requireNativePrivateStorage(dbTx); err != nil {
			return 0, err
		}
		return m.fManifest.spendChainSlot, nil
	}
	return 0, AssertError("private native UTXO requires its verified slot profile")
}

// Stored T custody is valid in a verified private instance as well as the
// existing T-only scope. This is only a storage capability. The callers
// must still commit the exact authenticated UTXO transition.
func nativeXAPAllowsTStorage(dbTx database.Tx, m *devBTCNativeMContext) bool {
	if m.privateStorage(dbTx) {
		_, err := m.nativeXAPStorageSlot(dbTx)
		return err == nil
	}
	return dbDevBTCNativeTStorage(dbTx)
}

func encodeStoredNativePrivateForSlot(out *wire.TxOut, height int32, coinbase bool, slot byte) ([]byte, error) {
	if out == nil || out.SAssets == nil || out.SAssets.SpendChain != uint32(slot) ||
		out.Value != 0 || len(out.Assets) != 0 {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	var version byte
	switch out.SAssets.Mode {
	case wire.PrivacyModeSemi:
		if !xwire.IsNativeXAPP2TRScript(out.PkScript) {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
		version = storedNativeMVersion
	case wire.PrivacyModeFull:
		version = storedNativeFVersion
	default:
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	if height <= 0 || coinbase {
		return nil, AssertError("invalid native private output birth")
	}
	var raw bytes.Buffer
	raw.WriteString(storedNativeMPrefix)
	raw.WriteByte(version)
	if err := wire.WriteVarInt(&raw, 0, uint64(height)); err != nil {
		return nil, err
	}
	if err := xwire.WriteTxOutput(&raw, out, wire.MaxBlockPayload-raw.Len()); err != nil {
		return nil, err
	}
	return raw.Bytes(), nil
}

func decodeStoredNativePrivateForSlot(raw []byte, slot byte) (*wire.TxOut, int32, int, error) {
	offset := len(storedNativeMPrefix)
	if len(raw) <= offset || !bytes.HasPrefix(raw, []byte(storedNativeMPrefix)) ||
		(raw[offset] != storedNativeMVersion && raw[offset] != storedNativeFVersion) {
		return nil, 0, 0, errDeserialize("invalid native private storage prefix/version")
	}
	r := bytes.NewReader(raw[offset+1:])
	h, err := wire.ReadVarInt(r, 0)
	if err != nil || h == 0 || h > math.MaxInt32 {
		return nil, 0, 0, errDeserialize("invalid native private output birth")
	}
	offset = len(raw) - r.Len()
	limit := &io.LimitedReader{R: r, N: int64(min(r.Len(), wire.MaxBlockPayload-offset))}
	start := limit.N
	out, err := xwire.ReadTxOutput(limit)
	if err != nil {
		return nil, 0, 0, errDeserialize(fmt.Sprintf("invalid native private output: %v", err))
	}
	n := offset + int(start-limit.N)
	canonical, err := encodeStoredNativePrivateForSlot(out, int32(h), false, slot)
	if err != nil || !bytes.Equal(canonical, raw[:n]) {
		return nil, 0, 0, errDeserialize("noncanonical or wrong-slot native private output")
	}
	return out, int32(h), n, nil
}
