package wire

import (
	"bytes"
	"io"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// NativeXAPSemiSpendProofSize is the existing compact BN254 proof width
// (32-byte A, 64-byte B, 32-byte C). This codec checks only its framing.
const NativeXAPSemiSpendProofSize = 128

const (
	nativeXAPSemiSpendCountOffset = nativeXAPBaseHeaderSize + nativeXAPContextSize
	nativeXAPSemiSpendDefaultLen  = 64
	nativeXAPSemiSpendAll         = 0x01
	nativeXAPSemiSpendMinStack    = 1 + 1 + nativeXAPSemiSpendDefaultLen // stack count, item length, signature
)

// NativeXAPSemiSpendFull owns a native semi-spend Full frame and its original
// input stacks. This type records only syntax; the caller must resolve the
// actual mature native inputs and authenticate all signatures, the proof,
// and the transaction's effects. The common MsgTx retains the proof.
type NativeXAPSemiSpendFull struct {
	frame  *NativeXAPFrame
	stacks []TxWitness
}

func (f *NativeXAPSemiSpendFull) BaseBytes() []byte         { return f.frame.BaseBytes() }
func (f *NativeXAPSemiSpendFull) FullBytes() []byte         { return f.frame.FullBytes() }
func (f *NativeXAPSemiSpendFull) TxID() chainhash.Hash      { return f.frame.TxID() }
func (f *NativeXAPSemiSpendFull) WitnessID() chainhash.Hash { return f.frame.WitnessID() }

// ProofBytes returns a detached copy of the terminal proof bytes. Canonical
// point decoding and proof verification are the proof layer's responsibility.
func (f *NativeXAPSemiSpendFull) ProofBytes() []byte {
	witness := f.frame.WitnessBytes()
	return bytes.Clone(witness[len(witness)-NativeXAPSemiSpendProofSize:])
}

// InputWitnesses returns detached copies of the original ordered vin stacks.
// A caller may separately parse BaseBytes with the unsigned native reader.
func (f *NativeXAPSemiSpendFull) InputWitnesses() []TxWitness {
	stacks := make([]TxWitness, len(f.stacks))
	for i, stack := range f.stacks {
		if len(stack) > 0 {
			stacks[i] = TxWitness{bytes.Clone(stack[0])}
		}
	}
	return stacks
}

// ParseNativeXAPSemiSpendFull consumes a single exact detached frame. Full
// contains the ordinary Base core, followed by CompactSize(WLen) and W.
// W is one original stack per Base vin followed immediately by one fixed
// proof; there is no second length, mode tag, envelope or legacy fallback.
func ParseNativeXAPSemiSpendFull(raw []byte, expected NativeXAPContext, expectedVersion int32, maxBytes int) (*NativeXAPSemiSpendFull, error) {
	maxBytes = min(maxBytes, MaxBlockPayload)
	count := nativeXAPSemiSpendInputCount(raw, nativeXAPFullMarker, maxBytes)
	if count == 0 || !expected.regtest() {
		return nil, ErrInvalidNativeXAPFrame
	}
	minWitness := NativeXAPSemiSpendProofSize + count*nativeXAPSemiSpendMinStack - 32
	maxWitness := NativeXAPSemiSpendProofSize + count*(nativeXAPSemiSpendMinStack+1)
	r := bytes.NewReader(raw)
	var tx *MsgTx
	frame, err := ReadNativeXAPFrame(r, len(raw), func(version int32, core io.Reader) error {
		if version != expectedVersion {
			return ErrInvalidNativeXAPFrame
		}
		parsed, err := readNativeXAPBaseCoreWithOutputSyntax(core, version, len(raw)-nativeXAPBaseHeaderSize, false, nativeXAPOutputSyntax{stock: true})
		if err != nil || !isNativeXAPSemiSpendBase(parsed, expected, count) {
			return ErrInvalidNativeXAPFrame
		}
		if nativeJointFExit(parsed) {
			minWitness = NativeXAPSemiSpendProofSize + count + 1 + nativeXAPFullMoveAuthSize
		}
		// The common core reader is unbuffered. Tighten the remaining
		// budget before ReadNativeXAPFrame allocates the witness payload.
		if r.Len() < nativeXAPSemiSpendFramedSize(minWitness) || r.Len() > nativeXAPSemiSpendFramedSize(maxWitness) {
			return ErrInvalidNativeXAPFrame
		}
		tx = parsed
		return nil
	})
	if err != nil || r.Len() != 0 || !frame.MatchesFull(raw) {
		return nil, ErrInvalidNativeXAPFrame
	}
	rawWitness := frame.WitnessBytes()
	if len(rawWitness) < minWitness || len(rawWitness) > maxWitness {
		return nil, ErrInvalidNativeXAPFrame
	}
	// Reserve the entire terminal proof so a malformed stack item cannot
	// consume its bytes. Read the bounded prefix to exact EOF.
	prefix := bytes.NewReader(rawWitness[:len(rawWitness)-NativeXAPSemiSpendProofSize])
	if err := readNativeXAPInputWitnesses(prefix, tx); err != nil || prefix.Len() != 0 {
		return nil, ErrInvalidNativeXAPFrame
	}
	if err := checkNativeXAPSemiSpendWitness(tx, rawWitness[len(rawWitness)-NativeXAPSemiSpendProofSize:]); err != nil {
		return nil, err
	}
	return newNativeXAPSemiSpendFull(tx, frame), nil
}

// EncodeNativeXAPSemiSpendFull takes the exact ordinary, unsigned native
// Base bytes, one canonical P2TR key-path stack per actual vin, and opaque
// proof bytes. It preserves the given Base identity and owns all retained
// bytes. Neither this encoder nor the detached parser admits a spend.
func EncodeNativeXAPSemiSpendFull(base []byte, stacks []TxWitness, proof []byte, expected NativeXAPContext, expectedVersion int32, maxBytes int) (*NativeXAPSemiSpendFull, error) {
	maxBytes = min(maxBytes, MaxBlockPayload)
	count := nativeXAPSemiSpendInputCount(base, nativeXAPBaseMarker, maxBytes)
	if count == 0 || len(stacks) != count || len(proof) != NativeXAPSemiSpendProofSize {
		return nil, ErrInvalidNativeXAPFrame
	}
	witnessLen := NativeXAPSemiSpendProofSize
	fullTags := 0
	for i, stack := range stacks {
		if i > 0 && len(stack) == 0 && isNativeXAPFTag(stacks[0]) {
			witnessLen++
			continue
		}
		if isNativeXAPFTag(stack) {
			fullTags++
		} else if !isNativeXAPSemiSpendStack(stack) {
			return nil, ErrInvalidNativeXAPFrame
		}
		witnessLen += 1 + 1 + len(stack[0])
	}
	if fullTags > 1 {
		return nil, ErrInvalidNativeXAPFrame
	}
	if nativeXAPSemiSpendFramedSize(witnessLen) > maxBytes-len(base) {
		return nil, ErrInvalidNativeXAPFrame
	}
	tx, baseFrame, err := ParseNativeXAPSpendBase(base, expected, expectedVersion, maxBytes)
	if err != nil || !isNativeXAPSemiSpendBase(tx, expected, count) {
		return nil, ErrInvalidNativeXAPFrame
	}
	for i, stack := range stacks {
		if len(stack) > 0 {
			tx.TxIn[i].Witness = TxWitness{bytes.Clone(stack[0])}
		}
	}
	witness, err := encodeNativeXAPSemiSpendWitness(tx, proof, witnessLen)
	if err != nil || len(witness) != witnessLen {
		return nil, ErrInvalidNativeXAPFrame
	}
	baseCore := baseFrame.BaseBytes()[nativeXAPBaseHeaderSize:]
	frame, err := BuildNativeXAPFrame(tx.Version, baseCore, witness, maxBytes,
		func(version int32, core io.Reader) error {
			_, err := readNativeXAPBaseCoreWithOutputSyntax(core, version, len(baseCore), false, nativeXAPOutputSyntax{stock: true})
			return err
		})
	if err != nil {
		return nil, err
	}
	return newNativeXAPSemiSpendFull(tx, frame), nil
}

// Read the actual canonical CompactSize input count. The common Base
// codec owns the input vector; the Full budget bounds the witness vector.
// Supported proof layouts are selected only after authenticating prevouts.
func nativeXAPSemiSpendInputCount(raw []byte, marker byte, maxBytes int) int {
	if len(raw) > maxBytes || len(raw) <= nativeXAPSemiSpendCountOffset || raw[4] != TxFlagMarker || raw[5] != marker {
		return 0
	}
	count, err := ReadVarInt(bytes.NewReader(raw[nativeXAPSemiSpendCountOffset:]), 0)
	if err != nil || count == 0 || count > uint64(maxBytes/nativeXAPInputSize) {
		return 0
	}
	return int(count)
}

func nativeXAPSemiSpendFramedSize(witnessLen int) int {
	return witnessLen + VarIntSerializeSize(uint64(witnessLen))
}

// IsNativeFAllocation identifies a local payment from ordinary P2TR
// inputs. Its T/C/M prefix (including change) precedes every F receipt.
// A possible sat refund comes last. Unsigned Base is used while signing.
func (tx *MsgTx) IsNativeFAllocation() bool {
	if !xwire.NativeFEnabled || tx == nil || !tx.IsNativeXAP() || tx.LockTime != 0 || len(tx.TxIn) == 0 || len(tx.TxOut) == 0 || len(tx.TxIn) == 1 && len(tx.TxOut) == 1 {
		return false
	}
	for _, in := range tx.TxIn {
		if in == nil || in.Sequence != MaxTxInSequenceNum || len(in.SignatureScript) != 0 || len(in.Witness) > 0 && !isNativeXAPSemiSpendStack(in.Witness) {
			return false
		}
	}
	full := false
	for i, out := range tx.TxOut {
		if out == nil {
			return false
		}
		if out.Value != 0 {
			if !full || out.Value < 0 || i != len(tx.TxOut)-1 || out.SAssets != nil || len(out.Assets) != 0 || !xwire.IsNativeXAPP2TRScript(out.PkScript) {
				return false
			}
			continue
		}
		if h := out.SAssets; h != nil && h.Mode == PrivacyModeFull {
			if _, err := ExtractNativeXAPFullLock(out.PkScript); err != nil || len(out.Assets) != 0 || out.IsFCExitReturn() {
				return false
			}
			full = true
			continue
		}
		if full || !xwire.IsNativeXAPP2TRScript(out.PkScript) {
			return false
		}
		if h := out.SAssets; h != nil {
			if len(out.Assets) > 0 || h.Mode != PrivacyModeSemi || h.IsProofAnchor() || h.IsSemiReturn() {
				return false
			}
		} else if len(out.Assets) == 0 {
			return false
		}
	}
	return full
}

func isNativeXAPSemiSpendBase(tx *MsgTx, expected NativeXAPContext, count int) bool {
	if !tx.IsNativeXAP() || tx.nativeXAP.context != expected || len(tx.TxIn) != count {
		return false
	}
	allocation := tx.IsNativeFAllocation() || tx.IsJointFullExit()
	for i, out := range tx.TxOut {
		if out == nil || out.SAssets != nil && out.SAssets.Mode != PrivacyModeSemi && !allocation &&
			!((i < len(tx.TxOut)-1 || len(tx.TxOut) == 1) && nativeFundedFOutputs(tx)) && !(i == 1 && nativeFExitChange(tx)) {
			return false
		}
	}
	seen := make(map[OutPoint]struct{}, count)
	for _, in := range tx.TxIn {
		if in == nil || in.PreviousOutPoint.Hash == (chainhash.Hash{}) || len(in.SignatureScript) != 0 {
			return false
		}
		if _, duplicate := seen[in.PreviousOutPoint]; duplicate {
			return false
		}
		seen[in.PreviousOutPoint] = struct{}{}
	}
	return true
}

// An F to T, C or M departure can have a single local F return. Only a
// full authorization tag may use this ordering in the semi-spend frame.
func nativeFExitChange(tx *MsgTx) bool {
	if !xwire.NativeFEnabled || len(tx.TxIn) == 0 || len(tx.TxOut) != 2 {
		return false
	}
	pay, back := tx.TxOut[0], tx.TxOut[1]
	if pay == nil || pay.Value != 0 ||
		back == nil || back.Value != 0 || len(back.Assets) != 0 || back.SAssets == nil || back.SAssets.Mode != PrivacyModeFull {
		return false
	}
	parse := xwire.ParsePaymentD3Script
	if pay.SAssets != nil {
		if len(pay.Assets) != 0 || pay.SAssets.Mode != PrivacyModeSemi {
			return false
		}
		if pay.SAssets.NativeTicker() != "" {
			if len(pay.SAssets.Recovery) != 64 || (len(tx.TxIn) == 1) != back.IsFCExitReturn() {
				return false
			}
			_, _, err := parse(pay.PkScript)
			return err == nil
		}
		parse = xwire.ParseSemiD3Script
	} else if len(pay.Assets) != 1 {
		return false
	}
	if _, _, err := parse(pay.PkScript); err != nil || back.IsFCExitReturn() {
		return false
	}
	_, err := ExtractNativeXAPFullLock(back.PkScript)
	return err == nil
}

func nativeFundedFOutputs(tx *MsgTx) bool {
	if xwire.NativeFEnabled && len(tx.TxIn) == 2 && len(tx.TxOut) == 1 {
		out := tx.TxOut[0]
		if out == nil || out.Value != 0 || len(out.Assets) != 0 || out.SAssets == nil || out.SAssets.Mode != PrivacyModeFull {
			return false
		}
		_, err := ExtractNativeXAPFullLock(out.PkScript)
		return err == nil
	}
	if len(tx.TxIn) == 2 && xwire.HasPaidFChange(tx.TxOut) {
		return true
	}
	n := len(tx.TxOut)
	if xwire.NativeFEnabled && (n == len(tx.TxIn)+1 || n == 2 && len(tx.TxIn) == 2) && (n == 2 || n == 3) {
		back, pay := tx.TxOut[0], tx.TxOut[1]
		if back == nil || back.SAssets == nil || back.SAssets.Mode != PrivacyModeFull || pay == nil ||
			n == 3 && (tx.TxOut[2] == nil || tx.TxOut[2].SAssets != nil) {
			return false
		}
		if pay.SAssets == nil || pay.SAssets.Mode == PrivacyModeSemi {
			return pay.Value == 0 && xwire.IsNativeXAPP2TRScript(pay.PkScript) &&
				(pay.SAssets == nil && len(pay.Assets) > 0 || pay.SAssets != nil && !pay.SAssets.IsProofAnchor() && len(pay.Assets) == 0)
		}
	}
	if len(tx.TxIn) != 2 || n != 2 && !(xwire.NativeFEnabled && n == 3) || tx.TxOut[n-1] == nil || tx.TxOut[n-1].SAssets != nil {
		return false
	}
	for _, out := range tx.TxOut[:n-1] {
		if out == nil || out.SAssets == nil || out.SAssets.Mode != PrivacyModeFull {
			return false
		}
	}
	return true
}

// IsNativeFundedCreation recognizes the local F payment and T GAS
// change, if present, for two signed T/C/M inputs. It also accepts unsigned Base
// while preparing both signatures. The actual UTXOs select the proof.
func (tx *MsgTx) IsNativeFundedCreation() bool {
	if !xwire.NativeFEnabled || tx == nil || len(tx.TxIn) != 2 || len(tx.TxOut) > 2 && !xwire.HasPaidFChange(tx.TxOut) || !nativeFundedFOutputs(tx) {
		return false
	}
	for _, in := range tx.TxIn {
		if in == nil || len(in.Witness) > 0 && !isNativeXAPSemiSpendStack(in.Witness) {
			return false
		}
	}
	if len(tx.TxOut) == 1 || xwire.HasPaidFChange(tx.TxOut) {
		return true
	}
	pay, back := tx.TxOut[0], tx.TxOut[1]
	return pay.Value == 0 && len(pay.Assets) == 0 && back.Value == 0 && len(back.Assets) == 1 && back.Assets[0].Name.Ticker == "gas" && xwire.IsNativeXAPP2TRScript(back.PkScript)
}

func isNativeXAPSemiSpendStack(stack TxWitness) bool {
	if len(stack) != 1 {
		return false
	}
	sig := stack[0]
	return len(sig) == nativeXAPSemiSpendDefaultLen ||
		(len(sig) == nativeXAPSemiSpendDefaultLen+1 && sig[nativeXAPSemiSpendDefaultLen] == nativeXAPSemiSpendAll)
}

func isNativeXAPFTag(stack TxWitness) bool {
	return len(stack) == 1 && len(stack[0]) == nativeXAPFullMoveAuthSize
}

// NativeXAPFTagVin locates the one F-tag stack in this witness format.
// Consensus independently checks the actual predecessor at that vin.
func (msg *MsgTx) NativeXAPFTagVin() (int, bool) {
	if !msg.IsNativeXAPSemiSpend() {
		return 0, false
	}
	idx := -1
	for i, in := range msg.TxIn {
		if in != nil && isNativeXAPFTag(in.Witness) {
			if idx >= 0 {
				return 0, false
			}
			idx = i
		}
	}
	return idx, idx >= 0
}

func (msg *MsgTx) IsNativeXAPFConversion() bool {
	_, ok := msg.NativeXAPFTagVin()
	return ok
}

// IsJointFullExit checks the unsigned multi-input F destination.
// The native verifier authenticates every input and any return.
func (tx *MsgTx) IsJointFullExit() bool {
	if !xwire.NativeFEnabled || !tx.IsNativeXAP() || len(tx.TxIn) < 2 || tx.LockTime != 0 || len(tx.TxOut) < 1 || len(tx.TxOut) > 2 || !bytes.Equal(tx.nativeXAP.txData, []byte{0, 0, 0}) {
		return false
	}
	o := tx.TxOut[0]
	if o == nil || o.Value != 0 || len(o.Assets) != 0 || o.SAssets == nil || o.SAssets.Mode != PrivacyModeFull {
		return false
	}
	_, _, err := xwire.ParseFullD3Script(o.PkScript)
	return err == nil
}

// One owner tag at vin 0 covers all F commitments in the exit proof.
// Later input stacks are empty only for this independent departure.
func nativeJointFExit(tx *MsgTx) bool {
	if tx.IsJointFullExit() {
		return true
	}
	if !xwire.NativeFEnabled || len(tx.TxIn) < 2 || tx.LockTime != 0 ||
		len(tx.TxOut) != 1 && !nativeFExitChange(tx) {
		return false
	}
	pay := tx.TxOut[0]
	if pay == nil || pay.Value != 0 {
		return false
	}
	if pay.SAssets != nil && pay.SAssets.NativeTicker() != "" {
		_, _, err := xwire.ParsePaymentD3Script(pay.PkScript)
		return err == nil && len(tx.nativeXAP.txData) > 3 && len(pay.SAssets.Recovery) == 64
	}
	if !bytes.Equal(tx.nativeXAP.txData, []byte{0, 0, 0}) {
		return false
	}
	if pay.SAssets != nil {
		_, _, err := xwire.ParseSemiD3Script(pay.PkScript)
		return err == nil && pay.SAssets.Mode == PrivacyModeSemi && pay.SAssets.NativeTicker() == "" && len(pay.Assets) == 0
	}
	_, _, err := xwire.ParsePaymentD3Script(pay.PkScript)
	return err == nil && len(pay.Assets) == 1
}

func checkNativeXAPSemiSpendWitness(tx *MsgTx, proof []byte) error {
	if !tx.IsNativeXAP() || !tx.nativeXAP.context.regtest() || len(proof) != NativeXAPSemiSpendProofSize {
		return ErrInvalidNativeXAPFrame
	}
	count := len(tx.TxIn)
	if count < 1 || count > MaxBlockPayload/nativeXAPInputSize ||
		!isNativeXAPSemiSpendBase(tx, tx.nativeXAP.context, count) {
		return ErrInvalidNativeXAPFrame
	}
	if nativeJointFExit(tx) && isNativeXAPFTag(tx.TxIn[0].Witness) {
		for _, in := range tx.TxIn[1:] {
			if len(in.Witness) != 0 {
				return ErrInvalidNativeXAPFrame
			}
		}
		return nil
	}
	fullTags := 0
	for _, in := range tx.TxIn {
		if isNativeXAPFTag(in.Witness) {
			fullTags++
		} else if !isNativeXAPSemiSpendStack(in.Witness) {
			return ErrInvalidNativeXAPFrame
		}
	}
	if nativeJointFExit(tx) && fullTags != 0 {
		return ErrInvalidNativeXAPFrame // Only the leading tag form above is valid.
	}
	if tx.IsJointFullExit() {
		return nil
	}
	// All inputs for this layout carry ordinary signatures.
	if tx.IsNativeFAllocation() {
		return nil
	}
	// A funded F spend uses one tag. Ordinary creation uses signatures.
	if fullTags > 1 || len(tx.TxIn) == 2 && len(tx.TxOut) == 1 && nativeFundedFOutputs(tx) && fullTags != 0 || nativeFExitChange(tx) && fullTags != 1 || nativeFundedFOutputs(tx) && fullTags == 0 && !tx.IsNativeFundedCreation() {
		return ErrInvalidNativeXAPFrame
	}
	return nil
}

func encodeNativeXAPSemiSpendWitness(tx *MsgTx, proof []byte, maxBytes int) ([]byte, error) {
	if maxBytes <= NativeXAPSemiSpendProofSize {
		return nil, ErrInvalidNativeXAPFrame
	}
	if err := checkNativeXAPSemiSpendWitness(tx, proof); err != nil {
		return nil, err
	}
	witness, err := encodeNativeXAPInputWitnesses(tx, maxBytes-NativeXAPSemiSpendProofSize)
	if err != nil {
		return nil, err
	}
	return append(witness, proof...), nil
}

func newNativeXAPSemiSpendFull(tx *MsgTx, frame *NativeXAPFrame) *NativeXAPSemiSpendFull {
	stacks := make([]TxWitness, len(tx.TxIn))
	for i, in := range tx.TxIn {
		stacks[i] = in.Witness // both call sites own these input stacks
	}
	return &NativeXAPSemiSpendFull{frame: frame, stacks: stacks}
}
