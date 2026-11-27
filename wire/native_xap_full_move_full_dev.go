//go:build xapnative

package wire

import (
	"bytes"
	"io"
)

const (
	devNativeXAPFullMoveAuthSize     = 32
	devNativeXAPFullMoveProofSize    = 128
	devNativeXAPFullMoveWitnessSize  = 1 + 1 + devNativeXAPFullMoveAuthSize + 1 + devNativeXAPFullMoveProofSize
	devNativeXAPFullMoveFullOverhead = 1 + devNativeXAPFullMoveWitnessSize // one-byte CompactSize(163)
)

// DevNativeXAPFullMoveWitness is the detached, stock vin-0 stack: an
// authorization tag followed by a compact proof. It is not a proof verdict.
type DevNativeXAPFullMoveWitness struct {
	AuthTag [devNativeXAPFullMoveAuthSize]byte
	Proof   [devNativeXAPFullMoveProofSize]byte
}

func readDevNativeXAPFullMoveCore(r io.Reader, version int32, expected NativeXAPContext,
	previous OutPoint, slot byte, coreSize int) (*MsgTx, error) {

	if version != TxVersion {
		return nil, ErrInvalidNativeXAPFrame
	}
	syntax := nativeXAPOutputSyntax{move: &nativeXAPFullMoveSyntax{context: expected, previous: previous, slot: slot}}
	return readNativeXAPBaseCoreWithOutputSyntax(r, version, coreSize, false, syntax)
}

// BuildDevNativeXAPFullMove adds the two stock witness items to the exact
// canonical 00 FE Base. No ordinary encoder, node path or spend policy
// selects this profile. The caller owns predecessor and proof validation.
func BuildDevNativeXAPFullMove(base []byte, expected NativeXAPContext, previous OutPoint,
	slot byte, witness DevNativeXAPFullMoveWitness, maxBytes int) (*NativeXAPFrame, error) {

	maxBytes = min(maxBytes, MaxBlockPayload)
	if maxBytes < nativeXAPBaseHeaderSize+devNativeXAPFullMoveFullOverhead ||
		len(base) > maxBytes-devNativeXAPFullMoveFullOverhead {
		return nil, ErrInvalidNativeXAPFrame
	}
	draft, checked, err := ParseDevNativeXAPFullMoveBase(base, expected, previous, slot,
		maxBytes-devNativeXAPFullMoveFullOverhead)
	if err != nil {
		return nil, err
	}
	tx := newNativeXAPTx(TxVersion, expected, nil, 0)
	tx.AddTxIn(NewTxIn(&draft.Previous, nil, TxWitness{witness.AuthTag[:], witness.Proof[:]}))
	stack, err := encodeNativeXAPInputWitnesses(tx, devNativeXAPFullMoveWitnessSize)
	if err != nil || len(stack) != devNativeXAPFullMoveWitnessSize {
		return nil, ErrInvalidNativeXAPFrame
	}
	checkedBase := checked.BaseBytes()
	core := checkedBase[nativeXAPBaseHeaderSize:]
	full, err := BuildNativeXAPFrame(TxVersion, core, stack, maxBytes, func(version int32, r io.Reader) error {
		_, err := readDevNativeXAPFullMoveCore(r, version, expected, previous, slot, len(core))
		return err
	})
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(full.BaseBytes(), checkedBase) {
		return nil, ErrInvalidNativeXAPFrame
	}
	return full, nil
}

// ParseDevNativeXAPFullMove reads exactly one detached 00 FF frame with a
// canonical F-to-F core and exactly two stock vin-0 witness items. BaseBytes
// on its returned frame owns the exact bytes used for DEFAULT, not a second
// caller-supplied draft. TxData remains opaque at the wire layer.
func ParseDevNativeXAPFullMove(raw []byte, expected NativeXAPContext, previous OutPoint,
	slot byte, maxBytes int) (DevNativeXAPFullMoveBase, DevNativeXAPFullMoveWitness, *NativeXAPFrame, error) {

	var draft DevNativeXAPFullMoveBase
	var witness DevNativeXAPFullMoveWitness
	maxBytes = min(maxBytes, MaxBlockPayload)
	baseSize := len(raw) - devNativeXAPFullMoveFullOverhead
	if !expected.regtest() || len(raw) > maxBytes || baseSize <= nativeXAPBaseHeaderSize ||
		raw[4] != TxFlagMarker || raw[5] != nativeXAPFullMarker || raw[baseSize] != devNativeXAPFullMoveWitnessSize {
		return draft, witness, nil, ErrInvalidNativeXAPFrame
	}
	var tx *MsgTx
	frame, err := ParseNativeXAPFrame(raw, len(raw), func(version int32, r io.Reader) error {
		var err error
		// Stop at the fixed suffix. The shared framer receives exactly the
		// already-checked WLen byte, not a length from the core.
		coreSize := baseSize - nativeXAPBaseHeaderSize
		core := &io.LimitedReader{R: r, N: int64(coreSize)}
		tx, err = readDevNativeXAPFullMoveCore(core, version, expected, previous, slot, coreSize)
		if err == nil && core.N != 0 {
			return ErrInvalidNativeXAPFrame
		}
		return err
	})
	if err != nil {
		return draft, witness, nil, err
	}
	if frame.BaseSize() != baseSize || frame.WitnessSize() != devNativeXAPFullMoveWitnessSize {
		return draft, witness, nil, ErrInvalidNativeXAPFrame
	}
	if err := decodeNativeXAPFullWitness(tx, frame, false); err != nil {
		return draft, witness, nil, err
	}
	stack := tx.TxIn[0].Witness
	if len(stack) != 2 || len(stack[0]) != len(witness.AuthTag) || len(stack[1]) != len(witness.Proof) {
		return draft, witness, nil, ErrInvalidNativeXAPFrame
	}
	copy(witness.AuthTag[:], stack[0])
	copy(witness.Proof[:], stack[1])
	draft = DevNativeXAPFullMoveBase{Previous: tx.TxIn[0].PreviousOutPoint, Output: tx.TxOut[0], TxData: tx.nativeXAP.txData}
	return draft, witness, frame, nil
}
