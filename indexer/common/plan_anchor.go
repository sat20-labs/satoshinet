//go:build xap_plan_chain

package common

import (
	"bytes"

	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// PlanLocator is H:n, not the spent XAP output P:n. Neither a Bitcoin
// funding vout nor the order of transactions in the native block is n.
func PlanLocator(tx *wire.MsgTx) (xwire.ItemRef, bool) {
	if tx == nil || len(tx.TxIn) != 1 || tx.TxIn[0] == nil ||
		tx.TxIn[0].PreviousOutPoint != (wire.OutPoint{Index: wire.AnchorTxOutIndex}) {
		return xwire.ItemRef{}, false
	}
	ref, err := xwire.ReadItem(tx.TxIn[0].SignatureScript)
	return ref, err == nil
}

// PlanAnchor reconstructs a single item in the original signed order. A
// native recipient creates R:0. An external destination only has a D3
// marker, with no spendable intermediate output.
func PlanAnchor(ref xwire.OutPoint, terms accountbtc.ExportTerms) (*wire.MsgTx, error) {
	source := terms.Body.Context.Chain
	if source != uint32(DevXAPBTCChain) && source != uint32(DevXAPETHChain) || terms.XAPTxID == (xwire.TxID{}) ||
		uint64(ref.Index) >= uint64(len(terms.Body.Outputs)) || !terms.ValidSlots() {
		return nil, errInvalidPureXAPAscendScript
	}
	script, err := xwire.ItemScript(source, ref.Hash, ref.Index)
	if err != nil {
		return nil, err
	}
	lock := terms.Body.Outputs[ref.Index]
	if terms.NativeCAt(ref.Index) != nil {
		ctx := wire.NativeXAPContext{Universe: terms.Body.Context.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.Regtest}}
		return wire.NewPlanCAnchor(ctx, script, lock.PublicCondition, terms.NativeSlot)
	}
	if m := terms.NativeM; m != nil {
		if ref.Index != 0 || len(terms.Body.Outputs) != 1 || lock.SpendChain != uint32(envelope.SatoshiNet)<<8|uint32(envelope.Regtest) ||
			lock.Tier != txcore.TierAssetHidden || m.EntryCount != 1 || lock.Commitment != m.Commitment || lock.EncryptionKey != m.EncryptionKey || len(terms.Native)+len(terms.Markers) != 0 {
			return nil, errInvalidPureXAPAscendScript
		}
		ctx := wire.NativeXAPContext{Universe: terms.Body.Context.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.Regtest}}
		tx, _, err := wire.NewNativeInboundMBase(ctx, wire.TxVersion, script, lock.PublicCondition, *m, terms.NativeSlot, wire.MaxBlockPayload)
		return tx, err
	}
	// Reconstruct the actual asset and amount from the signed output.
	// Native and Markers are convenient wallet projections only.
	if lock.SpendChain == uint32(DevXAPSNChain) {
		if lock.Tier == txcore.TierFullyHidden {
			ctx := wire.NativeXAPContext{Universe: terms.Body.Context.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.Regtest}}
			return wire.NewPlanFAnchor(ctx, script, terms.NativeSlot)
		}
		if lock.NativeBasketM() {
			if terms.MOutputs[ref.Index] != nil {
				ctx := wire.NativeXAPContext{Universe: terms.Body.Context.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.Regtest}}
				return wire.NewPlanCMAnchor(ctx, script, lock.PublicCondition, terms.NativeSlot)
			}
			body := terms.Body
			if uint64(lock.Group) >= uint64(len(body.Recovery)) || body.Ephemeral == ([32]byte{}) {
				return nil, errInvalidPureXAPAscendScript
			}
			group := body.Recovery[lock.Group]
			m := xwire.NativeXAPSemiOutputData{EntryCount: 1, EncryptionKey: lock.EncryptionKey,
				Commitment: lock.Commitment, Ephemeral: body.Ephemeral, Ciphertext: group.Ciphertext, Tag: group.Tag}
			ctx := wire.NativeXAPContext{Universe: body.Context.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.Regtest}}
			tx, _, err := wire.NewNativeInboundMBase(ctx, wire.TxVersion, script, lock.PublicCondition, m, terms.NativeSlot, wire.MaxBlockPayload)
			return tx, err
		}
		if lock.Tier != txcore.TierTransparent {
			return nil, errInvalidPureXAPAscendScript
		}
		assetOut, err := txcore.PlanTOutput(lock)
		if err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		if err := xwire.WriteNativeXAPTransparentOutput(&buf, assetOut, wire.MaxBlockPayload, make([]byte, 8)); err != nil {
			return nil, err
		}
		out, used, err := wire.DecodeNativeXAPBTCInboundTOutput(buf.Bytes(), wire.MaxBlockPayload)
		if err != nil || used != buf.Len() || !bytes.Equal(lock.PublicCondition, out.PkScript) {
			return nil, errInvalidPureXAPAscendScript
		}
		ctx := wire.NativeXAPContext{Universe: terms.Body.Context.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.Regtest}}
		tx, _, err := wire.NewNativeXAPInboundTBase(ctx, wire.TxVersion, script, []*wire.TxOut{out}, wire.MaxBlockPayload)
		return tx, err
	}
	if lock.SpendChain != source && (lock.SpendChain == uint32(DevXAPETHChain) || lock.SpendChain == uint32(DevXAPBTCChain)) {
		pay := lock.PublicCondition
		if point, ok := lock.BTCBasketPoint(); ok && source == uint32(DevXAPETHChain) {
			pay = xwire.AppendOutPoint(nil, point)
		}
		d3, err := DescendD3Script(DescendD3Payload{Destination: uint16(lock.SpendChain), Kind: DescendD3XAP, PayScript: pay})
		if err != nil {
			return nil, err
		}
		tx := wire.NewMsgTx(wire.TxVersion)
		tx.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Index: wire.AnchorTxOutIndex},
			SignatureScript: script, Sequence: wire.AnchorTxOutIndex})
		tx.AddTxOut(wire.NewTxOut(0, nil, d3))
		return tx, nil
	}
	return nil, errInvalidPureXAPAscendScript
}

// Match the entire transaction, including the asset, destination,
// script, all input fields, and absence of extra outputs or witnesses.
func CheckPlanAnchor(tx *wire.MsgTx, terms accountbtc.ExportTerms) (xwire.OutPoint, error) {
	ref, ok := PlanLocator(tx)
	if !ok || ref.Chain != terms.Body.Context.Chain || tx.HasWitness() || len(tx.TxOut) != 1 || tx.TxOut[0] == nil {
		return xwire.OutPoint{}, errInvalidPureXAPAscendScript
	}
	want, err := PlanAnchor(ref.OutPoint, terms)
	if err != nil || tx.IsNativeXAP() != want.IsNativeXAP() {
		return xwire.OutPoint{}, errInvalidPureXAPAscendScript
	}
	var got, expected bytes.Buffer
	if tx.Serialize(&got) != nil || want.Serialize(&expected) != nil || !bytes.Equal(got.Bytes(), expected.Bytes()) {
		return xwire.OutPoint{}, errInvalidPureXAPAscendScript
	}
	return xwire.OutPoint{Hash: terms.XAPTxID, Index: ref.Index}, nil
}
