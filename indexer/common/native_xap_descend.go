package common

import (
	"fmt"

	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// NativeXAPDescendCandidate locates the actual TxOut in the native source.
// It keeps only the existing D3 decoder's projection, with no new wire
// basket or script, local UTXO, channel settlement, or fee exemption. The
// verified native source's TxID, not the dormant legacy MsgTx hash, gives
// the exported outpoint. A private candidate's mode comes from the typed
// output, not the lock shape. The caller still authenticates that body.
type NativeXAPDescendCandidate struct {
	Vout    uint32
	Descend DescendD3Payload
	Mode    wire.PrivacyMode // zero denotes the transparent (nil SAssets) output
}

// ClassifyNativeXAPDescends is a passive pre-legacy dispatch contract. On a
// typed native transaction native is always true, including on errors and
// when there is no export. None of those cases may fall through to GenDescend.
// For a legacy transaction this helper does not inspect or qualify its scripts.
// A caller must still verify the accepted original source, tier/target locks,
// deployment balances and fees before applying anything. The slot map
// must be obtained from the verified
// instance, not inferred from a transaction or from the two-byte ChainTag.
// T-only callers need no map. A private output without a resolved slot
// is not classified as either local or exported.
func ClassifyNativeXAPDescends(tx *wire.MsgTx, chainSlots map[byte]uint32) (exports []NativeXAPDescendCandidate, native bool, err error) {
	if tx == nil {
		return nil, false, fmt.Errorf("missing native XAP descend source transaction")
	}
	if !tx.IsNativeXAP() {
		return nil, false, nil
	}
	context, _, _ := tx.NativeXAPFields()
	source := uint16(context.ExecChain[0])<<8 | uint16(context.ExecChain[1])
	if uint64(len(tx.TxOut)) > uint64(^uint32(0))+1 {
		return nil, true, fmt.Errorf("native XAP descend source output index is not representable")
	}
	for i, out := range tx.TxOut {
		if out == nil {
			return nil, true, fmt.Errorf("nil native XAP output at vout %d", i)
		}
		var mode wire.PrivacyMode
		spendChain := uint32(source)
		if out.SAssets != nil {
			mode = out.SAssets.Mode
			if mode != wire.PrivacyModeSemi && mode != wire.PrivacyModeFull {
				return nil, true, fmt.Errorf("native XAP vout %d has no recognized private mode: %w", i, ErrInvalidDescendD3)
			}
			// SpendChain is a one-byte instance ChainSlot, never a ChainTag.
			// In particular, slot zero is valid when it has been assigned.
			slot := out.SAssets.SpendChain
			var found bool
			if slot <= 0xff {
				spendChain, found = chainSlots[byte(slot)]
			}
			if !found || spendChain > 0xffff || spendChain>>8 > 2 {
				return nil, true, fmt.Errorf("native XAP vout %d requires an authenticated spend ChainSlot: %w", i, ErrInvalidDescendD3)
			}
		}
		// A resolved foreign private output requires D3; a missing or
		// unrelated script cannot make it local.
		foreignPrivate := out.SAssets != nil && spendChain != uint32(source)
		if !foreignPrivate && !isNativeXAPDescendCandidate(out.PkScript) {
			continue
		}
		descend, err := ParseDescendD3Script(out.PkScript)
		if err != nil || descend.Kind != DescendD3XAP || descend.Destination == source {
			// Do not return ErrNotDescendD3 here: in a typed native source a
			// descending output cannot be interpreted as historical D1/D2 or STP.
			return nil, true, fmt.Errorf("native XAP vout %d requires a canonical foreign XAP D3 output: %w", i, ErrInvalidDescendD3)
		}
		if out.SAssets == nil {
			if len(out.Assets) == 0 || len(descend.PayScript) == 0 {
				return nil, true, fmt.Errorf("native XAP vout %d missing transparent basket or target lock: %w", i, ErrInvalidDescendD3)
			}
		} else {
			if len(out.Assets) != 0 || spendChain != uint32(descend.Destination) {
				return nil, true, fmt.Errorf("native XAP vout %d has conflicting private basket or spend chain: %w", i, ErrInvalidDescendD3)
			}
			if mode == wire.PrivacyModeFull {
				if _, _, err := xwire.ParseFullD3Script(out.PkScript); err != nil {
					return nil, true, ErrInvalidDescendD3
				}
			} else if len(descend.PayScript) == 0 {
				return nil, true, fmt.Errorf("native XAP vout %d has a D3 payment lock inconsistent with its private mode: %w", i, ErrInvalidDescendD3)
			}
		}
		exports = append(exports, NativeXAPDescendCandidate{Vout: uint32(i), Descend: descend, Mode: mode})
	}
	return exports, true, nil
}

// Selection only, not a second D3 parser. The exact wrapper prefix also
// selects a broken/truncated data push for the strict parser so that it is not
// mistaken for an unrelated OP_RETURN. The existing generic reader selects
// a noncanonical encoding of the same content type, which will then fail.
func isNativeXAPDescendCandidate(script []byte) bool {
	if len(script) == 0 || script[0] != txscript.OP_RETURN {
		return false
	}
	if len(script) >= 3 && script[1] == SAT20_MAGIC_NUMBER && script[2] == txscript.OP_2 {
		return true
	}
	ctype, _, err := ReadDataFromNullDataScript(script)
	return err == nil && ctype == CONTENT_TYPE_DESCENDING
}
