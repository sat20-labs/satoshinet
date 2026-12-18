//go:build xap_plan_chain && xap_rules_20261216

package wire

import (
	"bytes"
	"testing"

	xwire "github.com/sat20-labs/xaplib/wire"
)

func TestPlanFAnchorTransport(t *testing.T) {
	ctx := NativeXAPContext{Universe: [32]byte{1}, ExecChain: [2]byte{xwire.SatoshiNet, xwire.Regtest}}
	// The compact C change and a standalone F output reconstruct the
	// same kind of lock. The recovery must identify the shape after decoding.
	const word = xwire.NativeXAPFWordBytes
	const shortest = xwire.NativeXAPFullLocalRecovery + xwire.NativeXAPFMinCipher
	for n := word; n < shortest; n += word {
		cipher := bytes.Repeat([]byte{0x13}, n)
		change, err := xwire.NewFCExitReturn(7, [32]byte{2}, cipher)
		if err != nil {
			t.Fatal(err)
		}
		b, err := xwire.EncodeNativeXAPFullLocalOutput(change, 7, MaxBlockPayload)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := xwire.DecodeNativeXAPFullLocalOutput(b, 7, len(b))
		if err != nil || !decoded.IsFCExitReturn() || !bytes.Equal(decoded.SAssets.Recovery, cipher) {
			t.Fatalf("compact change with %d bytes of recovery: %v", n, err)
		}
	}
	if _, err := xwire.NewFCExitReturn(7, [32]byte{2}, make([]byte, shortest)); err == nil {
		t.Fatal("ordinary F recovery size accepted for compact change")
	}
	host := xwire.TxID{3}
	for _, family := range []byte{xwire.Bitcoin, xwire.Ethereum} {
		chain := uint32(family)<<8 | uint32(xwire.Regtest)
		script, err := xwire.ItemScript(chain, host, 1)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := NewPlanFAnchor(ctx, script, 7)
		if err != nil {
			t.Fatal(err)
		}
		var raw bytes.Buffer
		if err := tx.Serialize(&raw); err != nil {
			t.Fatalf("chain %d compact F registration: %v", chain, err)
		}
		got := checkSyntheticXAPCompatStock(t, raw.Bytes())
		if len(got.TxIn) != 1 || len(got.TxOut) != 1 || !got.TxOut[0].IsFAnchor() ||
			got.TxOut[0].SAssets.SpendChain != 7 || got.TxHash() != tx.TxHash() {
			t.Fatalf("chain %d changed compact F reference", chain)
		}
		ref, err := xwire.ReadItem(got.TxIn[0].SignatureScript)
		if err != nil || ref.Chain != chain || ref.Hash != host || ref.Index != 1 {
			t.Fatalf("chain %d lost source item: %v", chain, err)
		}
		got.AddTxOut(got.TxOut[0])
		if err := got.Serialize(&raw); err == nil {
			t.Fatal("one F registration accepted two outputs")
		}
		// A host hash without the ordinal cannot identify a compact F output.
		short := append([]byte{34}, script[1:35]...)
		tx.TxIn[0].SignatureScript = append(short, 0, 0, 0, 0)
		if err := tx.Serialize(&raw); err == nil {
			t.Fatal("compact F registration accepted a bare source hash")
		}
	}
}
