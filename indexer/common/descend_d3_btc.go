package common

import (
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// BTCDescendD3Target describes the BTC output referenced by a transparent or
// semi-private native XAP departure. OutPoint is not the source TxOut's ID.
type BTCDescendD3Target struct {
	Destination uint16
	OutPoint    wire.OutPoint
}

// EncodeBTCDescendD3TM adapts SatoshiNet's native hash type to the shared
// existing D3 routing codec. This does not authenticate the BTC target.
func EncodeBTCDescendD3TM(target BTCDescendD3Target) ([]byte, error) {
	raw, err := xwire.EncodeBTCXAPDescendD3TM(uint32(target.Destination),
		xwire.OutPoint{Hash: xwire.TxID(target.OutPoint.Hash), Index: target.OutPoint.Index})
	if err != nil {
		return nil, ErrInvalidDescendD3
	}
	return raw, nil
}

// ParseBTCDescendD3TM accepts only the explicitly selected BTC T/M form.
func ParseBTCDescendD3TM(raw []byte) (BTCDescendD3Target, error) {
	destination, target, err := xwire.ParseBTCXAPDescendD3TM(raw)
	if err != nil {
		return BTCDescendD3Target{}, ErrInvalidDescendD3
	}
	return BTCDescendD3Target{
		Destination: uint16(destination),
		OutPoint: wire.OutPoint{Hash: chainhash.Hash(target.Hash), Index: target.Index},
	}, nil
}
