//go:build rpctest || xapnative

package blockchain

import (
	"bytes"
	"testing"

	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

func TestNativePrivateStorageRequiresSlotProfile(t *testing.T) {
	const slot = byte(0)
	key, pub := btcec.PrivKeyFromBytes([]byte{1})
	defer key.Zero()
	pay, err := txscript.PayToTaprootScript(txscript.ComputeTaprootKeyNoScript(pub))
	if err != nil {
		t.Fatal(err)
	}
	context := wire.NativeXAPContext{Universe: [32]byte{1}, ExecChain: [2]byte{1, 2}}
	ascend := append([]byte{34, 0, 2}, bytes.Repeat([]byte{6}, 32)...)
	ascend = append(ascend, 0, 0, 0, 0)
	selected := wire.NativeXAPBTCInboundMOutput{
		EntryCount: 2, EncryptionKey: [32]byte{7}, Commitment: [32]byte{8},
		Ephemeral: [32]byte{9}, Ciphertext: bytes.Repeat([]byte{10}, 4*32), Tag: [32]byte{11},
	}
	tx, _, err := wire.NewNativeXAPBTCInboundMSlottedBase(context, wire.TxVersion, ascend, pay, selected, slot, wire.MaxBlockPayload)
	if err != nil {
		t.Fatal(err)
	}
	m := tx.TxOut[0]
	mRaw, err := encodeStoredNativePrivateForSlot(m, 5, false, slot)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := wire.EncodeDevNativeXAPSemiLocalOutput(m, slot, wire.MaxBlockPayload)
	if err != nil {
		t.Fatal(err)
	}
	var expected bytes.Buffer
	expected.WriteString(storedNativeMPrefix)
	expected.WriteByte(storedNativeMVersion)
	if err := wire.WriteVarInt(&expected, 0, 5); err != nil {
		t.Fatal(err)
	}
	expected.Write(payload)
	if !bytes.Equal(expected.Bytes(), mRaw) {
		t.Fatal("canonical M storage payload changed")
	}
	mOut, height, n, err := decodeStoredNativePrivateForSlot(mRaw, slot)
	if err != nil || height != 5 || n != len(mRaw) || mOut.SAssets.SpendChain != uint32(slot) {
		t.Fatal("canonical M storage roundtrip failed", err)
	}
	if _, err := serializeUtxoEntry(NewUtxoEntry(m, 5, false)); err == nil {
		t.Fatal("unscoped UTXO accepted M")
	}
	if _, err := deserializeUtxoEntry(mRaw); err == nil {
		t.Fatal("unscoped UTXO decoded M")
	}
	if _, err := serializeSpendJournalEntryChecked([]SpentTxOut{{SAssets: m.SAssets, PkScript: m.PkScript, Height: 5}}); err == nil {
		t.Fatal("unscoped undo journal accepted M")
	}

	f, err := wire.NewNativeXAPFullLocalOutput([32]byte{1}, slot, bytes.Repeat([]byte{2}, 6*32))
	if err != nil {
		t.Fatal(err)
	}
	manifest := &devBTCNativeFVerifiedManifest{spendChainSlot: slot}
	fRaw, err := serializeStoredNativeFForManifest(f, 5, false, manifest)
	if err != nil {
		t.Fatal(err)
	}
	fOut, height, err := decodeStoredNativeFForManifest(fRaw, manifest)
	if err != nil || height != 5 || fOut.SAssets.SpendChain != uint32(slot) || !bytes.Equal(fOut.PkScript, f.PkScript) {
		t.Fatal("canonical F storage roundtrip failed", err)
	}
	if _, err := serializeStoredNativeFForManifest(f, 5, false, nil); err == nil {
		t.Fatal("unscoped F serializer accepted output")
	}
	if _, _, err := decodeStoredNativeFForManifest(fRaw, nil); err == nil {
		t.Fatal("unscoped F decoder accepted output")
	}
	if _, _, err := decodeStoredNativeFForManifest(fRaw, &devBTCNativeFVerifiedManifest{spendChainSlot: slot + 1}); err == nil {
		t.Fatal("F decoder accepted a different slot")
	}
	if _, err := serializeUtxoEntry(NewUtxoEntry(f, 5, false)); err == nil {
		t.Fatal("unscoped UTXO accepted F")
	}
	if _, err := deserializeUtxoEntry(fRaw); err == nil {
		t.Fatal("unscoped UTXO decoded F")
	}
	// The shared decoder selects the stored row tier, not the arrival
	// profile or the witness shape. The actual slot remains mandatory.
	for _, item := range []struct {
		raw []byte
		out *wire.TxOut
		version byte
	}{
		{mRaw, m, storedNativeMVersion},
		{fRaw, f, storedNativeFVersion},
	} {
		got, h, n, err := decodeStoredNativePrivateForSlot(append(bytes.Clone(item.raw), 42), slot)
		if err != nil || h != 5 || n != len(item.raw) || !equalNativeSpendOutput(got, item.out) {
			t.Fatal("shared private record failed to roundtrip", err)
		}
		if _, _, _, err := decodeStoredNativePrivateForSlot(item.raw, slot+1); err == nil {
			t.Fatal("shared private decoder accepted a different slot")
		}
		wrongVersion := bytes.Clone(item.raw)
		wrongVersion[len(storedNativeMPrefix)] = storedNativeMVersion
		if item.version == storedNativeMVersion {
			wrongVersion[len(storedNativeMPrefix)] = storedNativeFVersion
		}
		if _, _, _, err := decodeStoredNativePrivateForSlot(wrongVersion, slot); err == nil {
			t.Fatal("shared private decoder accepted inconsistent record version and output tier")
		}
	}
}
