package wire

import (
	"bytes"
	"io"

	xwire "github.com/sat20-labs/xaplib/wire"
)

const (
	nativeXAPBTCFullMode = xwire.NativeXAPFullMode // wire discriminator, not the in-memory PrivacyMode value
	nativeXAPFullLock    = 0x00 // exactly one OP_FALSE, not an empty or payment script

	nativeXAPFWordBytes   = xwire.NativeXAPFWordBytes
	nativeXAPFFixedBytes  = 3 * nativeXAPFWordBytes // commitment, ephemeral key, tag
	nativeXAPFMinCipher   = xwire.NativeXAPFMinCipher // encrypted owner, seed and two packed fields
	nativeXAPFHeaderBytes = 1 + 2                   // F mode and varbytes(OP_FALSE)
	nativeXAPFMinBody     = nativeXAPFHeaderBytes + nativeXAPFFixedBytes + nativeXAPFMinCipher
	nativeXAPFTailBytes   = 1 + nativeXAPLockTimeSize // empty TxData and zero LockTime
	nativeXAPFMinCore     = nativeXAPPurePrefixSize + 1 + 1 + 1 + nativeXAPFMinBody + nativeXAPFTailBytes
)

// NativeXAPBTCFullOutput is the opaque selected F descriptor and receiver
// recovery group from the BTC source. The caller owns authentication of
// that original and comparison of all these bytes. No recipient key or
// opening is used by this codec.
type NativeXAPBTCFullOutput struct {
	Commitment [nativeXAPFWordBytes]byte
	Ephemeral  [nativeXAPFWordBytes]byte
	Ciphertext []byte
	Tag        [nativeXAPFWordBytes]byte
}

// NativeXAPBTCFullAnchor is a detached syntax projection, not a stock
// MsgTx. Its Output has zero Value, no TxAssets or Disclosure, and F
// SAssets.Recovery holds exactly Epk || receiver ciphertext || tag.
type NativeXAPBTCFullAnchor struct {
	AscendScript []byte
	Output       *TxOut
}

// EncodeNativeXAPBTCFullBase constructs a detached 00 FE BTC-to-SatoshiNet
// regtest F frame using the common pure ASCEND syntax. It confers no admission.
func EncodeNativeXAPBTCFullBase(expected NativeXAPContext, expectedVersion int32, ascendScript []byte,
	selected NativeXAPBTCFullOutput, maxBytes int) (*NativeXAPFrame, error) {
	maxBytes = min(maxBytes, MaxBlockPayload)
	if !expected.regtest() || !isNativeXAPAscendScriptFor(ascendScript, nativeXAPBitcoin) ||
		maxBytes < nativeXAPBaseHeaderSize+nativeXAPFMinCore || len(selected.Ciphertext) > maxBytes ||
		!nativeXAPFRecoveryFits(len(selected.Ciphertext)) {
		return nil, ErrInvalidNativeXAPFrame
	}

	bodyLen := nativeXAPFHeaderBytes + nativeXAPFFixedBytes + len(selected.Ciphertext)
	suffix := 1 + 1 + VarIntSerializeSize(uint64(bodyLen)) + bodyLen + nativeXAPFTailBytes
	if suffix > maxBytes-nativeXAPBaseHeaderSize-nativeXAPPurePrefixSize {
		return nil, ErrInvalidNativeXAPFrame
	}
	recovery := make([]byte, 0, 2*nativeXAPFWordBytes+len(selected.Ciphertext))
	recovery = append(recovery, selected.Ephemeral[:]...)
	recovery = append(recovery, selected.Ciphertext...)
	recovery = append(recovery, selected.Tag[:]...)
	tx := newNativeXAPTx(expectedVersion, expected, nil, 0)
	tx.AddTxIn(&TxIn{PreviousOutPoint: OutPoint{Index: AnchorTxOutIndex}, Sequence: AnchorTxOutIndex,
		SignatureScript: bytes.Clone(ascendScript)})
	tx.AddTxOut(&TxOut{PkScript: []byte{nativeXAPFullLock}, SAssets: &SOutput{
		Mode: PrivacyModeFull, SpendChain: uint32(expected.ExecChain[0])<<8 | uint32(expected.ExecChain[1]),
		Commitment: selected.Commitment, Recovery: recovery,
	}})
	return encodeNativeXAPPureAscendBase(tx, expected, expectedVersion, maxBytes, nativeXAPBitcoin)
}

// ParseNativeXAPBTCFullBase accepts exactly one detached F Base frame. It
// does not verify Bitcoin evidence, proof, ownership, fees or spendability.
func ParseNativeXAPBTCFullBase(raw []byte, expected NativeXAPContext, expectedVersion int32, maxBytes int) (NativeXAPBTCFullAnchor, *NativeXAPFrame, error) {
	tx, frame, err := parseNativeXAPPureAscendBase(raw, expected, expectedVersion, maxBytes, nativeXAPBitcoin)
	if err != nil {
		return NativeXAPBTCFullAnchor{}, nil, err
	}
	if nativeXAPBTCInboundMode(tx) != PrivacyModeFull {
		return NativeXAPBTCFullAnchor{}, nil, ErrInvalidNativeXAPFrame
	}
	return NativeXAPBTCFullAnchor{AscendScript: tx.TxIn[0].SignatureScript, Output: tx.TxOut[0]}, frame, nil
}

// EncodeNativeXAPBTCFullOutput writes just the canonical local regtest F
// output TLV, not a transaction, source proof or spend authorization.
func EncodeNativeXAPBTCFullOutput(out *TxOut, maxBytes int) ([]byte, error) {
	var raw bytes.Buffer
	if err := writeNativeXAPBTCFullOutput(&raw, out, min(maxBytes, MaxBlockPayload), [2]byte{1, 2}); err != nil {
		return nil, err
	}
	return raw.Bytes(), nil
}

// DecodeNativeXAPBTCFullOutput reads one canonical F output from a prefix.
// Its buffers are owned. The caller checks the enclosing record's EOF.
func DecodeNativeXAPBTCFullOutput(raw []byte, maxBytes int) (*TxOut, int, error) {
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
	size, err := ReadVarIntBuf(r, 0, buf)
	if err != nil || size < nativeXAPFMinBody || size > uint64(r.N) {
		return nil, 0, ErrInvalidNativeXAPFrame
	}
	// This is the output alone. Unlike the stock Base reader, there is
	// no TxData/LockTime after its bounded body.
	body := &io.LimitedReader{R: r, N: int64(size)}
	if _, err := io.ReadFull(body, buf[:1]); err != nil || buf[0] != nativeXAPBTCFullMode {
		return nil, 0, ErrInvalidNativeXAPFrame
	}
	out, err := readNativeXAPBTCFullBody(body, [2]byte{1, 2})
	if err != nil {
		return nil, 0, err
	}
	if body.N != 0 {
		return nil, 0, ErrInvalidNativeXAPFrame
	}
	return out, limit - int(r.N), nil
}

// The F group encrypts an owner and seed, followed by 256 bits per entry
// packed into 248-bit fields. Each field occupies 32 ciphertext bytes.
// Invert only the shape and reject lengths with no exact source preimage.
// Like txcore.fullNativeCount's dimension check, this needs no public count.
func nativeXAPFRecoveryFits(cipherBytes int) bool {
	return xwire.NativeXAPFRecoveryFits(cipherBytes)
}

// readNativeXAPBTCFullBody starts after the canonical outer TLV and F mode.
func readNativeXAPBTCFullBody(body *io.LimitedReader, execChain [2]byte) (*TxOut, error) {
	if !nativeXAPFRecoveryFits(int(body.N) - (nativeXAPFHeaderBytes - 1) - nativeXAPFFixedBytes) {
		return nil, ErrInvalidNativeXAPFrame
	}
	var script [2]byte
	if _, err := io.ReadFull(body, script[:]); err != nil || script != ([2]byte{1, nativeXAPFullLock}) {
		return nil, ErrInvalidNativeXAPFrame
	}
	assets := &SOutput{Mode: PrivacyModeFull, SpendChain: uint32(execChain[0])<<8 | uint32(execChain[1])}
	if _, err := io.ReadFull(body, assets.Commitment[:]); err != nil {
		return nil, err
	}
	assets.Recovery = make([]byte, int(body.N))
	if _, err := io.ReadFull(body, assets.Recovery); err != nil {
		return nil, err
	}
	return &TxOut{PkScript: []byte{nativeXAPFullLock}, SAssets: assets}, nil
}

func writeNativeXAPBTCFullOutput(w *bytes.Buffer, out *TxOut, maxBytes int, execChain [2]byte) error {
	if out == nil || out.Value != 0 || len(out.Assets) != 0 || len(out.PkScript) != 1 || out.PkScript[0] != nativeXAPFullLock ||
		maxBytes < nativeXAPFMinBody {
		return ErrInvalidNativeXAPFrame
	}
	s := out.SAssets
	if s == nil || s.Mode != PrivacyModeFull || s.SpendChain != uint32(execChain[0])<<8|uint32(execChain[1]) ||
		len(s.Disclosure) != 0 || len(s.Recovery) > maxBytes ||
		!nativeXAPFRecoveryFits(len(s.Recovery)-2*nativeXAPFWordBytes) {
		return ErrInvalidNativeXAPFrame
	}
	size := nativeXAPFHeaderBytes + len(s.Commitment) + len(s.Recovery)
	if size > maxBytes-1-VarIntSerializeSize(uint64(size)) {
		return ErrInvalidNativeXAPFrame
	}
	w.WriteByte(nativeXAPOutputSUTXO)
	if err := WriteVarInt(w, 0, uint64(size)); err != nil {
		return err
	}
	w.Write([]byte{nativeXAPBTCFullMode, 1, nativeXAPFullLock})
	w.Write(s.Commitment[:])
	w.Write(s.Recovery)
	return nil
}
