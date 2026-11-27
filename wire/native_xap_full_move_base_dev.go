//go:build xapnative

package wire

// DevNativeXAPFullMoveBase is a detached projection of one unsigned local F→F
// Base. Output and TxData own their bytes. It is not a stock MsgTx, proof or
// witness. A draft's native TxID is NativeXAPFrame.TxID().
type DevNativeXAPFullMoveBase struct {
	Previous OutPoint
	Output   *TxOut
	TxData   []byte
}

// NewDevNativeXAPFullMoveBase constructs only the isolated unsigned F→F Base
// at stock TxVersion. The caller pins the actual previous outpoint and supplies
// the authenticated ChainSlot; the codec checks the given slot, not its
// authentication. TxData is opaque nonempty bytes, not a fee policy. The
// caller must not mutate out or txData during encoding.
func NewDevNativeXAPFullMoveBase(expected NativeXAPContext, previous OutPoint,
	expectedSpendChainSlot byte, out *TxOut, txData []byte, maxBytes int) (*NativeXAPFrame, error) {

	maxBytes = min(maxBytes, MaxBlockPayload)
	const fixed = nativeXAPBaseHeaderSize + nativeXAPFullMovePrefixSize + 1 + nativeXAPLockTimeSize
	overhead := fixed + VarIntSerializeSize(uint64(len(txData)))
	if !expected.regtest() || !validNativeXAPFullMovePrevious(previous) || len(txData) == 0 ||
		maxBytes < overhead || len(txData) > maxBytes-overhead || out == nil || out.SAssets == nil {
		return nil, ErrInvalidNativeXAPFrame
	}
	outputBudget := maxBytes - overhead - len(txData)
	if nativeXAPFullLocalBodySize(len(out.SAssets.Recovery), outputBudget) == 0 {
		return nil, ErrInvalidNativeXAPFrame
	}

	tx := newNativeXAPTx(TxVersion, expected, txData, 0)
	tx.AddTxIn(NewTxIn(&previous, nil, nil))
	tx.AddTxOut(out)
	syntax := nativeXAPOutputSyntax{move: &nativeXAPFullMoveSyntax{
		context: expected, previous: previous, slot: expectedSpendChainSlot,
	}}
	return encodeNativeXAPTypedFrameWithOutputSyntax(tx, TxVersion, maxBytes, nil, false, syntax)
}

// ParseDevNativeXAPFullMoveBase consumes exactly one 00 FE draft, with no
// witness or trailing bytes. It validates the caller-pinned context, full
// previous outpoint and slot (including zero), but does not establish
// existence or spendability of that previous output or authenticate the slot.
func ParseDevNativeXAPFullMoveBase(raw []byte, expected NativeXAPContext, expectedPrevious OutPoint,
	expectedSpendChainSlot byte, maxBytes int) (DevNativeXAPFullMoveBase, *NativeXAPFrame, error) {

	syntax := nativeXAPOutputSyntax{move: &nativeXAPFullMoveSyntax{
		context: expected, previous: expectedPrevious, slot: expectedSpendChainSlot,
	}}
	tx, frame, err := parseNativeXAPTypedFrameWithOutputSyntax(raw, expected, TxVersion, NativeXAPBaseForm,
		min(maxBytes, MaxBlockPayload), false, syntax)
	if err != nil {
		return DevNativeXAPFullMoveBase{}, nil, err
	}
	return DevNativeXAPFullMoveBase{
		Previous: tx.TxIn[0].PreviousOutPoint,
		Output:   tx.TxOut[0],
		TxData:   tx.nativeXAP.txData,
	}, frame, nil
}
