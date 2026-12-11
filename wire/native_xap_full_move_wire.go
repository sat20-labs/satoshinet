package wire

// These are the current F->F transport dimensions, not validity checks on
// the authorization tag or proof. Other proof relations may need different
// shapes; neither decoding nor hashing authorizes an input.
const (
	nativeXAPFullMoveAuthSize  = 32
	nativeXAPFullMoveProofSize = 128
)

func isNativeXAPFullMoveOutput(outputs []*TxOut) bool {
	if len(outputs) != 1 && len(outputs) != 2 {
		return false
	}
	for _, out := range outputs {
		if out == nil || out.SAssets == nil || out.SAssets.Mode != PrivacyModeFull {
			return false
		}
	}
	return true
}

// IsNativeXAPFullMove reports the confined local F-output spend syntax.
// In particular it does not establish that the previous output is F.
func (msg *MsgTx) IsNativeXAPFullMove() bool {
	return msg.IsNativeXAP() && len(msg.TxIn) == 1 && msg.TxIn[0] != nil &&
		!isNativeXAPPureAscend(msg.TxIn) && isNativeXAPFullMoveOutput(msg.TxOut)
}

func checkNativeXAPFullMoveStack(msg *MsgTx) error {
	if !msg.IsNativeXAPFullMove() || msg.IsNativeXAPSemiSpend() ||
		len(msg.TxIn) != 1 || msg.TxIn[0] == nil {
		return ErrInvalidNativeXAPFrame
	}
	stack := msg.TxIn[0].Witness
	if len(stack) != 2 || len(stack[1]) != nativeXAPFullMoveProofSize {
		return ErrInvalidNativeXAPFrame
	}
	// Only framing accepts either shape. The authenticated prevout
	// selects the applicable authorization and proof.
	size := len(stack[0])
	if size != nativeXAPFullMoveAuthSize && !(len(msg.TxOut) == 1 && (size == 64 || size == 65)) {
		return ErrInvalidNativeXAPFrame
	}
	return nil
}
