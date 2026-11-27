package wire

import (
	"bytes"
	"io"

	xwire "github.com/sat20-labs/xaplib/wire"
)

const (
	nativeXAPFullLockSize = xwire.NativeXAPFullLockSize
	nativeXAPFullLocalRecovery = xwire.NativeXAPFullLocalRecovery
	nativeXAPFullLocalFixedBody = xwire.NativeXAPFullLocalFixedBody
	nativeXAPFullLocalMinBody = xwire.NativeXAPFullLocalMinBody
)

// The zero value selects the original typed output grammar. Named readers
// can pin one exact BTC ASCEND output mode and its slot, including zero.
// Stock block/transaction decoding only recognizes syntax: chain admission
// must independently bind the decoded slot to the verified instance.
// move is a separate, named detached profile; it is never a stock option.
type nativeXAPOutputSyntax struct {
	stock    bool
	fullSlot *byte
	semiSlot *byte
	move     *nativeXAPFullMoveSyntax
}

type nativeXAPFullMoveSyntax struct {
	context  NativeXAPContext
	previous OutPoint
	slot     byte
}

// The protocol library owns the canonical F commitment lock and output codec.
// SatoshiNet only applies its own byte budget and the authenticated slot.
func EncodeNativeXAPFullLock(commitment [32]byte) ([]byte, error) {
	return xwire.EncodeNativeXAPFullLock(commitment)
}

func ExtractNativeXAPFullLock(lock []byte) ([32]byte, error) {
	return xwire.ExtractNativeXAPFullLock(lock)
}

func NewNativeXAPFullLocalOutput(commitment [32]byte, slot byte, recovery []byte) (*TxOut, error) {
	return xwire.NewNativeXAPFullLocalOutput(commitment, slot, recovery, MaxBlockPayload)
}

func nativeXAPFullLocalBodySize(recoveryLen, maxBytes int) int {
	return xwire.NativeXAPFullLocalBodySize(recoveryLen, min(maxBytes, MaxBlockPayload))
}

func EncodeNativeXAPFullLocalOutput(out *TxOut, slot byte, maxBytes int) ([]byte, error) {
	return xwire.EncodeNativeXAPFullLocalOutput(out, slot, min(maxBytes, MaxBlockPayload))
}

func writeNativeXAPFullLocalOutput(raw *bytes.Buffer, out *TxOut, slot *byte, maxBytes int) error {
	return xwire.WriteNativeXAPFullLocalOutput(raw, out, slot, min(maxBytes, MaxBlockPayload))
}

func DecodeNativeXAPFullLocalOutput(raw []byte, slot byte, maxBytes int) (*TxOut, error) {
	return xwire.DecodeNativeXAPFullLocalOutput(raw, slot, min(maxBytes, MaxBlockPayload))
}

func readNativeXAPFullLocalOutput(r *io.LimitedReader, buf []byte, slot byte, exact bool) (*TxOut, error) {
	return xwire.ReadNativeXAPFullLocalOutput(r, buf, slot, exact)
}

func readNativeXAPFullLocalBody(body *io.LimitedReader, slot *byte) (*TxOut, error) {
	return xwire.ReadNativeXAPFullLocalBody(body, slot)
}

// EncodeNativeXAPBTCFullLocalBase constructs a pure BTC-to-SatoshiNet regtest
// F 00 FE frame with the original commitment and recovery bytes. The caller
// supplies the independently authenticated local slot and source descriptor.
func EncodeNativeXAPBTCFullLocalBase(expected NativeXAPContext, expectedVersion int32,
	expectedSpendChainSlot byte, ascendScript []byte, selected NativeXAPBTCFullOutput, maxBytes int) (*NativeXAPFrame, error) {

	maxBytes = min(maxBytes, MaxBlockPayload)
	const overhead = nativeXAPBaseHeaderSize + nativeXAPPurePrefixSize + 1 + nativeXAPFTailBytes
	if maxBytes < overhead || !expected.regtest() || !isNativeXAPAscendScriptFor(ascendScript, nativeXAPBitcoin) {
		return nil, ErrInvalidNativeXAPFrame
	}
	outputBudget := maxBytes - overhead
	if len(selected.Ciphertext) > outputBudget ||
		nativeXAPFullLocalBodySize(nativeXAPFullLocalRecovery+len(selected.Ciphertext), outputBudget) == 0 {
		return nil, ErrInvalidNativeXAPFrame
	}
	recovery := make([]byte, 0, nativeXAPFullLocalRecovery+len(selected.Ciphertext))
	recovery = append(recovery, selected.Ephemeral[:]...)
	recovery = append(recovery, selected.Ciphertext...)
	recovery = append(recovery, selected.Tag[:]...)
	tx := newNativeXAPTx(expectedVersion, expected, nil, 0)
	tx.AddTxIn(&TxIn{PreviousOutPoint: OutPoint{Index: AnchorTxOutIndex}, Sequence: AnchorTxOutIndex,
		SignatureScript: bytes.Clone(ascendScript)})
	out, err := xwire.NewNativeXAPFullLocalOutput(selected.Commitment, expectedSpendChainSlot, recovery, outputBudget)
	if err != nil {
		return nil, err
	}
	tx.AddTxOut(out)
	return encodeNativeXAPTypedFrameWithOutputSyntax(tx, expectedVersion, maxBytes, nil, true,
		nativeXAPOutputSyntax{fullSlot: &expectedSpendChainSlot})
}

// ParseNativeXAPBTCFullLocalBase accepts only the commitment-lock F Base and
// the caller's independently authenticated slot. It does not verify Bitcoin
// evidence, the commitment's canonical field encoding, proof or spendability.
func ParseNativeXAPBTCFullLocalBase(raw []byte, expected NativeXAPContext,
	expectedVersion int32, expectedSpendChainSlot byte, maxBytes int) (NativeXAPBTCFullAnchor, *NativeXAPFrame, error) {

	tx, frame, err := parseNativeXAPTypedFrameWithOutputSyntax(raw, expected, expectedVersion, NativeXAPBaseForm,
		min(maxBytes, MaxBlockPayload), true, nativeXAPOutputSyntax{fullSlot: &expectedSpendChainSlot})
	if err != nil {
		return NativeXAPBTCFullAnchor{}, nil, err
	}
	return NativeXAPBTCFullAnchor{AscendScript: tx.TxIn[0].SignatureScript, Output: tx.TxOut[0]}, frame, nil
}
