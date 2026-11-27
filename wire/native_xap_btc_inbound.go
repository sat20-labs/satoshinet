package wire

import (
	"bytes"
	"io"

	xwire "github.com/sat20-labs/xaplib/wire"
)

const (
	nativeXAPOutputSUTXO = xwire.OutputSUTXO
	nativeXAPBTCInboundMMode = xwire.NativeXAPMMode
	nativeXAPMWordSize = xwire.NativeXAPMWordSize
	nativeXAPMFixedDataSize = xwire.NativeXAPMFixedDataSize
	nativeXAPMMinCipherSize = xwire.NativeXAPMMinCipherSize
	nativeXAPMMinOutputBody = xwire.NativeXAPMMinOutputBody
	nativeXAPMSlottedMinBody = xwire.NativeXAPMSlottedMinBody
)

// NewNativeXAPBTCInboundTBase constructs one detached pure BTC-to-SatoshiNet
// regtest T Anchor. Use only the original source's complete P2TR script and
// asset basket. This syntax helper does not authenticate either or admit R.
func NewNativeXAPBTCInboundTBase(expected NativeXAPContext, expectedVersion int32,
	ascendScript, pkScript []byte, assets TxAssets, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {

	tx := newNativeXAPTx(expectedVersion, expected, nil, 0)
	tx.AddTxIn(&TxIn{
		PreviousOutPoint: OutPoint{Index: AnchorTxOutIndex},
		SignatureScript:  ascendScript,
		Sequence:         AnchorTxOutIndex,
	})
	tx.AddTxOut(NewTxOut(0, assets, pkScript))
	frame, err := EncodeNativeXAPBTCInboundTBase(tx, expected, expectedVersion, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	return tx.Copy(), frame, nil
}

// ParseNativeXAPBTCInboundTBase accepts the exact witnessless BTC T profile,
// not BTC M/F, any other source family or an ordinary unsigned spend.
func ParseNativeXAPBTCInboundTBase(raw []byte, expected NativeXAPContext, expectedVersion int32, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {
	tx, frame, err := parseNativeXAPPureAscendBase(raw, expected, expectedVersion, maxBytes, nativeXAPBitcoin)
	if err != nil {
		return nil, nil, err
	}
	if !isNativeXAPBTCInboundT(tx) {
		return nil, nil, ErrInvalidNativeXAPFrame
	}
	return tx, frame, nil
}

// EncodeNativeXAPBTCInboundTBase is the matching pure BTC T encoder. The
// resulting TxID and WitnessID identify the actual native R, not source P:n.
func EncodeNativeXAPBTCInboundTBase(tx *MsgTx, expected NativeXAPContext, expectedVersion int32, maxBytes int) (*NativeXAPFrame, error) {
	if !isNativeXAPBTCInboundT(tx) {
		return nil, ErrInvalidNativeXAPFrame
	}
	return encodeNativeXAPPureAscendBase(tx, expected, expectedVersion, maxBytes, nativeXAPBitcoin)
}

// BTC and ETH pure T Anchors use the same zero-sat P2TR output grammar.
func isNativeXAPBTCInboundT(tx *MsgTx) bool {
	return tx != nil && len(tx.TxOut) == 1 && isNativeXAPETHInboundTOutput(tx.TxOut[0])
}

// EncodeNativeXAPBTCInboundTOutput writes one existing canonical pure BTC T
// output for local storage. It does not encode an output vector or a transaction.
func EncodeNativeXAPBTCInboundTOutput(out *TxOut, maxBytes int) ([]byte, error) {
	if !isNativeXAPETHInboundTOutput(out) {
		return nil, ErrInvalidNativeXAPFrame
	}
	var raw bytes.Buffer
	buf := binarySerializer.Borrow()
	defer binarySerializer.Return(buf)
	if err := writeNativeXAPTransparentOutput(&raw, out, min(maxBytes, MaxBlockPayload), buf); err != nil {
		return nil, err
	}
	return raw.Bytes(), nil
}

// DecodeNativeXAPBTCInboundTOutput reads one existing canonical pure BTC T
// output from a prefix. The caller checks consumption of the enclosing record.
// Output data does not alias the input.
func DecodeNativeXAPBTCInboundTOutput(raw []byte, maxBytes int) (*TxOut, int, error) {
	limit := min(len(raw), maxBytes, MaxBlockPayload)
	if limit <= 0 {
		return nil, 0, ErrInvalidNativeXAPFrame
	}
	r := &io.LimitedReader{R: bytes.NewReader(raw), N: int64(limit)}
	buf := binarySerializer.Borrow()
	defer binarySerializer.Return(buf)
	out, err := readNativeXAPTransparentOutput(r, buf)
	if err != nil {
		return nil, 0, err
	}
	if !isNativeXAPETHInboundTOutput(out) {
		return nil, 0, ErrInvalidNativeXAPFrame
	}
	return out, limit - int(r.N), nil
}

// NativeXAPBTCInboundMOutput is the selected original carrier's public M
// descriptor and receiver recovery group. The caller owns authenticating
// the source and matching the actual payment script to its commitment.
type NativeXAPBTCInboundMOutput = xwire.NativeXAPSemiOutputData

// NewNativeXAPBTCInboundMBase constructs one detached witnessless Anchor
// using the stock ASCEND input script and one actual zero-sats output. This
// encodes syntax only. It does not verify H, a BTC proof or a fee, and the
// result cannot be submitted through the ordinary transaction codec.
func NewNativeXAPBTCInboundMBase(expected NativeXAPContext, expectedVersion int32,
	ascendScript, pkScript []byte, selected NativeXAPBTCInboundMOutput, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {

	return newNativeXAPBTCInboundMBase(expected, expectedVersion, ascendScript, pkScript, selected, nil, maxBytes)
}

func newNativeXAPBTCInboundMBase(expected NativeXAPContext, expectedVersion int32,
	ascendScript, pkScript []byte, selected NativeXAPBTCInboundMOutput, slot *byte, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {

	maxBytes = min(maxBytes, MaxBlockPayload)
	if !expected.regtest() || !isNativeXAPAscendScriptFor(ascendScript, nativeXAPBitcoin) || !isNativeXAPAnchorPaymentScript(pkScript) ||
		maxBytes < nativeXAPMMinOutputBody || len(selected.Ciphertext) > maxBytes ||
		!nativeXAPMRecoveryMatches(selected.EntryCount, len(selected.Ciphertext)) {
		return nil, nil, ErrInvalidNativeXAPFrame
	}
	tx := newNativeXAPTx(expectedVersion, expected, nil, 0)
	spendChain := nativeXAPMSpendChain(expected.ExecChain)
	if slot != nil {
		value := *slot
		spendChain = uint32(value)
		tx.nativeXAP.semiSlot = &value
	}
	tx.AddTxIn(&TxIn{
		PreviousOutPoint: OutPoint{Index: AnchorTxOutIndex},
		SignatureScript:  bytes.Clone(ascendScript),
		Sequence:         AnchorTxOutIndex,
	})
	out, err := xwire.NewNativeXAPSemiOutput(pkScript, spendChain, selected, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	tx.AddTxOut(out)
	frame, err := encodeNativeXAPBTCInboundMBase(tx, expected, expectedVersion, slot, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	return tx, frame, nil
}

// ParseNativeXAPBTCInboundMBase parses exactly one detached BTC-to-SatoshiNet
// regtest M Anchor. It accepts only 00 FE with the exact local output shape
// and neither establishes source authority nor admits the transaction.
func ParseNativeXAPBTCInboundMBase(raw []byte, expected NativeXAPContext, expectedVersion int32, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {
	tx, frame, err := parseNativeXAPPureAscendBase(raw, expected, expectedVersion, maxBytes, nativeXAPBitcoin)
	if err != nil {
		return nil, nil, err
	}
	if nativeXAPBTCInboundMode(tx) != PrivacyModeSemi {
		return nil, nil, ErrInvalidNativeXAPFrame
	}
	return tx, frame, nil
}

// EncodeNativeXAPBTCInboundMBase is the paired detached encoder. The
// common prefix checks the exact stock ASCEND input and refuses even
// attached dummy witness. The resulting TxID and WitnessID are both R.
func EncodeNativeXAPBTCInboundMBase(tx *MsgTx, expected NativeXAPContext, expectedVersion int32, maxBytes int) (*NativeXAPFrame, error) {
	return encodeNativeXAPBTCInboundMBase(tx, expected, expectedVersion, nil, maxBytes)
}

func encodeNativeXAPBTCInboundMBase(tx *MsgTx, expected NativeXAPContext, expectedVersion int32,
	slot *byte, maxBytes int) (*NativeXAPFrame, error) {

	if nativeXAPBTCInboundMode(tx) != PrivacyModeSemi || !tx.IsNativeXAP() ||
		tx.nativeXAP.context != expected || !expected.regtest() || !isNativeXAPPureAscend(tx.TxIn) ||
		!isNativeXAPAscendScriptFor(tx.TxIn[0].SignatureScript, nativeXAPBitcoin) {
		return nil, ErrInvalidNativeXAPFrame
	}
	return encodeNativeXAPTypedFrameWithOutputSyntax(tx, expectedVersion, min(maxBytes, MaxBlockPayload),
		nil, true, nativeXAPOutputSyntax{semiSlot: slot})
}

// Mode selects wire syntax only. A BTC ASCEND source is authenticated later.
func nativeXAPBTCInboundMode(tx *MsgTx) PrivacyMode {
	if tx == nil || len(tx.TxOut) != 1 || tx.TxOut[0] == nil || tx.TxOut[0].SAssets == nil {
		return 0
	}
	return tx.TxOut[0].SAssets.Mode
}

// EncodeNativeXAPBTCInboundMOutput writes only the existing framed local
// regtest M output. It does not encode a transaction or confer admission.
func EncodeNativeXAPBTCInboundMOutput(out *TxOut, maxBytes int) ([]byte, error) {
	return encodeNativeXAPBTCInboundMOutput(out, nil, maxBytes)
}

func encodeNativeXAPBTCInboundMOutput(out *TxOut, slot *byte, maxBytes int) ([]byte, error) {
	var raw bytes.Buffer
	if err := writeNativeXAPBTCInboundMOutput(&raw, out, min(maxBytes, MaxBlockPayload), [2]byte{1, 2}, slot); err != nil {
		return nil, err
	}
	return raw.Bytes(), nil
}

// DecodeNativeXAPBTCInboundMOutput reads one canonical local regtest M
// output from a prefix. The caller checks consumption of its enclosing
// record or journal. Output buffers do not alias the input.
func DecodeNativeXAPBTCInboundMOutput(raw []byte, maxBytes int) (*TxOut, int, error) {
	return decodeNativeXAPBTCInboundMOutput(raw, nil, maxBytes)
}

func decodeNativeXAPBTCInboundMOutput(raw []byte, slot *byte, maxBytes int) (*TxOut, int, error) {
	limit := min(len(raw), maxBytes, MaxBlockPayload)
	if limit <= 0 {
		return nil, 0, ErrInvalidNativeXAPFrame
	}
	r := &io.LimitedReader{R: bytes.NewReader(raw), N: int64(limit)}
	buf := binarySerializer.Borrow()
	defer binarySerializer.Return(buf)
	if _, err := io.ReadFull(r, buf[:1]); err != nil || buf[0] != nativeXAPOutputSUTXO {
		return nil, 0, ErrInvalidNativeXAPFrame
	}
	out, _, err := readNativeXAPBTCInboundPrivateAfterTag(r, buf, [2]byte{1, 2}, false, nativeXAPOutputSyntax{semiSlot: slot})
	if err != nil {
		return nil, 0, err
	}
	return out, limit - int(r.N), nil
}

func nativeXAPMSpendChain(chain [2]byte) uint32 {
	return uint32(chain[0])<<8 | uint32(chain[1])
}

// The original one-member M group uses one seed field and ceil(32*n/31)
// packed fields (32 entry bytes in 31-byte limbs), each encoded in 32 bytes.
// Bound the count by the available ciphertext before performing arithmetic.
func nativeXAPMRecoveryMatches(entries uint64, cipherBytes int) bool {
	return xwire.NativeXAPMRecoveryMatches(entries, cipherBytes)
}

// The pure BTC slot selects its output grammar from the already-defined
// output tag. A failed branch is never retried as another type or as legacy.
// The extra result records the explicit M slot for exact MsgTx re-encoding.
func readNativeXAPPureBTCInboundOutput(r *io.LimitedReader, buf []byte, execChain [2]byte,
	syntax nativeXAPOutputSyntax) (*TxOut, *byte, error) {

	if _, err := io.ReadFull(r, buf[:1]); err != nil {
		return nil, nil, ErrInvalidNativeXAPFrame
	}
	switch buf[0] {
	case nativeXAPOutputPublic:
		if syntax.fullSlot != nil || syntax.semiSlot != nil {
			return nil, nil, ErrInvalidNativeXAPFrame
		}
		out, err := readNativeXAPTransparentOutputAfterTag(r, buf)
		if err != nil || !isNativeXAPETHInboundTOutput(out) {
			return nil, nil, ErrInvalidNativeXAPFrame
		}
		return out, nil, nil
	case nativeXAPOutputSUTXO:
		return readNativeXAPBTCInboundPrivateAfterTag(r, buf, execChain, true, syntax)
	default:
		return nil, nil, ErrInvalidNativeXAPFrame
	}
}

// This is the same bounded output reader for a standalone M output and the
// BTC ASCEND transaction. Only the latter enables F and has a Base tail.
func readNativeXAPBTCInboundPrivateAfterTag(r *io.LimitedReader, buf []byte, execChain [2]byte,
	allowF bool, syntax nativeXAPOutputSyntax) (*TxOut, *byte, error) {

	size, err := ReadVarIntBuf(r, 0, buf)
	minBody := nativeXAPMMinOutputBody
	if allowF {
		minBody = min(minBody, nativeXAPFMinBody)
	}
	if err != nil || size < uint64(minBody) || size > uint64(r.N) {
		return nil, nil, ErrInvalidNativeXAPFrame
	}
	body := &io.LimitedReader{R: r, N: int64(size)}
	if _, err := io.ReadFull(body, buf[:1]); err != nil {
		return nil, nil, ErrInvalidNativeXAPFrame
	}
	switch buf[0] {
	case nativeXAPBTCInboundMMode:
		if syntax.fullSlot != nil || size < nativeXAPMMinOutputBody {
			break
		}
		// The original M body is odd-sized: 36 fixed mode/script bytes,
		// one odd-width CompactSize count, and whole 32-byte words. The
		// explicit slot makes the new body even. This is a dispatch,
		// not a probe or a fallback after an invalid body.
		if size&1 == 0 {
			if !nativeXAPSlottedMEnabled || (!syntax.stock && syntax.semiSlot == nil) ||
				size < nativeXAPMSlottedMinBody || (allowF && r.N-body.N < nativeXAPFTailBytes) {
				break
			}
			if _, err := io.ReadFull(body, buf[:1]); err != nil ||
				(syntax.semiSlot != nil && buf[0] != *syntax.semiSlot) {
				return nil, nil, ErrInvalidNativeXAPFrame
			}
			slot := buf[0]
			out, err := readNativeXAPBTCInboundMBody(body, buf, uint32(slot))
			if err != nil {
				return nil, nil, err
			}
			return out, &slot, nil
		}
		if syntax.semiSlot == nil {
			out, err := readNativeXAPBTCInboundMBody(body, buf, nativeXAPMSpendChain(execChain))
			return out, nil, err
		}
	case nativeXAPBTCFullMode:
		// Preserve the pure Base tail budget. The body length selects exactly
		// one F grammar: legacy 99+32*k or local 101+32*k. Each reader then
		// checks the exact script and valid recovery size, without fallback.
		if !allowF || syntax.semiSlot != nil || r.N < nativeXAPFTailBytes || body.N > r.N-nativeXAPFTailBytes {
			break
		}
		switch size % nativeXAPFWordBytes {
		case (nativeXAPFHeaderBytes + nativeXAPFFixedBytes) % nativeXAPFWordBytes:
			if syntax.fullSlot == nil {
				out, err := readNativeXAPBTCFullBody(body, execChain)
				return out, nil, err
			}
		case nativeXAPFullLocalFixedBody % nativeXAPFWordBytes:
			if syntax.stock || syntax.fullSlot != nil {
				out, err := readNativeXAPFullLocalBody(body, syntax.fullSlot)
				return out, nil, err
			}
		}
	}
	return nil, nil, ErrInvalidNativeXAPFrame
}

func readNativeXAPBTCInboundMBody(body *io.LimitedReader, _ []byte, spendChain uint32) (*TxOut, error) {
	return xwire.ReadNativeXAPSemiBody(body, spendChain)
}

func writeNativeXAPBTCInboundMOutput(w *bytes.Buffer, out *TxOut, maxBytes int, execChain [2]byte, slot *byte) error {
	spendChain := nativeXAPMSpendChain(execChain)
	if slot != nil {
		if !nativeXAPSlottedMEnabled {
			return ErrInvalidNativeXAPFrame
		}
		spendChain = uint32(*slot)
	}
	return xwire.WriteNativeXAPSemiOutput(w, out, maxBytes, spendChain, slot)
}
