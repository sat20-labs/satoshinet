package anchortx

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	btcchaincfg "github.com/btcsuite/btcd/chaincfg"
	btcchainhash "github.com/btcsuite/btcd/chaincfg/chainhash"
	btcscript "github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerdb "github.com/sat20-labs/indexer/indexer/db"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/rgb11/baid64"
	"github.com/sat20-labs/rgb11/consensus"
	"github.com/sat20-labs/rgb11/consignment"
	"github.com/sat20-labs/rgb11/issuance"
	"github.com/sat20-labs/rgb11/schemas"
	"github.com/sat20-labs/rgb11/seals"
	"github.com/sat20-labs/rgb11/strict_types"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/btcec/ecdsa"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	common "github.com/sat20-labs/satoshinet/indexer/common"
	dkvs "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/stretchr/testify/require"
)

type nativeAnchorFacts struct {
	txid          [32]byte
	raw           []byte
	spent         bool
	archived      bool
	witnessCalls  int
	outpointCalls int
}

func (f *nativeAnchorFacts) CheckRGB11ChainNet(value strict_types.Value) error {
	return nativeproof.CheckBitcoinChainNet(value, btcchaincfg.TestNet4Params.GenesisHash.String())
}

func (f *nativeAnchorFacts) ResolveRGB11Witness(txid [32]byte) (consignment.WitnessEvidence, error) {
	f.witnessCalls++
	if txid != f.txid {
		return consignment.WitnessEvidence{}, consignment.ErrWitnessUnresolved
	}
	if f.archived {
		return consignment.WitnessEvidence{State: consignment.WitnessArchived}, nil
	}
	return consignment.WitnessEvidence{RawTx: f.raw, State: consignment.WitnessMined,
		BlockHeight: 10, BlockHash: strings.Repeat("3", 64)}, nil
}
func (f *nativeAnchorFacts) ResolveRGB11Outpoint(point consignment.Outpoint) (consignment.OutpointEvidence, error) {
	f.outpointCalls++
	return consignment.OutpointEvidence{Known: true, Exists: point.TxID == f.txid && point.Vout == 0, Spent: f.spent}, nil
}

func nativeAnchor(t *testing.T, named, legacy bool) (*wire.MsgTx, *nativeAnchorFacts) {
	t.Helper()
	return nativeAnchorWithFunding(t, named, legacy, false, nil)
}

func fixtureRegistryCore(t *testing.T) *btcec.PrivateKey {
	t.Helper()
	return testAnchorKeyFromMnemonic(t, "uniform bulb body vital later special era tourist build chief devote annual", 0)
}

func withTestnetRegistry(t *testing.T) {
	t.Helper()
	chain, testing := indexer.CHAIN, indexer.ENABLE_TESTING
	indexer.CHAIN, indexer.ENABLE_TESTING = "testnet", false
	t.Cleanup(func() { indexer.CHAIN, indexer.ENABLE_TESTING = chain, testing })
}

func nativeAnchorWithFunding(t *testing.T, named, legacy, public bool, coinbaseScript []byte) (*wire.MsgTx, *nativeAnchorFacts) {
	t.Helper()
	core, peer := testAnchorKeys(t)
	registryCore := fixtureRegistryCore(t)
	if public {
		peer = registryCore
	}
	witness, channelScript, err := GetP2WSHscript(core.PubKey().SerializeCompressed(), peer.PubKey().SerializeCompressed())
	require.NoError(t, err)
	funding := btcwire.NewMsgTx(2)
	if coinbaseScript != nil {
		funding.AddTxIn(btcwire.NewTxIn(&btcwire.OutPoint{Index: ^uint32(0)}, coinbaseScript, nil))
	} else {
		funding.AddTxIn(btcwire.NewTxIn(&btcwire.OutPoint{Hash: btcchainhash.Hash{7}, Index: 1}, nil, nil))
	}
	funding.AddTxOut(btcwire.NewTxOut(600, channelScript))
	hash := funding.TxHash()
	seal, err := seals.NewGraphBlindSeal(hash[:], 0, 21)
	require.NoError(t, err)
	issued, err := issuance.Issue(issuance.Spec{Kind: schemas.NIA, Network: issuance.BitcoinTestnet4,
		Ticker: "NAT", Name: "STP native anchor", Precision: 2, Timestamp: 1_700_000_001,
		Allocations: []issuance.Allocation{{Seal: seal, Amount: 12_345}}})
	require.NoError(t, err)
	proof, err := nativeproof.BuildRGB11([]byte(issued.Armor), nil)
	require.NoError(t, err)
	id, err := consensus.ParseContractID(issued.ContractID)
	require.NoError(t, err)
	fullID := hex.EncodeToString(id[:])
	ticker, err := dkvs.RGB11NameTicker("NAT", fullID)
	require.NoError(t, err)
	if !public && coinbaseScript == nil {
		require.Equal(t, nativeproof.RGB11AssetName("NAT", indexer.ASSET_TYPE_FT, id).Ticker, ticker)
	}
	assetTicker := ticker
	if legacy {
		assetTicker = fullID
	}
	assets := wire.TxAssets{{Name: wire.AssetName{Protocol: "rgb11", Type: indexer.ASSET_TYPE_FT,
		Ticker: assetTicker}, Amount: *indexer.NewDecimalWithScale(12_345, 2)}}
	if named {
		key, err := dkvs.RGB11NameKey(ticker)
		require.NoError(t, err)
		value, err := dkvs.RGB11NameValue(fullID)
		require.NoError(t, err)
		pubkey := registryCore.PubKey().SerializeCompressed()
		require.Equal(t, indexer.GetCoreNodePubKey(), hex.EncodeToString(pubkey))
		record, err := dkvs.NewRecord(key, value, pubkey,
			dkvs.RecordOptions{Seq: dkvs.RGB11NameProofSeq, IssueHeight: 10})
		require.NoError(t, err)
		digest := dkvs.SigningHash(record)
		record.Signature = ecdsa.Sign(registryCore, digest[:]).Serialize()
		proof, err = nativeproof.WithRGB11Name(proof, record)
		require.NoError(t, err)
	}
	var serialized bytes.Buffer
	require.NoError(t, funding.Serialize(&serialized))
	facts := &nativeAnchorFacts{txid: [32]byte(hash), raw: serialized.Bytes()}
	require.True(t, StartAnchorManager(&AnchorConfig{ChainParams: &chaincfg.TestNetParams,
		IndexerScheme: "http", IndexerHost: "unused.invalid", IndexerProxy: "testnet", NativeAssetResolver: facts}))
	t.Cleanup(Stop)
	outpoint := (&btcwire.OutPoint{Hash: hash, Index: 0}).String()
	unsigned, err := common.StandardAnchorScriptWithSig(outpoint, witness, 0, assets, nil)
	require.NoError(t, err)
	tx := wire.NewMsgTx(wire.TxVersion)
	input := wire.NewTxIn(&wire.OutPoint{Index: wire.AnchorTxOutIndex}, unsigned, nil)
	input.Sequence = wire.AnchorTxOutIndex
	tx.AddTxIn(input)
	tx.AddTxOut(wire.NewTxOut(0, assets, channelScript))
	addAscendingTicker(t, tx, assets)
	require.NoError(t, common.SetNativeAssetProof(tx, proof))
	signNativeAnchor(t, tx)
	return tx, facts
}

func signNativeAnchor(t *testing.T, tx *wire.MsgTx) {
	t.Helper()
	core, _ := testAnchorKeys(t)
	info, err := ParseAnchorScript(tx.TxIn[0].SignatureScript)
	require.NoError(t, err)
	// Native invoices force output binding even while POS v2 is unscheduled.
	invoice, err := common.AnchorInvoice(tx, false)
	require.NoError(t, err)
	tx.TxIn[0].SignatureScript, err = common.StandardAnchorScriptWithSig(info.Utxo, info.WitnessScript,
		info.Value, info.TxAssets, ecdsa.Sign(core, chainhash.HashB(invoice)).Serialize())
	require.NoError(t, err)
}

func TestNativeAnchorAdmissionAndHistoricalReplay(t *testing.T) {
	t.Run("full contract ID", func(t *testing.T) {
		tx, _ := nativeAnchor(t, false, true)
		for _, current := range []bool{true, false} {
			_, err := CheckAnchorTxValid(tx, current, false)
			require.ErrorContains(t, err, "RGB11 Anchor requires a registered asset name")
		}
	})
	t.Run("short name without binding", func(t *testing.T) {
		tx, _ := nativeAnchor(t, false, false)
		for _, current := range []bool{true, false} {
			_, err := CheckAnchorTxValid(tx, current, false)
			require.ErrorContains(t, err, "RGB11 name binding is required")
		}
	})
	tx, facts := nativeAnchor(t, true, false)
	info, err := CheckAnchorTxValid(tx, true, false)
	require.NoError(t, err)
	require.Equal(t, tx.TxOut[0].Assets, info.TxAssets)
	require.Zero(t, info.TxAssets[0].Amount.Cmp(indexer.NewDecimalWithScale(12_345, 2)))
	require.Zero(t, info.Value, "the BTC carrier remains on L1 for a native asset-only mapping")
	_, err = CheckAnchorPkScript(tx.TxIn[0].SignatureScript, false, tx.TxOut, true)
	require.ErrorContains(t, err, "complete native anchor proof")
	facts.spent = true
	_, err = CheckAnchorTxValid(tx, true, false)
	require.ErrorContains(t, err, "currently unspent")
	facts.outpointCalls = 0
	_, err = CheckAnchorTxValid(tx, false, false)
	require.NoError(t, err)
	locked, err := GetLockedTxInfo(tx, false, false)
	require.NoError(t, err)
	require.Equal(t, info.Utxo, locked.Utxo)
	require.Zero(t, facts.outpointCalls)
	facts.archived = true
	_, err = CheckAnchorTxValid(tx, false, false)
	require.Error(t, err)
}

func TestRGB11StoredNameUsesOriginalSignedKey(t *testing.T) {
	withTestnetRegistry(t)
	core := fixtureRegistryCore(t)
	id := [32]byte{29: 0x31, 30: 0x0e, 31: 0x53}
	fullID := hex.EncodeToString(id[:])
	value, err := dkvs.RGB11NameValue(fullID)
	require.NoError(t, err)
	old, err := dkvs.NewRecord("/contract/rgb11-name/qan17t9/0e53", value, core.PubKey().SerializeCompressed(),
		dkvs.RecordOptions{Seq: dkvs.RGB11NameProofSeq, IssueHeight: 10})
	require.NoError(t, err)
	hash := dkvs.SigningHash(old)
	old.Signature = ecdsa.Sign(core, hash[:]).Serialize()
	name, ok := dkvs.StoredRGB11NameFromKey(old.Key)
	require.True(t, ok)
	require.Equal(t, "qan17t9@0e53", name)
	read, err := dkvs.VerifyStoredRGB11Name(old, name)
	require.NoError(t, err)
	require.Equal(t, fullID, read)
	_, err = dkvs.VerifyRGB11NameRecord(old, name)
	require.Error(t, err)
	current, err := dkvs.RGB11NameTicker("QAN17T9", fullID)
	require.NoError(t, err)
	rekeyed := *old
	rekeyed.Key, err = dkvs.RGB11NameKey(current)
	require.NoError(t, err)
	_, err = dkvs.VerifyStoredRGB11Name(&rekeyed, current)
	require.Error(t, err)
	indexer.CHAIN = "mainnet"
	_, err = dkvs.VerifyStoredRGB11Name(old, name)
	require.ErrorIs(t, err, dkvs.ErrInvalidRecord)
}

func TestRGB11FilteredNameRegistrationIsImmutable(t *testing.T) {
	withTestnetRegistry(t)
	core := fixtureRegistryCore(t)
	pubkey := core.PubKey().SerializeCompressed()
	encoding := base64.NewEncoding(baid64.Alphabet).WithPadding(base64.NoPadding)
	database := indexerdb.NewKVDB(t.TempDir())
	t.Cleanup(func() { _ = database.Close() })
	store := dkvs.New(database, dkvs.Config{
		EndpointID: "rgb11-collision-fixture", CurrentHeight: func() uint64 { return 10 },
		SystemVerifier: dkvs.StaticSystemVerifier{Keys: [][]byte{pubkey}},
	})
	record := func(tail string, seq uint64) (*wire.DKVSRecord, string) {
		t.Helper()
		raw, err := encoding.Strict().DecodeString(strings.Repeat("Z", 43-len(tail)) + tail)
		require.NoError(t, err)
		id := hex.EncodeToString(raw)
		name, err := dkvs.RGB11NameTicker("TWIN", id)
		require.NoError(t, err)
		require.Equal(t, "twin@A1bE", name)
		key, err := dkvs.RGB11NameKey(name)
		require.NoError(t, err)
		value, err := dkvs.RGB11NameValue(id)
		require.NoError(t, err)
		signed, err := dkvs.NewRecord(key, value, pubkey, dkvs.RecordOptions{Seq: seq, IssueHeight: 10})
		require.NoError(t, err)
		digest := dkvs.SigningHash(signed)
		signed.Signature = ecdsa.Sign(core, digest[:]).Serialize()
		verified, err := dkvs.VerifyRGB11NameRecord(signed, name)
		require.NoError(t, err)
		require.Equal(t, id, verified)
		return signed, id
	}
	claim, first := record("A1_~bE", dkvs.RGB11NameClaimSeq)
	changed, err := store.PutInternalContract(claim)
	require.NoError(t, err)
	require.True(t, changed)
	proof, _ := record("A1_~bE", dkvs.RGB11NameProofSeq)
	changed, err = store.PutInternalContract(proof)
	require.NoError(t, err)
	require.True(t, changed)
	changed, err = store.PutInternalContract(proof)
	require.NoError(t, err)
	require.False(t, changed)
	other, second := record("WZA1bE", dkvs.RGB11NameClaimSeq)
	require.NotEqual(t, first, second)
	require.Equal(t, proof.Key, other.Key)
	changed, err = store.PutInternalContract(other)
	require.ErrorIs(t, err, dkvs.ErrWriteConflict)
	require.False(t, changed)
	stored, err := store.Get(proof.Key)
	require.NoError(t, err)
	id, err := dkvs.VerifyRGB11Name(stored, "twin@A1bE")
	require.NoError(t, err)
	require.Equal(t, first, id)
}

func TestPublicNativeAnchorUsesVerifiedBitcoinSource(t *testing.T) {
	for _, tc := range []struct {
		name, wantError string
		sourceKind      string
		marked          bool
		viaHTTP         bool
	}{
		{name: "ordinary defaults to one raw lookup", viaHTTP: true},
		{name: "ordinary custom resolver needs no HTTP"},
		{name: "forbidden Lucky coinbase", sourceKind: "lucky", wantError: "must use the public settlement Anchor"},
		{name: "malformed Lucky coinbase", sourceKind: "malformed", wantError: "invalid BTC Lucky coinbase extra nonce"},
		{name: "Lucky marker cannot carry a native proof", marked: true, wantError: "requires the public channel's Core signature and plain sats"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var coinbaseScript []byte
			if tc.sourceKind != "" {
				builder := btcscript.NewScriptBuilder().AddInt64(10).AddData([]byte("satoshinet"))
				if tc.sourceKind == "lucky" {
					bootstrap, _ := testAnchorKeys(t)
					addr, err := common.PubKeyBytesToP2TRAddress(bootstrap.PubKey().SerializeCompressed(), &chaincfg.TestNetParams)
					require.NoError(t, err)
					payout, err := common.BTCLuckyPaymentScript(addr, &chaincfg.TestNetParams)
					require.NoError(t, err)
					builder.AddData(make([]byte, 8)).AddData(payout)
				}
				var err error
				coinbaseScript, err = builder.Script()
				require.NoError(t, err)
			}
			tx, facts := nativeAnchorWithFunding(t, true, false, true, coinbaseScript)
			if tc.marked {
				marker, err := (common.BTCLuckyMetadata{Version: common.BTCLuckyVersion, BlockHeight: 10, BlockHash: chainhash.Hash{3}}).Script()
				require.NoError(t, err)
				tx.AddTxOut(wire.NewTxOut(0, nil, marker))
				signNativeAnchor(t, tx)
			}
			var rawCalls atomic.Int64
			source := btcchainhash.Hash(facts.txid).String()
			blockHash := strings.Repeat("3", 64)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !tc.viaHTTP {
					t.Errorf("custom resolver must not need a direct HTTP request: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				switch r.URL.Path {
				case "/testnet/v3/bitcoin/block-header/0":
					assertJSON(t, w, indexerwire.BitcoinBlockHeaderResp{Data: &indexerwire.BitcoinBlockHeader{Hash: btcchaincfg.TestNet4Params.GenesisHash.String()}})
				case "/testnet/v3/bitcoin/block-header/10":
					assertJSON(t, w, indexerwire.BitcoinBlockHeaderResp{Data: &indexerwire.BitcoinBlockHeader{Height: 10, Hash: blockHash, Confirmations: 100}})
				case "/testnet/v3/bitcoin/tx/status/batch":
					assertJSON(t, w, indexerwire.BitcoinTxStatusResp{Data: []*indexerwire.BitcoinTxStatus{{TxID: source,
						Exists: true, Confirmed: true, BlockHeight: 10, BlockHash: blockHash, Confirmations: 100}}})
				case "/testnet/v3/bitcoin/rawtx/batch":
					rawCalls.Add(1)
					var req indexerwire.BitcoinTxIDsReq
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.TxIDs) != 1 || req.TxIDs[0] != source {
						t.Error("raw lookup must target the exact native source")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					assertJSON(t, w, indexerwire.BitcoinRawTxResp{Data: []*indexerwire.BitcoinRawTx{{TxID: source, RawTx: hex.EncodeToString(facts.raw)}}})
				case "/testnet/v3/bitcoin/outspends/batch":
					assertJSON(t, w, indexerwire.BitcoinOutspendsResp{Data: []*indexerwire.BitcoinOutspend{{Outpoint: source + ":0", Exists: true}}})
				default:
					t.Errorf("unexpected L1 request %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(server.Close)
			anchorManager.anchorConfig.IndexerHost = strings.TrimPrefix(server.URL, "http://")
			if tc.viaHTTP {
				anchorManager.anchorConfig.NativeAssetResolver = nil
			}
			info, err := CheckAnchorTxValid(tx, true, false)
			if tc.wantError == "" {
				require.NoError(t, err)
				require.Equal(t, source+":0", info.Utxo)
			} else {
				require.ErrorContains(t, err, tc.wantError)
			}
			if tc.viaHTTP {
				require.EqualValues(t, 1, rawCalls.Load())
			} else if tc.marked {
				require.Zero(t, facts.witnessCalls, "native plus Lucky marker is rejected before contacting the resolver")
			} else {
				require.Equal(t, 1, facts.witnessCalls)
			}
		})
	}
}

func TestNativeAnchorProofAndInvoiceCannotBeSubstituted(t *testing.T) {
	tx, _ := nativeAnchor(t, true, false)
	for _, test := range []struct {
		name   string
		mutate func(*wire.MsgTx)
	}{
		{"missing witness", func(tx *wire.MsgTx) { tx.TxIn[0].Witness = nil }},
		{"missing commitment", func(tx *wire.MsgTx) { tx.TxOut = tx.TxOut[:len(tx.TxOut)-1] }},
		{"both missing", func(tx *wire.MsgTx) { tx.TxIn[0].Witness = nil; tx.TxOut = tx.TxOut[:len(tx.TxOut)-1] }},
		{"tampered proof", func(tx *wire.MsgTx) { tx.TxIn[0].Witness[0][12] ^= 1 }},
		{"extra witness", func(tx *wire.MsgTx) { tx.TxIn[0].Witness = append(tx.TxIn[0].Witness, []byte{1}) }},
		{"duplicate commitment", func(tx *wire.MsgTx) { tx.AddTxOut(tx.TxOut[len(tx.TxOut)-1]) }},
		{"funded commitment", func(tx *wire.MsgTx) { tx.TxOut[len(tx.TxOut)-1].Value = 1 }},
		{"trailing commitment", func(tx *wire.MsgTx) {
			tx.TxOut[len(tx.TxOut)-1].PkScript = append(tx.TxOut[len(tx.TxOut)-1].PkScript, 0x51)
		}},
		{"output destination", func(tx *wire.MsgTx) { tx.TxOut[0].PkScript = []byte{0x51} }},
		{"noncanonical envelope", func(tx *wire.MsgTx) { tx.LockTime = 1 }},
	} {
		t.Run(test.name, func(t *testing.T) {
			mutated := tx.Copy()
			test.mutate(mutated)
			_, err := CheckAnchorTxValid(mutated, true, false)
			require.Error(t, err)
		})
	}
	proof, present, err := common.NativeAssetProof(tx)
	require.NoError(t, err)
	require.True(t, present)
	unsigned := tx.Copy()
	unsigned.TxIn[0].Witness = nil
	unsigned.TxOut = unsigned.TxOut[:len(unsigned.TxOut)-1]
	require.ErrorContains(t, common.SetNativeAssetProof(unsigned, proof), "before signing")
}

func TestNativeAnchorRejectsResignedPartialClaim(t *testing.T) {
	tx, _ := nativeAnchor(t, true, false)
	info, err := ParseAnchorScript(tx.TxIn[0].SignatureScript)
	require.NoError(t, err)
	info.TxAssets[0].Amount = *indexer.NewDecimalWithScale(12_000, 2)
	tx.TxOut[0].Assets = info.TxAssets.Clone()
	tx.TxIn[0].SignatureScript, err = common.StandardAnchorScriptWithSig(info.Utxo, info.WitnessScript, info.Value, info.TxAssets, nil)
	require.NoError(t, err)
	signNativeAnchor(t, tx)
	_, err = CheckAnchorTxValid(tx, true, false)
	require.ErrorContains(t, err, "full validated source amount")
}
