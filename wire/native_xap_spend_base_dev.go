//go:build xapnative

package wire

// NewDevNativeXAPSpendBase builds the isolated ordinary M-to-T unsigned Base
// with the existing native codec. It does not authenticate previous outputs,
// construct a proof, sign, or admit the transaction. The caller must not
// mutate the input or output vectors during the call.
func NewDevNativeXAPSpendBase(expected NativeXAPContext, version int32, inputs []*TxIn,
	outputs []*TxOut, txData []byte, lockTime uint32, maxBytes int) (*NativeXAPFrame, error) {

	// Retain the existing proof relation's shape limit, not a limit of
	// the native T vector codec or unsigned transaction constructor.
	if len(inputs) > nativeXAPSemiSpendMaxInputs || len(outputs) > 2 {
		return nil, ErrInvalidNativeXAPFrame
	}
	return NewNativeXAPTransparentSpendBase(expected, version, inputs, outputs, txData, lockTime, maxBytes)
}
