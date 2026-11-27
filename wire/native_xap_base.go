package wire

import (
	"bytes"
	"io"

	xwire "github.com/sat20-labs/xaplib/wire"
)

const (
	nativeXAPBaseHeaderSize = 6 // Version, 00 FE
	nativeXAPLockTimeSize   = 4
)

// NativeXAPFrameForm selects one existing outer marker, not a signing mode
// or a network activation policy.
type NativeXAPFrameForm byte

const (
	NativeXAPBaseForm = NativeXAPFrameForm(nativeXAPBaseMarker)
	NativeXAPFullForm = NativeXAPFrameForm(nativeXAPFullMarker)
)

// NativeXAPContext is the instance and execution chain of a typed native
// transaction. ExecChain is the two on-wire bytes in family, network order.
type NativeXAPContext struct {
	Universe  [32]byte
	ExecChain [2]byte
}

func (context NativeXAPContext) regtest() bool {
	return context.Universe != ([32]byte{}) && context.ExecChain == ([2]byte{nativeXAPSatoshiNet, nativeXAPRegtest})
}

func writeNativeXAPContext(w io.Writer, context NativeXAPContext) error {
	if w == nil || !context.regtest() {
		return ErrInvalidNativeXAPFrame
	}
	chain, err := xwire.DecodeChainTag(context.ExecChain)
	if err != nil {
		return err
	}
	return xwire.WriteContext(w, xwire.Context{Universe: context.Universe, Chain: chain})
}

// Presence on MsgTx identifies the native format. Version, inputs, outputs
// and LockTime live only on MsgTx; no parallel raw bytes or hash are stored.
type nativeXAPFields struct {
	context        NativeXAPContext
	txData         []byte
	semiSpendProof *[NativeXAPSemiSpendProofSize]byte
	semiSlot       *byte // retained explicit M output grammar and slot; nil for legacy
}

func (f *nativeXAPFields) clone() *nativeXAPFields {
	if f == nil {
		return nil
	}
	out := &nativeXAPFields{context: f.context, txData: bytes.Clone(f.txData)}
	if f.semiSpendProof != nil {
		proof := *f.semiSpendProof
		out.semiSpendProof = &proof
	}
	if f.semiSlot != nil {
		slot := *f.semiSlot
		out.semiSlot = &slot
	}
	return out
}

// IsNativeXAP reports the explicitly selected native transaction format, not
// whether this transaction is authenticated, witnessed or enabled on a node.
func (msg *MsgTx) IsNativeXAP() bool { return msg != nil && msg.nativeXAP != nil }

// IsNativeXAPSemiSpend reports the retained Full proof alternative. This is
// wire shape only, not the actual predecessor type or a proof verdict.
func (msg *MsgTx) IsNativeXAPSemiSpend() bool {
	return msg.IsNativeXAP() && msg.nativeXAP.semiSpendProof != nil
}

// NativeXAPSemiSpendChainSlot reports the retained slot of an explicitly
// slotted semi-private output. Zero with true is a real slot. It does not
// authenticate the slot or infer it from the transaction's execution chain.
func (msg *MsgTx) NativeXAPSemiSpendChainSlot() (byte, bool) {
	if !msg.IsNativeXAP() || msg.nativeXAP.semiSlot == nil {
		return 0, false
	}
	return *msg.nativeXAP.semiSlot, true
}

// NativeXAPFields returns a detached context and opaque TxData from a typed
// native transaction. It does not classify any operation or verify these bytes.
func (msg *MsgTx) NativeXAPFields() (NativeXAPContext, []byte, bool) {
	if !msg.IsNativeXAP() {
		return NativeXAPContext{}, nil, false
	}
	return msg.nativeXAP.context, bytes.Clone(msg.nativeXAP.txData), true
}

// WriteNativeXAPContext writes only the existing native Base context, in its
// family/network order, without version, marker, inputs, or a signing scope.
func (msg *MsgTx) WriteNativeXAPContext(w io.Writer) error {
	if !msg.IsNativeXAP() {
		return ErrInvalidNativeXAPFrame
	}
	return writeNativeXAPContext(w, msg.nativeXAP.context)
}

// WriteNativeXAPTxData writes only the existing CompactSize-framed opaque
// TxData field. It neither interprets the operation nor chooses a preimage.
func (msg *MsgTx) WriteNativeXAPTxData(w io.Writer, maxBytes int) error {
	if w == nil || !msg.IsNativeXAP() {
		return ErrInvalidNativeXAPFrame
	}
	data := msg.nativeXAP.txData
	prefixSize := VarIntSerializeSize(uint64(len(data)))
	if maxBytes < prefixSize || len(data) > maxBytes-prefixSize {
		return ErrInvalidNativeXAPFrame
	}
	var raw bytes.Buffer
	if err := WriteVarBytes(&raw, 0, data); err != nil {
		return err
	}
	return writeNativeXAPProjection(w, raw.Bytes())
}

func writeNativeXAPProjection(w io.Writer, raw []byte) error {
	n, err := w.Write(raw)
	if err == nil && n != len(raw) {
		return io.ErrShortWrite
	}
	return err
}

// Keep native construction inside wire. expectedVersion is a caller-selected
// profile value here, not a new or activated SatoshiNet version assignment.
func newNativeXAPTx(expectedVersion int32, context NativeXAPContext, txData []byte, lockTime uint32) *MsgTx {
	return &MsgTx{
		Version: expectedVersion, LockTime: lockTime,
		nativeXAP: &nativeXAPFields{context: context, txData: bytes.Clone(txData)},
	}
}

// ParseNativeXAPTransparentBase is the explicit unsigned Base decoder for
// offline coordination. It pins the caller's version and exact native
// context. It never accepts Full or legacy wire, and does not admit the tx.
func ParseNativeXAPTransparentBase(raw []byte, expected NativeXAPContext, expectedVersion int32, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {
	return parseNativeXAPTypedFrame(raw, expected, expectedVersion, NativeXAPBaseForm, maxBytes, false)
}

func parseNativeXAPTypedFrame(raw []byte, expected NativeXAPContext, expectedVersion int32, form NativeXAPFrameForm, maxBytes int, pureAscend bool) (*MsgTx, *NativeXAPFrame, error) {
	return parseNativeXAPTypedFrameWithOutputSyntax(raw, expected, expectedVersion, form, maxBytes, pureAscend, nativeXAPOutputSyntax{})
}

func parseNativeXAPTypedFrameWithOutputSyntax(raw []byte, expected NativeXAPContext, expectedVersion int32,
	form NativeXAPFrameForm, maxBytes int, pureAscend bool, syntax nativeXAPOutputSyntax) (*MsgTx, *NativeXAPFrame, error) {

	if len(raw) > maxBytes || len(raw) < nativeXAPBaseHeaderSize {
		return nil, nil, ErrInvalidNativeXAPFrame
	}
	r := bytes.NewReader(raw)
	tx, frame, err := readNativeXAPTypedFrameWithOutputSyntax(r, expected, expectedVersion, form, len(raw), pureAscend, syntax)
	if err != nil {
		return nil, nil, err
	}
	if r.Len() != 0 || !frame.MatchesFull(raw) {
		return nil, nil, ErrInvalidNativeXAPFrame
	}
	return tx, frame, nil
}

// ReadNativeXAPTransparentFrame consumes one explicitly selected native T
// frame and leaves subsequent bytes unread on success. It is not a format
// probe: on error some bytes may be consumed and callers must not retry as
// legacy. maxBytes bounds this frame, not the remaining enclosing stream.
// The detached frame provides TxID/WitnessID; neither result is admitted.
func ReadNativeXAPTransparentFrame(r io.Reader, expected NativeXAPContext, expectedVersion int32, form NativeXAPFrameForm, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {
	return readNativeXAPTypedFrame(r, expected, expectedVersion, form, maxBytes, false)
}

func readNativeXAPTypedFrame(r io.Reader, expected NativeXAPContext, expectedVersion int32, form NativeXAPFrameForm, maxBytes int, pureAscend bool) (*MsgTx, *NativeXAPFrame, error) {
	return readNativeXAPTypedFrameWithOutputSyntax(r, expected, expectedVersion, form, maxBytes, pureAscend, nativeXAPOutputSyntax{})
}

func readNativeXAPTypedFrameWithOutputSyntax(r io.Reader, expected NativeXAPContext, expectedVersion int32,
	form NativeXAPFrameForm, maxBytes int, pureAscend bool, syntax nativeXAPOutputSyntax) (*MsgTx, *NativeXAPFrame, error) {

	if r == nil || maxBytes < nativeXAPBaseHeaderSize || !expected.regtest() ||
		(form != NativeXAPBaseForm && form != NativeXAPFullForm) || (pureAscend && form != NativeXAPBaseForm) {
		return nil, nil, ErrInvalidNativeXAPFrame
	}
	if syntax.move != nil && (form != NativeXAPBaseForm || expectedVersion != TxVersion ||
		pureAscend || syntax.stock || syntax.fullSlot != nil || syntax.semiSlot != nil) {
		return nil, nil, ErrInvalidNativeXAPFrame
	}
	var header [nativeXAPBaseHeaderSize]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, nil, err
	}
	if header[4] != TxFlagMarker || !isNativeXAPMarker(header[5]) {
		return nil, nil, ErrNotNativeXAPFrame
	}
	if header[5] != byte(form) {
		return nil, nil, ErrNativeXAPWireDisabled
	}
	if int32(littleEndian.Uint32(header[:4])) != expectedVersion {
		return nil, nil, ErrInvalidNativeXAPFrame
	}
	tx, frame, err := readNativeXAPFrameAfterHeader(r, header, maxBytes, pureAscend, false, syntax)
	if err != nil {
		return nil, nil, err
	}
	if tx.nativeXAP.context != expected {
		return nil, nil, ErrInvalidNativeXAPFrame
	}
	return tx, frame, nil
}

// Stock transaction syntax retains the confined semi-spend proof alternative
// and can round-trip the supported pure BTC output shapes. An explicit slot
// is syntactic here; named readers and admission bind it independently.
func readNativeXAPTypedFrameAfterHeader(r io.Reader, header [nativeXAPBaseHeaderSize]byte, maxBytes int, pureAscend bool) (*MsgTx, *NativeXAPFrame, error) {
	return readNativeXAPFrameAfterHeader(r, header, maxBytes, pureAscend, true, nativeXAPOutputSyntax{stock: true})
}

func readNativeXAPFrameAfterHeader(r io.Reader, header [nativeXAPBaseHeaderSize]byte, maxBytes int,
	pureAscend, allowSemiSpend bool, syntax nativeXAPOutputSyntax) (*MsgTx, *NativeXAPFrame, error) {

	// Replay just the inspected header to the shared frame reader; do not
	// buffer the following transaction or move the original stream twice.
	stream := io.MultiReader(bytes.NewReader(header[:]), r)
	var tx *MsgTx
	frame, err := ReadNativeXAPFrame(stream, maxBytes, func(version int32, core io.Reader) error {
		parsed, err := readNativeXAPBaseCoreWithOutputSyntax(core, version, maxBytes-nativeXAPBaseHeaderSize, pureAscend, syntax)
		if err != nil {
			return err
		}
		tx = parsed
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	if header[5] == nativeXAPFullMarker {
		if err := decodeNativeXAPFullWitness(tx, frame, allowSemiSpend); err != nil {
			return nil, nil, err
		}
	}
	return tx, frame, nil
}

// nativeXAPReadLimit can tighten the syntax cap to bytes known to be
// available, without assuming that all those bytes belong to one record.
func nativeXAPReadLimit(r io.Reader) int {
	switch r := r.(type) {
	case interface{ Len() int }:
		return min(MaxBlockPayload, r.Len())
	case *io.LimitedReader:
		return int(max(0, min(int64(MaxBlockPayload), r.N)))
	default:
		return MaxBlockPayload
	}
}

// readNativeXAPBaseCore stops at the real LockTime. Ordinary transfer
// TxData remains opaque; a pure Anchor has empty TxData and zero LockTime.
func readNativeXAPBaseCore(r io.Reader, version int32, maxBytes int, pureAscend bool) (*MsgTx, error) {
	return readNativeXAPBaseCoreWithOutputSyntax(r, version, maxBytes, pureAscend, nativeXAPOutputSyntax{})
}

func readNativeXAPBaseCoreWithOutputSyntax(r io.Reader, version int32, maxBytes int, pureAscend bool,
	syntax nativeXAPOutputSyntax) (*MsgTx, error) {

	limit := &io.LimitedReader{R: r, N: int64(maxBytes)}
	prefix, outputs, semiSlot, err := readNativeXAPBaseVectors(limit, pureAscend, syntax)
	if err != nil {
		return nil, err
	}
	dataSize, err := ReadVarInt(limit, 0)
	if err != nil || limit.N < nativeXAPLockTimeSize || dataSize > uint64(limit.N-nativeXAPLockTimeSize) ||
		(pureAscend && dataSize != 0) || (syntax.move != nil && dataSize == 0) {
		return nil, ErrInvalidNativeXAPFrame
	}
	txData := make([]byte, int(dataSize))
	if _, err := io.ReadFull(limit, txData); err != nil {
		return nil, err
	}
	var lockTime [nativeXAPLockTimeSize]byte
	if _, err := io.ReadFull(limit, lockTime[:]); err != nil {
		return nil, err
	}
	lock := littleEndian.Uint32(lockTime[:])
	if (pureAscend || syntax.move != nil) && lock != 0 {
		return nil, ErrInvalidNativeXAPFrame
	}
	return &MsgTx{
		Version: version, TxIn: prefix.Inputs, TxOut: outputs, LockTime: lock,
		nativeXAP: &nativeXAPFields{
			context:  NativeXAPContext{Universe: prefix.Universe, ExecChain: prefix.ExecChain},
			txData:   txData,
			semiSlot: semiSlot,
		},
	}, nil
}

// NewNativeXAPTransparentSpendBase constructs an unsigned ordinary native
// transparent spend. The existing vector codec owns the input/output and byte
// budgets; there is no proof-profile-specific input or output count here.
// This is framing only: actual predecessors, signatures, assets, fees and
// admission must still be authenticated by the corresponding validators.
func NewNativeXAPTransparentSpendBase(context NativeXAPContext, version int32,
	inputs []*TxIn, outputs []*TxOut, txData []byte, lockTime uint32, maxBytes int) (*NativeXAPFrame, error) {

	maxBytes = min(maxBytes, MaxBlockPayload)
	if !context.regtest() || version != TxVersion || len(inputs) == 0 ||
		len(outputs) == 0 || len(outputs) > nativeXAPMaxOutputs ||
		len(txData) == 0 || len(txData) > maxBytes ||
		len(inputs) > maxBytes/nativeXAPInputSize {
		return nil, ErrInvalidNativeXAPFrame
	}
	seen := make(map[OutPoint]struct{}, len(inputs))
	for _, in := range inputs {
		if in == nil || in.PreviousOutPoint.Hash == ([32]byte{}) ||
			len(in.SignatureScript) != 0 || len(in.Witness) != 0 {
			return nil, ErrInvalidNativeXAPFrame
		}
		if _, duplicate := seen[in.PreviousOutPoint]; duplicate {
			return nil, ErrInvalidNativeXAPFrame
		}
		seen[in.PreviousOutPoint] = struct{}{}
	}
	tx := newNativeXAPTx(version, context, txData, lockTime)
	tx.TxIn, tx.TxOut = inputs, outputs
	return EncodeNativeXAPTransparentBase(tx, context, version, maxBytes)
}

// EncodeNativeXAPTransparentBase is the paired unsigned Base encoder. Unlike
// the internal identity path, it refuses to strip attached input signatures,
// witness stacks or a retained proof into an unsigned coordination item.
func EncodeNativeXAPTransparentBase(tx *MsgTx, expected NativeXAPContext, expectedVersion int32, maxBytes int) (*NativeXAPFrame, error) {
	if !tx.IsNativeXAP() || tx.IsNativeXAPSemiSpend() || !expected.regtest() ||
		tx.nativeXAP.context != expected || tx.Version != expectedVersion {
		return nil, ErrInvalidNativeXAPFrame
	}
	for _, in := range tx.TxIn {
		if in == nil || len(in.SignatureScript) != 0 || len(in.Witness) != 0 {
			return nil, ErrInvalidNativeXAPFrame
		}
	}
	return encodeNativeXAPTransparentBase(tx, expectedVersion, maxBytes)
}

// encodeNativeXAPTransparentBase constructs the exact non-witness frame from
// MsgTx, using the existing frame identity implementation. It does not
// assign or activate a version and does not include input witnesses.
func encodeNativeXAPTransparentBase(tx *MsgTx, expectedVersion int32, maxBytes int) (*NativeXAPFrame, error) {
	return encodeNativeXAPTypedFrame(tx, expectedVersion, maxBytes, nil, false)
}

func encodeNativeXAPTypedFrame(tx *MsgTx, expectedVersion int32, maxBytes int, witness []byte, pureAscend bool) (*NativeXAPFrame, error) {
	return encodeNativeXAPTypedFrameWithOutputSyntax(tx, expectedVersion, maxBytes, witness, pureAscend, nativeXAPOutputSyntax{})
}

func encodeNativeXAPTypedFrameWithOutputSyntax(tx *MsgTx, expectedVersion int32, maxBytes int, witness []byte, pureAscend bool,
	syntax nativeXAPOutputSyntax) (*NativeXAPFrame, error) {

	if !tx.IsNativeXAP() || tx.Version != expectedVersion {
		return nil, ErrInvalidNativeXAPFrame
	}
	data := tx.nativeXAP.txData
	if pureAscend && (tx.LockTime != 0 || len(data) != 0 || len(witness) != 0 || tx.IsNativeXAPSemiSpend()) {
		return nil, ErrInvalidNativeXAPFrame
	}
	if syntax.move != nil && (expectedVersion != TxVersion || pureAscend || syntax.stock || syntax.fullSlot != nil ||
		syntax.semiSlot != nil || tx.LockTime != 0 || len(data) == 0 || len(witness) != 0 || tx.IsNativeXAPSemiSpend()) {
		return nil, ErrInvalidNativeXAPFrame
	}
	retained := tx.nativeXAP.semiSlot
	if syntax.stock {
		syntax.semiSlot = retained
	}
	// Never silently rewrite an old output as slotted, or a slotted
	// output as old. A changed slot requires a new transaction, not a
	// reinterpretation of this transaction's physical output.
	if (syntax.semiSlot == nil) != (retained == nil) ||
		(retained != nil && (!nativeXAPSlottedMEnabled || !pureAscend || syntax.fullSlot != nil ||
			*syntax.semiSlot != *retained)) {
		return nil, ErrInvalidNativeXAPFrame
	}
	overhead := nativeXAPBaseHeaderSize + nativeXAPLockTimeSize + VarIntSerializeSize(uint64(len(data)))
	if maxBytes < overhead || len(data) > maxBytes-overhead {
		return nil, ErrInvalidNativeXAPFrame
	}
	remaining := maxBytes - overhead - len(data)
	if len(witness) != 0 {
		witnessPrefix := VarIntSerializeSize(uint64(len(witness)))
		if witnessPrefix > remaining || len(witness) > remaining-witnessPrefix {
			return nil, ErrInvalidNativeXAPFrame
		}
		remaining -= witnessPrefix + len(witness)
	}
	context := tx.nativeXAP.context
	prefix := NativeXAPBasePrefix{Universe: context.Universe, ExecChain: context.ExecChain, Inputs: tx.TxIn}
	var core bytes.Buffer
	if err := writeNativeXAPBaseVectors(&core, prefix, tx.TxOut, remaining, pureAscend, syntax); err != nil {
		return nil, err
	}
	if err := WriteVarBytes(&core, 0, data); err != nil {
		return nil, err
	}
	var lockTime [nativeXAPLockTimeSize]byte
	littleEndian.PutUint32(lockTime[:], tx.LockTime)
	core.Write(lockTime[:])
	return BuildNativeXAPFrame(tx.Version, core.Bytes(), witness, maxBytes, func(version int32, r io.Reader) error {
		_, err := readNativeXAPBaseCoreWithOutputSyntax(r, version, core.Len(), pureAscend, syntax)
		return err
	})
}

// parseNativeXAPPureAscendBase pins one external source family on top
// of the shared pure Anchor grammar. Neither parse path authenticates H.
func parseNativeXAPPureAscendBase(raw []byte, expected NativeXAPContext, expectedVersion int32, maxBytes int, family byte) (*MsgTx, *NativeXAPFrame, error) {
	tx, frame, err := parseNativeXAPTypedFrame(raw, expected, expectedVersion, NativeXAPBaseForm, min(maxBytes, MaxBlockPayload), true)
	if err != nil {
		return nil, nil, err
	}
	if !isNativeXAPAscendScriptFor(tx.TxIn[0].SignatureScript, family) {
		return nil, nil, ErrNativeXAPWireDisabled
	}
	return tx, frame, nil
}

func encodeNativeXAPPureAscendBase(tx *MsgTx, expected NativeXAPContext, expectedVersion int32, maxBytes int, family byte) (*NativeXAPFrame, error) {
	if !tx.IsNativeXAP() || tx.nativeXAP.context != expected || !expected.regtest() ||
		!isNativeXAPPureAscend(tx.TxIn) || !isNativeXAPAscendScriptFor(tx.TxIn[0].SignatureScript, family) {
		return nil, ErrInvalidNativeXAPFrame
	}
	return encodeNativeXAPTypedFrame(tx, expectedVersion, min(maxBytes, MaxBlockPayload), nil, true)
}

// nativeXAPBlockProjection supplies canonical bytes to the typed MsgTx
// identities, sizes and serialization within the native block budget.
// Both projections use 00 FE for a pure Anchor. A spend needs its complete
// 00 FF witness, including any retained proof, for the Full projection.
func (msg *MsgTx) nativeXAPBlockProjection(enc MessageEncoding) (*NativeXAPFrame, error) {
	if !msg.IsNativeXAP() {
		return nil, ErrInvalidNativeXAPFrame
	}
	if (enc == BaseEncoding || enc == WitnessEncoding) && isNativeXAPPureAscend(msg.TxIn) {
		return encodeNativeXAPTypedFrameWithOutputSyntax(msg, msg.Version, MaxBlockPayload, nil, true, nativeXAPOutputSyntax{stock: true})
	}
	switch enc {
	case BaseEncoding:
		return encodeNativeXAPTransparentBase(msg, msg.Version, MaxBlockPayload)
	case WitnessEncoding:
		if msg.IsNativeXAPSemiSpend() {
			witness, err := encodeNativeXAPSemiSpendWitness(msg, msg.nativeXAP.semiSpendProof[:],
				MaxBlockPayload-nativeXAPBaseHeaderSize-1)
			if err != nil {
				return nil, err
			}
			return encodeNativeXAPTypedFrame(msg, msg.Version, MaxBlockPayload, witness, false)
		}
		return EncodeNativeXAPTransparentFull(msg, msg.nativeXAP.context, msg.Version, MaxBlockPayload)
	default:
		return nil, ErrNativeXAPWireDisabled
	}
}

func (msg *MsgTx) writeNativeXAP(w io.Writer, enc MessageEncoding, offlineStripped bool) error {
	if enc == BaseEncoding && !offlineStripped && !isNativeXAPPureAscend(msg.TxIn) {
		return ErrNativeXAPWireDisabled
	}
	frame, err := msg.nativeXAPBlockProjection(enc)
	if err != nil {
		return err
	}
	return frame.WriteFull(w)
}
