//go:build rpctest || xapnative

package wire

const nativeXAPSlottedMEnabled = true
const nativeXAPFullMoveEnabled = true

// NewNativeXAPBTCInboundMSlottedBase constructs the existing BTC Anchor FE
// with one explicit local M slot. The caller supplies the authenticated slot,
// including zero, and the original source fields. Syntax is not admission.
func NewNativeXAPBTCInboundMSlottedBase(expected NativeXAPContext, expectedVersion int32,
	ascendScript, pkScript []byte, selected NativeXAPBTCInboundMOutput, expectedSpendChainSlot byte,
	maxBytes int) (*MsgTx, *NativeXAPFrame, error) {

	if !isNativeXAPAscendScriptFor(ascendScript, nativeXAPBitcoin) {
		return nil, nil, ErrInvalidNativeXAPFrame
	}
	return NewNativeInboundMBase(expected, expectedVersion, ascendScript, pkScript, selected, expectedSpendChainSlot, maxBytes)
}

// ParseNativeXAPBTCInboundMSlottedBase consumes one exact BTC Anchor FE,
// requiring the M output's slot to match the independently verified slot.
// Neither a legacy output nor a malformed new output is reinterpreted.
func ParseNativeXAPBTCInboundMSlottedBase(raw []byte, expected NativeXAPContext, expectedVersion int32,
	expectedSpendChainSlot byte, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {

	tx, frame, err := ParseNativeInboundMBase(raw, expected, expectedVersion, expectedSpendChainSlot, maxBytes)
	if err != nil || !isNativeXAPAscendScriptFor(tx.TxIn[0].SignatureScript, nativeXAPBitcoin) {
		return nil, nil, ErrInvalidNativeXAPFrame
	}
	return tx, frame, nil
}

// EncodeNativeXAPBTCInboundMSlottedBase writes only a transaction originally
// built or parsed with the same explicit M slot. It never upgrades a legacy
// transaction or changes the already encoded slot and physical output ID.
func EncodeNativeXAPBTCInboundMSlottedBase(tx *MsgTx, expected NativeXAPContext, expectedVersion int32,
	expectedSpendChainSlot byte, maxBytes int) (*NativeXAPFrame, error) {

	if tx == nil || !isNativeXAPPureAscend(tx.TxIn) || !isNativeXAPAscendScriptFor(tx.TxIn[0].SignatureScript, nativeXAPBitcoin) {
		return nil, ErrInvalidNativeXAPFrame
	}
	return EncodeNativeInboundMBase(tx, expected, expectedVersion, expectedSpendChainSlot, maxBytes)
}

// EncodeDevNativeXAPSemiLocalOutput writes one canonical M output using the
// very same codec as the transaction writer. This checks only the slot and
// field syntax, not the source, proof or ownership.
func EncodeDevNativeXAPSemiLocalOutput(out *TxOut, expectedSpendChainSlot byte, maxBytes int) ([]byte, error) {
	return encodeNativeXAPBTCInboundMOutput(out, &expectedSpendChainSlot, maxBytes)
}

// DecodeDevNativeXAPSemiLocalOutput consumes exactly one M output under the
// caller's authenticated slot. The returned fields own their bytes.
func DecodeDevNativeXAPSemiLocalOutput(raw []byte, expectedSpendChainSlot byte, maxBytes int) (*TxOut, error) {
	if len(raw) > min(maxBytes, MaxBlockPayload) {
		return nil, ErrInvalidNativeXAPFrame
	}
	out, consumed, err := DecodeDevNativeXAPSemiLocalOutputPrefix(raw, expectedSpendChainSlot, maxBytes)
	if err != nil || consumed != len(raw) {
		return nil, ErrInvalidNativeXAPFrame
	}
	return out, nil
}

// DecodeDevNativeXAPSemiLocalOutputPrefix consumes one canonical M output
// under the caller's authenticated slot. It leaves subsequent journal bytes
// to their enclosing decoder and does not fall back to the old grammar.
func DecodeDevNativeXAPSemiLocalOutputPrefix(raw []byte, expectedSpendChainSlot byte, maxBytes int) (*TxOut, int, error) {
	return decodeNativeXAPBTCInboundMOutput(raw, &expectedSpendChainSlot, maxBytes)
}
