package wire

import "bytes"

const (
	devNativeXAPFullMoveAuthSize     = nativeXAPFullMoveAuthSize
	devNativeXAPFullMoveProofSize    = nativeXAPFullMoveProofSize
	devNativeXAPFullMoveWitnessSize  = 1 + 1 + devNativeXAPFullMoveAuthSize + 1 + devNativeXAPFullMoveProofSize
	devNativeXAPFullMoveFullOverhead = 1 + devNativeXAPFullMoveWitnessSize // one-byte CompactSize(163)
)

// DevNativeXAPFullMoveWitness is the detached, stock vin-0 stack: an
// authorization tag followed by a compact proof. It is not a proof verdict.
type DevNativeXAPFullMoveWitness struct {
	AuthTag [devNativeXAPFullMoveAuthSize]byte
	Proof   [devNativeXAPFullMoveProofSize]byte
}

// BuildDevNativeXAPFullMove attaches the enrolled proof relation's witness
// to the ordinary native transaction. The common codec owns all framing
// and identities; the named parser independently pins its relation shape.
func BuildDevNativeXAPFullMove(base []byte, expected NativeXAPContext, previous OutPoint,
	slot byte, witness DevNativeXAPFullMoveWitness, maxBytes int) (*NativeXAPFrame, error) {

	maxBytes = min(maxBytes, MaxBlockPayload)
	if maxBytes < nativeXAPBaseHeaderSize+devNativeXAPFullMoveFullOverhead ||
		len(base) > maxBytes-devNativeXAPFullMoveFullOverhead {
		return nil, ErrInvalidNativeXAPFrame
	}
	_, checked, err := ParseDevNativeXAPFullMoveBase(base, expected, previous, slot,
		maxBytes-devNativeXAPFullMoveFullOverhead)
	if err != nil {
		return nil, err
	}
	tx, _, err := ParseNativeXAPSpendBase(checked.BaseBytes(), expected, TxVersion, maxBytes)
	if err != nil {
		return nil, err
	}
	tx.TxIn[0].Witness = TxWitness{witness.AuthTag[:], witness.Proof[:]}
	full, err := EncodeNativeXAPSpendFull(tx, expected, TxVersion, maxBytes)
	if err != nil {
		return nil, err
	}
	if full.WitnessSize() != devNativeXAPFullMoveWitnessSize || !bytes.Equal(full.BaseBytes(), checked.BaseBytes()) {
		return nil, ErrInvalidNativeXAPFrame
	}
	return full, nil
}

// ParseDevNativeXAPFullMove uses the common bounded Full parser, then pins
// the exact enrolled one-input/one-F-output relation. No offsets are guessed
// from a fixed witness suffix or used to derive a second transaction ID.
func ParseDevNativeXAPFullMove(raw []byte, expected NativeXAPContext, previous OutPoint,
	slot byte, maxBytes int) (DevNativeXAPFullMoveBase, DevNativeXAPFullMoveWitness, *NativeXAPFrame, error) {

	var draft DevNativeXAPFullMoveBase
	var witness DevNativeXAPFullMoveWitness
	maxBytes = min(maxBytes, MaxBlockPayload)
	tx, frame, err := ParseNativeXAPSpendFull(raw, expected, TxVersion, maxBytes)
	if err != nil {
		return draft, witness, nil, err
	}
	if !tx.IsNativeXAPFullMove() || tx.IsNativeXAPSemiSpend() ||
		frame.WitnessSize() != devNativeXAPFullMoveWitnessSize {
		return draft, witness, nil, ErrInvalidNativeXAPFrame
	}
	draft, checked, err := ParseDevNativeXAPFullMoveBase(frame.BaseBytes(), expected, previous, slot, maxBytes)
	if err != nil {
		return draft, witness, nil, err
	}
	if checked.TxID() != frame.TxID() {
		return draft, witness, nil, ErrInvalidNativeXAPFrame
	}
	stack := tx.TxIn[0].Witness
	if len(stack) != 2 || len(stack[0]) != len(witness.AuthTag) || len(stack[1]) != len(witness.Proof) {
		return draft, witness, nil, ErrInvalidNativeXAPFrame
	}
	copy(witness.AuthTag[:], stack[0])
	copy(witness.Proof[:], stack[1])
	return draft, witness, frame, nil
}
