package wire

import (
	"bytes"
	"io"

	"github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	xwire "github.com/sat20-labs/xaplib/wire"
)

const (
	nativeXAPOutPointSize = chainhash.HashSize + 4
	nativeXAPInputSize    = 1 + nativeXAPOutPointSize + 4 // CompactSize(36), OutPoint, Sequence
	nativeXAPContextSize  = 32 + 2
	// The shared XAP ChainTag writes the family byte then the network byte.
	nativeXAPBitcoin    = 0
	nativeXAPSatoshiNet = 1
	nativeXAPEthereum   = 2
	nativeXAPRegtest    = 2

	// Stock ASCEND uses one minimal data push for family/network and
	// display-order host H, followed by four OP_0 (N/A) fields.
	nativeXAPOriginSize          = 2 + chainhash.HashSize
	nativeXAPAscendScriptSize    = 1 + nativeXAPOriginSize + 4
	nativeXAPAnchorPayScriptSize = xwire.NativeXAPP2TRScriptSize
	nativeXAPPurePrefixSize      = nativeXAPContextSize + 1 + nativeXAPInputSize + 1 + nativeXAPAscendScriptSize

	nativeXAPFullMovePrefixSize = nativeXAPContextSize + 1 + nativeXAPInputSize
	nativeXAPFullMoveMinTail    = 1 + 1 + nativeXAPLockTimeSize // CompactSize, nonempty TxData, LockTime

	nativeXAPOutputPublic = xwire.OutputPublic
	nativeXAPMaxOutputs = xwire.MaxTxOutputs
	nativeXAPMinPublicOutput = xwire.NativeXAPMinPublicOutput
)

// NativeXAPBasePrefix is the decided core prefix immediately after the
// native Version and 00 FE/FF frame header. ExecChain uses the common
// family/network byte order, identical to the external-host transaction context.
// This is not a complete core or a separately hashable transaction.
type NativeXAPBasePrefix struct {
	Universe  [32]byte
	ExecChain [2]byte
	Inputs    []*TxIn
}

// ReadNativeXAPBasePrefix reads the context and input vector without
// consuming outputs, TxData, LockTime or witness. Ordinary references
// contain only the long OutPoint and Sequence. The sole stock ASCEND
// sentinel instead retains its canonical input script in the Base. This
// is only a prefix; the complete transaction profile and source evidence
// must be checked separately. maxBytes bounds this prefix.
func ReadNativeXAPBasePrefix(r io.Reader, maxBytes int) (NativeXAPBasePrefix, error) {
	var zero NativeXAPBasePrefix
	if r == nil || maxBytes < nativeXAPContextSize+1+nativeXAPInputSize {
		return zero, ErrInvalidNativeXAPFrame
	}
	limit := &io.LimitedReader{R: r, N: int64(maxBytes)}
	var prefix NativeXAPBasePrefix
	ctx, err := xwire.ReadContext(limit)
	if err != nil {
		return zero, err
	}
	prefix.Universe = ctx.Universe
	prefix.ExecChain, err = xwire.EncodeChainTag(ctx.Chain)
	if err != nil {
		return zero, err
	}
	context := NativeXAPContext{Universe: prefix.Universe, ExecChain: prefix.ExecChain}
	if !context.regtest() {
		return zero, ErrInvalidNativeXAPFrame
	}
	buf := binarySerializer.Borrow()
	defer binarySerializer.Return(buf)
	count, err := ReadVarIntBuf(limit, 0, buf)
	if err != nil || count == 0 || count > uint64(limit.N/nativeXAPInputSize) {
		return zero, ErrInvalidNativeXAPFrame
	}
	// Do not allocate a full input array based only on a declared count.
	for i := uint64(0); i < count; i++ {
		n, err := ReadVarIntBuf(limit, 0, buf)
		if err != nil || n != nativeXAPOutPointSize {
			return zero, ErrInvalidNativeXAPFrame
		}
		in := new(TxIn)
		if err := readOutPointBuf(limit, 0, 0, &in.PreviousOutPoint, buf); err != nil {
			return zero, err
		}
		ascend := isNativeXAPAscendInput(in)
		if ascend {
			if count != 1 || limit.N < 1+nativeXAPAscendScriptSize+4 {
				return zero, ErrInvalidNativeXAPFrame
			}
			script, err := ReadVarBytesBuf(limit, 0, buf, nativeXAPAscendScriptSize, "native XAP ASCEND script")
			if _, known := nativeXAPAscendScriptFamily(script); err != nil || !known {
				return zero, ErrInvalidNativeXAPFrame
			}
			in.SignatureScript = script
		}
		if _, err := io.ReadFull(limit, buf[:4]); err != nil {
			return zero, err
		}
		in.Sequence = littleEndian.Uint32(buf[:4])
		if ascend && in.Sequence != AnchorTxOutIndex {
			return zero, ErrInvalidNativeXAPFrame
		}
		prefix.Inputs = append(prefix.Inputs, in)
	}
	return prefix, nil
}

func isNativeXAPAscendInput(in *TxIn) bool {
	return in != nil && in.PreviousOutPoint == (OutPoint{Index: AnchorTxOutIndex})
}

// This selects the virtual-input shape only, not the asset protocol or
// whether the script, source evidence or outputs are valid.
func isNativeXAPPureAscend(inputs []*TxIn) bool {
	return len(inputs) == 1 && isNativeXAPAscendInput(inputs[0])
}

// nativeXAPAscendScriptFamily recognizes only the existing minimal
// five-push envelope and the two supported regtest source tags. The family
// selects the detached codec shape, not the asset protocol or authenticity.
func nativeXAPAscendScriptFamily(script []byte) (byte, bool) {
	const hStart = 1 + 2
	const hEnd = hStart + chainhash.HashSize
	if len(script) != nativeXAPAscendScriptSize || script[0] != nativeXAPOriginSize ||
		script[2] != nativeXAPRegtest || ([chainhash.HashSize]byte)(script[hStart:hEnd]) == ([chainhash.HashSize]byte{}) ||
		([4]byte)(script[hEnd:]) != ([4]byte{}) {
		return 0, false
	}
	family := script[1]
	return family, family == nativeXAPBitcoin || family == nativeXAPEthereum
}

func isNativeXAPAscendScriptFor(script []byte, expectedFamily byte) bool {
	family, known := nativeXAPAscendScriptFamily(script)
	return known && family == expectedFamily
}

// The first detached Anchor profiles use a standard, ordinary P2TR script.
// The x-only key and the binding to the original payment are verified later.
func isNativeXAPAnchorPaymentScript(script []byte) bool {
	return xwire.IsNativeXAPP2TRScript(script)
}

// WriteNativeXAPBasePrefix writes the same canonical prefix. Only the
// sole stock ASCEND input has a Base SignatureScript; ordinary inputs
// have no script placeholder. No input witness is silently dropped.
func WriteNativeXAPBasePrefix(w io.Writer, prefix NativeXAPBasePrefix, maxBytes int) error {
	return writeNativeXAPBasePrefix(w, prefix, maxBytes, false)
}

func writeNativeXAPBasePrefix(w io.Writer, prefix NativeXAPBasePrefix, maxBytes int, stripWitness bool) error {
	count := len(prefix.Inputs)
	overhead := nativeXAPContextSize + VarIntSerializeSize(uint64(count))
	if count == 0 || maxBytes < overhead || count > (maxBytes-overhead)/nativeXAPInputSize {
		return ErrInvalidNativeXAPFrame
	}
	for _, in := range prefix.Inputs {
		if in == nil || (!stripWitness && len(in.Witness) != 0) {
			return ErrInvalidNativeXAPFrame
		}
		if isNativeXAPAscendInput(in) {
			_, known := nativeXAPAscendScriptFamily(in.SignatureScript)
			if count != 1 || in.Sequence != AnchorTxOutIndex || len(in.Witness) != 0 || !known ||
				maxBytes-overhead-nativeXAPInputSize < 1+nativeXAPAscendScriptSize {
				return ErrInvalidNativeXAPFrame
			}
		} else if len(in.SignatureScript) != 0 {
			return ErrInvalidNativeXAPFrame
		}
	}
	context := NativeXAPContext{Universe: prefix.Universe, ExecChain: prefix.ExecChain}
	if err := writeNativeXAPContext(w, context); err != nil {
		return err
	}
	buf := binarySerializer.Borrow()
	defer binarySerializer.Return(buf)
	if err := WriteVarIntBuf(w, 0, uint64(count), buf); err != nil {
		return err
	}
	for _, in := range prefix.Inputs {
		if err := WriteVarIntBuf(w, 0, nativeXAPOutPointSize, buf); err != nil {
			return err
		}
		if isNativeXAPAscendInput(in) {
			// Reuse the stock input body including its script length and
			// exact envelope, so the source H remains in the Base bytes.
			if err := writeTxInBuf(w, 0, 0, in, buf); err != nil {
				return err
			}
			continue
		}
		if err := writeOutPointBuf(w, 0, 0, &in.PreviousOutPoint, buf); err != nil {
			return err
		}
		littleEndian.PutUint32(buf[:4], in.Sequence)
		if _, err := w.Write(buf[:4]); err != nil {
			return err
		}
	}
	return nil
}

// Native ticker, Decimal, and transparent output rules are protocol-owned.
func ReadNativeXAPTransparentTicker(r io.Reader) (string, error) {
	return xwire.ReadNativeXAPTransparentTicker(r)
}

func WriteNativeXAPTransparentTicker(w io.Writer, ticker string) error {
	return xwire.WriteNativeXAPTransparentTicker(w, ticker)
}

func ReadNativeXAPTransparentAmount(r io.Reader, precision uint8) (common.Decimal, error) {
	return xwire.ReadNativeXAPTransparentAmount(r, precision)
}

func WriteNativeXAPTransparentAmount(w io.Writer, amount *common.Decimal, precision uint8) error {
	return xwire.WriteNativeXAPTransparentAmount(w, amount, precision)
}

func CheckNativeXAPTransparentOutput(out *TxOut, precisions map[string]uint8) error {
	return xwire.CheckNativeXAPTransparentOutput(out, precisions)
}

func validNativeXAPFullMovePrevious(previous OutPoint) bool {
	return previous.Hash != ([32]byte{}) && previous.Index < nativeXAPMaxOutputs
}

func (move *nativeXAPFullMoveSyntax) matchesPrefix(prefix NativeXAPBasePrefix) bool {
	if prefix.Universe != move.context.Universe || prefix.ExecChain != move.context.ExecChain ||
		len(prefix.Inputs) != 1 || !validNativeXAPFullMovePrevious(move.previous) {
		return false
	}
	in := prefix.Inputs[0]
	return in != nil && in.PreviousOutPoint == move.previous &&
		in.Sequence == MaxTxInSequenceNum && len(in.SignatureScript) == 0 && len(in.Witness) == 0
}

// readNativeXAPBaseVectors reads the common prefix and one flat output
// vector. It validates framing, not source evidence or asset authorization.
func readNativeXAPBaseVectors(limit *io.LimitedReader, pureAscend bool, syntax nativeXAPOutputSyntax) (NativeXAPBasePrefix, []*TxOut, *byte, error) {
	var zero NativeXAPBasePrefix
	if limit.N < nativeXAPMinPublicOutput {
		return zero, nil, nil, ErrInvalidNativeXAPFrame
	}
	prefixBudget := int(limit.N)
	if pureAscend {
		prefixBudget = min(prefixBudget, nativeXAPPurePrefixSize)
	} else if syntax.move != nil {
		prefixBudget = min(prefixBudget, nativeXAPFullMovePrefixSize)
	}
	prefix, err := ReadNativeXAPBasePrefix(limit, prefixBudget)
	if err != nil {
		return zero, nil, nil, err
	}
	// Never reinterpret a stock ASCEND as a transparent spend, or a
	// regular unsigned input as the witnessless Anchor exception.
	if isNativeXAPPureAscend(prefix.Inputs) != pureAscend {
		return zero, nil, nil, ErrNativeXAPWireDisabled
	}
	if syntax.move != nil && !syntax.move.matchesPrefix(prefix) {
		return zero, nil, nil, ErrInvalidNativeXAPFrame
	}
	buf := binarySerializer.Borrow()
	defer binarySerializer.Return(buf)
	count, err := ReadVarIntBuf(limit, 0, buf)
	if err != nil || count == 0 || count > nativeXAPMaxOutputs || count > uint64(limit.N/nativeXAPMinPublicOutput) {
		return zero, nil, nil, ErrInvalidNativeXAPFrame
	}
	if syntax.move != nil {
		if count != 1 || limit.N < nativeXAPFullMoveMinTail {
			return zero, nil, nil, ErrInvalidNativeXAPFrame
		}
		// Leave enough room for the required nonempty TxData and LockTime
		// before trusting the output length or allocating recovery.
		output := &io.LimitedReader{R: limit, N: limit.N - nativeXAPFullMoveMinTail}
		out, err := readNativeXAPFullLocalOutput(output, buf, syntax.move.slot, false)
		if err != nil {
			return zero, nil, nil, err
		}
		return prefix, []*TxOut{out}, nil, nil
	}
	if pureAscend {
		if count != 1 {
			return zero, nil, nil, ErrInvalidNativeXAPFrame
		}
		// The prefix already checked the complete original source script.
		switch prefix.Inputs[0].SignatureScript[1] {
		case nativeXAPBitcoin:
			out, semiSlot, err := readNativeXAPPureBTCInboundOutput(limit, buf, prefix.ExecChain, syntax)
			if err != nil {
				return zero, nil, nil, err
			}
			return prefix, []*TxOut{out}, semiSlot, nil
		case nativeXAPEthereum:
			if syntax.fullSlot != nil || syntax.semiSlot != nil {
				return zero, nil, nil, ErrInvalidNativeXAPFrame
			}
			out, err := readNativeXAPTransparentOutput(limit, buf)
			if err != nil || !isNativeXAPETHInboundTOutput(out) {
				return zero, nil, nil, ErrInvalidNativeXAPFrame
			}
			return prefix, []*TxOut{out}, nil, nil
		default:
			return zero, nil, nil, ErrNativeXAPWireDisabled
		}
	}
	var outputs []*TxOut
	assetBearing := false
	for i := uint64(0); i < count; i++ {
		out, err := readNativeXAPTransparentOutput(limit, buf)
		if err != nil {
			return zero, nil, nil, err
		}
		outputs = append(outputs, out)
		assetBearing = assetBearing || len(out.Assets) != 0
	}
	if !assetBearing {
		return zero, nil, nil, ErrInvalidNativeXAPFrame
	}
	return prefix, outputs, nil, nil
}

func readNativeXAPTransparentOutput(r *io.LimitedReader, buf []byte) (*TxOut, error) {
	return xwire.ReadNativeXAPTransparentOutput(r, buf)
}

func readNativeXAPTransparentOutputAfterTag(r *io.LimitedReader, buf []byte) (*TxOut, error) {
	return xwire.ReadNativeXAPTransparentOutputAfterTag(r, buf)
}

// writeNativeXAPBaseVectors writes the common prefix and output vector.
// The byte budget includes any bytes already in raw.
func writeNativeXAPBaseVectors(raw *bytes.Buffer, prefix NativeXAPBasePrefix, outputs []*TxOut, maxBytes int,
	pureAscend bool, syntax nativeXAPOutputSyntax) error {

	if maxBytes < raw.Len() {
		return ErrInvalidNativeXAPFrame
	}
	if isNativeXAPPureAscend(prefix.Inputs) != pureAscend {
		return ErrNativeXAPWireDisabled
	}
	if syntax.move != nil && !syntax.move.matchesPrefix(prefix) {
		return ErrInvalidNativeXAPFrame
	}
	if err := writeNativeXAPBasePrefix(raw, prefix, maxBytes-raw.Len(), true); err != nil {
		return err
	}
	if syntax.move != nil {
		if len(outputs) != 1 || raw.Len() >= maxBytes {
			return ErrInvalidNativeXAPFrame
		}
		raw.WriteByte(1) // canonical CompactSize of the sole actual output
		return writeNativeXAPFullLocalOutput(raw, outputs[0], &syntax.move.slot, maxBytes-raw.Len())
	}
	if pureAscend {
		if len(outputs) != 1 || raw.Len() >= maxBytes {
			return ErrInvalidNativeXAPFrame
		}
		// The prefix writer already checked the complete source script.
		switch prefix.Inputs[0].SignatureScript[1] {
		case nativeXAPBitcoin:
			out := outputs[0]
			if out == nil ||
				(syntax.fullSlot != nil && (out.SAssets == nil || out.SAssets.Mode != PrivacyModeFull)) ||
				(syntax.semiSlot != nil && (out.SAssets == nil || out.SAssets.Mode != PrivacyModeSemi)) {
				return ErrInvalidNativeXAPFrame
			}
			if out.SAssets == nil {
				if !isNativeXAPETHInboundTOutput(out) {
					return ErrInvalidNativeXAPFrame
				}
				return writeNativeXAPTransparentOutputs(raw, outputs, maxBytes)
			}
			raw.WriteByte(1) // canonical CompactSize of the sole actual output
			switch out.SAssets.Mode {
			case PrivacyModeSemi:
				return writeNativeXAPBTCInboundMOutput(raw, out, maxBytes-raw.Len(), prefix.ExecChain, syntax.semiSlot)
			case PrivacyModeFull:
				if syntax.fullSlot != nil || (syntax.stock && len(out.PkScript) == nativeXAPFullLockSize) {
					return writeNativeXAPFullLocalOutput(raw, out, syntax.fullSlot, maxBytes-raw.Len())
				}
				return writeNativeXAPBTCFullOutput(raw, out, maxBytes-raw.Len(), prefix.ExecChain)
			default:
				return ErrInvalidNativeXAPFrame
			}
		case nativeXAPEthereum:
			if syntax.fullSlot != nil || syntax.semiSlot != nil || !isNativeXAPETHInboundTOutput(outputs[0]) {
				return ErrInvalidNativeXAPFrame
			}
		default:
			return ErrNativeXAPWireDisabled
		}
	}
	return writeNativeXAPTransparentOutputs(raw, outputs, maxBytes)
}

// WriteNativeXAPOutputs writes the exact ordered transparent output vector
// (CompactSize count and typed output frames), without selecting any signing
// mode or authenticating asset definitions. Legacy or unsupported shapes fail.
func (msg *MsgTx) WriteNativeXAPOutputs(w io.Writer, maxBytes int) error {
	if w == nil || !msg.IsNativeXAP() || isNativeXAPPureAscend(msg.TxIn) {
		return ErrInvalidNativeXAPFrame
	}
	var raw bytes.Buffer
	if err := writeNativeXAPTransparentOutputs(&raw, msg.TxOut, maxBytes); err != nil {
		return err
	}
	return writeNativeXAPProjection(w, raw.Bytes())
}

func writeNativeXAPTransparentOutputs(raw *bytes.Buffer, outputs []*TxOut, maxBytes int) error {
	return xwire.WriteNativeXAPTransparentOutputs(raw, outputs, maxBytes)
}

func writeNativeXAPTransparentOutput(w *bytes.Buffer, out *TxOut, maxBytes int, buf []byte) error {
	return xwire.WriteNativeXAPTransparentOutput(w, out, maxBytes, buf)
}
