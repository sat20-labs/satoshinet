package wire

import "bytes"

// ParseNativeXAPTransparentFull reads exactly one Full frame under an
// explicitly selected native T transport profile. Its detached frame gives
// TxID and WitnessID, not proof of inclusion, tier or spend authorization.
func ParseNativeXAPTransparentFull(raw []byte, expected NativeXAPContext, expectedVersion int32, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {
	return parseNativeXAPTypedFrame(raw, expected, expectedVersion, NativeXAPFullForm, maxBytes, false)
}

func decodeNativeXAPFullWitness(tx *MsgTx, frame *NativeXAPFrame, allowSemiSpend bool) error {
	rawWitness := frame.WitnessBytes()
	witness := bytes.NewReader(rawWitness)
	if err := readNativeXAPInputWitnesses(witness, tx); err != nil {
		return err
	}
	if witness.Len() != 0 {
		// ReadNativeXAPFrame already bounded this witness to WLen. The
		// canonical stacks for all Base inputs have been consumed: only
		// their residual in this frame can be the transaction proof.
		if !allowSemiSpend || witness.Len() != NativeXAPSemiSpendProofSize {
			return ErrNativeXAPWireDisabled
		}
		proof := rawWitness[len(rawWitness)-NativeXAPSemiSpendProofSize:]
		if err := checkNativeXAPSemiSpendWitness(tx, proof); err != nil {
			return err
		}
		owned := new([NativeXAPSemiSpendProofSize]byte)
		copy(owned[:], proof)
		tx.nativeXAP.semiSpendProof = owned
		return nil
	}
	if !tx.HasWitness() {
		return errSuperfluousWitnessRecord
	}
	return nil
}

// EncodeNativeXAPTransparentFull appends only the same ordered ordinary
// input stacks. Version and the shared non-witness core are identical to
// Base; the supplied context and version must match exactly. It never
// activates ordinary MsgTx serialization or verifies input signatures.
func EncodeNativeXAPTransparentFull(tx *MsgTx, expected NativeXAPContext, expectedVersion int32, maxBytes int) (*NativeXAPFrame, error) {
	if !tx.IsNativeXAP() || tx.IsNativeXAPSemiSpend() || !expected.regtest() ||
		tx.nativeXAP.context != expected || tx.Version != expectedVersion || maxBytes <= nativeXAPBaseHeaderSize {
		return nil, ErrInvalidNativeXAPFrame
	}
	// Reserve the frame header and at least one byte of witness length.
	// The common frame writer checks the exact combined byte budget.
	witness, err := encodeNativeXAPInputWitnesses(tx, maxBytes-nativeXAPBaseHeaderSize-1)
	if err != nil {
		return nil, err
	}
	if !tx.HasWitness() {
		return nil, errSuperfluousWitnessRecord
	}
	return encodeNativeXAPTypedFrame(tx, expectedVersion, maxBytes, witness, false)
}
