package common

import (
	"bytes"
	"math/big"
	"testing"

	idxcommon "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

func TestDescendPayloadV2RoundTrip(t *testing.T) {
	l1TxId := "820cf0b942b301b548fd1fd65c7cd7a8d57ddcbd31d9c1811b9da17fb8c38e58"
	payload, err := EncodeDescendPayloadV2(l1TxId, DESCEND_OP_SPLICING_OUT, []uint32{1, 3})
	if err != nil {
		t.Fatalf("EncodeDescendPayloadV2 failed: %v", err)
	}

	decoded, err := ParseDescendPayload(payload)
	if err != nil {
		t.Fatalf("ParseDescendPayload failed: %v", err)
	}
	if decoded.Version != 2 {
		t.Fatalf("version mismatch: got %d", decoded.Version)
	}
	if decoded.Operation != DESCEND_OP_SPLICING_OUT {
		t.Fatalf("operation mismatch: got %d", decoded.Operation)
	}
	if decoded.L1TxId != l1TxId {
		t.Fatalf("l1 txid mismatch: got %s want %s", decoded.L1TxId, l1TxId)
	}
	if len(decoded.ReturnedOutputVouts) != 2 ||
		decoded.ReturnedOutputVouts[0] != 1 ||
		decoded.ReturnedOutputVouts[1] != 3 {
		t.Fatalf("returned vouts mismatch: %v", decoded.ReturnedOutputVouts)
	}
}

func TestDescendPayloadV1Legacy(t *testing.T) {
	decoded, err := ParseDescendPayload([]byte("legacy-txid"))
	if err != nil {
		t.Fatalf("ParseDescendPayload failed: %v", err)
	}
	if decoded.Version != 1 {
		t.Fatalf("version mismatch: got %d", decoded.Version)
	}
	if decoded.Operation != DESCEND_OP_UNKNOWN {
		t.Fatalf("operation mismatch: got %d", decoded.Operation)
	}
	if decoded.L1TxId != "legacy-txid" {
		t.Fatalf("legacy l1 txid mismatch: %s", decoded.L1TxId)
	}
	if decoded.LegacyPayload != "legacy-txid" {
		t.Fatalf("legacy payload mismatch: %s", decoded.LegacyPayload)
	}
}


func TestNativeXAPDescendChainSlots(t *testing.T) {
	ctx := wire.NativeXAPContext{Universe: [32]byte{1}, ExecChain: [2]byte{1, 2}}
	locator := make([]byte, 34)
	locator[1], locator[2] = 2, 1
	ascend, err := EncodePureXAPAscendScript(locator)
	if err != nil {
		t.Fatal(err)
	}
	pay := make([]byte, 34)
	pay[0], pay[1], pay[2] = 0x51, 0x20, 1
	assets := wire.TxAssets{{
		Name: wire.AssetName{Protocol: "xap", Type: idxcommon.ASSET_TYPE_FT, Ticker: "gas"},
		Amount: idxcommon.Decimal{Precision: 0, Value: big.NewInt(1)},
	}}
	tx, _, err := wire.NewNativeXAPBTCInboundTBase(ctx, wire.TxVersion, ascend, pay, assets, wire.MaxBlockPayload)
	if err != nil {
		t.Fatal(err)
	}
	// The classifier is only a structural routing check, not proof or
	// admission. Exercise mixed actual output positions on this typed tx.
	slotMap := map[byte]uint32{0: uint32(DevXAPSNChain), 9: uint32(DevXAPETHChain), 2: uint32(DevXAPBTCChain)}
	mLocal := wire.NewSUTXOTxOut(&wire.SOutput{Mode: wire.PrivacyModeSemi, SpendChain: 0}, pay)
	fScript, err := DescendD3Script(DescendD3Payload{Destination: DevXAPETHChain, Kind: DescendD3XAP})
	if err != nil {
		t.Fatal(err)
	}
	fRemote := wire.NewSUTXOTxOut(&wire.SOutput{Mode: wire.PrivacyModeFull, SpendChain: 9}, fScript)
	mScript, err := DescendD3Script(DescendD3Payload{Destination: DevXAPETHChain, Kind: DescendD3XAP, PayScript: pay})
	if err != nil {
		t.Fatal(err)
	}
	mRemote := wire.NewSUTXOTxOut(&wire.SOutput{Mode: wire.PrivacyModeSemi, SpendChain: 9}, mScript)
	tx.TxOut = append(tx.TxOut, mLocal, fRemote, mRemote)
	exports, native, err := ClassifyNativeXAPDescends(tx, slotMap)
	if err != nil || !native || len(exports) != 2 || exports[0].Vout != 2 || exports[0].Mode != wire.PrivacyModeFull ||
		exports[1].Vout != 3 || exports[1].Mode != wire.PrivacyModeSemi {
		t.Fatalf("mixed slot routing: %+v %v %v", exports, native, err)
	}
	for _, tc := range []struct {
		name string
		slot uint32
		script []byte
		slots map[byte]uint32
	}{
		{"missing map", 0, pay, nil},
		{"unassigned slot", 8, pay, slotMap},
		{"legacy chain tag", uint32(DevXAPSNChain), pay, slotMap},
		{"foreign without D3", 9, pay, slotMap},
		{"different D3 destination", 2, mScript, slotMap},
		{"local with foreign D3", 0, mScript, slotMap},
		{"M without PayScript", 9, fScript, slotMap},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx.TxOut[1] = wire.NewSUTXOTxOut(&wire.SOutput{Mode: wire.PrivacyModeSemi, SpendChain: tc.slot}, tc.script)
			if got, native, err := ClassifyNativeXAPDescends(tx, tc.slots); err == nil || !native || got != nil {
				t.Fatalf("invalid private routing was accepted or partly published: %+v %v %v", got, native, err)
			}
		})
	}
}

func TestSharedXAPDescendD3Adapter(t *testing.T) {
	// The shared codec must retain the exact original SatoshiNet D3
	// wrapper for both small and PUSHDATA2-sized payloads.
	for _, n := range []int{0, 21, 70, MAX_PAYLOAD_LEN - 5} {
		body := bytes.Repeat([]byte{0x42}, n)
		p := DescendD3Payload{Destination: DevXAPETHChain, Kind: DescendD3XAP, PayScript: body}
		raw, err := EncodeDescendD3(p)
		if err != nil {
			t.Fatal(err)
		}
		want := append([]byte{0x58, 0x01, 0x02, 0x02, 0x02}, body...)
		if !bytes.Equal(raw, want) {
			t.Fatalf("XAP payload changed at %d bytes", n)
		}
		oldScript, err := NullDataScript(CONTENT_TYPE_DESCENDING, raw)
		if err != nil {
			t.Fatal(err)
		}
		script, err := DescendD3Script(p)
		if err != nil || !bytes.Equal(script, oldScript) {
			t.Fatalf("XAP wrapper changed at %d bytes: %v", n, err)
		}
		decoded, err := ParseDescendD3Script(script)
		if err != nil || decoded.Destination != p.Destination || decoded.Kind != p.Kind ||
			decoded.STP != nil || !bytes.Equal(decoded.PayScript, body) {
			t.Fatalf("XAP wrapper round trip at %d bytes: %v", n, err)
		}
		for _, invalid := range [][]byte{
			append(bytes.Clone(script), 0),
			script[:len(script)-1],
		} {
			if _, err := ParseDescendD3Script(invalid); err == nil {
				t.Fatal("malformed D3 wrapper accepted")
			}
		}
	}
	// STP is not the XAP route, and still has its original settlement layout.
	stp := DescendD3Payload{Destination: DevXAPBTCChain, Kind: DescendD3STP,
		STP: &DescendD3Settlement{Operation: DESCEND_OP_SPLICING_OUT, ReturnedOutputVouts: []uint32{1, 3}}}
	stp.STP.L1TxID[0] = 1
	script, err := DescendD3Script(stp)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := ParseDescendD3Script(script)
	if err != nil || decoded.Kind != DescendD3STP || decoded.STP == nil ||
		decoded.STP.L1TxID != stp.STP.L1TxID ||
		len(decoded.STP.ReturnedOutputVouts) != 2 ||
		decoded.STP.ReturnedOutputVouts[0] != 1 || decoded.STP.ReturnedOutputVouts[1] != 3 {
		t.Fatalf("STP D3 settlement changed: %v", err)
	}
}
