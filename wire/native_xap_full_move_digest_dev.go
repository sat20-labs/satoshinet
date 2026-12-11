package wire

import (
	"bytes"

	xwire "github.com/sat20-labs/xaplib/wire"
)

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
	draft, frame, err := ParseNativeFBase(raw, expected, expectedPrevious, expectedSpendChainSlot, maxBytes)
	if err != nil {
		return zero, err
	}

	// The checked frame owns the original bytes. Derive the signature
	// spans from the common core reader's real vector boundaries rather
	// than a fixed one-input prefix or a separate output codec.
	base := frame.BaseBytes()
	common, parts, err := xwire.ParseTxCoreParts(base[nativeXAPBaseHeaderSize:],
		TxVersion, maxBytes-nativeXAPBaseHeaderSize, false)
	if err != nil || len(common.TxIn) != 1 ||
		!bytes.Equal(common.TxData, draft.nativeXAP.txData) {
		return zero, ErrInvalidNativeXAPFrame
	}
	input := nativeXAPInputs(common.TxIn)[0]
	if input.PreviousOutPoint != expectedPrevious {
		return zero, ErrInvalidNativeXAPFrame
	}
	return DevNativeXAPFullMoveDigestParts{
		Version:      common.Version,
		LockTime:     common.LockTime,
		Input:        *input,
		Context:      parts.Context,
		OutputVector: parts.Outputs,
		FramedTxData: parts.FramedTxData,
	}, nil
}
