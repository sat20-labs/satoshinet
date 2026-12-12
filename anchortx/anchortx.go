// Copyright (c) 2024 The sats20 developers

package anchortx

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/sat20-labs/rgb11/consignment"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/btcec/ecdsa"
	"github.com/sat20-labs/satoshinet/btcec/schnorr"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/httpclient"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	dkvs "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	"github.com/sat20-labs/satoshinet/mining/posminer/bootstrapnode"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"

	"github.com/sat20-labs/indexer/common"
)

const (
	// 65 txid,
	// 35 output script, it should be p2tr
	// 8 amount for Anchor
	// 8 extra nonce
	MIN_LEN_ANCHORTX_SCRIPT = 102
	MAX_LEN_ANCHORTX_SCRIPT = 116

	// P2WSHSize 34 bytes
	//	- OP_0: 1 byte
	//	- OP_DATA: 1 byte (WitnessScriptSHA256 length)
	//	- WitnessScriptSHA256: 32 bytes
	P2WSHSize = 1 + 1 + 32
)

type AnchorConfig struct {
	IndexerAccessKey string
	IndexerPubKey    string
	IndexerScheme    string
	IndexerHost      string
	IndexerProxy     string
	ChainParams      *chaincfg.Params
	// NativeAssetResolver supplies Bitcoin facts, never client-side balances.
	// Nil uses the configured indexer's existing Bitcoin evidence endpoints.
	NativeAssetResolver consignment.BitcoinResolver
}
type AnchorManager struct {
	anchorConfig  *AnchorConfig
	superNodeList map[string][]byte // address > public key
	quit          chan struct{}
	luckyMaturity *btcLuckyMaturityState
}

// var anchorConfig *AnchorConfig
var anchorManager AnchorManager

// txscript.NewScriptBuilder().AddData(txid).AddData(WitnessScript).
// AddInt64(int64(amount)).AddInt64(int64(extraNonce)).Script()
type AnchorInfo struct {
	Utxo          string        `json:"utxo"`          // the utxo with locked in lnd
	WitnessScript []byte        `json:"witnessScript"` // WitnessScript for locked in lnd
	Value         int64         `json:"value"`         // the amount with locked in lnd
	TxAssets      wire.TxAssets `json:"txAssets"`      // The assets locked
	Sig           []byte        `json:"sig"`
}

type AscendInfo struct {
	AnchorInfo
	Address string `json:"address"`
	PubKeyA []byte `json:"pubKeyA"` // server node
	PubKeyB []byte `json:"pubKeyB"` // client node
}

func StartAnchorManager(config *AnchorConfig) bool {
	if config == nil {
		return false
	}

	anchorManager.superNodeList = make(map[string][]byte)
	anchorManager.anchorConfig = config
	anchorManager.quit = make(chan struct{})
	anchorManager.luckyMaturity = &btcLuckyMaturityState{done: make(chan struct{})}
	log.Debugf("AnchorConfig: IndexerScheme: %s", anchorManager.anchorConfig.IndexerScheme)
	log.Debugf("AnchorConfig: IndexerHost: %s", anchorManager.anchorConfig.IndexerHost)
	log.Debugf("AnchorConfig: IndexerNet: %s", anchorManager.anchorConfig.IndexerProxy)
	log.Debugf("AnchorConfig: ChainParams: %s", anchorManager.anchorConfig.ChainParams.Name)

	// Default， the node will check anchor tx
	if anchorManager.anchorConfig.IndexerHost == "" || anchorManager.anchorConfig.IndexerProxy == "" {
		//anchorManager.verifyAnchorTx = false
		//log.Debugf("The node not config indexer infomation, will not check anchor tx")
		return false
	}

	return true
}

func Stop() {
	if anchorManager.quit != nil {
		close(anchorManager.quit)
	}
}

func CheckAnchorTxValid(tx *wire.MsgTx, bCheckUtxoAssets, bindOutputs bool) (*AscendInfo, error) {
	return CheckAnchorTxValidWithCoreCheck(tx, bCheckUtxoAssets, bindOutputs, IsCoreNode)
}

// CheckAnchorTxValidWithCoreCheck lets block indexing authenticate the complete
// native witness using its already locked Core membership view.
func CheckAnchorTxValidWithCoreCheck(tx *wire.MsgTx, bCheckUtxoAssets, bindOutputs bool,
	isCoreNode func([]byte) bool) (*AscendInfo, error) {
	lockedInfo, err := checkAnchorInput(tx, bCheckUtxoAssets, bindOutputs, isCoreNode)
	if err != nil {
		return nil, err
	}

	// Activated invoices also authenticate the actual output distribution.
	// Keep the historical signature message only below the activation height.
	var anchorAssets wire.TxAssets
	anchorValue := int64(0)
	for _, out := range tx.TxOut {
		operation, _, parseErr := sindexer.ReadDataFromNullDataScript(out.PkScript)
		if parseErr == nil {
			switch operation {
			case sindexer.CONTENT_TYPE_DESCENDING, sindexer.CONTENT_TYPE_BINDREFERRER, sindexer.CONTENT_TYPE_UNSTAKE:
				return nil, fmt.Errorf("anchor operation %d requires an ordinary input", operation)
			}
		}
		// Merge sums amounts but can hide a conflicting BindingSat on an
		// earlier output. Each UTXO must preserve the signed invoice binding.
		for _, asset := range out.Assets {
			signedAsset, err := lockedInfo.TxAssets.Find(&asset.Name)
			if err != nil || signedAsset == nil || signedAsset.BindingSat != asset.BindingSat {
				return nil, fmt.Errorf("anchor output asset %s binding does not match signed invoice", asset.Name.String())
			}
		}
		anchorValue += out.Value
		anchorAssets.Merge(out.Assets)
	}

	if anchorValue != lockedInfo.Value {
		err := fmt.Errorf("invalid Anchor tx, Anchor amount(%d) is exceed the locked amount (%d): %s", anchorValue, lockedInfo.Value, tx.TxHash().String())
		return nil, err
	}
	if !anchorAssets.Equal(lockedInfo.TxAssets) {
		log.Errorf("anchor tx assets not equal %v %v", anchorAssets, lockedInfo.TxAssets)
		return nil, fmt.Errorf("anchor tx assets not equal %v %v", anchorAssets, lockedInfo.TxAssets)
	}
	if err := checkAscendingTickerInfo(tx, lockedInfo); err != nil {
		return nil, err
	}

	// Check the Anchor tx is valid
	return lockedInfo, nil
}

func checkAscendingTickerInfo(tx *wire.MsgTx, lockedInfo *AscendInfo) error {
	if len(lockedInfo.TxAssets) > 1 {
		return fmt.Errorf("anchor contains %d assets", len(lockedInfo.TxAssets))
	}

	var tickerInfo *sindexer.TickerInfo
	for _, output := range tx.TxOut {
		contentType, data, err := sindexer.ReadDataFromNullDataScript(output.PkScript)
		if err != nil || contentType != sindexer.CONTENT_TYPE_ASCENDING {
			continue
		}
		if tickerInfo != nil {
			return fmt.Errorf("anchor contains duplicate ascending markers")
		}
		tickerInfo, err = sindexer.ValidateAscendingTicker(data, lockedInfo.TxAssets)
		if err != nil {
			return fmt.Errorf("invalid ascending ticker: %w", err)
		}
	}
	if tickerInfo == nil {
		return fmt.Errorf("anchor is missing ascending ticker")
	}

	return nil
}

// The Anchor tx info is record in Anchor tx input script
// return txscript.NewScriptBuilder().AddData(data).AddData(outputScript).
// AddInt64(int64(amount)).AddInt64(int64(extraNonce)).Script()
func GetLockedTxInfo(tx *wire.MsgTx, bCheckUtxoAssets, bindOutputs bool) (*AnchorInfo, error) {
	lockedTxInfo, err := checkAnchorInput(tx, bCheckUtxoAssets, bindOutputs, IsCoreNode)
	if err != nil {
		return nil, err
	}
	return &lockedTxInfo.AnchorInfo, nil
}

func checkAnchorInput(tx *wire.MsgTx, current, bindOutputs bool,
	isCoreNode func([]byte) bool) (*AscendInfo, error) {
	if tx == nil || len(tx.TxIn) != 1 || tx.TxIn[0] == nil {
		return nil, fmt.Errorf("anchor requires one input")
	}
	proof, native, err := sindexer.NativeAssetProof(tx)
	if err != nil {
		return nil, err
	}
	bindOutputs = bindOutputs || native
	if bindOutputs {
		if err := sindexer.CheckAnchorTxEncoding(tx); err != nil {
			return nil, err
		}
	}
	info, err := checkAnchorPkScriptWithCoreCheck(tx.TxIn[0].SignatureScript, current,
		isCoreNode, tx.TxOut, bindOutputs, native)
	if err != nil {
		return nil, err
	}
	for _, asset := range info.TxAssets {
		if asset.Name.Protocol == nativeproof.ProtocolRGB11 {
			if _, err := dkvs.RGB11NameKey(asset.Name.Ticker); !native || err != nil || info.Value != 0 {
				return nil, fmt.Errorf("RGB11 Anchor requires a registered asset name, native proof and zero value")
			}
		}
	}
	if !native {
		return info, nil
	}
	config := anchorManager.anchorConfig
	if config == nil || config.ChainParams == nil {
		return nil, fmt.Errorf("native anchor configuration is missing")
	}
	resolver := config.NativeAssetResolver
	if resolver == nil {
		resolver = &indexerBitcoinResolver{client: httpclient.NewIndexerClient(config.IndexerScheme, config.IndexerHost, config.IndexerProxy)}
	}
	pkScript, err := WitnessScriptHash(info.WitnessScript)
	if err != nil {
		return nil, err
	}
	mode := nativeproof.Historical
	var publicFunding *nativeAnchorSourceResolver
	if current {
		mode = nativeproof.Current
		if btcLuckyCore(info.WitnessScript, info.PubKeyA, info.PubKeyB, isCoreNode) != nil {
			publicFunding, err = captureNativeAnchorSource(resolver, info.Utxo)
			if err != nil {
				return nil, err
			}
			resolver = publicFunding
		}
	}
	_, err = nativeproof.Validate(proof, nativeproof.Source{Outpoint: info.Utxo, PkScript: pkScript,
		Value: info.Value, Assets: info.TxAssets, BitcoinNetwork: config.ChainParams.Name, VerifyName: dkvs.VerifyRGB11Name}, resolver, mode)
	if err != nil {
		return nil, fmt.Errorf("invalid native anchor proof: %w", err)
	}
	if publicFunding != nil {
		if err := publicFunding.rejectLuckyFunding(pkScript); err != nil {
			return nil, err
		}
	}
	return info, nil
}

func ParseAnchorScript(AnchorScript []byte) (*AnchorInfo, error) {

	const scriptVersion = 0
	tokenizer := txscript.MakeScriptTokenizer(scriptVersion, AnchorScript)

	// The First opcode must be a canonical data push, the length of the
	// data push is bounded to 40 by the initial check on overall script
	// length.
	if !tokenizer.Next() ||
		!isCanonicalPush(tokenizer.Opcode(), tokenizer.Data()) {
		err := fmt.Errorf("invalid Anchor tx script for txid")
		return nil, err
	}
	utxo := tokenizer.Data()

	// The Second opcode must be a canonical data push, the length of the
	// data push is bounded to 40 by the initial check on overall script
	// length.
	if !tokenizer.Next() ||
		!isCanonicalPush(tokenizer.Opcode(), tokenizer.Data()) {
		err := fmt.Errorf("invalid Anchor tx script for witnessScript")
		return nil, err
	}
	witnessScript := tokenizer.Data()

	// The third opcode must be a int64 ScriptNum.
	if !tokenizer.Next() {
		err := fmt.Errorf("invalid Anchor tx script for amount")
		return nil, err
	}
	// This parser also handles invoices below H and bookkeeping. Bound the
	// amount here, independently of the activated canonical-encoding check.
	if len(tokenizer.Data()) > 8 {
		return nil, fmt.Errorf("invalid Anchor amount: number exceeds eight bytes")
	}
	value := tokenizer.ExtractInt64()

	// The Third opcode must be a canonical data push, The data is
	// serialized as assets
	if !tokenizer.Next() ||
		!isCanonicalPush(tokenizer.Opcode(), tokenizer.Data()) {
		err := fmt.Errorf("invalid Anchor tx script for witnessScript")
		return nil, err
	}
	assetsData := tokenizer.Data()

	txAssets := wire.TxAssets{}
	if assetsData != nil {
		err := wire.DeserializeTxAssets(&txAssets, assetsData)
		if err != nil {
			return nil, err
		}
	}

	// 读取sig
	if !tokenizer.Next() {
		return nil, fmt.Errorf("script too short: missing signature")
	}
	sig := tokenizer.Data()

	info := &AnchorInfo{
		Utxo:          string(utxo),
		WitnessScript: witnessScript,
		Value:         value,
		TxAssets:      txAssets,
		Sig:           sig,
	}
	return info, nil
}

// isCanonicalPush returns true if the opcode is either not a push instruction
// or the data associated with the push instruction uses the smallest
// instruction to do the job.  False otherwise.
//
// For example, it is possible to push a value of 1 to the stack as "OP_1",
// "OP_DATA_1 0x01", "OP_PUSHDATA1 0x01 0x01", and others, however, the first
// only takes a single byte, while the rest take more.  Only the first is
// considered canonical.
func isCanonicalPush(opcode byte, data []byte) bool {
	dataLen := len(data)
	if opcode > txscript.OP_16 {
		return true
	}

	if opcode < txscript.OP_PUSHDATA1 && opcode > txscript.OP_0 && (dataLen == 1 && data[0] <= 16) {
		return false
	}
	if opcode == txscript.OP_PUSHDATA1 && dataLen < txscript.OP_PUSHDATA1 {
		return false
	}
	if opcode == txscript.OP_PUSHDATA2 && dataLen <= 0xff {
		return false
	}
	if opcode == txscript.OP_PUSHDATA4 && dataLen <= 0xffff {
		return false
	}
	return true
}

// WitnessScriptHash generates a pay-to-witness-script-hash public key script
// paying to a version 0 witness program paying to the passed redeem script.
func WitnessScriptHash(witnessScript []byte) ([]byte, error) {
	bldr := txscript.NewScriptBuilder(
		txscript.WithScriptAllocSize(P2WSHSize),
	)

	bldr.AddOp(txscript.OP_0)
	scriptHash := sha256.Sum256(witnessScript)
	bldr.AddData(scriptHash[:])
	return bldr.Script()
}

// HexToSecp256k1PublicKey 将十六进制字符串格式的公钥转换为 secp256k1.PublicKey
func BytesToPublicKey(pubKeyBytes []byte) (*secp256k1.PublicKey, error) {
	// 检查公钥长度
	if len(pubKeyBytes) != 33 && len(pubKeyBytes) != 65 {
		return nil, fmt.Errorf("invalid public key length: %d", len(pubKeyBytes))
	}

	// 解析公钥
	pubKey, err := secp256k1.ParsePubKey(pubKeyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse public key: %v", err)
	}

	return pubKey, nil
}

func PublicKeyToTaprootAddress(pubKey *btcec.PublicKey) (*btcutil.AddressTaproot, error) {
	taprootPubKey := txscript.ComputeTaprootKeyNoScript(pubKey)
	return btcutil.NewAddressTaproot(schnorr.SerializePubKey(taprootPubKey), anchorManager.anchorConfig.ChainParams)
}

func StandardAnchorScript(fundingUtxo string, witnessScript []byte, value int64, assets wire.TxAssets) ([]byte, error) {
	return sindexer.StandardAnchorScript(fundingUtxo, witnessScript, value, assets)
}

func VerifyMessage(pubKey *secp256k1.PublicKey, msg []byte, signature *ecdsa.Signature) bool {
	// Compute the hash of the message.
	var msgDigest []byte
	doubleHash := false
	if doubleHash {
		msgDigest = chainhash.DoubleHashB(msg)
	} else {
		msgDigest = chainhash.HashB(msg)
	}

	// Verify the signature using the public key.
	return signature.Verify(msgDigest, pubKey)
}

func CheckAnchorPkScript(anchorPkScript []byte, bCheckUtxoAssets bool, outputs []*wire.TxOut, bindOutputs bool) (*AscendInfo, error) {
	return CheckAnchorPkScriptWithCoreCheck(anchorPkScript, bCheckUtxoAssets, IsCoreNode, outputs, bindOutputs)
}

// CheckAnchorPkScriptWithCoreCheck uses the caller's Core membership state.
// Indexing a block must use its own locked view, rather than reentering the
// global indexer (which may also represent a different historical branch).
func CheckAnchorPkScriptWithCoreCheck(anchorPkScript []byte, bCheckUtxoAssets bool,
	isCoreNode func([]byte) bool, outputs []*wire.TxOut, bindOutputs bool) (*AscendInfo, error) {
	return checkAnchorPkScriptWithCoreCheck(anchorPkScript, bCheckUtxoAssets, isCoreNode, outputs, bindOutputs, false)
}

func checkAnchorPkScriptWithCoreCheck(anchorPkScript []byte, current bool,
	isCoreNode func([]byte) bool, outputs []*wire.TxOut, bindOutputs, nativeProof bool) (*AscendInfo, error) {
	lucky, err := sindexer.BTCLuckyMetadataFromOutputs(outputs)
	if err != nil {
		return nil, err
	}
	if lucky != nil && !bindOutputs {
		return nil, fmt.Errorf("BTC lucky marker requires output-bound anchor invoices")
	}
	if bindOutputs {
		if err := sindexer.CheckAnchorScriptEncoding(anchorPkScript); err != nil {
			return nil, err
		}
	}
	if isCoreNode == nil {
		return nil, fmt.Errorf("Core membership check is required")
	}
	lockedTxInfo, err := ParseAnchorScript(anchorPkScript)
	if err != nil {
		return nil, err
	}
	for _, asset := range lockedTxInfo.TxAssets {
		if asset.Name.Protocol == nativeproof.ProtocolRGB11 && !nativeProof {
			return nil, fmt.Errorf("RGB11 mapping requires the complete native anchor proof")
		}
	}
	if anchorManager.anchorConfig == nil || anchorManager.anchorConfig.ChainParams == nil {
		return nil, fmt.Errorf("anchor configuration is missing")
	}

	pkScript, err := WitnessScriptHash(lockedTxInfo.WitnessScript)
	if err != nil {
		return nil, err
	}

	addrType, addresses, _, err := txscript.ExtractPkScriptAddrs(pkScript, anchorManager.anchorConfig.ChainParams)
	if err != nil {
		return nil, err
	}
	if addrType != txscript.WitnessV0ScriptHashTy {
		return nil, fmt.Errorf("invalid addr type %d", addrType)
	}
	log.Infof("multi-signed address: %s", addresses[0].EncodeAddress()) // 多签地址，也就是L2锁定对应聪的地址

	addrType2, addresses2, _, err := txscript.ExtractPkScriptAddrs(lockedTxInfo.WitnessScript, anchorManager.anchorConfig.ChainParams)
	if err != nil {
		return nil, err
	}
	if addrType2 != txscript.MultiSigTy {
		return nil, fmt.Errorf("invalid addr type %d", addrType)
	}

	invoice, err := sindexer.StandardAnchorInvoice(lockedTxInfo.Utxo, lockedTxInfo.WitnessScript,
		lockedTxInfo.Value, lockedTxInfo.TxAssets, outputs, bindOutputs)
	if err != nil {
		return nil, err
	}

	sig, err := ecdsa.ParseDERSignature(lockedTxInfo.Sig)
	if err != nil {
		return nil, err
	}

	if len(addresses2) != 2 {
		return nil, fmt.Errorf("invalid multi-sig addresses")
	}
	pubkeyBytes0 := addresses2[0].ScriptAddress()
	pubkeyBytes1 := addresses2[1].ScriptAddress()

	pubkeyA, err := BytesToPublicKey(pubkeyBytes0)
	if err != nil {
		return nil, fmt.Errorf("BytesToPublicKey failed. %v", err)
	}
	pubkeyB, err := BytesToPublicKey(pubkeyBytes1)
	if err != nil {
		return nil, fmt.Errorf("BytesToPublicKey failed. %v", err)
	}
	if !VerifyMessage(pubkeyA, invoice, sig) {
		if VerifyMessage(pubkeyB, invoice, sig) {
			pubkeyA, pubkeyB = pubkeyB, pubkeyA
			pubkeyBytes0, pubkeyBytes1 = pubkeyBytes1, pubkeyBytes0
		} else {
			return nil, fmt.Errorf("VerifyMessage failed")
		}
	}
	// A is server node, sign this invoice

	if !isCoreNode(pubkeyBytes0) {
		return nil, fmt.Errorf("not signed by core node")
	}

	knownNonCoinbase := false
	if current && !nativeProof && lucky == nil {
		// 因为L1 indexer没有保存已经花费的utxo，所以仅在该Tx广播时检查，其他时间都不检查
		//utxoLocked := fmt.Sprintf("%s:%d", lockedTxInfo.TxId, lockedTxInfo.Index)
		lockedInfoInBTC, err := GetLockedUtxoInfo(lockedTxInfo.Utxo)
		if err != nil {
			return nil, err
		}
		if lockedInfoInBTC.Value < lockedTxInfo.Value {
			log.Debugf("lockedInfoInBTC.Amount: %d, lockedTxInfo.Amount: %d", lockedInfoInBTC.Value, lockedTxInfo.Value)
			return nil, fmt.Errorf("invalid value %d", lockedTxInfo.Value)
		}
		if !bytes.Equal(lockedInfoInBTC.pkScript, pkScript) {
			return nil, fmt.Errorf("invalid pkscript")
		}

		bindedValue := lockedTxInfo.TxAssets.GetBindingSatAmout()
		if bindedValue > lockedTxInfo.Value {
			log.Debugf("bindedValue: %d, lockedTxInfo.Amount: %d", bindedValue, lockedTxInfo.Value)
			return nil, fmt.Errorf("invalid binded value %d", bindedValue)
		}

		if !includeAssets(lockedInfoInBTC.AssetInfo, lockedTxInfo.TxAssets) {
			return nil, fmt.Errorf("invalid assets")
		}
		knownNonCoinbase = lockedInfoInBTC.knownNonCoinbase
	}
	if err := checkBTCLuckyAnchor(lockedTxInfo, pkScript, pubkeyBytes0, pubkeyBytes1, outputs, lucky,
		current, nativeProof, knownNonCoinbase, isCoreNode); err != nil {
		return nil, err
	}

	return &AscendInfo{
		AnchorInfo: *lockedTxInfo,
		Address:    addresses[0].EncodeAddress(),
		PubKeyA:    pubkeyBytes0,
		PubKeyB:    pubkeyBytes1,
	}, nil
}

func includeAssets(utxoAssetInfo wire.TxAssets, txAssets wire.TxAssets) bool {
	if utxoAssetInfo == nil && txAssets == nil {
		return true
	}

	if utxoAssetInfo == nil && txAssets != nil {
		log.Errorf("includeAssets failed, utxoAssetInfo: %v, txAssets: %v", utxoAssetInfo, txAssets)
		return false
	}

	if len(utxoAssetInfo) < len(txAssets) {
		log.Errorf("includeAssets failed, utxoAssetInfo: %v, txAssets: %v", utxoAssetInfo, txAssets)
		return false
	}

	for _, assetLocked := range txAssets {
		info, err := utxoAssetInfo.Find(&assetLocked.Name)
		if err != nil {
			log.Errorf("includeAssets failed, locked Asset: %v not found in utxo", assetLocked)
			return false
		}
		if info.Amount.Cmp(&assetLocked.Amount) < 0 {
			log.Errorf("includeAssets failed, locked Asset: %v not enough amount in utxo", assetLocked)
			return false
		}
	}

	return true
}

// GenMultiSigScript generates the non-p2sh'd multisig script for 2 of 2
// pubkeys.
func GenMultiSigScript(aPub, bPub []byte) ([]byte, error) {
	if len(aPub) != 33 || len(bPub) != 33 {
		return nil, fmt.Errorf("pubkey size error: compressed " +
			"pubkeys only")
	}

	// Swap to sort pubkeys if needed. Keys are sorted in lexicographical
	// order. The signatures within the scriptSig must also adhere to the
	// order, ensuring that the signatures for each public key appears in
	// the proper order on the stack.
	if bytes.Compare(aPub, bPub) == 1 {
		aPub, bPub = bPub, aPub
	}

	// MultiSigSize 71 bytes
	//	- OP_2: 1 byte
	//	- OP_DATA: 1 byte (pubKeyAlice length)
	//	- pubKeyAlice: 33 bytes
	//	- OP_DATA: 1 byte (pubKeyBob length)
	//	- pubKeyBob: 33 bytes
	//	- OP_2: 1 byte
	//	- OP_CHECKMULTISIG: 1 byte
	MultiSigSize := 1 + 1 + 33 + 1 + 33 + 1 + 1
	bldr := txscript.NewScriptBuilder(txscript.WithScriptAllocSize(
		MultiSigSize,
	))
	bldr.AddOp(txscript.OP_2)
	bldr.AddData(aPub) // Add both pubkeys (sorted).
	bldr.AddData(bPub)
	bldr.AddOp(txscript.OP_2)
	bldr.AddOp(txscript.OP_CHECKMULTISIG)
	return bldr.Script()
}

func GetP2WSHscript(a, b []byte) ([]byte, []byte, error) {
	// 根据闪电网络的规则，小的公钥放前面
	witnessScript, err := GenMultiSigScript(a, b)
	if err != nil {
		return nil, nil, err
	}

	pkScript, err := WitnessScriptHash(witnessScript)
	if err != nil {
		return nil, nil, err
	}

	return witnessScript, pkScript, nil
}

func GetBTCAddressFromPkScript(pkScript []byte, chainParams *chaincfg.Params) (string, error) {
	_, addresses, _, err := txscript.ExtractPkScriptAddrs(pkScript, chainParams)
	if err != nil {
		return "", err
	}

	if len(addresses) == 0 {
		return "", fmt.Errorf("can't generate BTC address")
	}

	return addresses[0].EncodeAddress(), nil
}

func GetP2TRAddressFromPubkey(pubKey []byte, chainParams *chaincfg.Params) (string, error) {
	key, err := btcec.ParsePubKey(pubKey)
	if err != nil {
		return "", err
	}

	taprootPubKey := txscript.ComputeTaprootKeyNoScript(key)
	addr, err := btcutil.NewAddressTaproot(schnorr.SerializePubKey(taprootPubKey), chainParams)
	if err != nil {
		return "", err
	}
	return addr.EncodeAddress(), nil
}

func GetBootstrapPubKey() []byte {
	pubkey, _ := hex.DecodeString(common.GetBootstrapPubKey())
	return pubkey
}

func IsBootstrapPubKey(pubkey []byte) bool {
	return hex.EncodeToString(pubkey) == common.GetBootstrapPubKey()
}

func GetCoreNodeChannelAddress(pubkey []byte, chainParams *chaincfg.Params) (string, error) {
	return GetChannelAddress(GetBootstrapPubKey(), pubkey, chainParams)
}

func GetChannelAddress(pk1, pk2 []byte, chainParams *chaincfg.Params) (string, error) {
	// 生成P2WSH地址
	_, pkScript, err := GetP2WSHscript(pk1, pk2)
	if err != nil {
		return "", err
	}

	// 生成地址
	address, err := GetBTCAddressFromPkScript(pkScript, chainParams)
	if err != nil {
		return "", err
	}

	return address, nil
}

// 只包含核心节点和引导节点
func IsCoreNode(pubKey []byte) bool {
	return bootstrapnode.IsCoreNode(pubKey)
}

// 所有有资质挖矿的节点
func IsMinerNode(pubKey []byte) bool {
	return bootstrapnode.IsMinerNode(pubKey)
}

func GetIndexerPubkey(localPubkey string) (string, error) {
	if anchorManager.anchorConfig.IndexerPubKey != "" {
		return anchorManager.anchorConfig.IndexerPubKey, nil
	}

	scheme := anchorManager.anchorConfig.IndexerScheme
	host := anchorManager.anchorConfig.IndexerHost
	proxy := anchorManager.anchorConfig.IndexerProxy

	// Get TxInfo from BTC chain (Layer 1 chain)
	indexerClient := httpclient.NewIndexerClient(scheme, host, proxy)
	indexerPubKey, err := indexerClient.GetIndexerPubkey(localPubkey)
	if err != nil {
		return "", err
	}
	anchorManager.anchorConfig.IndexerPubKey = indexerPubKey
	return indexerPubKey, nil
}
