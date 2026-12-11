package wire

import (
	"bytes"

	xwire "github.com/sat20-labs/xaplib/wire"
)

const (
	nativeXAPFullLockSize      = xwire.NativeXAPFullLockSize
	nativeXAPFullLocalRecovery = xwire.NativeXAPFullLocalRecovery
	nativeXAPFullLocalMinBody  = xwire.NativeXAPFullLocalMinBody
)

// All readers use the shared canonical output grammar. Named readers
// can pin one exact BTC ASCEND output mode and its slot, including zero.
// Stock block/transaction decoding only recognizes syntax: chain admission
// must independently bind the decoded slot to the verified instance.
// move is a separate, named detached profile; it is never a stock option.
type nativeXAPOutputSyntax struct {
	stock      bool
	tAnchor    bool // named transparent Anchor uses the common core
	fullSlot   *byte
	semiSlot   *byte
	basketSlot *byte
	move       *nativeXAPFullMoveSyntax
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

func DecodeNativeXAPFullLocalOutput(raw []byte, slot byte, maxBytes int) (*TxOut, error) {
	return xwire.DecodeNativeXAPFullLocalOutput(raw, slot, min(maxBytes, MaxBlockPayload))
}

// EncodeNativeXAPBTCFullLocalBase constructs a pure BTC-to-SatoshiNet regtest
// F 00 FE frame with the original commitment and recovery bytes. The caller
// supplies the independently authenticated local slot and source descriptor.
func EncodeNativeXAPBTCFullLocalBase(expected NativeXAPContext, expectedVersion int32,
	expectedSpendChainSlot byte, ascendScript []byte, selected NativeXAPBTCFullOutput, maxBytes int) (*NativeXAPFrame, error) {

	if !isNativeXAPAscendScriptFor(ascendScript, nativeXAPBitcoin) {
		return nil, ErrInvalidNativeXAPFrame
	}
	return EncodeNativeXAPFullInboundBase(expected, expectedVersion, expectedSpendChainSlot, ascendScript, selected, maxBytes)
}

// NewNativeBTCMixedFBase encodes the F receipts and their Ethereum markers
// with the same witnessless BTC Anchor framing.
func NewNativeBTCMixedFBase(expected NativeXAPContext, version int32, ascend []byte, slot byte,
	outputs []*TxOut, maxBytes int) (*NativeXAPFrame, error) {
	start := BTCETHFullD3Start(outputs)
	if !isNativeXAPAscendScriptFor(ascend, nativeXAPBitcoin) || len(outputs) != 4 || start == 0 || start == len(outputs) {
		return nil, ErrInvalidNativeXAPFrame
	}
	tx := newNativeXAPTx(version, expected, nil, 0)
	tx.AddTxIn(&TxIn{PreviousOutPoint: OutPoint{Index: AnchorTxOutIndex}, Sequence: AnchorTxOutIndex, SignatureScript: ascend})
	tx.TxOut = outputs
	return encodeNativeXAPTypedFrameWithOutputSyntax(tx, version, min(maxBytes, MaxBlockPayload),
		nil, true, nativeXAPOutputSyntax{fullSlot: &slot})
}

// EncodeNativeXAPFullInboundBase uses the same native F output for BTC- and
// ETH-sourced Anchors. A combined ETH registration may append the empty BTC
// D3 marker. Admission independently authenticates the source.
func EncodeNativeXAPFullInboundBase(expected NativeXAPContext, expectedVersion int32,
	expectedSpendChainSlot byte, ascendScript []byte, selected NativeXAPBTCFullOutput, maxBytes int,
	btcMarker ...*TxOut) (*NativeXAPFrame, error) {
	maxBytes = min(maxBytes, MaxBlockPayload)
	const overhead = nativeXAPBaseHeaderSize + nativeXAPPurePrefixSize + 1 + nativeXAPFTailBytes
	family, ok := nativeXAPAscendScriptFamily(ascendScript)
	if maxBytes < overhead || !expected.regtest() || !ok || family != nativeXAPBitcoin && family != nativeXAPEthereum {
		return nil, ErrInvalidNativeXAPFrame
	}
	outputBudget := maxBytes - overhead
	recovery, err := xwire.PackNativeXAPFullRecovery(selected.Ephemeral, selected.Ciphertext, selected.Tag, outputBudget)
	if err != nil {
		return nil, err
	}
	tx := newNativeXAPTx(expectedVersion, expected, nil, 0)
	tx.AddTxIn(&TxIn{PreviousOutPoint: OutPoint{Index: AnchorTxOutIndex}, Sequence: AnchorTxOutIndex,
		SignatureScript: bytes.Clone(ascendScript)})
	out, err := xwire.NewNativeXAPFullLocalOutput(selected.Commitment, expectedSpendChainSlot, recovery, outputBudget)
	if err != nil {
		return nil, err
	}
	tx.AddTxOut(out)
	if len(btcMarker) != 0 {
		if len(btcMarker) != 1 || family != nativeXAPEthereum || !IsEmptyBTCXAPD3(btcMarker[0]) {
			return nil, ErrInvalidNativeXAPFrame
		}
		tx.AddTxOut(NewTxOut(0, nil, bytes.Clone(btcMarker[0].PkScript)))
	}
	return encodeNativeXAPTypedFrameWithOutputSyntax(tx, expectedVersion, maxBytes, nil, true,
		nativeXAPOutputSyntax{fullSlot: &expectedSpendChainSlot})
}

// ParseNativeXAPBTCFullLocalBase accepts only the commitment-lock F Base and
// the caller's independently authenticated slot. It does not verify Bitcoin
// evidence, the commitment's canonical field encoding, proof or spendability.
func ParseNativeXAPBTCFullLocalBase(raw []byte, expected NativeXAPContext,
	expectedVersion int32, expectedSpendChainSlot byte, maxBytes int) (NativeXAPBTCFullAnchor, *NativeXAPFrame, error) {

	a, frame, err := ParseNativeXAPFullInboundBase(raw, expected, expectedVersion, expectedSpendChainSlot, maxBytes)
	if err == nil && !isNativeXAPAscendScriptFor(a.AscendScript, nativeXAPBitcoin) {
		return NativeXAPBTCFullAnchor{}, nil, ErrInvalidNativeXAPFrame
	}
	return a, frame, err
}

// ParseNativeXAPFullInboundBase checks a canonical witnessless F Anchor and
// its authenticated local slot. The caller still verifies source evidence.
func ParseNativeXAPFullInboundBase(raw []byte, expected NativeXAPContext,
	expectedVersion int32, expectedSpendChainSlot byte, maxBytes int) (NativeXAPBTCFullAnchor, *NativeXAPFrame, error) {
	tx, frame, err := parseNativeXAPTypedFrameWithOutputSyntax(raw, expected, expectedVersion, NativeXAPBaseForm,
		min(maxBytes, MaxBlockPayload), true, nativeXAPOutputSyntax{fullSlot: &expectedSpendChainSlot})
	if err != nil {
		return NativeXAPBTCFullAnchor{}, nil, err
	}
	return NativeXAPBTCFullAnchor{AscendScript: tx.TxIn[0].SignatureScript, Output: tx.TxOut[0]}, frame, nil
}
