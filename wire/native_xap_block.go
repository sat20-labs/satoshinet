package wire

import (
	"bytes"
	"io"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
)

// NativeXAPBlockRef is the caller's pinned position and instance. Height is
// not in a wire block header and must come from the authenticated source.
type NativeXAPBlockRef struct {
	Context    NativeXAPContext
	Height     int32
	Hash       chainhash.Hash
	ParentHash chainhash.Hash
}

// NativeXAPBlockTx is one parsed transaction in the original block order.
// Loc refers to the supplied raw block, which is not retained. The IDs are
// from the original framing, not from a subsequently modified Tx projection.
// WitnessID is the actual transaction hash even for coinbase; commitment
// verification separately applies the ordinary zero coinbase witness leaf.
type NativeXAPBlockTx struct {
	Tx        *MsgTx
	Loc       TxLoc
	TxID      chainhash.Hash
	WitnessID chainhash.Hash
}

// NativeXAPBlock is a transport snapshot, not a consensus MsgBlock.
// Its identities remain pinned to the raw original after returning a
// caller-modifiable MsgTx projection.
type NativeXAPBlock struct {
	Reference    NativeXAPBlockRef
	Header       BlockHeader
	Transactions []NativeXAPBlockTx
}

// ParseNativeXAPTransparentBlock parses exactly one pinned raw block. It
// uses the stock header, transaction count and legacy transaction decoder.
// Explicit native markers are never retried as legacy. The detached mixed
// profile recognizes transparent Full and pure Anchor Base for BTC/ETH T
// or BTC M. Ordinary unsigned Base is not a block slot. Historical and
// PoS v2 coinbase stacks are preserved without authenticating the schedule,
// either commitment, a Bootstrap approval or source evidence.
func ParseNativeXAPTransparentBlock(raw []byte, expected NativeXAPBlockRef, expectedVersion int32, maxBytes int) (*NativeXAPBlock, error) {
	if len(raw) < blockHeaderLen+1 || len(raw) > maxBytes || len(raw) > MaxBlockPayload ||
		!expected.Context.regtest() || expected.Height < 0 || expected.Hash == (chainhash.Hash{}) {
		return nil, ErrInvalidNativeXAPFrame
	}
	r := bytes.NewReader(raw)
	buf := binarySerializer.Borrow()
	defer binarySerializer.Return(buf)
	var header BlockHeader
	if err := readBlockHeaderBuf(r, 0, &header, buf); err != nil {
		return nil, err
	}
	if header.BlockHash() != expected.Hash || header.PrevBlock != expected.ParentHash {
		return nil, ErrInvalidNativeXAPFrame
	}
	count, err := ReadVarIntBuf(r, 0, buf)
	if err != nil || count == 0 || count > maxTxPerBlock || count > uint64(r.Len()/minTxPayload) {
		return nil, ErrInvalidNativeXAPFrame
	}
	scriptBuf := scriptPool.Borrow()
	defer scriptPool.Return(scriptBuf)
	var result NativeXAPBlock
	result.Reference, result.Header = expected, header
	var legacy bytes.Buffer
	for i := uint64(0); i < count; i++ {
		start := len(raw) - r.Len()
		// Leave at least the stock minimum bytes for every later slot.
		budget := r.Len() - int(count-i-1)*minTxPayload
		tx, frame, err := readNativeXAPBlockTx(r, expected.Context, expectedVersion, budget, buf, scriptBuf[:])
		if err != nil {
			return nil, err
		}
		end := len(raw) - r.Len()
		item := NativeXAPBlockTx{Tx: tx, Loc: TxLoc{TxStart: start, TxLen: end - start}}
		original := raw[start:end]
		if frame != nil {
			if !frame.MatchesFull(original) {
				return nil, ErrInvalidNativeXAPFrame
			}
			item.TxID, item.WitnessID = frame.TxID(), frame.WitnessID()
		} else {
			// A stock round trip prevents differences such as normalized
			// legacy asset strings from entering evidence under another ID.
			legacy.Reset()
			if err := tx.btcEncode(&legacy, 0, WitnessEncoding, buf); err != nil || !bytes.Equal(legacy.Bytes(), original) {
				return nil, ErrInvalidNativeXAPFrame
			}
			item.TxID, item.WitnessID = tx.TxHash(), chainhash.DoubleHashH(original)
		}
		result.Transactions = append(result.Transactions, item)
	}
	if r.Len() != 0 {
		return nil, ErrInvalidNativeXAPFrame
	}
	return &result, nil
}

func readNativeXAPBlockTx(r *bytes.Reader, expected NativeXAPContext, expectedVersion int32, maxBytes int, buf, scriptBuf []byte) (*MsgTx, *NativeXAPFrame, error) {
	if maxBytes < minTxPayload {
		return nil, nil, ErrInvalidNativeXAPFrame
	}
	var header [nativeXAPBaseHeaderSize]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, nil, err
	}
	stream := io.MultiReader(bytes.NewReader(header[:]), r)
	if header[4] == TxFlagMarker && isNativeXAPMarker(header[5]) {
		if header[5] == nativeXAPBaseMarker {
			tx, frame, err := readNativeXAPTypedFrameWithOutputSyntax(stream, expected, expectedVersion,
				NativeXAPBaseForm, maxBytes, true, nativeXAPOutputSyntax{stock: true})
			if err != nil {
				return nil, nil, err
			}
			// This detached evidence profile remains T/M-only even though
			// the stock MsgBlock wire grammar can now represent an F Anchor.
			if nativeXAPBTCInboundMode(tx) == PrivacyModeFull {
				return nil, nil, ErrNativeXAPWireDisabled
			}
			return tx, frame, nil
		}
		return ReadNativeXAPTransparentFrame(stream, expected, expectedVersion, NativeXAPFullForm, maxBytes)
	}
	limit := &io.LimitedReader{R: stream, N: int64(maxBytes)}
	tx := new(MsgTx)
	if err := tx.btcDecode(limit, 0, WitnessEncoding, buf, scriptBuf, 0); err != nil {
		return nil, nil, err
	}
	return tx, nil, nil
}
