// Copyright (c) 2013-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package wire

import (
	"bytes"
	"fmt"
	"io"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
)

// defaultTransactionAlloc is the default size used for the backing array
// for transactions.  The transaction array will dynamically grow as needed, but
// this figure is intended to provide enough space for the number of
// transactions in the vast majority of blocks without needing to grow the
// backing array multiple times.
const defaultTransactionAlloc = 2048

// MaxBlocksPerMsg is the maximum number of blocks allowed per message.
const MaxBlocksPerMsg = 500

// MaxBlockPayload is the maximum bytes a block message can be in bytes.
// After Segregated Witness, the max block payload has been raised to 4MB.
const MaxBlockPayload = 4000000

// maxTxPerBlock is the maximum number of transactions that could
// possibly fit into a block.
const maxTxPerBlock = (MaxBlockPayload / minTxPayload) + 1

// TxLoc holds locator data for the offset and length of where a transaction is
// located within a MsgBlock data buffer.
type TxLoc struct {
	TxStart int
	TxLen   int
}

// MsgBlock implements the Message interface and represents a bitcoin
// block message.  It is used to deliver block and transaction information in
// response to a getdata message (MsgGetData) for a given block hash.
type MsgBlock struct {
	Header       BlockHeader
	Transactions []*MsgTx

	framedLegacy legacyBlockFrame
}

// legacyBlockFrame records only a successful default peer decode. It does
// not authenticate block validity or grant native peer admission.
type legacyBlockFrame struct {
	length int
	hash   chainhash.Hash
}

// MatchesFramedLegacyPayload reports whether raw is the same payload already
// decoded in the default legacy-only peer envelope. This is syntax provenance
// for the raw cache, not a check of caller mutations to legacy fields.
func (msg *MsgBlock) MatchesFramedLegacyPayload(raw []byte) bool {
	frame := msg.framedLegacy
	return frame.length != 0 && len(raw) == frame.length && !msg.HasNativeXAPTransactions() &&
		chainhash.DoubleHashH(raw) == frame.hash
}

// Copy creates a deep copy of MsgBlock.
func (msg *MsgBlock) Copy() *MsgBlock {
	block := &MsgBlock{
		Header:       msg.Header,
		Transactions: make([]*MsgTx, len(msg.Transactions)),
	}

	for i, tx := range msg.Transactions {
		block.Transactions[i] = tx.Copy()
	}

	return block
}

// AddTransaction adds a transaction to the message.
func (msg *MsgBlock) AddTransaction(tx *MsgTx) error {
	msg.framedLegacy = legacyBlockFrame{}
	msg.Transactions = append(msg.Transactions, tx)
	return nil

}

// ClearTransactions removes all transactions from the message.
func (msg *MsgBlock) ClearTransactions() {
	msg.framedLegacy = legacyBlockFrame{}
	msg.Transactions = make([]*MsgTx, 0, defaultTransactionAlloc)
}

// HasNativeXAPTransactions reports the presence of the explicit native wire
// type. It is not a chain, source, or activation check.
func (msg *MsgBlock) HasNativeXAPTransactions() bool {
	for _, tx := range msg.Transactions {
		if tx.IsNativeXAP() {
			return true
		}
	}
	return false
}

// BtcDecode decodes r using the bitcoin protocol encoding into the receiver.
// This is part of the Message interface implementation.
// See Deserialize for decoding blocks stored to disk, such as in a database, as
// opposed to decoding blocks from the wire.
func (msg *MsgBlock) BtcDecode(r io.Reader, pver uint32, enc MessageEncoding) error {
	_, err := msg.btcDecode(r, pver, enc, false, true)
	return err
}

// BtcDecodeLegacy decodes the pre-native block grammar, including SegWit.
// It keeps opaque peer block payloads on the same policy as framed MsgBlock.
func (msg *MsgBlock) BtcDecodeLegacy(r io.Reader, pver uint32, enc MessageEncoding) error {
	_, err := msg.btcDecode(r, pver, enc, false, false)
	return err
}

// blockDecodeReader counts the original bytes for both legacy and typed
// transaction locations. The cap, when set, applies only to mixed blocks;
// a stream of entirely legacy transactions keeps its historical behavior.
type blockDecodeReader struct {
	io.Reader
	n, end int // end == 0 means unbounded
	// Generic streams retain at most the possible native block budget.
	// A bytes.Buffer can supply the same original bytes directly.
	captureLimit int
	captured     []byte
}

func (r *blockDecodeReader) Read(p []byte) (int, error) {
	if r.end != 0 {
		if r.n >= r.end {
			return 0, io.EOF
		}
		p = p[:min(len(p), r.end-r.n)]
	}
	n, err := r.Reader.Read(p)
	if r.n < r.captureLimit {
		keep := min(n, r.captureLimit-r.n)
		r.captured = append(r.captured, p[:keep]...)
	}
	r.n += n
	return n, err
}

func (msg *MsgBlock) btcDecode(r io.Reader, pver uint32, enc MessageEncoding, wantLocs, allowNative bool) ([]TxLoc, error) {
	msg.framedLegacy = legacyBlockFrame{}
	buf := binarySerializer.Borrow()
	defer binarySerializer.Return(buf)

	stream := &blockDecodeReader{Reader: r}
	maxNative := 0
	var original []byte
	if allowNative {
		maxNative = nativeXAPReadLimit(r)
		if raw, ok := r.(*bytes.Buffer); ok {
			original = raw.Bytes()[:maxNative]
		} else {
			stream.captureLimit = maxNative
		}
	}
	err := readBlockHeaderBuf(stream, pver, &msg.Header, buf)
	if err != nil {
		return nil, err
	}

	txCount, err := ReadVarIntBuf(stream, pver, buf)
	if err != nil {
		return nil, err
	}

	// Prevent more transactions than could possibly fit into a block.
	// It would be possible to cause memory exhaustion and panics without
	// a sane upper bound on this count.
	if txCount > maxTxPerBlock {
		str := fmt.Sprintf("too many transactions to fit into a block "+
			"[count %d, max %d]", txCount, maxTxPerBlock)
		method := "MsgBlock.BtcDecode"
		if wantLocs {
			method = "MsgBlock.DeserializeTxLoc"
		}
		return nil, messageError(method, str)
	}

	scriptBuf := scriptPool.Borrow()
	defer scriptPool.Return(scriptBuf)

	msg.Transactions = make([]*MsgTx, 0, txCount)
	var txLocs []TxLoc
	if wantLocs || maxNative > 0 {
		txLocs = make([]TxLoc, txCount)
	}
	haveNative := false
	for i := uint64(0); i < txCount; i++ {
		start := stream.n
		// Bound a typed slot to the actual enclosing budget, reserving
		// the minimum wire footprint for every following transaction.
		end := maxNative - int(txCount-i-1)*minTxPayload
		if haveNative {
			if end-start < minTxPayload {
				return nil, ErrInvalidNativeXAPFrame
			}
			stream.end = end
		}
		tx := new(MsgTx)
		if err := tx.btcDecode(stream, pver, enc, buf, scriptBuf[:], end-start); err != nil {
			return nil, err
		}
		haveNative = haveNative || tx.IsNativeXAP()
		msg.Transactions = append(msg.Transactions, tx)
		if txLocs != nil {
			txLocs[i] = TxLoc{TxStart: start, TxLen: stream.n - start}
		}
	}
	if haveNative {
		if original == nil {
			original = stream.captured
		}
		// Legacy normalization (e.g. asset amounts or BindingSat) is
		// historical, but must not produce different raw/cached and
		// re-encoded identities beside a typed slot.
		var canonical bytes.Buffer
		for i, tx := range msg.Transactions {
			if tx.IsNativeXAP() {
				continue
			}
			canonical.Reset()
			loc := txLocs[i]
			if err := tx.btcEncode(&canonical, pver, enc, buf); err != nil ||
				!bytes.Equal(canonical.Bytes(), original[loc.TxStart:loc.TxStart+loc.TxLen]) {
				return nil, ErrInvalidNativeXAPFrame
			}
		}
	}
	if !wantLocs {
		return nil, nil
	}
	return txLocs, nil
}

// Deserialize decodes a block from r into the receiver using a format that is
// suitable for long-term storage such as a database while respecting the
// Version field in the block.  This function differs from BtcDecode in that
// BtcDecode decodes from the bitcoin wire protocol as it was sent across the
// network.  The wire encoding can technically differ depending on the protocol
// version and doesn't even really need to match the format of a stored block at
// all.  As of the time this comment was written, the encoded block is the same
// in both instances, but there is a distinct difference and separating the two
// allows the API to be flexible enough to deal with changes.
func (msg *MsgBlock) Deserialize(r io.Reader) error {
	// At the current time, there is no difference between the wire encoding
	// at protocol version 0 and the stable long-term storage format.  As
	// a result, make use of BtcDecode.
	//
	// Passing an encoding type of WitnessEncoding to BtcEncode for the
	// MessageEncoding parameter indicates that the transactions within the
	// block are expected to be serialized according to the new
	// serialization structure defined in BIP0141.
	return msg.BtcDecode(r, 0, WitnessEncoding)
}

// DeserializeBytes decodes an entire serialized block. Mixed native blocks
// must exhaust their byte envelope; legacy trailing-byte behavior is unchanged.
func (msg *MsgBlock) DeserializeBytes(raw []byte) error {
	r := bytes.NewBuffer(raw)
	if err := msg.Deserialize(r); err != nil {
		return err
	}
	if msg.HasNativeXAPTransactions() && r.Len() != 0 {
		return ErrInvalidNativeXAPFrame
	}
	return nil
}

// DeserializeNoWitness decodes a complete BaseEncoding block. A stripped
// ordinary native spend is an offline projection, not a valid block slot.
func (msg *MsgBlock) DeserializeNoWitness(r io.Reader) error {
	return msg.BtcDecode(r, 0, BaseEncoding)
}

// DeserializeTxLoc decodes r in the same manner Deserialize does, but it takes
// a byte buffer instead of a generic reader and returns a slice containing the
// start and length of each transaction within the raw data that is being
// deserialized.
func (msg *MsgBlock) DeserializeTxLoc(r *bytes.Buffer) ([]TxLoc, error) {
	txLocs, err := msg.btcDecode(r, 0, WitnessEncoding, true, true)
	if err != nil {
		return nil, err
	}
	if msg.HasNativeXAPTransactions() && r.Len() != 0 {
		return nil, ErrInvalidNativeXAPFrame
	}
	return txLocs, nil
}

// BtcEncode encodes the receiver to w using the bitcoin protocol encoding.
// This is part of the Message interface implementation.
// See Serialize for encoding blocks to be stored to disk, such as in a
// database, as opposed to encoding blocks for the wire.
func (msg *MsgBlock) BtcEncode(w io.Writer, pver uint32, enc MessageEncoding) error {
	return msg.btcEncode(w, pver, enc, false)
}

type nativeBlockWriter struct{ buf bytes.Buffer }

func (w *nativeBlockWriter) Write(p []byte) (int, error) {
	if len(p) > MaxBlockPayload-w.buf.Len() {
		return 0, ErrInvalidNativeXAPFrame
	}
	return w.buf.Write(p)
}

func (msg *MsgBlock) btcEncode(w io.Writer, pver uint32, enc MessageEncoding, offlineStripped bool) error {
	if !msg.HasNativeXAPTransactions() {
		return msg.writeBlock(w, pver, enc, false)
	}
	// Validate the total payload and every slot before handing a typed
	// block to an external writer. Legacy blocks retain streaming writes.
	if len(msg.Transactions) > maxTxPerBlock {
		return ErrInvalidNativeXAPFrame
	}
	for _, tx := range msg.Transactions {
		if tx == nil {
			return ErrInvalidNativeXAPFrame
		}
		if !tx.IsNativeXAP() {
			// A zero-input legacy encoding can be read as marker +
			// flag rather than as a complete legacy transaction.
			if len(tx.TxIn) == 0 && (enc == WitnessEncoding || len(tx.TxOut) >= 1<<16) {
				return ErrInvalidNativeXAPFrame
			}
			for _, in := range tx.TxIn {
				if in == nil {
					return ErrInvalidNativeXAPFrame
				}
			}
			for _, out := range tx.TxOut {
				if out == nil {
					return ErrInvalidNativeXAPFrame
				}
			}
		}
	}
	var raw nativeBlockWriter
	if err := msg.writeBlock(&raw, pver, enc, offlineStripped); err != nil {
		return err
	}
	return writeNativeXAPProjection(w, raw.buf.Bytes())
}

func (msg *MsgBlock) writeBlock(w io.Writer, pver uint32, enc MessageEncoding, offlineStripped bool) error {
	buf := binarySerializer.Borrow()
	defer binarySerializer.Return(buf)

	err := writeBlockHeaderBuf(w, pver, &msg.Header, buf)
	if err != nil {
		return err
	}

	err = WriteVarIntBuf(w, pver, uint64(len(msg.Transactions)), buf)
	if err != nil {
		return err
	}

	for _, tx := range msg.Transactions {
		if offlineStripped && tx.IsNativeXAP() {
			err = tx.writeNativeXAP(w, enc, true)
		} else {
			err = tx.btcEncode(w, pver, enc, buf)
		}
		if err != nil {
			return err
		}
	}

	return nil
}

// Serialize encodes the block to w using a format that suitable for long-term
// storage such as a database while respecting the Version field in the block.
// This function differs from BtcEncode in that BtcEncode encodes the block to
// the bitcoin wire protocol in order to be sent across the network.  The wire
// encoding can technically differ depending on the protocol version and doesn't
// even really need to match the format of a stored block at all.  As of the
// time this comment was written, the encoded block is the same in both
// instances, but there is a distinct difference and separating the two allows
// the API to be flexible enough to deal with changes.
func (msg *MsgBlock) Serialize(w io.Writer) error {
	// At the current time, there is no difference between the wire encoding
	// at protocol version 0 and the stable long-term storage format.  As
	// a result, make use of BtcEncode.
	//
	// Passing WitnessEncoding as the encoding type here indicates that
	// each of the transactions should be serialized using the witness
	// serialization structure defined in BIP0141.
	return msg.BtcEncode(w, 0, WitnessEncoding)
}

// SerializeNoWitness encodes a block without witness data. A block containing
// an ordinary native spend becomes an offline projection, not a complete
// serialized block. Peer transport uses its separate message encoder.
func (msg *MsgBlock) SerializeNoWitness(w io.Writer) error {
	return msg.btcEncode(w, 0, BaseEncoding, true)
}

// SerializeSize returns the number of bytes it would take to serialize the
// block, factoring in any witness data within transaction.
func (msg *MsgBlock) SerializeSize() int {
	return msg.serializeSize(false)
}

// SerializeSizeStripped returns the number of bytes it would take to serialize
// the block, excluding any witness data (if any).
func (msg *MsgBlock) SerializeSizeStripped() int {
	return msg.serializeSize(true)
}

func (msg *MsgBlock) serializeSize(stripped bool) int {
	// Block header bytes + Serialized varint size for the number of
	// transactions.
	n := blockHeaderLen + VarIntSerializeSize(uint64(len(msg.Transactions)))
	mixed := msg.HasNativeXAPTransactions()
	for _, tx := range msg.Transactions {
		if mixed && tx == nil {
			return 0
		}
		var size int
		if stripped {
			size = tx.SerializeSizeStripped()
		} else {
			size = tx.SerializeSize()
		}
		if mixed && (size == 0 || size > MaxBlockPayload-n) {
			return 0
		}
		n += size
	}
	return n
}

// Command returns the protocol command string for the message.  This is part
// of the Message interface implementation.
func (msg *MsgBlock) Command() string {
	return CmdBlock
}

// MaxPayloadLength returns the maximum length the payload can be for the
// receiver.  This is part of the Message interface implementation.
func (msg *MsgBlock) MaxPayloadLength(pver uint32) uint32 {
	// Block header at 80 bytes + transaction count + max transactions
	// which can vary up to the MaxBlockPayload (including the block header
	// and transaction count).
	return MaxBlockPayload
}

// BlockHash computes the block identifier hash for this block.
func (msg *MsgBlock) BlockHash() chainhash.Hash {
	return msg.Header.BlockHash()
}

// TxHashes returns a slice of hashes of all of transactions in this block.
func (msg *MsgBlock) TxHashes() ([]chainhash.Hash, error) {
	hashList := make([]chainhash.Hash, 0, len(msg.Transactions))
	for _, tx := range msg.Transactions {
		hashList = append(hashList, tx.TxHash())
	}
	return hashList, nil
}

// NewMsgBlock returns a new bitcoin block message that conforms to the
// Message interface.  See MsgBlock for details.
func NewMsgBlock(blockHeader *BlockHeader) *MsgBlock {
	return &MsgBlock{
		Header:       *blockHeader,
		Transactions: make([]*MsgTx, 0, defaultTransactionAlloc),
	}
}
