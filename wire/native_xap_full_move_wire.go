package wire

import xwire "github.com/sat20-labs/xaplib/wire"

// These are the current F->F transport dimensions, not validity checks on
// the authorization tag or proof. Other proof relations may need different
// shapes; neither decoding nor hashing authorizes an input.
const (
	nativeXAPFullMoveAuthSize  = 32
	nativeXAPFullMoveProofSize = 128
)

func isNativeXAPFullMoveOutput(outputs []*TxOut) bool {
	return fullMoveOutputs(outputs, 2)
}

func fullMoveOutputs(outputs []*TxOut, limit int) bool {
	if len(outputs) == 0 || len(outputs) > limit {
		return false
	}
	for _, out := range outputs {
		if out == nil || out.SAssets == nil || out.SAssets.Mode != PrivacyModeFull {
			return false
		}
	}
	return true
}

// localBasketOutputs validates physical destinations in their signed
// order. Only a plain sat refund has a reserved position at the end.
func (msg *MsgTx) localBasketOutputs() (int, bool) {
	full := 0
	for i, o := range msg.TxOut {
		if o == nil {
			return 0, false
		}
		if o.Value != 0 {
			if o.Value < 0 || i == 0 || i != len(msg.TxOut)-1 || len(msg.TxIn) < 2 || o.SAssets != nil ||
				len(o.Assets) != 0 || !xwire.IsNativeXAPP2TRScript(o.PkScript) {
				return 0, false
			}
			continue
		}
		if s := o.SAssets; s != nil && s.Mode == PrivacyModeFull {
			if _, err := ExtractNativeXAPFullLock(o.PkScript); err != nil || len(o.Assets) != 0 || o.IsFCExitReturn() {
				return 0, false
			}
			full++
			continue
		}
		if !xwire.IsNativeXAPP2TRScript(o.PkScript) {
			return 0, false
		}
		if s := o.SAssets; s != nil {
			if s.Mode != PrivacyModeSemi || len(o.Assets) != 0 || s.IsProofAnchor() || s.IsSemiReturn() {
				return 0, false
			}
		} else if len(o.Assets) == 0 {
			return 0, false
		}
	}
	return full, len(msg.TxOut) != 0
}

// mergeVin locates the one stack containing all owner tags and the
// proof. The verifier binds this vin to the first actual F predecessor.
func (msg *MsgTx) mergeVin() int {
	vin := -1
	for i, in := range msg.TxIn {
		if in == nil {
			return -1
		}
		if len(in.Witness) != 2 {
			continue
		}
		size := len(in.Witness[0])
		if vin >= 0 || size == 0 || size%nativeXAPFullMoveAuthSize != 0 || size/nativeXAPFullMoveAuthSize > len(msg.TxIn) ||
			len(in.Witness[1]) != nativeXAPFullMoveProofSize {
			return -1
		}
		vin = i
	}
	return vin
}

// IsNativeFullMerge identifies a local F payment. A one-input F to F
// payment with up to one change output keeps its dedicated relation.
func (msg *MsgTx) IsNativeFullMerge() bool {
	if !xwire.NativeFEnabled || !msg.IsNativeXAP() || msg.IsNativeXAPSemiSpend() || len(msg.TxIn) == 0 {
		return false
	}
	full, ok := msg.localBasketOutputs()
	if !ok {
		return false
	}
	if full == len(msg.TxOut) && len(msg.TxIn) == 1 && full <= 2 {
		if _, burn := xwire.NativeBurnFee(msg.nativeXAP.txData); !burn {
			return false
		}
	}
	seen := make(map[OutPoint]bool, len(msg.TxIn))
	for _, in := range msg.TxIn {
		if in == nil || seen[in.PreviousOutPoint] || in.Sequence != MaxTxInSequenceNum || len(in.SignatureScript) != 0 || !validNativeXAPFullMovePrevious(in.PreviousOutPoint) {
			return false
		}
		seen[in.PreviousOutPoint] = true
	}
	return msg.mergeVin() >= 0 || full == len(msg.TxOut) && !msg.HasWitness()
}

// IsNativeXAPFullMove reports the local F spend syntax.
// In particular it does not establish that the previous output is F.
func (msg *MsgTx) IsNativeXAPFullMove() bool {
	return msg.IsNativeFullMerge() || msg.IsNativeXAP() && len(msg.TxIn) == 1 && msg.TxIn[0] != nil &&
		!isNativeXAPPureAscend(msg.TxIn) && (isNativeXAPFullMoveOutput(msg.TxOut) ||
		!msg.IsNativeXAPSemiSpend() && xwire.HasFChange(msg.TxOut))
}

func checkNativeXAPFullMoveStack(msg *MsgTx) error {
	if !msg.IsNativeXAPFullMove() || msg.IsNativeXAPSemiSpend() {
		return ErrInvalidNativeXAPFrame
	}
	if msg.IsNativeFullMerge() {
		vin := msg.mergeVin()
		if vin < 0 {
			return ErrInvalidNativeXAPFrame
		}
		full := 1
		for i, in := range msg.TxIn {
			if i == vin || isNativeXAPSemiSpendStack(in.Witness) {
				continue
			}
			if i < vin || len(in.Witness) != 0 {
				return ErrInvalidNativeXAPFrame
			}
			full++
		}
		if len(msg.TxIn[vin].Witness[0])/nativeXAPFullMoveAuthSize > full {
			return ErrInvalidNativeXAPFrame
		}
		return nil
	}
	stack := msg.TxIn[0].Witness
	if len(stack) != 2 || len(stack[1]) != nativeXAPFullMoveProofSize {
		return ErrInvalidNativeXAPFrame
	}
	size := len(stack[0])
	if xwire.HasFChange(msg.TxOut) {
		if size != 64 && size != 65 {
			return ErrInvalidNativeXAPFrame
		}
		return nil
	}
	if size != nativeXAPFullMoveAuthSize && !(len(msg.TxOut) == 1 && (size == 64 || size == 65)) {
		return ErrInvalidNativeXAPFrame
	}
	return nil
}
