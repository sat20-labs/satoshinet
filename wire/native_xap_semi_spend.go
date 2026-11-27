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
	nativeXAPSemiSpendMaxInputs   = 2 // one asset input, optionally one sats-only input
	nativeXAPSemiSpendDefaultLen = 64
	nativeXAPSemiSpendAll        = 0x01
	nativeXAPSemiSpendMinStack   = 1 + 1 + nativeXAPSemiSpendDefaultLen // stack count, item length, signature
)

// NativeXAPSemiSpendFull owns an isolated M-to-T Full frame and its original
// input stacks. It is deliberately not a Message or MsgTx: serializing a
// generic MsgTx could discard the transaction-wide proof. This type records
// only syntax; the caller must resolve the actual mature native R:0 and
// authenticate all signatures, the proof, and the transaction's effects.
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
	minWitness := NativeXAPSemiSpendProofSize + count*nativeXAPSemiSpendMinStack
	maxWitness := minWitness + count
	r := bytes.NewReader(raw)
	var tx *MsgTx
	frame, err := ReadNativeXAPFrame(r, len(raw), func(version int32, core io.Reader) error {
		if version != expectedVersion {
			return ErrInvalidNativeXAPFrame
		}
		parsed, err := readNativeXAPBaseCore(core, version, len(raw)-nativeXAPBaseHeaderSize, false)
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
	for _, stack := range stacks {
		if !isNativeXAPSemiSpendStack(stack) {
			return nil, ErrInvalidNativeXAPFrame
		}
		witnessLen += 1 + 1 + len(stack[0])
	}
	if nativeXAPSemiSpendFramedSize(witnessLen) > maxBytes-len(base) {
		return nil, ErrInvalidNativeXAPFrame
	}
	tx, baseFrame, err := ParseNativeXAPTransparentBase(base, expected, expectedVersion, maxBytes)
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
			_, err := readNativeXAPBaseCore(core, version, len(baseCore), false)
			return err
		})
	if err != nil {
		return nil, err
	}
	return newNativeXAPSemiSpendFull(tx, frame), nil
}

// This profile has at most two actual vins. Their CompactSize count must
// occupy one byte; reject larger counts before reading/allocating the core.
func nativeXAPSemiSpendInputCount(raw []byte, marker byte, maxBytes int) int {
	if len(raw) > maxBytes || len(raw) <= nativeXAPSemiSpendCountOffset || raw[4] != TxFlagMarker || raw[5] != marker {
		return 0
	}
	count := int(raw[nativeXAPSemiSpendCountOffset])
	if count == 0 || count > nativeXAPSemiSpendMaxInputs {
		return 0
	}
	return count
}

func nativeXAPSemiSpendFramedSize(witnessLen int) int {
	return witnessLen + VarIntSerializeSize(uint64(witnessLen))
}

func isNativeXAPSemiSpendBase(tx *MsgTx, expected NativeXAPContext, count int) bool {
	if !tx.IsNativeXAP() || tx.nativeXAP.context != expected || len(tx.TxIn) != count {
		return false
	}
	for i, in := range tx.TxIn {
		if in == nil || in.PreviousOutPoint.Hash == (chainhash.Hash{}) || len(in.SignatureScript) != 0 {
			return false
		}
		for _, prior := range tx.TxIn[:i] {
			if in.PreviousOutPoint == prior.PreviousOutPoint {
				return false
			}
		}
	}
	return true
}

func isNativeXAPSemiSpendStack(stack TxWitness) bool {
	if len(stack) != 1 {
		return false
	}
	sig := stack[0]
	return len(sig) == nativeXAPSemiSpendDefaultLen ||
		(len(sig) == nativeXAPSemiSpendDefaultLen+1 && sig[nativeXAPSemiSpendDefaultLen] == nativeXAPSemiSpendAll)
}

func checkNativeXAPSemiSpendWitness(tx *MsgTx, proof []byte) error {
	if !tx.IsNativeXAP() || !tx.nativeXAP.context.regtest() || len(proof) != NativeXAPSemiSpendProofSize {
		return ErrInvalidNativeXAPFrame
	}
	count := len(tx.TxIn)
	if count < 1 || count > nativeXAPSemiSpendMaxInputs ||
		!isNativeXAPSemiSpendBase(tx, tx.nativeXAP.context, count) {
		return ErrInvalidNativeXAPFrame
	}
	for _, in := range tx.TxIn {
		if !isNativeXAPSemiSpendStack(in.Witness) {
			return ErrInvalidNativeXAPFrame
		}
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
