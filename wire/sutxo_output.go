package wire

import (
	"errors"

	xwire "github.com/sat20-labs/xaplib/wire"
)

// ErrUnencodedSUTXOOutput is returned by the legacy codec for a typed SUTXO
// output. The detached native codec is not enabled in the legacy codec.
var ErrUnencodedSUTXOOutput = errors.New("SatoshiNet sUTXO output has no activated wire encoding")

type PrivacyMode = xwire.PrivacyMode

const (
	PrivacyModeSemi = xwire.PrivacyModeSemi
	PrivacyModeFull = xwire.PrivacyModeFull
)

type SOutput = xwire.SOutput

func NewSUTXOTxOut(sutxo *SOutput, pkScript []byte) *TxOut {
	return xwire.NewSUTXOTxOut(sutxo, pkScript)
}

// HasSUTXOOutputs lets legacy validation reject an in-memory draft without
// classifying a departure script as an old STP DeAnchor.
func (msg *MsgTx) HasSUTXOOutputs() bool {
	for _, out := range msg.TxOut {
		if out != nil && out.SAssets != nil {
			return true
		}
	}
	return false
}
