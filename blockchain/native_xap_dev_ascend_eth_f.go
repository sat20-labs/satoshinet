//go:build darwin || linux

package blockchain

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"sync"

	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	btchash "github.com/btcsuite/btcd/chaincfg/chainhash"
	btcscript "github.com/btcsuite/btcd/txscript"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
)

const (
	devBTCETHFullSourceURL = "http://xap-dev-ascend.invalid/btc-ascend/combined-f-eth-source"
	devBTCETHFullSourceTag = "xap/dev/btc-eth-combined-f-source/v1\x00"
)

type devBTCETHFullSourceRequest struct {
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

type devBTCETHFullOriginal struct {
	Height       uint64 `json:"height"`
	BlockHash    string `json:"block_hash"`
	ParentHash   string `json:"parent_hash"`
	TxIndex      uint32 `json:"tx_index"`
	CarrierIndex uint32 `json:"carrier_index"`
	RawBlock     []byte `json:"raw_block"`
	WitnessTxID  string `json:"witness_txid"`
}

type devBTCETHFullProjection struct {
	TxID               string `json:"txid"`
	Vout               uint32 `json:"vout"`
	DestinationChain   uint32 `json:"destination_chain"`
	ProofCarrierSHA256 string `json:"proof_carrier_sha256"`
}

type devBTCETHFullSourceReply struct {
	Version       uint32                         `json:"version"`
	RequestSHA256 string                         `json:"request_sha256"`
	Parent        devASCENDPoint                 `json:"parent"`
	Original      devBTCETHFullOriginal          `json:"original"`
	SourceSpend   DevBTCNativeMRegistrationSpend `json:"source_spend"`
	Output        devBTCETHFullProjection        `json:"output"`
	InputMaturity []devASCENDPoint               `json:"input_maturity"`
	Fence         devASCENDFence                 `json:"fence"`
}

// Enrollment never dials the source or runs crypto proof code. The positive
// reply must come from the independently pinned, same-UID indexer inode.
func openDevBTCETHFullCombinedSource(cfg DevXAPCombinedRegistrationConfig) (devXAPCombinedSource, error) {
	if cfg.BTCETHFull == nil || !validDevASCENDIdentity(cfg.Socket, cfg.Instance, cfg.BitcoinGenesis, cfg.Universe) ||
		!devASCENDID(cfg.BTCETHFull.EthereumGenesis) || chaincfg.RegressionNetParams.GenesisHash == nil {
		return nil, ErrDevXAPCombinedUnavailable
	}
	ethGenesis := cfg.BTCETHFull.EthereumGenesis
	snGenesis := chaincfg.RegressionNetParams.GenesisHash.String()
	var mu sync.Mutex
	var client *devASCENDClient
	return func(ctx context.Context, slots []devXAPCombinedCandidate) error {
		if ctx == nil || ctx.Err() != nil || len(slots) == 0 {
			return ErrDevXAPCombinedUnavailable
		}
		mu.Lock()
		if client == nil {
			client, _ = newDevASCENDClient(cfg.Socket, cfg.Instance, cfg.BitcoinGenesis, cfg.Universe)
		}
		c := client
		mu.Unlock()
		if c == nil {
			return ErrDevXAPCombinedUnavailable
		}
		for i := range slots {
			if err := prepareDevBTCETHFullOriginal(ctx, c, &slots[i], snGenesis, ethGenesis); err != nil {
				return err
			}
		}
		return nil
	}, nil
}

func (c *devASCENDClient) readDevBTCETHFullSource(ctx context.Context, q devBTCETHFullSourceRequest) (devBTCETHFullSourceReply, error) {
	var zero devBTCETHFullSourceReply
	body, err := json.Marshal(q)
	if err != nil {
		return zero, ErrDevXAPCombinedUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, devBTCETHFullSourceURL, bytes.NewReader(body))
	if err != nil {
		return zero, ErrDevXAPCombinedUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return zero, ErrDevXAPCombinedUnavailable
	}
	defer resp.Body.Close()
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || resp.StatusCode != http.StatusOK ||
		resp.Header.Get("Content-Encoding") != "" || resp.ContentLength > devASCENDMaxBody {
		return zero, ErrDevXAPCombinedUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, devASCENDMaxBody+1))
	if err != nil || len(raw) == 0 || len(raw) > devASCENDMaxBody {
		return zero, ErrDevXAPCombinedUnavailable
	}
	var r devBTCETHFullSourceReply
	if json.Unmarshal(raw, &r) != nil {
		return zero, ErrDevXAPCombinedUnavailable
	}
	canonical, err := json.Marshal(r)
	digest := sha256.Sum256(append([]byte(devBTCETHFullSourceTag), body...))
	if err != nil || !bytes.Equal(canonical, raw) || r.Version != q.Version || r.Parent != q.Parent ||
		r.RequestSHA256 != hex.EncodeToString(digest[:]) || ctx.Err() != nil {
		return zero, ErrDevXAPCombinedUnavailable
	}
	return r, nil
}

func (r devBTCETHFullSourceReply) boundTo(q devBTCETHFullSourceRequest) bool {
	o, f := r.Original, r.Fence
	if o.Height == 0 || o.Height > devASCENDMaxHeight || !devASCENDID(o.BlockHash) || !devASCENDID(o.ParentHash) ||
		o.BlockHash == o.ParentHash || o.TxIndex == 0 || o.TxIndex >= 1<<16-1 || o.CarrierIndex != 1 ||
		!devASCENDID(o.WitnessTxID) || o.WitnessTxID == q.HostTxID ||
		!devASCENDID(r.Output.TxID) || r.Output.TxID == q.HostTxID || r.Output.Vout != 1 ||
		r.Output.DestinationChain != devASCENDETH || !devASCENDID(r.Output.ProofCarrierSHA256) ||
		!devASCENDID(r.SourceSpend.TxID) || r.SourceSpend.Vout >= 256 || r.InputMaturity == nil ||
		len(f.Chains) != 3 || !f.coversBTCASCEND(q.Instance, o.Height, o.BlockHash) {
		return false
	}
	if f.Chains[0].Chain != devASCENDBTC || f.Chains[1].Chain != devASCENDSN || f.Chains[2].Chain != devASCENDETH {
		return false
	}
	sn := f.Chains[1].Live
	if sn.Height < int64(q.Parent.Height) && q.Parent.Height >= devBTCNativeStockPOSV2Height ||
		sn.Height == int64(q.Parent.Height) && sn.Hash != q.Parent.BlockHash {
		return false
	}
	for i, p := range r.InputMaturity {
		if p.Chain != devASCENDBTC || p.Height > o.Height || !devASCENDID(p.BlockHash) ||
			p.Height == o.Height && p.BlockHash != o.BlockHash || i > 0 && r.InputMaturity[i-1].Height >= p.Height {
			return false
		}
	}
	return true
}

func prepareDevBTCETHFullOriginal(ctx context.Context, c *devASCENDClient, slot *devXAPCombinedCandidate,
	snGenesis, ethGenesis string) error {
	r := &slot.receipt
	h, ok := DevBTCETHFullStockMember(slot.tx)
	if !ok || c.request.Chain != devASCENDBTC || r.originHost != h || r.regID == (chainhash.Hash{}) ||
		r.regWitness != r.regID || slot.tx.TxHash() != r.regID || r.full == nil ||
		r.full.registrationParent == (chainhash.Hash{}) ||
		r.regHeight < devBTCNativeStockPOSV2Height || r.regHeight >= 1<<31-1 {
		return ErrDevXAPCombinedUnavailable
	}
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil || nonce == ([32]byte{}) {
		return ErrDevXAPCombinedUnavailable
	}
	q := devBTCETHFullSourceRequest{Version: 1, Nonce: hex.EncodeToString(nonce[:]), Instance: c.request.Instance,
		Universe: c.universe, BTCGenesis: c.request.Genesis, SNGenesis: snGenesis, ETHGenesis: ethGenesis,
		HostTxID: h.String(), RegistrationID: r.regID.String(),
		Parent: devASCENDPoint{Chain: devASCENDSN, Height: uint64(r.regHeight - 1), BlockHash: r.full.registrationParent.String()}}
	reply, err := c.readDevBTCETHFullSource(ctx, q)
	if err != nil || !reply.boundTo(q) {
		return ErrDevXAPCombinedUnavailable
	}

	// The sidecar is responsible for canonical source selection, authentic
	// earlier input terms, BTC and XAP fees and the full creation proof on
	// exactly this instance. Independently check the complete raw Bitcoin
	// block and both roots, H/W/slot, and the one literal bonded BTC vin.
	o := reply.Original
	tx, w, ok := checkDevASCENDOriginal(o.RawBlock, o.BlockHash, o.ParentHash, o.TxIndex, o.CarrierIndex, btchash.Hash(h))
	if !ok || w.String() != o.WitnessTxID || len(tx.TxIn) != 1 || len(tx.TxOut) != 2 ||
		tx.TxIn[0] == nil || tx.TxOut[0] == nil || tx.TxOut[1] == nil ||
		tx.TxOut[0].Value <= 0 || !btcscript.IsPayToTaproot(tx.TxOut[0].PkScript) || tx.TxOut[1].Value != 0 ||
		tx.TxIn[0].PreviousOutPoint.Hash.String() != reply.SourceSpend.TxID ||
		tx.TxIn[0].PreviousOutPoint.Index != reply.SourceSpend.Vout {
		return ErrDevXAPCombinedUnavailable
	}
	if _, err := schnorr.ParsePubKey(tx.TxOut[0].PkScript[2:]); err != nil {
		return ErrDevXAPCombinedUnavailable
	}
	var raw bytes.Buffer
	if tx.Serialize(&raw) != nil || ctx.Err() != nil {
		return ErrDevXAPCombinedUnavailable
	}

	read := func(s string) chainhash.Hash {
		h, _ := chainhash.NewHashFromStr(s) // all fields already checked above
		return *h
	}
	proofDigest, err := hex.DecodeString(reply.Output.ProofCarrierSHA256)
	if err != nil {
		return ErrDevXAPCombinedUnavailable
	}
	r.originWitness, r.originBlock, r.originHeight, r.originIndex =
		chainhash.Hash(w), read(o.BlockHash), uint32(o.Height), o.TxIndex
	r.xap = wire.OutPoint{Hash: read(reply.Output.TxID), Index: reply.Output.Vout}
	r.full.originParent, r.full.carrier = read(o.ParentHash), o.CarrierIndex
	r.full.rawTxSHA, r.full.proofCarrierSHA = sha256.Sum256(raw.Bytes()), [32]byte(proofDigest)
	r.full.sourceSpend = wire.OutPoint{Hash: chainhash.Hash(tx.TxIn[0].PreviousOutPoint.Hash), Index: reply.SourceSpend.Vout}
	btc := reply.Fence.Chains[0].Live
	r.full.sourceEpoch, r.full.sourceTip, r.full.sourceTipHeight = read(reply.Fence.ReplayEpoch), read(btc.Hash), uint32(btc.Height)
	if !r.validBTCETHFullOrigin() {
		return ErrDevXAPCombinedUnavailable
	}
	return nil
}
