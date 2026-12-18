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

// IsNativeFullMerge identifies an F payment with optional T GAS and sat funding.
// One proof covers all commitments and all distinct owner tags.
func (msg *MsgTx) IsNativeFullMerge() bool {
	if !xwire.NativeFEnabled || !msg.IsNativeXAP() || msg.IsNativeXAPSemiSpend() || len(msg.TxOut) == 0 || len(msg.TxIn) == 0 {
		return false
	}
	private := msg.TxOut
	if back := private[len(private)-1]; back != nil && back.Value > 0 {
		if len(msg.TxIn) < 2 || back.SAssets != nil || len(back.Assets) != 0 || !xwire.IsNativeXAPP2TRScript(back.PkScript) {
			return false
		}
		private = private[:len(private)-1]
	}
	// T and individually encrypted C/M receipts use local P2TR scripts.
	mixed, semi := false, false
	for len(private) > 0 {
		pay := private[0]
		if pay == nil {
			return false
		}
		if pay.SAssets != nil && pay.SAssets.Mode == PrivacyModeFull {
			break
		}
		if pay.Value != 0 || !xwire.IsNativeXAPP2TRScript(pay.PkScript) {
			return false
		}
		if s := pay.SAssets; s != nil {
			if s.Mode != PrivacyModeSemi || len(pay.Assets) != 0 || s.IsProofAnchor() || s.IsSemiReturn() {
				return false
			}
			semi = true
		} else if len(pay.Assets) == 0 {
			return false
		}
		mixed = true
		private = private[1:]
	}
	// The first input carries the F tags and proof together. Funded
	// conversions use a tag alone and a terminal proof. Output widths
	// cannot distinguish them after an F basket has been split.
	in := msg.TxIn[0]
	if in == nil {
		return false
	}
	mergeProof := len(in.Witness) == 2 && len(in.Witness[0]) != 0 &&
		len(in.Witness[0])%nativeXAPFullMoveAuthSize == 0 && len(in.Witness[1]) == nativeXAPFullMoveProofSize
	noFull := mixed && len(private) == 0
	if noFull || semi {
		if !mergeProof {
			return false
		}
	} else if len(private) == 0 {
		return false
	} else if !mixed && len(msg.TxIn) == 1 && len(msg.TxOut) <= 2 {
		// A private destruction uses the merge proof with a single
		// authenticated F source, even if it has no fee input.
		if _, burn := xwire.NativeBurnFee(msg.nativeXAP.txData); !burn {
			return false
		}
	}
	if !noFull && (len(msg.TxIn) >= 3 || len(msg.TxIn) == 2 && (mixed || len(private) > 3 || mergeProof)) {
		last := private[len(private)-1]
		if last != nil && last.SAssets == nil {
			if last.Value != 0 || len(last.Assets) != 1 || last.Assets[0].Name.Ticker != "gas" || !xwire.IsNativeXAPP2TRScript(last.PkScript) {
				return false
			}
			private = private[:len(private)-1]
		}
	}
	if !noFull && !fullMoveOutputs(private, len(private)) {
		return false
	}
	seen := make(map[OutPoint]bool, len(msg.TxIn))
	for _, in := range msg.TxIn {
		if in == nil || seen[in.PreviousOutPoint] || in.Sequence != MaxTxInSequenceNum || len(in.SignatureScript) != 0 || !validNativeXAPFullMovePrevious(in.PreviousOutPoint) {
			return false
		}
		seen[in.PreviousOutPoint] = true
	}
	return true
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
	stack := msg.TxIn[0].Witness
	if len(stack) != 2 || len(stack[1]) != nativeXAPFullMoveProofSize {
		return ErrInvalidNativeXAPFrame
	}
	// Only framing accepts either shape. The authenticated prevout
	// selects the applicable authorization and proof.
	size := len(stack[0])
	if msg.IsNativeFullMerge() {
		// The authenticated parents determine the signed suffix.
		n := len(msg.TxIn)
		for n > 1 && len(msg.TxIn[n-1].Witness) != 0 {
			if !isNativeXAPSemiSpendStack(msg.TxIn[n-1].Witness) {
				return ErrInvalidNativeXAPFrame
			}
			n--
		}
		if size == 0 || size%nativeXAPFullMoveAuthSize != 0 || size/nativeXAPFullMoveAuthSize > n {
			return ErrInvalidNativeXAPFrame
		}
		for _, in := range msg.TxIn[1:n] {
			if len(in.Witness) != 0 {
				return ErrInvalidNativeXAPFrame
			}
		}
		return nil
	}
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
