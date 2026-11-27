//go:build xapnative

package wire

import "bytes"

// DevNativeXAPFullMoveDigestParts contains owned, checked Base fields. The
// three byte spans are the original context, output vector and framed TxData,
// not re-encodings. The caller must still authenticate the previous output
// and expected slot before using these fields for an authorization digest.
type DevNativeXAPFullMoveDigestParts struct {
	Version      int32
	LockTime     uint32
	Input        TxIn
	Context      []byte
	OutputVector []byte
	FramedTxData []byte
}

// ParseDevNativeXAPFullMoveDigestParts derives digest spans only after the
// named F Base parser checks the entire frame and the supplied context,
// previous outpoint and slot. It never accepts a stock or witnessed frame.
func ParseDevNativeXAPFullMoveDigestParts(raw []byte, expected NativeXAPContext, expectedPrevious OutPoint,
	expectedSpendChainSlot byte, maxBytes int) (DevNativeXAPFullMoveDigestParts, error) {

	var zero DevNativeXAPFullMoveDigestParts
	draft, frame, err := ParseDevNativeXAPFullMoveBase(raw, expected, expectedPrevious, expectedSpendChainSlot, maxBytes)
	if err != nil {
		return zero, err
	}

	// The strict decoder built this owned copy, compared it against raw
	// and checked EOF. No other caller can retain a view of this frame.
	base := frame.BaseBytes()
	const contextStart = nativeXAPBaseHeaderSize
	const contextEnd = contextStart + nativeXAPContextSize
	core := bytes.NewReader(base[contextStart:])
	prefix, err := ReadNativeXAPBasePrefix(core, nativeXAPFullMovePrefixSize)
	if err != nil || len(prefix.Inputs) != 1 || prefix.Inputs[0] == nil ||
		prefix.Inputs[0].PreviousOutPoint != draft.Previous {
		return zero, ErrInvalidNativeXAPFrame
	}
	outputStart := len(base) - core.Len()
	dataEnd := len(base) - nativeXAPLockTimeSize
	dataLen := len(draft.TxData)
	dataStart := dataEnd - dataLen - VarIntSerializeSize(uint64(dataLen))
	if outputStart != contextStart+nativeXAPFullMovePrefixSize || dataStart <= outputStart {
		return zero, ErrInvalidNativeXAPFrame
	}
	data := bytes.NewReader(base[dataStart:dataEnd])
	n, err := ReadVarInt(data, 0)
	if err != nil || n != uint64(dataLen) || data.Len() != dataLen ||
		!bytes.Equal(base[dataEnd-dataLen:dataEnd], draft.TxData) {
		return zero, ErrInvalidNativeXAPFrame
	}
	return DevNativeXAPFullMoveDigestParts{
		Version:      int32(littleEndian.Uint32(base[:4])),
		LockTime:     littleEndian.Uint32(base[dataEnd:]),
		Input:        *prefix.Inputs[0],
		Context:      base[contextStart:contextEnd:contextEnd],
		OutputVector: base[outputStart:dataStart:dataStart],
		FramedTxData: base[dataStart:dataEnd:dataEnd],
	}, nil
}
