package common

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// D3 is a logical name; its payload starts with 0x58, 0x01, not ASCII D3.
const (
	descendD3Prefix  byte = 0x58
	descendD3Version byte = 0x01
)

type DescendD3Kind byte

const (
	DescendD3STP DescendD3Kind = 0x01
	DescendD3XAP DescendD3Kind = 0x02
)

var (
	// ErrNotDescendD3 permits a caller to consider a separately validated
	// historical grammar. Invalid or unknown-version D3 never returns it.
	ErrNotDescendD3     = errors.New("not a D3 descending payload")
	ErrInvalidDescendD3 = errors.New("invalid D3 descending payload or script")
)

// DescendD3Payload is an unactivated codec model. Destination is the two-byte
// ChainTag (family followed by network), not a configured position slot.
// Encoding does not prove the destination is enabled or native XAP is valid.
type DescendD3Payload struct {
	Destination uint16
	Kind        DescendD3Kind
	STP         *DescendD3Settlement
	// PayScript is the entire XAP body. Its presence/absence must be
	// checked against the authenticated output tier by the future verifier.
	PayScript []byte
}

type DescendD3Settlement struct {
	Operation           uint8
	L1TxID              chainhash.Hash
	ReturnedOutputVouts []uint32
}

func EncodeDescendD3(p DescendD3Payload) ([]byte, error) {
	// This validates only the known ChainTag family encoding. It does not
	// restrict the network code or authorize any configured destination.
	if p.Destination>>8 > 2 {
		return nil, ErrInvalidDescendD3
	}
	switch p.Kind {
	case DescendD3STP:
		if p.STP == nil || len(p.PayScript) != 0 ||
			!validD3Settlement(p.STP.Operation, p.STP.ReturnedOutputVouts) {
			return nil, ErrInvalidDescendD3
		}
	case DescendD3XAP:
		if p.STP != nil {
			return nil, ErrInvalidDescendD3
		}
		raw, err := xwire.EncodeXAPDescendD3(uint32(p.Destination), p.PayScript)
		if err != nil {
			return nil, ErrInvalidDescendD3
		}
		return raw, nil
	default:
		return nil, ErrInvalidDescendD3
	}
	raw := []byte{descendD3Prefix, descendD3Version, byte(p.Destination >> 8), byte(p.Destination), byte(p.Kind)}

	// Copy chainhash in its internal byte order, just as D2 does.
	raw = append(raw, p.STP.Operation)
	raw = append(raw, p.STP.L1TxID[:]...)
	raw = append(raw, byte(len(p.STP.ReturnedOutputVouts)))
	for _, index := range p.STP.ReturnedOutputVouts {
		raw = binary.LittleEndian.AppendUint32(raw, index)
	}
	if len(raw) > MAX_PAYLOAD_LEN {
		return nil, ErrInvalidDescendD3
	}
	return raw, nil
}

func validD3Settlement(op uint8, returned []uint32) bool {
	if op > DESCEND_OP_FORCE_CLOSE || len(returned) > 9 ||
		(op != DESCEND_OP_SPLICING_OUT && len(returned) != 0) {
		return false
	}
	for i := range returned {
		for j := 0; j < i; j++ {
			if returned[j] == returned[i] {
				return false
			}
		}
	}
	return true
}

func ParseDescendD3(raw []byte) (DescendD3Payload, error) {
	var p DescendD3Payload
	if len(raw) == 0 || raw[0] != descendD3Prefix {
		return p, ErrNotDescendD3
	}
	if len(raw) < 5 || len(raw) > MAX_PAYLOAD_LEN || raw[1] != descendD3Version {
		return p, ErrInvalidDescendD3
	}
	p.Destination = binary.BigEndian.Uint16(raw[2:4])
	p.Kind = DescendD3Kind(raw[4])
	body := raw[5:]
	switch p.Kind {
	case DescendD3STP:
		if len(body) < 34 {
			return DescendD3Payload{}, ErrInvalidDescendD3
		}
		n := int(body[33])
		if n > 9 || len(body) != 34+4*n {
			return DescendD3Payload{}, ErrInvalidDescendD3
		}
		s := &DescendD3Settlement{Operation: body[0]}
		copy(s.L1TxID[:], body[1:33])
		for i := 0; i < n; i++ {
			s.ReturnedOutputVouts = append(s.ReturnedOutputVouts, binary.LittleEndian.Uint32(body[34+4*i:]))
		}
		p.STP = s
	case DescendD3XAP:
		destination, body, err := xwire.ParseXAPDescendD3(raw)
		if err != nil || destination != uint32(p.Destination) {
			return DescendD3Payload{}, ErrInvalidDescendD3
		}
		p.PayScript = body
	default:
		return DescendD3Payload{}, ErrInvalidDescendD3
	}
	canonical, err := EncodeDescendD3(p)
	if err != nil || !bytes.Equal(canonical, raw) {
		return DescendD3Payload{}, ErrInvalidDescendD3
	}
	return p, nil
}

// DescendD3Script uses the existing DESCENDING carrier; it does not wire a
// parser into ordinary SatoshiNet handling or grant an STP fee exception.
func DescendD3Script(p DescendD3Payload) ([]byte, error) {
	if p.Kind == DescendD3XAP {
		if p.STP != nil {
			return nil, ErrInvalidDescendD3
		}
		script, err := xwire.EncodeXAPDescendD3Script(uint32(p.Destination), p.PayScript)
		if err != nil {
			return nil, ErrInvalidDescendD3
		}
		return script, nil
	}
	raw, err := EncodeDescendD3(p)
	if err != nil {
		return nil, err
	}
	return NullDataScript(CONTENT_TYPE_DESCENDING, raw)
}

// ParseDescendD3Script validates the strict D3 wrapper. It is not a validator
// for historical scripts. A future dispatcher must leave historical outputs
// on their existing parser and must not downgrade malformed recognized D3.
func ParseDescendD3Script(script []byte) (DescendD3Payload, error) {
	t := txscript.MakeScriptTokenizer(0, script)
	if !t.Next() || t.Opcode() != txscript.OP_RETURN ||
		!t.Next() || t.Opcode() != SAT20_MAGIC_NUMBER ||
		!t.Next() || t.Opcode() != txscript.OP_2 ||
		!t.Next() || t.Data() == nil {
		return DescendD3Payload{}, ErrInvalidDescendD3
	}
	raw := t.Data()
	if !t.Done() || t.Err() != nil {
		return DescendD3Payload{}, ErrInvalidDescendD3
	}
	// Recognize the XAP branch before the unchanged STP parser. A
	// malformed XAP wrapper is an error, never a fallback to STP.
	if len(raw) >= 5 && raw[0] == descendD3Prefix && raw[4] == byte(DescendD3XAP) {
		destination, body, err := xwire.ParseXAPDescendD3Script(script)
		if err != nil {
			return DescendD3Payload{}, ErrInvalidDescendD3
		}
		return DescendD3Payload{Destination: uint16(destination), Kind: DescendD3XAP, PayScript: body}, nil
	}
	outer, err := NullDataScript(CONTENT_TYPE_DESCENDING, raw)
	if err != nil || !bytes.Equal(outer, script) {
		return DescendD3Payload{}, ErrInvalidDescendD3
	}
	return ParseDescendD3(raw)
}
