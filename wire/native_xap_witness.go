package wire

import (
	"bytes"

	xwire "github.com/sat20-labs/xaplib/wire"
)

// Keep native transaction selection at the host boundary. The common
// input model owns the stack grammar and attaches witnesses atomically.
func readNativeXAPInputWitnesses(r *bytes.Reader, tx *MsgTx) error {
	if r == nil || !tx.IsNativeXAP() || len(tx.TxIn) == 0 || len(tx.TxIn) > r.Len() {
		return ErrInvalidNativeXAPFrame
	}
	inputs := sharedNativeXAPInputs(tx.TxIn)
	if err := xwire.ReadTxWitnesses(r, inputs); err != nil {
		return err
	}
	for i, in := range inputs {
		tx.TxIn[i].Witness = in.Witness
	}
	return nil
}

func encodeNativeXAPInputWitnesses(tx *MsgTx, maxBytes int) ([]byte, error) {
	if !tx.IsNativeXAP() || len(tx.TxIn) == 0 || len(tx.TxIn) > maxBytes {
		return nil, ErrInvalidNativeXAPFrame
	}
	return xwire.EncodeTxWitnesses(sharedNativeXAPInputs(tx.TxIn), maxBytes)
}
