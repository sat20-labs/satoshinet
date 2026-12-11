//go:build xapnative

package wire

import (
	"bytes"
	"testing"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
)

func TestDevNativeXAPFullMoveFrame(t *testing.T) {
	context := NativeXAPContext{Universe: [32]byte{1}, ExecChain: [2]byte{nativeXAPSatoshiNet, nativeXAPRegtest}}
	previous := OutPoint{Hash: chainhash.Hash{2}, Index: 0}
	out, err := NewNativeXAPFullLocalOutput([32]byte{3}, 0, make([]byte, nativeXAPFullLocalRecovery+nativeXAPFMinCipher))
	if err != nil {
		t.Fatal(err)
	}
	draft, err := NewDevNativeXAPFullMoveBase(context, previous, 0, out, []byte{4}, MaxBlockPayload)
	if err != nil {
		t.Fatal(err)
	}
	// These are frame test bytes, not a valid authorization or proof.
	witness := DevNativeXAPFullMoveWitness{AuthTag: [32]byte{5}, Proof: [128]byte{6}}
	cap := len(draft.BaseBytes()) + devNativeXAPFullMoveFullOverhead
	full, err := BuildDevNativeXAPFullMove(draft.BaseBytes(), context, previous, 0, witness, cap)
	if err != nil {
		t.Fatal(err)
	}
	raw := full.FullBytes()
	if raw[5] != 0xff || len(raw) != cap || raw[len(draft.BaseBytes())] != 0xa3 ||
		!bytes.Equal(full.WitnessBytes()[:3], []byte{0x02, 0x20, 0x05}) || full.WitnessBytes()[34] != 0x80 {
		t.Fatalf("not the canonical two-item stock stack: %x", full.WitnessBytes()[:35])
	}
	gotDraft, gotWitness, gotFull, err := ParseDevNativeXAPFullMove(raw, context, previous, 0, cap)
	if err != nil {
		t.Fatal(err)
	}
	if gotWitness != witness || gotDraft.Previous != previous || !bytes.Equal(gotDraft.TxData, []byte{4}) ||
		!bytes.Equal(gotDraft.Output.SAssets.Recovery, out.SAssets.Recovery) ||
		!bytes.Equal(gotFull.BaseBytes(), draft.BaseBytes()) || gotFull.TxID() != draft.TxID() ||
		gotFull.WitnessID() != full.WitnessID() || gotFull.WitnessID() == gotFull.TxID() {
		t.Fatal("frame changed Base, identities, output, or witness")
	}
	if _, _, err := ParseNativeXAPTransparentFull(raw, context, TxVersion, cap); err == nil {
		t.Fatal("ordinary transparent parser selected the development profile")
	}
	if _, err := BuildDevNativeXAPFullMove(draft.BaseBytes(), context, previous, 0, witness, cap-1); err == nil {
		t.Fatal("build exceeded cap")
	}
	wrongCount := bytes.Clone(raw)
	wrongCount[len(draft.BaseBytes())+1] = 1
	for _, sample := range [][]byte{draft.BaseBytes(), raw[:len(raw)-1], append(bytes.Clone(raw), 0), wrongCount} {
		if _, _, _, err := ParseDevNativeXAPFullMove(sample, context, previous, 0, MaxBlockPayload); err == nil {
			t.Fatal("accepted noncanonical detached Full")
		}
	}
	if _, _, _, err := ParseDevNativeXAPFullMove(raw, context, previous, 1, cap); err == nil {
		t.Fatal("accepted mismatched ChainSlot")
	}
	if _, _, _, err := ParseDevNativeXAPFullMove(raw, context, previous, 0, cap-1); err == nil {
		t.Fatal("parse exceeded cap")
	}
}

func TestNativeXAPFullMoveStockRoundTrip(t *testing.T) {
	ctx := NativeXAPContext{Universe: [32]byte{1}, ExecChain: [2]byte{nativeXAPSatoshiNet, nativeXAPRegtest}}
	previous := OutPoint{Hash: chainhash.Hash{2}, Index: 1}
	for _, slot := range []byte{0, 2, 255} {
		out, err := NewNativeXAPFullLocalOutput([32]byte{3}, slot, make([]byte, nativeXAPFullLocalRecovery+nativeXAPFMinCipher))
		if err != nil {
			t.Fatal(err)
		}
		draft, err := NewDevNativeXAPFullMoveBase(ctx, previous, slot, out, []byte{4}, MaxBlockPayload)
		if err != nil {
			t.Fatal(err)
		}
		witness := DevNativeXAPFullMoveWitness{AuthTag: [32]byte{5}, Proof: [128]byte{6}}
		full, err := BuildDevNativeXAPFullMove(draft.BaseBytes(), ctx, previous, slot, witness, MaxBlockPayload)
		if err != nil {
			t.Fatal(err)
		}
		raw := full.FullBytes()
		// Stream framing must leave the next transaction untouched.
		stream := bytes.NewReader(append(bytes.Clone(raw), 0x42))
		var tx MsgTx
		if err := tx.Deserialize(stream); err != nil {
			t.Fatal("stock F spend decode", err)
		}
		if stream.Len() != 1 || !tx.IsNativeXAPFullMove() || tx.IsNativeXAPSemiSpend() ||
			tx.TxHash() != full.TxID() || tx.WitnessHash() != full.WitnessID() ||
			tx.SerializeSize() != len(raw) || tx.SerializeSizeStripped() != len(draft.BaseBytes()) ||
			tx.TxOut[0].SAssets.SpendChain != uint32(slot) {
			t.Fatal("stock F spend framing changed canonical identities or geometry")
		}
		var encoded, stripped bytes.Buffer
		if err := tx.Copy().Serialize(&encoded); err != nil || !bytes.Equal(encoded.Bytes(), raw) {
			t.Fatal("stock F Full round trip", err)
		}
		if err := tx.SerializeNoWitness(&stripped); err != nil || !bytes.Equal(stripped.Bytes(), draft.BaseBytes()) {
			t.Fatal("stock F Base round trip", err)
		}
		changed := tx.Copy()
		changed.TxIn[0].Witness[1][0] ^= 1
		if changed.TxHash() != tx.TxHash() || changed.WitnessHash() == tx.WitnessHash() {
			t.Fatal("witness changed base identity or failed to change witness identity")
		}
		changed.TxIn[0].Witness[1] = changed.TxIn[0].Witness[1][:127]
		if changed.Serialize(&bytes.Buffer{}) == nil {
			t.Fatal("stock encoder accepted wrong proof width")
		}
		// No implicit proof or slot authorization follows from stock decoding.
		if _, _, _, err := ParseDevNativeXAPFullMove(raw, ctx, previous, slot^1, MaxBlockPayload); err == nil {
			t.Fatal("named proof parser accepted wrong slot")
		}
		bad := bytes.Clone(raw)
		bad[len(draft.BaseBytes())+1] = 1
		for _, sample := range [][]byte{bad, raw[:len(raw)-1], draft.BaseBytes()} {
			if err := new(MsgTx).Deserialize(bytes.NewReader(sample)); err == nil {
				t.Fatal("stock decoder accepted malformed or incomplete F spend")
			}
		}
	}
}
