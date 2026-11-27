package wire

import (
	"bytes"
	"io"
)

// readNativeXAPInputWitnesses reads exactly one ordinary SatoshiNet stack
// per canonical TxIn, in order, from a bounded witness section. It leaves
// any transaction-wide authorization and proof bytes unread and assigns no
// stacks on failure. An empty stack is valid syntax, not a spend authorization.
func readNativeXAPInputWitnesses(r *bytes.Reader, tx *MsgTx) error {
	if r == nil || !tx.IsNativeXAP() || len(tx.TxIn) == 0 || len(tx.TxIn) > r.Len() {
		return ErrInvalidNativeXAPFrame
	}
	for _, in := range tx.TxIn {
		if in == nil || len(in.SignatureScript) != 0 || len(in.Witness) != 0 {
			return ErrInvalidNativeXAPFrame
		}
	}
	buf := binarySerializer.Borrow()
	defer binarySerializer.Return(buf)
	stacks := make([]TxWitness, len(tx.TxIn))
	for i := range tx.TxIn {
		// Every subsequent input needs at least its stack-count byte.
		laterInputs := len(tx.TxIn) - i - 1
		count, err := ReadVarIntBuf(r, 0, buf)
		if err != nil || count > maxWitnessItemsPerInput || r.Len() < laterInputs || count > uint64(r.Len()-laterInputs) {
			return ErrInvalidNativeXAPFrame
		}
		// Allocate per item, not from a count claim alone.
		for j := uint64(0); j < count; j++ {
			size, err := ReadVarIntBuf(r, 0, buf)
			// Leave at least one length byte for each remaining item.
			room := r.Len() - laterInputs - int(count-j-1)
			if err != nil || room < 0 || size > maxWitnessItemSize || size > uint64(room) {
				return ErrInvalidNativeXAPFrame
			}
			item := make([]byte, int(size))
			if _, err := io.ReadFull(r, item); err != nil {
				return err
			}
			stacks[i] = append(stacks[i], item)
		}
	}
	for i, in := range tx.TxIn {
		in.Witness = stacks[i]
	}
	return nil
}

// encodeNativeXAPInputWitnesses uses the stock SatoshiNet stack format and
// limits. No input count is repeated and no transaction-wide trailer or Full
// frame is produced by this helper.
func encodeNativeXAPInputWitnesses(tx *MsgTx, maxBytes int) ([]byte, error) {
	if !tx.IsNativeXAP() || len(tx.TxIn) == 0 || len(tx.TxIn) > maxBytes {
		return nil, ErrInvalidNativeXAPFrame
	}
	remaining := maxBytes
	for _, in := range tx.TxIn {
		if in == nil || len(in.SignatureScript) != 0 || len(in.Witness) > maxWitnessItemsPerInput {
			return nil, ErrInvalidNativeXAPFrame
		}
		remaining -= VarIntSerializeSize(uint64(len(in.Witness)))
		if remaining < 0 {
			return nil, ErrInvalidNativeXAPFrame
		}
		for _, item := range in.Witness {
			prefixSize := VarIntSerializeSize(uint64(len(item)))
			if len(item) > maxWitnessItemSize || prefixSize > remaining || len(item) > remaining-prefixSize {
				return nil, ErrInvalidNativeXAPFrame
			}
			remaining -= prefixSize + len(item)
		}
	}
	var raw bytes.Buffer
	raw.Grow(maxBytes - remaining)
	buf := binarySerializer.Borrow()
	defer binarySerializer.Return(buf)
	for _, in := range tx.TxIn {
		if err := writeTxWitnessBuf(&raw, 0, tx.Version, in.Witness, buf); err != nil {
			return nil, err
		}
	}
	return raw.Bytes(), nil
}
