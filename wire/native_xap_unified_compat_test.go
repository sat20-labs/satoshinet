package wire

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	xwire "github.com/sat20-labs/xaplib/wire"
)

type historicalXAPCompatTxPin struct {
	start, length int
	txid, wtxid   string
	anchor        bool
}

// These are committed SatoshiNet testnet blocks, not synthetic wire vectors.
// The three block identities also appear in blockchain/validate.go's
// historical replay rules. The transaction positions and hashes below were
// independently extracted from the raw fixtures using the old framing;
// they are not derived by serializing transactions under test.
func TestNativeXAPUnifiedCompatHistorical(t *testing.T) {
	const sameAnchor = "2025513a5ad2bdb180bc1d239915fa813237f9c6724acfcaf5ae02971d803215"
	const historicA = "12818525d7a1a6801dce1143e03c2b4bea6f59c8e76c2e7dad1cb6f2fff094e7"
	const historicB = "ffd55194f0dae8daf18b1831fda96257cd73ad835869838cc49c1cf1f6bcbd49"
	const historicC = "5da834f2e726daac5341dec4d7ce20c906969ac8517fb3b7f776b703b72030e9"
	vectors := []struct {
		height int
		block  string
		txs    []historicalXAPCompatTxPin
	}{
		{1708, "ac11b5d39e67af3ea2177150be8021a969383c7528675e97a4c6c93ce4785964", []historicalXAPCompatTxPin{
			{81, 204, "a1f64bc3407f2e986cfc285545907d8f3a5938f347f80f0684e89b7c6181172a", "c890d14aea22d7c49912bbe1828c933c181802f2571d1dd894c1c732a2458eb7", false},
			{285, 609, sameAnchor, sameAnchor, true},
		}},
		{1709, "7120c6cb241034f458893b38d7a01e8c8b65fd7962c0b42ac76e526ea355ef30", []historicalXAPCompatTxPin{
			{81, 204, "078bbb4e535eee04f98f998de9d2912baa6a46b2f105ed467f21320c00200722", "2a5d564cf8c0872cf8fa753373d68cc90116262f33a919a0205f713df2437469", false},
			{285, 609, sameAnchor, sameAnchor, true},
		}},
		{1748, "af898ea0b898e1e93024aef9e39aefd26077421666eabbac37f14f7743fa712e", []historicalXAPCompatTxPin{
			{81, 204, "6e3edd6616a5e8622e28ddbaf9a30c414566898611fac7fb362a9f97f8ba8a30", "15545eb1221548c098f6cf48bd32915401990c0baa5e8ec219734e4447ac7e51", false},
			{285, 599, historicA, historicA, true},
			{884, 604, historicB, historicB, true},
			{1488, 606, historicC, historicC, true},
		}},
	}
	for _, vector := range vectors {
		t.Run(fmt.Sprint(vector.height), func(t *testing.T) {
			path := filepath.Join("..", "blockchain", "testdata", fmt.Sprintf("testnet-anchor-%d.hex", vector.height))
			historical, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := hex.DecodeString(strings.TrimSpace(string(historical)))
			if err != nil {
				t.Fatal(err)
			}
			checkHistoricalXAPCompatBlock(t, raw, vector.block, vector.txs)
		})
	}
}

func checkHistoricalXAPCompatBlock(t *testing.T, raw []byte, blockID string, pins []historicalXAPCompatTxPin) {
	t.Helper()
	var block MsgBlock
	reader := bytes.NewReader(raw)
	if err := block.BtcDecode(reader, ProtocolVersion, WitnessEncoding); err != nil || reader.Len() != 0 {
		t.Fatalf("whole historical block decode: remaining=%d, err=%v", reader.Len(), err)
	}
	if got := block.BlockHash(); got.String() != blockID || got != chainhash.DoubleHashH(raw[:MaxBlockHeaderPayload]) || block.HasNativeXAPTransactions() {
		t.Fatalf("historical block identity/classification changed: %s", got)
	}
	var encoded bytes.Buffer
	if err := block.Serialize(&encoded); err != nil || !bytes.Equal(raw, encoded.Bytes()) {
		t.Fatalf("historical block raw bytes changed: %v", err)
	}
	var located MsgBlock
	locationReader := bytes.NewBuffer(raw)
	locs, err := located.DeserializeTxLoc(locationReader)
	if err != nil || locationReader.Len() != 0 || len(locs) != len(pins) || len(block.Transactions) != len(pins) || located.BlockHash() != block.BlockHash() {
		t.Fatalf("historical block transaction boundaries changed: %v", err)
	}
	for i, pin := range pins {
		if locs[i] != (TxLoc{TxStart: pin.start, TxLen: pin.length}) || pin.start+pin.length > len(raw) {
			t.Fatalf("transaction %d: changed file location: %+v", i, locs[i])
		}
		original := raw[pin.start : pin.start+pin.length]
		var tx MsgTx
		standalone := bytes.NewReader(original)
		if err := tx.Deserialize(standalone); err != nil || standalone.Len() != 0 {
			t.Fatalf("transaction %d: standalone historical decode: %v", i, err)
		}
		checkHistoricalXAPCompatTx(t, original, &tx, pin)
		checkHistoricalXAPCompatTx(t, original, block.Transactions[i], pin)
		checkHistoricalXAPCompatTx(t, original, located.Transactions[i], pin)
	}
}

func checkHistoricalXAPCompatTx(t *testing.T, raw []byte, tx *MsgTx, pin historicalXAPCompatTxPin) {
	t.Helper()
	var full, base bytes.Buffer
	if tx.IsNativeXAP() || tx.HasSUTXOOutputs() || (pin.anchor && !isNativeXAPAscendInput(tx.TxIn[0])) ||
		tx.HasWitness() != (pin.txid != pin.wtxid) {
		t.Fatalf("historical transaction semantic classification changed: %s", pin.txid)
	}
	if err := tx.Serialize(&full); err != nil || !bytes.Equal(raw, full.Bytes()) {
		t.Fatalf("historical transaction %s full bytes changed: %v", pin.txid, err)
	}
	if err := tx.SerializeNoWitness(&base); err != nil {
		t.Fatalf("historical transaction %s stripped encode: %v", pin.txid, err)
	}
	txid, wtxid := tx.TxHash(), tx.WitnessHash()
	if txid.String() != pin.txid || wtxid.String() != pin.wtxid ||
		txid != chainhash.DoubleHashH(base.Bytes()) || wtxid != chainhash.DoubleHashH(raw) {
		t.Fatalf("historical transaction identifiers changed: TxID=%s WTxID=%s", txid, wtxid)
	}
}

// No accepted SatoshiNet block containing an old native M was located in
// the archived inputs. These are independent synthetic framing fixtures;
// their commitment and recovery bytes are not network authorization.
func TestNativeXAPUnifiedCompatSyntheticM(t *testing.T) {
	context := NativeXAPContext{Universe: [32]byte{0x11}, ExecChain: [2]byte{1, 2}}
	ascend := append([]byte{34, 0, 2}, bytes.Repeat([]byte{0x12}, 32)...)
	ascend = append(ascend, 0, 0, 0, 0)
	pay := append([]byte{0x51, 32}, bytes.Repeat([]byte{0x13}, 32)...)
	selected := NativeXAPBTCInboundMOutput{
		EntryCount: 1, EncryptionKey: [32]byte{0x14}, Commitment: [32]byte{0x15},
		Ephemeral: [32]byte{0x16}, Ciphertext: bytes.Repeat([]byte{0x17}, 96), Tag: [32]byte{0x18},
	}
	legacy, legacyBodyAt := syntheticXAPCompatM(context, ascend, pay, selected, nil)
	var legacyStock MsgTx
	if err := legacyStock.DeserializeBytes(legacy); err == nil {
		t.Fatal("stock decoder accepted the retired implicit-slot M grammar")
	}
	var legacyBlock MsgBlock
	if err := legacyBlock.DeserializeBytes(syntheticXAPCompatBlock(legacy)); err == nil {
		t.Fatal("block decoder accepted the retired implicit-slot M grammar")
	}
	for _, slot := range []byte{0, 37} {
		t.Run(fmt.Sprintf("explicit-slot-%d", slot), func(t *testing.T) {
			raw, bodyAt := syntheticXAPCompatM(context, ascend, pay, selected, &slot)
			if bodyAt != legacyBodyAt || len(raw) != len(legacy)+1 || raw[bodyAt+1] != slot || bytes.Equal(raw, legacy) {
				t.Fatal("bad synthetic fixture for exactly one explicit slot byte")
			}
			if !nativeXAPSlottedMEnabled {
				var tx MsgTx
				var block MsgBlock
				if err := tx.DeserializeBytes(raw); !errors.Is(err, ErrInvalidNativeXAPFrame) {
					t.Fatalf("default stock transaction parser selected experimental M: %v", err)
				}
				if err := block.DeserializeBytes(syntheticXAPCompatBlock(raw)); err == nil {
					t.Fatal("default block parser selected experimental M")
				}
				return
			}
			// Use the shared implementations of the development-only named
			// wrappers so the very same test file also builds with no tags.
			parseSlotted := func(data []byte, expected byte) (*MsgTx, *NativeXAPFrame, error) {
				return parseNativeXAPTypedFrameWithOutputSyntax(data, context, TxVersion, NativeXAPBaseForm,
					MaxBlockPayload, true, nativeXAPOutputSyntax{semiSlot: &expected})
			}
			buildSlotted := func(tx *MsgTx, expected byte) (*NativeXAPFrame, error) {
				return encodeNativeInboundMBase(tx, context, TxVersion, &expected, MaxBlockPayload)
			}
			built, builtFrame, err := newNativeInboundMBase(context, TxVersion, ascend, pay, selected, &slot, MaxBlockPayload)
			if err != nil || !bytes.Equal(builtFrame.BaseBytes(), raw) {
				t.Fatalf("named slotted M constructor differs from fixed raw: %v", err)
			}
			parsed, frame, err := parseSlotted(raw, slot)
			if err != nil || frame.TxID() != chainhash.DoubleHashH(raw) || parsed.TxOut[0].SAssets.SpendChain != uint32(slot) {
				t.Fatalf("named slotted M parser changed explicit slot or identity: %v", err)
			}
			// The independently constructed wire vector is also the shared
			// core's exact input/output/TxData/LockTime model, not another
			// native-only encoding. This covers the explicit zero slot too.
			commonRaw := raw[nativeXAPBaseHeaderSize:]
			commonReader := &io.LimitedReader{R: bytes.NewReader(commonRaw), N: int64(len(commonRaw))}
			commonTx, err := xwire.ReadTxCore(commonReader, TxVersion, true)
			if err != nil || commonReader.N != 0 || len(commonTx.TxIn) != 1 ||
				!commonTx.TxIn[0].IsAnchor() || len(commonTx.TxOut) != 1 ||
				commonTx.TxOut[0].SAssets == nil || commonTx.TxOut[0].SAssets.SpendChain != uint32(slot) ||
				len(commonTx.TxData) != 0 || commonTx.LockTime != 0 {
				t.Fatalf("shared core changed named M Anchor: %v", err)
			}
			var commonBytes bytes.Buffer
			if err := commonTx.WriteTxCore(&commonBytes, len(commonRaw), true); err != nil ||
				!bytes.Equal(commonBytes.Bytes(), commonRaw) {
				t.Fatalf("shared core re-encoding changed native M Anchor: %v", err)
			}
			if _, err := xwire.ReadTxCore(&io.LimitedReader{R: bytes.NewReader(commonRaw), N: int64(len(commonRaw))},
				TxVersion, false); err == nil {
				t.Fatal("ordinary shared core accepted an Anchor input")
			}
			stock := checkSyntheticXAPCompatStock(t, raw)
			if got, explicit := stock.NativeXAPSemiSpendChainSlot(); !explicit || got != slot || stock.TxOut[0].SAssets.SpendChain != uint32(slot) {
				t.Fatalf("stock syntax did not preserve explicit slot %d (got %d, present %v)", slot, got, explicit)
			}
			if got, err := buildSlotted(stock.Copy(), slot); err != nil || !bytes.Equal(got.BaseBytes(), raw) {
				t.Fatalf("named slotted encoder changed copied stock M bytes: %v", err)
			}
			if _, _, err := parseSlotted(raw, slot^1); err == nil {
				t.Fatal("named parser accepted the wrong authenticated slot")
			}
			if _, err := buildSlotted(built, slot^1); err == nil {
				t.Fatal("named encoder accepted the wrong authenticated slot")
			}
			if _, _, err := parseSlotted(legacy, slot); err == nil {
				t.Fatal("implicit legacy M was accepted as explicit")
			}
			if _, err := encodeNativeInboundMBase(stock, context, TxVersion, nil, MaxBlockPayload); err == nil {
				t.Fatal("encoder omitted explicit slot")
			}
			out := stock.Copy().TxOut[0]
			out.SAssets.SpendChain = uint32(slot) + 256
			if _, err := encodeNativeXAPBTCInboundMOutput(out, &slot, MaxBlockPayload); err == nil {
				t.Fatal("full-width SpendChain was truncated to the correct low byte")
			}

			// Keep the even new-body discriminator while breaking a field or
			// removing the slot byte without changing the body's length. Neither
			// ordinary nor named decode may fall back to legacy M or legacy tx.
			badScript := bytes.Clone(raw)
			badScript[bodyAt+2] = 33
			noSlot := append(bytes.Clone(raw[:bodyAt+1]), raw[bodyAt+2:]...)
			for _, malformed := range [][]byte{badScript, noSlot, raw[:len(raw)-1]} {
				var tx MsgTx
				if err := tx.DeserializeBytes(malformed); !errors.Is(err, ErrInvalidNativeXAPFrame) {
					t.Fatalf("ordinary decoder did not reject malformed recognized M: %v", err)
				}
				if _, _, err := parseSlotted(malformed, slot); err == nil {
					t.Fatal("slotted parser accepted malformed new M")
				}
				var block MsgBlock
				if err := block.DeserializeBytes(syntheticXAPCompatBlock(malformed)); err == nil {
					t.Fatal("mixed block rebounded malformed native M to a legacy slot")
				}
			}
		})
	}
}

// Produce the specific old/new test vector without calling either new
// encoder. Values use existing fixed version/context/ASCEND framing.
func syntheticXAPCompatM(context NativeXAPContext, ascend, pay []byte, selected NativeXAPBTCInboundMOutput, slot *byte) ([]byte, int) {
	raw := binary.LittleEndian.AppendUint32(nil, 1)
	raw = append(raw, 0x00, 0xfe)
	raw = append(raw, context.Universe[:]...)
	raw = append(raw, context.ExecChain[:]...)
	raw = append(raw, 1, 36) // one input, serialized OutPoint size
	raw = append(raw, make([]byte, 32)...)
	raw = binary.LittleEndian.AppendUint32(raw, 0xfffffffe)
	raw = append(raw, byte(len(ascend)))
	raw = append(raw, ascend...)
	raw = binary.LittleEndian.AppendUint32(raw, 0xfffffffe)
	raw = append(raw, 1, 0x01, 0xfd) // one output, private tag, uint16 CompactSize
	if slot == nil {
		raw = binary.LittleEndian.AppendUint16(raw, 261)
	} else {
		raw = binary.LittleEndian.AppendUint16(raw, 262)
	}
	bodyAt := len(raw)
	raw = append(raw, 0x02) // M mode
	if slot != nil {
		raw = append(raw, *slot)
	}
	raw = append(raw, 34)
	raw = append(raw, pay...)
	raw = append(raw, 1)
	raw = append(raw, selected.EncryptionKey[:]...)
	raw = append(raw, selected.Commitment[:]...)
	raw = append(raw, selected.Ephemeral[:]...)
	raw = append(raw, selected.Ciphertext...)
	raw = append(raw, selected.Tag[:]...)
	return append(raw, 0, 0, 0, 0, 0), bodyAt // empty TxData and zero LockTime
}

func syntheticXAPCompatBlock(native []byte) []byte {
	legacy := blockOneBytes[MaxBlockHeaderPayload+1:]
	raw := append(bytes.Clone(blockOneBytes[:MaxBlockHeaderPayload]), 3)
	raw = append(raw, legacy...)
	raw = append(raw, native...)
	return append(raw, legacy...)
}

func checkSyntheticXAPCompatStock(t *testing.T, raw []byte) *MsgTx {
	t.Helper()
	var tx MsgTx
	if err := tx.DeserializeBytes(raw); err != nil {
		t.Fatal(err)
	}
	if !tx.IsNativeXAP() || tx.HasWitness() || tx.TxHash() != chainhash.DoubleHashH(raw) || tx.WitnessHash() != tx.TxHash() {
		t.Fatal("stock transaction changed the native type or witnessless frame identity")
	}
	var encoded bytes.Buffer
	if err := tx.Serialize(&encoded); err != nil || !bytes.Equal(encoded.Bytes(), raw) {
		t.Fatalf("stock transaction did not preserve native bytes: %v", err)
	}
	original := syntheticXAPCompatBlock(raw)
	var block MsgBlock
	reader := bytes.NewBuffer(original)
	locs, err := block.DeserializeTxLoc(reader)
	if err != nil || reader.Len() != 0 || len(locs) != 3 || !block.HasNativeXAPTransactions() {
		t.Fatalf("mixed block did not consume exactly three original slots: %v", err)
	}
	if locs[1].TxLen != len(raw) || block.Transactions[0].IsNativeXAP() || block.Transactions[2].IsNativeXAP() ||
		block.Transactions[1].TxHash() != tx.TxHash() || block.Transactions[1].WitnessHash() != tx.WitnessHash() ||
		block.BlockHash() != chainhash.DoubleHashH(original[:MaxBlockHeaderPayload]) {
		t.Fatal("mixed block changed a transaction boundary, identity, native type or header hash")
	}
	encoded.Reset()
	if err := block.Serialize(&encoded); err != nil || !bytes.Equal(encoded.Bytes(), original) {
		t.Fatalf("mixed block round trip changed original bytes: %v", err)
	}
	return &tx
}

func TestNativeXAPCommonTransparentAnchor(t *testing.T) {
	context := NativeXAPContext{Universe: [32]byte{0x11}, ExecChain: [2]byte{1, 2}}
	pay := append([]byte{0x51, 32}, bytes.Repeat([]byte{0x13}, 32)...)
	assets := TxAssets{{
		Name: AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: "gas"},
		Amount: common.Decimal{Precision: 2, Value: big.NewInt(12345)},
	}}
	for _, family := range []byte{nativeXAPBitcoin, nativeXAPEthereum} {
		t.Run(fmt.Sprint(family), func(t *testing.T) {
			ascend := append([]byte{34, family, nativeXAPRegtest}, bytes.Repeat([]byte{0x12}, 32)...)
			ascend = append(ascend, 0, 0, 0, 0)
			build, parse, wrong := NewNativeXAPBTCInboundTBase, ParseNativeXAPBTCInboundTBase, ParseNativeXAPETHInboundTBase
			if family == nativeXAPEthereum {
				build = func(ctx NativeXAPContext, version int32, ascend, pay []byte, assets TxAssets, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {
					return NewNativeXAPETHInboundTBase(ctx, version, ascend, []*TxOut{NewTxOut(0, assets, pay)}, maxBytes)
				}
				parse, wrong = ParseNativeXAPETHInboundTBase, ParseNativeXAPBTCInboundTBase
			}
			tx, frame, err := build(context, TxVersion, ascend, pay, assets, MaxBlockPayload)
			if err != nil {
				t.Fatal(err)
			}
			common := &xwire.MsgTx{
				Version: TxVersion, Context: xwire.Context{Universe: context.Universe, Chain: 0x0102},
				TxIn: sharedNativeXAPInputs(tx.TxIn), TxOut: tx.TxOut,
			}
			want, err := common.BuildFrame(nil, frame.BaseSize(), true)
			if err != nil || !bytes.Equal(want.BaseBytes(), frame.BaseBytes()) ||
				chainhash.Hash(want.TxID()) != frame.TxID() {
				t.Fatalf("named transparent Anchor differs from shared model: %v", err)
			}
			raw := frame.BaseBytes()
			if _, decoded, err := parse(raw, context, TxVersion, len(raw)); err != nil ||
				decoded.TxID() != frame.TxID() {
				t.Fatalf("named transparent Anchor round trip: %v", err)
			}
			if _, _, err := wrong(raw, context, TxVersion, len(raw)); err == nil {
				t.Fatal("accepted another source family")
			}
			if _, err := common.BuildFrame([]byte{0}, len(raw)+2, true); err == nil {
				t.Fatal("shared Anchor acquired a witness")
			}
			checkSyntheticXAPCompatStock(t, raw)
		})
	}
}

// A stock F Anchor shares the exact local commitment lock and explicit
// slot with the canonical transaction core. The obsolete one-byte lock
// must never be parsed as a different valid slot.
func TestNativeXAPCommonFullAnchor(t *testing.T) {
	context := NativeXAPContext{Universe: [32]byte{0x11}, ExecChain: [2]byte{1, 2}}
	ascend := append([]byte{34, 0, 2}, bytes.Repeat([]byte{0x12}, 32)...)
	ascend = append(ascend, 0, 0, 0, 0)
	selected := NativeXAPBTCFullOutput{Commitment: [32]byte{0x13}, Ephemeral: [32]byte{0x14},
		Ciphertext: bytes.Repeat([]byte{0x15}, xwire.NativeXAPFMinCipher), Tag: [32]byte{0x16}}
	for _, slot := range []byte{0, 37, 255} {
		frame, err := EncodeNativeXAPBTCFullLocalBase(context, TxVersion, slot, ascend, selected, MaxBlockPayload)
		if err != nil {
			t.Fatal(err)
		}
		raw := frame.BaseBytes()
		tx := checkSyntheticXAPCompatStock(t, raw)
		out := tx.TxOut[0]
		c, err := ExtractNativeXAPFullLock(out.PkScript)
		if err != nil || c != selected.Commitment || out.SAssets.SpendChain != uint32(slot) ||
			out.SAssets.Commitment != ([32]byte{}) {
			t.Fatalf("F commitment or explicit slot changed: %v", err)
		}
		common := &xwire.MsgTx{Version: tx.Version, Context: xwire.Context{Universe: context.Universe, Chain: 0x0102},
			TxIn: sharedNativeXAPInputs(tx.TxIn), TxOut: tx.TxOut}
		want, err := common.BuildFrame(nil, len(raw), true)
		if err != nil || !bytes.Equal(want.BaseBytes(), raw) {
			t.Fatalf("stock F differs from canonical Base: %v", err)
		}
		if _, _, err := ParseNativeXAPBTCFullLocalBase(raw, context, TxVersion, slot^1, len(raw)); err == nil {
			t.Fatal("accepted incorrect authenticated F slot")
		}
	}
	// Build an obsolete F output solely as malformed test bytes. It has
	// no ChainSlot, an OP_FALSE lock and a separate commitment.
	frame, err := EncodeNativeXAPBTCFullLocalBase(context, TxVersion, 0, ascend, selected, MaxBlockPayload)
	if err != nil {
		t.Fatal(err)
	}
	raw := frame.BaseBytes()
	bodyAt := bytes.Index(raw, append([]byte{3, 0, 34, 32}, selected.Commitment[:]...))
	if bodyAt < 2 || raw[bodyAt-2] != 1 || raw[bodyAt-1] != byte(1+1+1+34+64+len(selected.Ciphertext)) {
		t.Fatal("unexpected F test fixture layout")
	}
	legacy := bytes.Clone(raw[:bodyAt-1])
	legacy = append(legacy, byte(3+96+len(selected.Ciphertext)), 3, 1, 0)
	legacy = append(legacy, selected.Commitment[:]...)
	legacy = append(legacy, selected.Ephemeral[:]...)
	legacy = append(legacy, selected.Ciphertext...)
	legacy = append(legacy, selected.Tag[:]...)
	legacy = append(legacy, 0, 0, 0, 0, 0)
	var tx MsgTx
	if err := tx.DeserializeBytes(legacy); err == nil {
		t.Fatal("stock decoder accepted the retired implicit-slot F grammar")
	}
	var block MsgBlock
	if err := block.DeserializeBytes(syntheticXAPCompatBlock(legacy)); err == nil {
		t.Fatal("block decoder accepted the retired implicit-slot F grammar")
	}
}
