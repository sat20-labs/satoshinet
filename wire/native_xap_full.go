package wire

import "bytes"

// ParseNativeXAPTransparentFull reads exactly one Full frame under an
// explicitly selected native T transport profile. Its detached frame gives
// TxID and WitnessID, not proof of inclusion, tier or spend authorization.
func ParseNativeXAPTransparentFull(raw []byte, expected NativeXAPContext, expectedVersion int32, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {
	return parseNativeXAPTypedFrame(raw, expected, expectedVersion, NativeXAPFullForm, maxBytes, false)
}

// ParseNativeXAPSpendFull reads one complete mixed native spend. The
// transaction proof is never considered verified merely because it parses.
func ParseNativeXAPSpendFull(raw []byte, expected NativeXAPContext, expectedVersion int32, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {
	return parseNativeXAPTypedFrameWithOutputSyntax(raw, expected, expectedVersion, NativeXAPFullForm,
		min(maxBytes, MaxBlockPayload), false, nativeXAPOutputSyntax{stock: true})
}

func decodeNativeXAPFullWitness(tx *MsgTx, frame *NativeXAPFrame, allowSemiSpend bool) error {
	rawWitness := frame.WitnessBytes()
	witness := bytes.NewReader(rawWitness)
	if err := readNativeXAPInputWitnesses(witness, tx); err != nil {
		return err
	}
	// Both T -> F with T change and F -> T with F change have [F, T]
	// outputs. Only the latter uses a single tag and a trailing proof.
	tagged := len(tx.TxIn) == 1 && tx.TxIn[0] != nil && isNativeXAPFTag(tx.TxIn[0].Witness) &&
		witness.Len() == NativeXAPSemiSpendProofSize && nativeFundedFOutputs(tx)
	// Two signed inputs paying an F output with or without GAS
	// change can have the same Base as an F merge. Only the signed
	// creation has a terminal proof.
	creation := witness.Len() == NativeXAPSemiSpendProofSize && (tx.IsNativeFundedCreation() || tx.IsNativeFAllocation() || tx.IsJointFullExit())
	if tx.IsNativeXAPFullMove() && !tagged && !creation {
		if tx.Version != TxVersion || tx.LockTime != 0 || len(tx.nativeXAP.txData) == 0 ||
			tx.TxIn[0].Sequence != MaxTxInSequenceNum || !validNativeXAPFullMovePrevious(tx.TxIn[0].PreviousOutPoint) ||
			witness.Len() != 0 {
			return ErrInvalidNativeXAPFrame
		}
		return checkNativeXAPFullMoveStack(tx)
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

// EncodeNativeXAPSpendFull writes the common ordered stacks on a native
// spend. Existing enrolled F->F and M->T proof formats retain their exact
// syntax. Other mixed output shapes use the ordinary per-input stacks;
// actual supported proof relations are selected by authenticated prevouts.
func EncodeNativeXAPSpendFull(tx *MsgTx, expected NativeXAPContext, expectedVersion int32, maxBytes int) (*NativeXAPFrame, error) {
	if !tx.IsNativeXAP() || !expected.regtest() || tx.nativeXAP.context != expected ||
		tx.Version != expectedVersion || maxBytes <= nativeXAPBaseHeaderSize+1 || isNativeXAPPureAscend(tx.TxIn) {
		return nil, ErrInvalidNativeXAPFrame
	}
	if tx.IsNativeXAPSemiSpend() {
		witness, err := encodeNativeXAPSemiSpendWitness(tx, tx.nativeXAP.semiSpendProof[:], maxBytes-nativeXAPBaseHeaderSize-1)
		if err != nil {
			return nil, err
		}
		return encodeNativeXAPTypedFrameWithOutputSyntax(tx, expectedVersion, maxBytes, witness, false, nativeXAPOutputSyntax{stock: true})
	}
	if tx.IsNativeXAPFullMove() {
		if tx.Version != TxVersion || tx.LockTime != 0 || len(tx.nativeXAP.txData) == 0 ||
			tx.TxIn[0].Sequence != MaxTxInSequenceNum || !validNativeXAPFullMovePrevious(tx.TxIn[0].PreviousOutPoint) {
			return nil, ErrInvalidNativeXAPFrame
		}
		if err := checkNativeXAPFullMoveStack(tx); err != nil {
			return nil, err
		}
	}
	witness, err := encodeNativeXAPInputWitnesses(tx, maxBytes-nativeXAPBaseHeaderSize-1)
	if err != nil {
		return nil, err
	}
	if !tx.HasWitness() {
		return nil, errSuperfluousWitnessRecord
	}
	return encodeNativeXAPTypedFrameWithOutputSyntax(tx, expectedVersion, maxBytes, witness, false, nativeXAPOutputSyntax{stock: true})
}
