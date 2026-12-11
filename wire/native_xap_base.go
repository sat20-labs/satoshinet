package wire

import (
	"bytes"
	"io"

	xwire "github.com/sat20-labs/xaplib/wire"
)

const (
	nativeXAPBaseHeaderSize = 6 // Version, 00 FE
	nativeXAPLockTimeSize   = xwire.LockTimeSize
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

// NativeXAPSemiSpendChainSlot reports the explicit slot of the single
// M Anchor output. Zero with true is a real slot. This is syntax only;
// callers must still authenticate it against the instance independently.
func (msg *MsgTx) NativeXAPSemiSpendChainSlot() (byte, bool) {
	if !msg.IsNativeXAP() || !isNativeXAPPureAscend(msg.TxIn) ||
		len(msg.TxOut) == 0 || msg.TxOut[0] == nil {
		return 0, false
	}
	if len(msg.TxOut) != 1 {
		family, _ := nativeXAPAscendScriptFamily(msg.TxIn[0].SignatureScript)
		if !hasNativeETHBTCTail(msg.TxOut, family) {
			return 0, false
		}
	}
	out := msg.TxOut[0].SAssets
	if out == nil || out.Mode != PrivacyModeSemi || out.SpendChain > 255 {
		return 0, false
	}
	return byte(out.SpendChain), true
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
	return xwire.WriteTxData(w, msg.nativeXAP.txData, maxBytes)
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

// ParseNativeXAPSpendBase reads a canonical unsigned mixed native spend.
// A pure Anchor or witnessed transaction is never accepted as a draft.
func ParseNativeXAPSpendBase(raw []byte, expected NativeXAPContext, expectedVersion int32, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {
	return parseNativeXAPTypedFrameWithOutputSyntax(raw, expected, expectedVersion, NativeXAPBaseForm,
		min(maxBytes, MaxBlockPayload), false, nativeXAPOutputSyntax{stock: true})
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
		pureAscend || syntax.stock || syntax.tAnchor || syntax.fullSlot != nil || syntax.semiSlot != nil) {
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
	tx, frame, err := readNativeXAPFrameAfterHeader(r, header, maxBytes, pureAscend, syntax.stock, syntax)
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
	common, err := xwire.ReadTxCore(limit, version, pureAscend)
	if err != nil {
		return nil, err
	}
	tag, err := xwire.EncodeChainTag(common.Context.Chain)
	if err != nil {
		return nil, err
	}
	prefix := NativeXAPBasePrefix{Universe: common.Context.Universe, ExecChain: tag, Inputs: nativeXAPInputs(common.TxIn)}
	if pureAscend {
		if err := checkNativeXAPCommonAnchor(prefix, common.TxOut, syntax); err != nil {
			return nil, err
		}
		if len(common.TxData) != 0 || common.LockTime != 0 {
			return nil, ErrInvalidNativeXAPFrame
		}
	} else {
		if err := checkNativeXAPSpendShape(prefix, common.TxOut, syntax); err != nil {
			return nil, err
		}
		if syntax.move != nil &&
			(version != TxVersion || len(common.TxData) == 0 || common.LockTime != 0) {
			return nil, ErrInvalidNativeXAPFrame
		}
	}
	return &MsgTx{
		Version: common.Version, TxIn: prefix.Inputs, TxOut: common.TxOut, LockTime: common.LockTime,
		nativeXAP: &nativeXAPFields{
			context: NativeXAPContext{Universe: prefix.Universe, ExecChain: prefix.ExecChain},
			txData:  common.TxData,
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

	return newNativeXAPSpendBase(context, version, inputs, outputs, txData, lockTime, maxBytes, nativeXAPOutputSyntax{})
}

// NewNativeXAPSpendBase constructs one canonical unsigned MsgTx with any
// supported T/M/F output combination. It is not an admission or fee check.
// Private syntax is still gated by the existing development configuration.
func NewNativeXAPSpendBase(context NativeXAPContext, version int32,
	inputs []*TxIn, outputs []*TxOut, txData []byte, lockTime uint32, maxBytes int) (*NativeXAPFrame, error) {
	return newNativeXAPSpendBase(context, version, inputs, outputs, txData, lockTime, maxBytes, nativeXAPOutputSyntax{stock: true})
}

func newNativeXAPSpendBase(context NativeXAPContext, version int32,
	inputs []*TxIn, outputs []*TxOut, txData []byte, lockTime uint32, maxBytes int,
	syntax nativeXAPOutputSyntax) (*NativeXAPFrame, error) {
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
	return encodeNativeXAPTypedFrameWithOutputSyntax(tx, version, maxBytes, nil, false, syntax)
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
	if syntax.move != nil && (expectedVersion != TxVersion || pureAscend || syntax.stock || syntax.tAnchor || syntax.fullSlot != nil ||
		syntax.semiSlot != nil || tx.LockTime != 0 || len(data) == 0 || len(witness) != 0 || tx.IsNativeXAPSemiSpend()) {
		return nil, ErrInvalidNativeXAPFrame
	}
	context := tx.nativeXAP.context
	prefix := NativeXAPBasePrefix{Universe: context.Universe, ExecChain: context.ExecChain, Inputs: tx.TxIn}
	if pureAscend && syntax.stock && len(tx.TxOut) == 1 && isNativeXAPETHInboundTOutput(tx.TxOut[0]) {
		syntax.tAnchor = true
	}
	if pureAscend {
		if err := checkNativeXAPCommonAnchor(prefix, tx.TxOut, syntax); err != nil {
			return nil, err
		}
	} else if err := checkNativeXAPSpendShape(prefix, tx.TxOut, syntax); err != nil {
		return nil, err
	}
	tag, err := xwire.DecodeChainTag(context.ExecChain)
	if err != nil {
		return nil, err
	}
	common := xwire.MsgTx{
		Version: tx.Version, Context: xwire.Context{Universe: context.Universe, Chain: tag},
		TxIn: sharedNativeXAPInputs(tx.TxIn), TxOut: tx.TxOut, TxData: data, LockTime: tx.LockTime,
	}
	frame, err := common.BuildFrame(witness, maxBytes, pureAscend)
	return (*NativeXAPFrame)(frame), err
}

// parseNativeXAPPureAscendBase pins one external source family on top
// of the shared pure Anchor grammar. Neither parse path authenticates H.
func parseNativeXAPPureAscendBase(raw []byte, expected NativeXAPContext, expectedVersion int32, maxBytes int, family byte, transparent bool) (*MsgTx, *NativeXAPFrame, error) {
	tx, frame, err := parseNativeXAPTypedFrameWithOutputSyntax(raw, expected, expectedVersion, NativeXAPBaseForm,
		min(maxBytes, MaxBlockPayload), true, nativeXAPOutputSyntax{tAnchor: transparent})
	if err != nil {
		return nil, nil, err
	}
	if !isNativeXAPAscendScriptFor(tx.TxIn[0].SignatureScript, family) {
		return nil, nil, ErrNativeXAPWireDisabled
	}
	return tx, frame, nil
}

func encodeNativeXAPPureAscendBase(tx *MsgTx, expected NativeXAPContext, expectedVersion int32, maxBytes int, family byte, transparent bool) (*NativeXAPFrame, error) {
	if !tx.IsNativeXAP() || tx.nativeXAP.context != expected || !expected.regtest() ||
		!isNativeXAPPureAscend(tx.TxIn) || !isNativeXAPAscendScriptFor(tx.TxIn[0].SignatureScript, family) {
		return nil, ErrInvalidNativeXAPFrame
	}
	return encodeNativeXAPTypedFrameWithOutputSyntax(tx, expectedVersion, min(maxBytes, MaxBlockPayload), nil, true,
		nativeXAPOutputSyntax{tAnchor: transparent})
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
	syntax := nativeXAPOutputSyntax{stock: true}
	switch enc {
	case BaseEncoding:
		return encodeNativeXAPTypedFrameWithOutputSyntax(msg, msg.Version, MaxBlockPayload, nil, false, syntax)
	case WitnessEncoding:
		return EncodeNativeXAPSpendFull(msg, msg.nativeXAP.context, msg.Version, MaxBlockPayload)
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
