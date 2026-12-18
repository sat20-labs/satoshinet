//go:build xap_plan_chain

package wire

import (
	"bytes"
	xwire "github.com/sat20-labs/xaplib/wire"
)

func NewPlanFAnchor(ctx NativeXAPContext, script []byte, slot byte) (*MsgTx, error) {
	if _, err := xwire.ReadItem(script); err != nil || !ctx.regtest() {
		return nil, ErrInvalidNativeXAPFrame
	}
	out, err := xwire.NewNativeFAnchor(slot)
	if err != nil {
		return nil, err
	}
	tx := newNativeXAPTx(TxVersion, ctx, nil, 0)
	tx.AddTxIn(&TxIn{PreviousOutPoint: OutPoint{Index: AnchorTxOutIndex}, SignatureScript: bytes.Clone(script), Sequence: AnchorTxOutIndex})
	tx.AddTxOut(out)
	if _, err = encodeNativeXAPTypedFrameWithOutputSyntax(tx, TxVersion, MaxBlockPayload, nil, true, nativeXAPOutputSyntax{fullSlot: &slot}); err != nil {
		return nil, err
	}
	return tx, nil
}

func NewPlanCAnchor(ctx NativeXAPContext, script, lock []byte, slot byte) (*MsgTx, error) {
	return planProofAnchor(ctx, script, lock, slot, false)
}

func NewPlanCMAnchor(ctx NativeXAPContext, script, lock []byte, slot byte) (*MsgTx, error) {
	return planProofAnchor(ctx, script, lock, slot, true)
}

func planProofAnchor(ctx NativeXAPContext, script, lock []byte, slot byte, toM bool) (*MsgTx, error) {
	family, ok := nativeXAPAscendScriptFamily(script)
	if !ok || family != nativeXAPBitcoin && family != nativeXAPEthereum || !ctx.regtest() {
		return nil, ErrInvalidNativeXAPFrame
	}
	build := xwire.NewNativeCAnchor
	if toM {
		build = xwire.NewNativeMAnchor
	}
	out, err := build(lock, slot)
	if err != nil {
		return nil, err
	}
	tx := newNativeXAPTx(TxVersion, ctx, nil, 0)
	tx.AddTxIn(&TxIn{PreviousOutPoint: OutPoint{Index: AnchorTxOutIndex}, SignatureScript: bytes.Clone(script), Sequence: AnchorTxOutIndex})
	tx.AddTxOut(out)
	if _, err = encodeNativeInboundMBase(tx, ctx, TxVersion, &slot, MaxBlockPayload); err != nil {
		return nil, err
	}
	return tx, nil
}
