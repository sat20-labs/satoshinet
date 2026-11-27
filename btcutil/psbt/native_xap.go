package psbt

import (
	"bytes"
	"fmt"
	"io"

	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

type nativeXAPTransparentProfile struct {
	context  wire.NativeXAPContext
	version  int32
	maxBytes int
}

// NewFromNativeXAPTransparentRawBytes opts into the regtest native T draft.
// The normal PSBT global unsigned transaction contains the exact native Base,
// not Full or a legacy placeholder. Only the existing key-path signature and
// optional sighash fields are allowed in each input map; output maps are empty.
// maxBytes bounds the complete packet. Expected context and transaction version
// are chosen independently of the packet. No prevout or signature is trusted.
func NewFromNativeXAPTransparentRawBytes(raw []byte, expected wire.NativeXAPContext,
	expectedVersion int32, maxBytes int) (*Packet, error) {
	if maxBytes <= 0 || maxBytes > MaxPsbtValueLength || len(raw) > maxBytes {
		return nil, ErrInvalidPsbtFormat
	}
	r := bytes.NewReader(raw)
	p, err := newFromRawBytes(r, false, &nativeXAPTransparentProfile{context: expected, version: expectedVersion, maxBytes: maxBytes})
	if err != nil {
		return nil, err
	}
	if r.Len() != 0 {
		return nil, ErrInvalidPsbtFormat
	}
	if err := p.checkNativeXAPTransparentMaps(); err != nil {
		return nil, err
	}
	return p, nil
}

// SerializeNativeXAPTransparent writes the same opt-in PSBT layout. It neither
// signs, verifies a signer, nor finalizes a native transaction. Prevouts must
// be resolved outside the packet. Keep the packet fixed during this call, and
// compare the real Base bytes across approvals and signer handoffs.
func (p *Packet) SerializeNativeXAPTransparent(w io.Writer, expected wire.NativeXAPContext,
	expectedVersion int32, maxBytes int) error {
	if w == nil || maxBytes <= 0 || maxBytes > MaxPsbtValueLength {
		return ErrInvalidPsbtFormat
	}
	if err := p.checkNativeXAPTransparentMaps(); err != nil {
		return err
	}
	frame, err := wire.EncodeNativeXAPTransparentBase(p.UnsignedTx, expected, expectedVersion, maxBytes)
	if err != nil {
		return err
	}
	raw, err := p.boundedNativeXAPTransparentBytes(frame.BaseBytes(), maxBytes)
	if err != nil {
		return err
	}
	_, err = raw.WriteTo(w)
	return err
}

// MergeNativeXAPTransparent merges two partial native T packets on the
// caller's fixed Base. Both packets must match it byte for byte. By native vin,
// an empty slot can receive a signature, equal signatures are idempotent, and
// conflicting signatures or sighash types fail. An absent sighash field does
// not assert DEFAULT for an empty slot. The result owns its transaction and
// signatures; do not mutate the arguments while merging.
//
// This only merges packet fields. It neither authenticates prevouts or
// accounts nor verifies signatures, authorizes spending, or finalizes.
// maxBytes also bounds the merged serialized packet.
func MergeNativeXAPTransparent(a, b *Packet, expectedBase []byte, expected wire.NativeXAPContext,
	expectedVersion int32, maxBytes int) (*Packet, error) {
	if maxBytes <= 0 || maxBytes > MaxPsbtValueLength {
		return nil, ErrInvalidPsbtFormat
	}
	tx, _, err := wire.ParseNativeXAPTransparentBase(expectedBase, expected, expectedVersion, maxBytes)
	if err != nil {
		return nil, err
	}
	for _, p := range [2]*Packet{a, b} {
		if err := p.checkNativeXAPTransparentMaps(); err != nil {
			return nil, err
		}
		if len(p.Inputs) != len(tx.TxIn) || len(p.Outputs) != len(tx.TxOut) {
			return nil, ErrInvalidPsbtFormat
		}
		frame, err := wire.EncodeNativeXAPTransparentBase(p.UnsignedTx, expected, expectedVersion, maxBytes)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(frame.BaseBytes(), expectedBase) {
			return nil, ErrInvalidPsbtFormat
		}
	}

	merged, err := NewFromUnsignedTx(tx)
	if err != nil {
		return nil, err
	}
	for i := range merged.Inputs {
		left, right := a.Inputs[i], b.Inputs[i]
		sig := left.TaprootKeySpendSig
		if sig != nil && right.TaprootKeySpendSig != nil && !bytes.Equal(sig, right.TaprootKeySpendSig) {
			return nil, fmt.Errorf("native XAP PSBT input %d has conflicting signatures: %w", i, ErrDuplicateKey)
		}
		if sig == nil {
			sig = right.TaprootKeySpendSig
		}
		sigHash := left.SighashType
		if right.SighashType == txscript.SigHashAll {
			sigHash = right.SighashType
		}
		merged.Inputs[i] = PInput{SighashType: sigHash, TaprootKeySpendSig: bytes.Clone(sig)}
	}
	// This also rejects a 64-byte DEFAULT signature paired with the other
	// packet's explicit ALL request for the same input.
	if err := merged.checkNativeXAPTransparentMaps(); err != nil {
		return nil, err
	}
	if _, err := merged.boundedNativeXAPTransparentBytes(expectedBase, maxBytes); err != nil {
		return nil, err
	}
	return merged, nil
}

// The caller has already checked the native Base and map profile.
func (p *Packet) boundedNativeXAPTransparentBytes(base []byte, maxBytes int) (*bytes.Buffer, error) {
	var raw bytes.Buffer
	if err := p.serialize(&raw, base); err != nil {
		return nil, err
	}
	if raw.Len() > maxBytes {
		return nil, ErrInvalidPsbtFormat
	}
	return &raw, nil
}

// Check only storage shape. Existing signature slots carry witness-shaped
// bytes: 64 bytes for DEFAULT, or 65 with the final ALL byte. A missing
// sighash field need not repeat the flag already present in a signature.
func (p *Packet) checkNativeXAPTransparentMaps() error {
	if p == nil || !p.UnsignedTx.IsNativeXAP() || len(p.Unknowns) != 0 ||
		len(p.Inputs) != len(p.UnsignedTx.TxIn) || len(p.Outputs) != len(p.UnsignedTx.TxOut) {
		return ErrInvalidPsbtFormat
	}
	for _, in := range p.Inputs {
		if in.NonWitnessUtxo != nil || in.WitnessUtxo != nil || len(in.PartialSigs) != 0 ||
			in.RedeemScript != nil || in.WitnessScript != nil || len(in.Bip32Derivation) != 0 ||
			in.FinalScriptSig != nil || in.FinalScriptWitness != nil || len(in.TaprootScriptSpendSig) != 0 ||
			len(in.TaprootLeafScript) != 0 || len(in.TaprootBip32Derivation) != 0 ||
			in.TaprootInternalKey != nil || in.TaprootMerkleRoot != nil || len(in.Unknowns) != 0 {
			return ErrInvalidPsbtFormat
		}
		if in.SighashType != txscript.SigHashDefault && in.SighashType != txscript.SigHashAll {
			return ErrInvalidSigHashFlags
		}
		sig := in.TaprootKeySpendSig
		if sig == nil {
			continue
		}
		switch len(sig) {
		case schnorrSigMinLength:
			if in.SighashType != txscript.SigHashDefault {
				return ErrInvalidSigHashFlags
			}
		case schnorrSigMaxLength:
			if sig[schnorrSigMinLength] != byte(txscript.SigHashAll) {
				return ErrInvalidSigHashFlags
			}
		default:
			return ErrInvalidKeyData
		}
		if !validateSchnorrSignature(sig[:schnorrSigMinLength]) {
			return ErrInvalidKeyData
		}
	}
	for _, out := range p.Outputs {
		if out.RedeemScript != nil || out.WitnessScript != nil || len(out.Bip32Derivation) != 0 ||
			out.TaprootInternalKey != nil || out.TaprootTapTree != nil ||
			len(out.TaprootBip32Derivation) != 0 || len(out.Unknowns) != 0 {
			return ErrInvalidPsbtFormat
		}
	}
	return nil
}
