package blockchain

import (
	"bytes"
	"fmt"
	"math"

	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/wire"
)

// Only the developer manifest binder can construct a codec for explicit
// slots. A nil facet selects the original M format, not a fallback.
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
	if s != nil {
		return s.encode(out, height, coinbase)
	}
	return serializeStoredNativeM(out, height, coinbase)
}

func (m *devBTCNativeMContext) encodeStoredNativeMInDB(dbTx database.Tx, out *wire.TxOut, height int32, coinbase bool) ([]byte, error) {
	s, err := m.nativeMStorageForDB(dbTx)
	if err != nil {
		return nil, err
	}
	if s != nil {
		return s.encode(out, height, coinbase)
	}
	return serializeStoredNativeM(out, height, coinbase)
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

// UTXOs and spent outputs use exactly the same local versioned value.
// The native frame already contains a bounded canonical length.
func serializeStoredNativeM(out *wire.TxOut, height int32, coinbase bool) ([]byte, error) {
	return serializeStoredNativeMWithOutput(out, height, coinbase, wire.EncodeNativeXAPBTCInboundMOutput)
}

// The scoped caller selects the output grammar. The v1 record envelope is
// the same and does not select or authenticate any instance.
func serializeStoredNativeMWithOutput(out *wire.TxOut, height int32, coinbase bool,
	encode func(*wire.TxOut, int) ([]byte, error)) ([]byte, error) {

	if height <= 0 || coinbase {
		return nil, AssertError("invalid native M output birth")
	}
	payload, err := encode(out, wire.MaxBlockPayload)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.Grow(len(storedNativeMPrefix) + 1 + wire.VarIntSerializeSize(uint64(height)) + len(payload))
	b.WriteString(storedNativeMPrefix)
	b.WriteByte(storedNativeMVersion)
	if err := wire.WriteVarInt(&b, 0, uint64(height)); err != nil {
		return nil, err
	}
	b.Write(payload)
	return b.Bytes(), nil
}

func decodeStoredNativeM(serialized []byte) (*wire.TxOut, int32, int, error) {
	return decodeStoredNativeMWithOutput(serialized, wire.DecodeNativeXAPBTCInboundMOutput)
}

func decodeStoredNativeMWithOutput(serialized []byte,
	decode func([]byte, int) (*wire.TxOut, int, error)) (*wire.TxOut, int32, int, error) {

	offset := len(storedNativeMPrefix)
	if len(serialized) <= offset || !bytes.HasPrefix(serialized, []byte(storedNativeMPrefix)) ||
		serialized[offset] != storedNativeMVersion {
		return nil, 0, 0, errDeserialize("unknown or truncated native M output storage prefix/version")
	}
	r := bytes.NewReader(serialized[offset+1:])
	h, err := wire.ReadVarInt(r, 0)
	if err != nil || h == 0 || h > math.MaxInt32 {
		return nil, 0, 0, errDeserialize("invalid native M output birth")
	}
	offset = len(serialized) - r.Len()
	out, n, err := decode(serialized[offset:], wire.MaxBlockPayload)
	if err != nil {
		return nil, 0, 0, errDeserialize(fmt.Sprintf("invalid native M output: %v", err))
	}
	return out, int32(h), offset + n, nil
}
