package common

import (
	"bytes"

	"github.com/sat20-labs/satoshinet/wire"
)

// BTCDescendD3Target describes the BTC output referenced by a transparent or
// semi-private native XAP departure. OutPoint is not the source TxOut's ID.
type BTCDescendD3Target struct {
	Destination uint16
	OutPoint    wire.OutPoint
	PayScript   []byte
}

// EncodeBTCDescendD3TM writes the D3 payload only for the explicitly selected
// BTC T/M form. The XAP body is the standard 36-byte OutPoint followed by the
// complete PayScript. This does not qualify the target output or its lock.
func EncodeBTCDescendD3TM(target BTCDescendD3Target) ([]byte, error) {
	if target.Destination>>8 != 0 || len(target.PayScript) == 0 || len(target.PayScript) > MAX_PAYLOAD_LEN {
		return nil, ErrInvalidDescendD3
	}
	var body bytes.Buffer
	if err := wire.WriteOutPoint(&body, 0, 0, &target.OutPoint); err != nil {
		return nil, err
	}
	body.Write(target.PayScript)
	return EncodeDescendD3(DescendD3Payload{
		Destination: target.Destination,
		Kind:        DescendD3XAP,
		PayScript:   body.Bytes(),
	})
}

// ParseBTCDescendD3TM reads only the explicitly selected BTC T/M form. It
// cannot distinguish a historical XAP PayScript-only body from this form;
// the caller must establish the format and authenticated tier before decoding.
// An error never authorizes falling back to another format.
func ParseBTCDescendD3TM(raw []byte) (BTCDescendD3Target, error) {
	var zero BTCDescendD3Target
	frame, err := ParseDescendD3(raw)
	if err != nil || frame.Kind != DescendD3XAP || frame.Destination>>8 != 0 {
		return zero, ErrInvalidDescendD3
	}
	body := bytes.NewReader(frame.PayScript)
	var target wire.OutPoint
	if err := wire.ReadOutPoint(body, 0, 0, &target); err != nil || body.Len() == 0 {
		return zero, ErrInvalidDescendD3
	}
	return BTCDescendD3Target{
		Destination: frame.Destination,
		OutPoint:    target,
		PayScript:   frame.PayScript[len(frame.PayScript)-body.Len():],
	}, nil
}
