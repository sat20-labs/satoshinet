package wire

import (
	"bytes"
	"errors"
)

// ErrUnencodedSUTXOOutput is returned by the legacy codec for a typed SUTXO
// output. There is not yet an activated wire encoding for that alternative.
var ErrUnencodedSUTXOOutput = errors.New("SatoshiNet sUTXO output has no activated wire encoding")

// SUTXOOutput is the native in-memory alternative to the ordinary asset
// fields. It lives on the actual TxOut, so its only output number is that
// TxOut's position, including when the output is sent to another chain.
//
// Disclosure and Recovery are owned data of this output, not witness or
// duplicate Value/Assets. Their encoding and verification are not defined by
// this in-memory type. A TxOut retains its own PkScript field. DeAnchor
// metadata must not duplicate Disclosure, Commitment or Recovery; its
// physical script placement is not specified by this in-memory type.
type SUTXOOutput struct {
	SpendChain uint32
	Commitment [32]byte
	Disclosure []byte
	Recovery   []byte
}

func (s *SUTXOOutput) clone() *SUTXOOutput {
	if s == nil {
		return nil
	}
	copyOf := *s
	copyOf.Disclosure = bytes.Clone(s.Disclosure)
	copyOf.Recovery = bytes.Clone(s.Recovery)
	return &copyOf
}

// NewSUTXOTxOut constructs one native, as-yet unencoded output. It does not
// allocate a parallel output or insert a second copy in Value or Assets.
// A nil sUTXO is not a native output.
func NewSUTXOTxOut(sutxo *SUTXOOutput, pkScript []byte) *TxOut {
	if sutxo == nil {
		return nil
	}
	return &TxOut{PkScript: bytes.Clone(pkScript), SUTXO: sutxo.clone()}
}

// HasSUTXOOutputs lets legacy validation reject an in-memory draft without
// classifying a departure script as an old STP DeAnchor.
func (msg *MsgTx) HasSUTXOOutputs() bool {
	for _, out := range msg.TxOut {
		if out != nil && out.SUTXO != nil {
			return true
		}
	}
	return false
}
