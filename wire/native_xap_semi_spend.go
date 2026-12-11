package wire

import (
	"bytes"
	"io"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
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
		stacks[i] = TxWitness{bytes.Clone(stack[0])} // precisely one item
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
	for _, stack := range stacks {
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
		tx.TxIn[i].Witness = TxWitness{bytes.Clone(stack[0])}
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
	if err != nil || count == 0 || count > uint64(maxBytes/nativeXAPInputSize) ||
		count > uint64(maxBytes/nativeXAPSemiSpendMinStack) {
		return 0
	}
	return int(count)
}

func nativeXAPSemiSpendFramedSize(witnessLen int) int {
	return witnessLen + VarIntSerializeSize(uint64(witnessLen))
}

func isNativeXAPSemiSpendBase(tx *MsgTx, expected NativeXAPContext, count int) bool {
	if !tx.IsNativeXAP() || tx.nativeXAP.context != expected || len(tx.TxIn) != count {
		return false
	}
	for i, out := range tx.TxOut {
		if out == nil || out.SAssets != nil && out.SAssets.Mode != PrivacyModeSemi &&
			!(i == 0 && nativeFundedFOutputs(tx)) {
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

func nativeFundedFOutputs(tx *MsgTx) bool {
	return len(tx.TxIn) == 2 && len(tx.TxOut) == 2 && tx.TxOut[0] != nil && tx.TxOut[1] != nil &&
		tx.TxOut[0].SAssets != nil && tx.TxOut[0].SAssets.Mode == PrivacyModeFull && tx.TxOut[1].SAssets == nil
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

func checkNativeXAPSemiSpendWitness(tx *MsgTx, proof []byte) error {
	if !tx.IsNativeXAP() || !tx.nativeXAP.context.regtest() || len(proof) != NativeXAPSemiSpendProofSize {
		return ErrInvalidNativeXAPFrame
	}
	count := len(tx.TxIn)
	if count < 1 || count > MaxBlockPayload/nativeXAPSemiSpendMinStack ||
		!isNativeXAPSemiSpendBase(tx, tx.nativeXAP.context, count) {
		return ErrInvalidNativeXAPFrame
	}
	fullTags := 0
	for _, in := range tx.TxIn {
		if isNativeXAPFTag(in.Witness) {
			fullTags++
		} else if !isNativeXAPSemiSpendStack(in.Witness) {
			return ErrInvalidNativeXAPFrame
		}
	}
	if fullTags > 1 || nativeFundedFOutputs(tx) && fullTags != 1 {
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
