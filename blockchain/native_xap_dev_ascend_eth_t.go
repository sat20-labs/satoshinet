//go:build darwin || linux

package blockchain

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/big"
	"mime"
	"net/http"

	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

const (
	devETHNativeTSourceURL = "http://xap-dev-ascend.invalid/eth-ascend/source"
	devETHNativeTSourceTag = "xap/dev/native-eth-t-source/v1\x00"
)

type devETHNativeTSourceRequest struct {
	Version        uint32         `json:"version"`
	Nonce          string         `json:"nonce"`
	Instance       string         `json:"instance"`
	Universe       string         `json:"universe"`
	BTCGenesis     string         `json:"btc_genesis"`
	SNGenesis      string         `json:"sn_genesis"`
	ETHGenesis     string         `json:"eth_genesis"`
	HostTxID       string         `json:"host_txid"`
	Parent         devASCENDPoint `json:"parent"`
	RegistrationID string         `json:"registration_txid"`
}

type devETHNativeTSourceOriginal struct {
	Height     uint64   `json:"height"`
	BlockHash  string   `json:"block_hash"`
	ParentHash string   `json:"parent_hash"`
	TxIndex    uint32   `json:"tx_index"`
	RawBlock   []byte   `json:"raw_block"`
	Receipts   [][]byte `json:"receipts"`
}

type devETHNativeTSourceAsset struct {
	Ticker              string `json:"ticker"`
	Amount              string `json:"amount"`
	Precision           uint8  `json:"precision"`
	DeploymentTxID      string `json:"deployment_txid"`
	DeploymentHeight    uint64 `json:"deployment_height"`
	DeploymentBlockHash string `json:"deployment_block_hash"`
}

type devETHNativeTSourceOutput struct {
	TxID      string                     `json:"txid"`
	Vout      uint32                     `json:"vout"`
	PayScript []byte                     `json:"pay_script"`
	Assets    [2]devETHNativeTSourceAsset `json:"assets"`
}

type devETHNativeTSourceReply struct {
	Version    uint32                             `json:"version"`
	RequestSHA string                             `json:"request_sha256"`
	Parent     devASCENDPoint                     `json:"parent"`
	Original   devETHNativeTSourceOriginal        `json:"original"`
	Antecedent devETHNativeTAntecedent             `json:"antecedent"`
	Inputs     [2]DevBTCNativeMRegistrationSpend `json:"inputs"`
	Output     devETHNativeTSourceOutput          `json:"output"`
	Fee        string                             `json:"fee"`
	ExtraFee   string                             `json:"extra_fee"`
	Fence      devASCENDFence                     `json:"fence"`
}

func (c *devASCENDClient) readETHNativeTSource(ctx context.Context, q devETHNativeTSourceRequest) (devETHNativeTSourceReply, error) {
	var empty devETHNativeTSourceReply
	payload, err := json.Marshal(q)
	if err != nil {
		return empty, errDevASCENDUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, devETHNativeTSourceURL, bytes.NewReader(payload))
	if err != nil {
		return empty, errDevASCENDUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return empty, errDevASCENDUnavailable
	}
	defer resp.Body.Close()
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || resp.StatusCode != http.StatusOK ||
		resp.Header.Get("Content-Encoding") != "" || resp.ContentLength > devASCENDMaxBody {
		return empty, errDevASCENDUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, devASCENDMaxBody+1))
	if err != nil || len(raw) == 0 || len(raw) > devASCENDMaxBody {
		return empty, errDevASCENDUnavailable
	}
	var reply devETHNativeTSourceReply
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&reply); err != nil {
		return empty, errDevASCENDUnavailable
	}
	canonical, err := json.Marshal(reply)
	want := sha256.Sum256(append([]byte(devETHNativeTSourceTag), payload...))
	if err != nil || !bytes.Equal(canonical, raw) || reply.Version != q.Version || reply.Parent != q.Parent ||
		reply.RequestSHA != hex.EncodeToString(want[:]) || ctx.Err() != nil {
		return empty, errDevASCENDUnavailable
	}
	return reply, nil
}

func (r *devETHNativeTSourceReply) sourceCut(q devETHNativeTSourceRequest) (devBTCNativeMSourceCut, bool) {
	var zero devBTCNativeMSourceCut
	f := r.Fence
	if len(f.Chains) != 3 || f.Instance != q.Instance || f.Scope != "live" || !devASCENDID(f.ReplayEpoch) ||
		r.Original.Height == 0 || r.Original.Height > devASCENDMaxHeight ||
		!devASCENDID(r.Original.BlockHash) || !devASCENDID(r.Original.ParentHash) || r.Original.BlockHash == r.Original.ParentHash ||
		r.Original.TxIndex >= 1<<16-1 {
		return zero, false
	}
	chains := [...]uint32{devASCENDBTC, devASCENDSN, devASCENDETH}
	for i, v := range f.Chains {
		if v.Chain != chains[i] ||
			!v.Live.valid() || !v.Stable.valid() || !v.Mature.valid() ||
			v.Stable.Height > v.Live.Height || v.Mature.Height > v.Live.Height ||
			v.Live.Height == v.Stable.Height && v.Live.Hash != v.Stable.Hash {
			return zero, false
		}
	}
	cover := func(f devASCENDFrontier, height uint64, hash string) bool {
		return f.Height >= int64(height) && (f.Height != int64(height) || f.Hash == hash)
	}
	if !cover(f.Chains[1].Live, q.Parent.Height, q.Parent.BlockHash) ||
		!cover(f.Chains[2].Live, r.Original.Height, r.Original.BlockHash) {
		return zero, false
	}
	for _, asset := range r.Output.Assets {
		if !devASCENDID(asset.DeploymentTxID) || !devASCENDID(asset.DeploymentBlockHash) || asset.DeploymentHeight == 0 ||
			asset.DeploymentHeight > devASCENDMaxHeight || !cover(f.Chains[0].Live, asset.DeploymentHeight, asset.DeploymentBlockHash) {
			return zero, false
		}
	}
	epoch, err := chainhash.NewHashFromStr(f.ReplayEpoch)
	if err != nil {
		return zero, false
	}
	tip, err := chainhash.NewHashFromStr(f.Chains[2].Live.Hash)
	if err != nil {
		return zero, false
	}
	return devBTCNativeMSourceCut{epoch: *epoch, tip: *tip, height: uint32(f.Chains[2].Live.Height)}, true
}

func devETHNativeTAmount(s string, positive bool) *big.Int {
	if len(s) == 0 || len(s) > 39 {
		return nil
	}
	v, ok := new(big.Int).SetString(s, 10)
	if !ok || v.String() != s || v.Sign() < 0 || positive && v.Sign() == 0 || v.BitLen() > 128 {
		return nil
	}
	return v
}

func devETHNativeTAppendAmount(dst []byte, value *big.Int) []byte {
	v := new(big.Int).Set(value)
	for v.BitLen() > 7 {
		dst = append(dst, byte(v.Uint64()&127)|128)
		v.Rsh(v, 7)
	}
	return append(dst, byte(v.Uint64()))
}

func devETHNativeTAppendField(dst []byte, data []byte) []byte {
	return append(binary.AppendUvarint(dst, uint64(len(data))), data...)
}

// Render exactly the existing proof-free named input/output vector, not an
// alternative accepted carrier. The existing XAP v0 envelope, v1 common
// MsgTx, Tiered T output and u128 amount codecs define these bytes. The result
// must equal the actual signed H calldata, byte for byte. In particular no
// node-side general XAP parser or new wire form is exposed here.
func devETHNativeTCalldata(universe [32]byte, spends []wire.OutPoint, lock []byte, assets wire.TxAssets,
	fee, extra *big.Int) ([]byte, []byte, error) {
	var base bytes.Buffer
	base.Write(binary.LittleEndian.AppendUint32(nil, 1))
	base.Write(universe[:])
	base.Write(binary.LittleEndian.AppendUint16(nil, devASCENDETH))
	if err := wire.WriteVarInt(&base, 0, uint64(len(spends))); err != nil {
		return nil, nil, err
	}
	for _, prev := range spends {
		ref := binary.LittleEndian.AppendUint32(bytes.Clone(prev.Hash[:]), prev.Index)
		if err := wire.WriteVarBytes(&base, 0, ref); err != nil {
			return nil, nil, err
		}
		base.Write(binary.LittleEndian.AppendUint32(nil, ^uint32(0)))
	}
	if err := wire.WriteVarInt(&base, 0, 1); err != nil {
		return nil, nil, err
	}
	base.WriteByte(0) // existing OutputPublic
	out := devETHNativeTAppendField([]byte{1, 1, 2}, lock) // T, SN/regtest
	out = binary.AppendUvarint(out, uint64(len(assets)))
	for _, a := range assets {
		out = devETHNativeTAppendField(out, []byte(a.Name.Ticker))
		out = devETHNativeTAppendAmount(out, a.Amount.Value)
	}
	if err := wire.WriteVarBytes(&base, 0, out); err != nil {
		return nil, nil, err
	}
	f := devETHNativeTAppendAmount(nil, fee)
	f = devETHNativeTAppendAmount(f, extra)
	f = append(f, 0) // no recovery
	if err := wire.WriteVarBytes(&base, 0, f); err != nil {
		return nil, nil, err
	}
	base.Write([]byte{0, 0, 0, 0}) // existing LockTime
	raw := binary.AppendUvarint([]byte{'X', 'A', 'P', 0}, uint64(base.Len()+1))
	raw = append(raw, 3) // TRANSFER
	raw = append(raw, base.Bytes()...)
	return append(raw, 0, 0), base.Bytes(), nil // no separate authorization or proof
}

// Independently authenticate canonical block structure and transaction and
// receipt roots. Its status as the canonical Ethereum occurrence and the
// exact ordinary account prestate are re-pinned by the protected provider;
// this function neither guesses prestate from From nor needs Geth RPC.
func checkDevETHNativeTSourceHost(o devETHNativeTSourceOriginal, h string, calldata []byte) ([sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	var block types.Block
	if len(o.RawBlock) == 0 || len(o.RawBlock) > devASCENDMaxBody ||
		rlp.DecodeBytes(o.RawBlock, &block) != nil {
		return zero, errDevASCENDUnavailable
	}
	header := block.Header()
	if header.Number == nil || !header.Number.IsUint64() || block.NumberU64() != o.Height ||
		block.Hash().Hex()[2:] != o.BlockHash || block.ParentHash().Hex()[2:] != o.ParentHash ||
		header.Difficulty == nil || header.Difficulty.Sign() != 0 {
		return zero, errDevASCENDUnavailable
	}
	canonical, err := rlp.EncodeToBytes(&block)
	if err != nil || !bytes.Equal(canonical, o.RawBlock) {
		return zero, errDevASCENDUnavailable
	}
	txs := block.Transactions()
	if len(txs) != len(o.Receipts) || len(txs) >= 1<<16 || int(o.TxIndex) >= len(txs) ||
		types.DeriveSha(txs, trie.NewStackTrie(nil)) != header.TxHash || types.CalcUncleHash(block.Uncles()) != header.UncleHash {
		return zero, errDevASCENDUnavailable
	}
	if header.WithdrawalsHash == nil {
		if block.Withdrawals() != nil {
			return zero, errDevASCENDUnavailable
		}
	} else if block.Withdrawals() == nil ||
		types.DeriveSha(types.Withdrawals(block.Withdrawals()), trie.NewStackTrie(nil)) != *header.WithdrawalsHash {
		return zero, errDevASCENDUnavailable
	}
	receipts := make(types.Receipts, len(o.Receipts))
	var cumulative, usedAtSlot uint64
	left := devASCENDMaxBody - len(o.RawBlock)
	for i, raw := range o.Receipts {
		if len(raw) == 0 || len(raw) > left {
			return zero, errDevASCENDUnavailable
		}
		left -= len(raw)
		r := new(types.Receipt)
		if err := r.UnmarshalBinary(raw); err != nil || r.Type != txs[i].Type() || len(r.PostState) != 0 ||
			r.Status > types.ReceiptStatusSuccessful || r.CumulativeGasUsed < cumulative || types.CreateBloom(r) != r.Bloom {
			return zero, errDevASCENDUnavailable
		}
		c, err := r.MarshalBinary()
		if err != nil || !bytes.Equal(c, raw) {
			return zero, errDevASCENDUnavailable
		}
		if i == int(o.TxIndex) {
			usedAtSlot = r.CumulativeGasUsed - cumulative
		}
		cumulative = r.CumulativeGasUsed
		receipts[i] = r
	}
	if cumulative != header.GasUsed || header.GasUsed > header.GasLimit ||
		types.DeriveSha(receipts, trie.NewStackTrie(nil)) != header.ReceiptHash || types.MergeBloom(receipts) != header.Bloom ||
		receipts[o.TxIndex].Status != types.ReceiptStatusSuccessful || usedAtSlot == 0 {
		return zero, errDevASCENDUnavailable
	}
	tx, chainID := txs[o.TxIndex], big.NewInt(1337)
	if tx.Hash().Hex()[2:] != h || tx.Type() != types.DynamicFeeTxType || tx.ChainId().Cmp(chainID) != 0 ||
		tx.Value().Sign() != 0 || tx.To() == nil || !bytes.Equal(tx.Data(), calldata) ||
		header.BaseFee == nil || header.BaseFee.Sign() < 0 || tx.GasFeeCap().Cmp(header.BaseFee) < 0 ||
		tx.GasTipCap().Cmp(tx.GasFeeCap()) > 0 ||
		(header.BaseFee.Sign() == 0 && (tx.GasTipCap().Sign() == 0 || tx.GasFeeCap().Sign() == 0)) {
		return zero, errDevASCENDUnavailable
	}
	signed, err := types.Sender(types.NewLondonSigner(chainID), tx)
	if err != nil || signed == (ethcommon.Address{}) || *tx.To() != signed {
		return zero, errDevASCENDUnavailable
	}
	return sha256.Sum256(o.Receipts[o.TxIndex]), nil
}

func prepareDevETHNativeTInbound(ctx context.Context, c *devASCENDClient, cfg DevBTCNativeMConfig,
	target wire.NativeXAPContext, slot devBTCNativeMCandidate) (devBTCNativeMOrigin, error) {
	var zero devBTCNativeMOrigin
	if ctx == nil || ctx.Err() != nil || c == nil || c.request.Chain != devASCENDBTC ||
		cfg.ArrivalMode != DevETHNativeArrivalT || cfg.EthereumGenesis != "" || !devASCENDID(cfg.EthereumSourceGenesis) ||
		cfg.Instance != c.request.Instance || cfg.BitcoinGenesis != c.request.Genesis ||
		hex.EncodeToString(target.Universe[:]) != c.universe || target.ExecChain != ([2]byte{1, 2}) ||
		slot.mode != devETHNativeTMode || slot.host == (chainhash.Hash{}) || slot.id == (chainhash.Hash{}) || slot.slot != 1 ||
		!slot.ethParent.valid() || chaincfg.RegressionNetParams.GenesisHash == nil {
		return zero, errDevASCENDUnavailable
	}
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil || nonce == ([32]byte{}) {
		return zero, errDevASCENDUnavailable
	}
	q := devETHNativeTSourceRequest{
		Version: 1, Nonce: hex.EncodeToString(nonce[:]), Instance: cfg.Instance, Universe: c.universe,
		BTCGenesis: cfg.BitcoinGenesis, SNGenesis: chaincfg.RegressionNetParams.GenesisHash.String(),
		ETHGenesis: cfg.EthereumSourceGenesis, HostTxID: slot.host.String(), RegistrationID: slot.id.String(),
		Parent: devASCENDPoint{Chain: devASCENDSN, Height: devETHPairParentHeight, BlockHash: slot.ethParent.hash.String()},
	}
	r, err := c.readETHNativeTSource(ctx, q)
	if err != nil || r.Antecedent != slot.ethParent.ancestryJSON() || r.Output.Vout != 0 || !devASCENDID(r.Output.TxID) ||
		!txscript.IsPayToTaproot(r.Output.PayScript) {
		return zero, errDevASCENDUnavailable
	}
	_, program, err := txscript.ExtractWitnessProgramInfo(r.Output.PayScript)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	if _, err := schnorr.ParsePubKey(program); err != nil {
		return zero, errDevASCENDUnavailable
	}
	cut, ok := r.sourceCut(q)
	if !ok {
		return zero, errDevASCENDUnavailable
	}
	spends := make([]wire.OutPoint, len(r.Inputs))
	for i, row := range r.Inputs {
		if !devASCENDID(row.TxID) || row.Vout > 1 {
			return zero, errDevASCENDUnavailable
		}
		p, err := chainhash.NewHashFromStr(row.TxID)
		if err != nil {
			return zero, errDevASCENDUnavailable
		}
		spends[i] = wire.OutPoint{Hash: *p, Index: row.Vout}
	}
	if spends[0].Hash != spends[1].Hash || spends[0].Index == spends[1].Index {
		return zero, errDevASCENDUnavailable
	}
	basket := make(wire.TxAssets, len(r.Output.Assets))
	precisions := make(map[string]uint8, len(basket))
	for i, asset := range r.Output.Assets {
		n := devETHNativeTAmount(asset.Amount, true)
		if n == nil || !devASCENDTicker(asset.Ticker) || asset.Precision > 38 ||
			i != 0 && (asset.Ticker <= r.Output.Assets[0].Ticker || asset.DeploymentTxID == r.Output.Assets[0].DeploymentTxID) {
			return zero, errDevASCENDUnavailable
		}
		basket[i] = wire.AssetInfo{Name: wire.AssetName{Protocol: "xap", Type: indexer.ASSET_TYPE_FT, Ticker: asset.Ticker},
			Amount: indexer.Decimal{Precision: int(asset.Precision), Value: n}}
		precisions[asset.Ticker] = asset.Precision
	}
	if _, gas := precisions["gas"]; !gas {
		return zero, errDevASCENDUnavailable
	}
	fee, extra := devETHNativeTAmount(r.Fee, true), devETHNativeTAmount(r.ExtraFee, false)
	if fee == nil || extra == nil || extra.Cmp(fee) > 0 {
		return zero, errDevASCENDUnavailable
	}
	calldata, base, err := devETHNativeTCalldata(target.Universe, spends, r.Output.PayScript, basket, fee, extra)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	receiptSHA, err := checkDevETHNativeTSourceHost(r.Original, q.HostTxID, calldata)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	hostDisplay, err := hex.DecodeString(q.HostTxID)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	preimage := append([]byte("XAP/hosted-txid/v1\x00"), 2, 2)
	preimage = append(preimage, hostDisplay...)
	p := chainhash.DoubleHashH(append(preimage, base...))
	if p.String() != r.Output.TxID {
		return zero, errDevASCENDUnavailable
	}
	script, err := sindexer.EncodePureXAPAscendScript(append([]byte{2, 2}, hostDisplay...))
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	tx, frame, err := wire.NewNativeXAPETHInboundTBase(target, cfg.TxVersion, script, r.Output.PayScript, basket, MaxBlockBaseSize)
	if err != nil || frame.TxID() != slot.id || frame.WitnessID() != slot.id || !bytes.Equal(slot.raw, frame.FullBytes()) ||
		wire.CheckNativeXAPTransparentOutput(tx.TxOut[0], precisions) != nil || ctx.Err() != nil {
		return zero, errDevASCENDUnavailable
	}
	block, err := chainhash.NewHashFromStr(r.Original.BlockHash)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	parent, err := chainhash.NewHashFromStr(r.Original.ParentHash)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	origin := devBTCNativeMOrigin{host: slot.host, block: *block, parent: *parent, point: wire.OutPoint{Hash: p},
		height: uint32(r.Original.Height), slot: r.Original.TxIndex, spends: spends, cut: cut,
		eth: &devETHNativeTOrigin{receiptSHA: receiptSHA, upstream: slot.ethParent}}
	if !origin.validETH() {
		return zero, errDevASCENDUnavailable
	}
	return origin, nil
}
