//go:build darwin || linux

package blockchain

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	btcchain "github.com/btcsuite/btcd/blockchain"
	btcutil "github.com/btcsuite/btcd/btcutil"
	btchash "github.com/btcsuite/btcd/chaincfg/chainhash"
	btcscript "github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
)

const (
	devASCENDURL       = "http://xap-dev-ascend.invalid/btc-ascend/source"
	devASCENDBTC       = 2
	devASCENDSN        = 258
	devASCENDETH       = 514
	devASCENDMaxBody   = 16 << 20 // the private source's encoded response bound
	devASCENDMaxHeight = 1<<32 - 1
)

var errDevASCENDUnavailable = errors.New("development BTC ASCEND source evidence unavailable")

type devASCENDRequest struct {
	Instance string `json:"instance"`
	Chain    uint32 `json:"chain"`
	Genesis  string `json:"genesis"`
	HostTxID string `json:"host_txid"`
}

type devASCENDPoint struct {
	Chain     uint32 `json:"chain"`
	Height    uint64 `json:"height"`
	BlockHash string `json:"block_hash"`
}

type devASCENDAsset struct {
	Ticker string `json:"ticker"`
	Amount string `json:"amount"`
}

type devASCENDOutput struct {
	TxID       string           `json:"txid"`
	Index      uint32           `json:"index"`
	Physical   bool             `json:"physical"`
	SpendChain uint32           `json:"spend_chain"`
	Lock       []byte           `json:"lock"`
	Assets     []devASCENDAsset `json:"assets"`
}

type devASCENDDeployment struct {
	Ticker    string `json:"ticker"`
	Chain     uint32 `json:"chain"`
	HostTxID  string `json:"host_txid"`
	Height    uint64 `json:"height"`
	BlockHash string `json:"block_hash"`
	Precision uint8  `json:"precision"`
}

type devASCENDFrontier struct {
	Height int64  `json:"height"`
	Hash   string `json:"hash"`
}

type devASCENDChainView struct {
	Chain  uint32            `json:"chain"`
	Live   devASCENDFrontier `json:"live"`
	Stable devASCENDFrontier `json:"stable"`
	Mature devASCENDFrontier `json:"mature"`
}

type devASCENDFence struct {
	Instance    string               `json:"instance"`
	ReplayEpoch string               `json:"replay_epoch"`
	Scope       string               `json:"scope"`
	Chains      []devASCENDChainView `json:"chains"`
}

type devASCENDReply struct {
	devASCENDRequest
	Universe     string                `json:"universe"`
	Height       uint64                `json:"height"`
	BlockHash    string                `json:"block_hash"`
	ParentHash   string                `json:"parent_hash"`
	TxIndex      uint32                `json:"tx_index"`
	CarrierIndex uint32                `json:"carrier_index"`
	RawBlock     []byte                `json:"raw_block"`
	XAPTxID      string                `json:"xap_txid"`
	BasketBase   []byte                `json:"basket_base,omitempty"`
	Outputs      []devASCENDOutput     `json:"outputs"`
	Deployments  []devASCENDDeployment `json:"deployments"`
	Dependencies []devASCENDPoint      `json:"dependencies"`
	Fence        devASCENDFence        `json:"fence"`
}

// devASCENDSourceEvidence is an operation-local, owned source observation.
// The private source's XAP history checks are trusted in this development
// composition only. Bitcoin commitments do not prove canonical history or
// the XAP ledger cut. Neither the fence nor the DTO authorizes an AnchorTx.
type devASCENDSourceEvidence struct {
	reply        devASCENDReply
	hostID       btchash.Hash
	witnessID    btchash.Hash
	solePrevious btcwire.OutPoint // zero unless the checked original has one literal vin
}

type devASCENDClient struct {
	client   *http.Client
	request  devASCENDRequest
	universe string
}

func validDevASCENDIdentity(socket, instance, genesis string, universe [32]byte) bool {
	return devASCENDID(instance) && devASCENDID(genesis) && universe != ([32]byte{}) &&
		filepath.IsAbs(socket) && filepath.Clean(socket) == socket && filepath.Dir(socket) != socket
}

// newDevASCENDClient takes launcher-pinned identity and an already-bound
// socket. It is not called from normal startup and cannot enable validation.
func newDevASCENDClient(socket, instance, genesis string, universe [32]byte) (*devASCENDClient, error) {
	if !validDevASCENDIdentity(socket, instance, genesis, universe) {
		return nil, errDevASCENDUnavailable
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(socket))
	if err != nil {
		return nil, errDevASCENDUnavailable
	}
	path := filepath.Join(dir, filepath.Base(socket))
	original, err := devASCENDSocket(path)
	if err != nil {
		return nil, errDevASCENDUnavailable
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if network != "tcp" || address != "xap-dev-ascend.invalid:80" {
				return nil, errDevASCENDUnavailable
			}
			info, err := devASCENDSocket(path)
			if err != nil || !os.SameFile(original, info) {
				return nil, errDevASCENDUnavailable
			}
			var dialer net.Dialer
			conn, err := dialer.DialContext(ctx, "unix", path)
			if err != nil {
				return nil, errDevASCENDUnavailable
			}
			info, err = devASCENDSocket(path)
			if err != nil || !os.SameFile(original, info) {
				_ = conn.Close()
				return nil, errDevASCENDUnavailable
			}
			return conn, nil
		},
		DisableCompression:     true,
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 32 << 10,
	}
	client := &http.Client{
		Transport:     transport,
		Timeout:       25 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &devASCENDClient{client: client, request: devASCENDRequest{Instance: instance, Chain: devASCENDBTC, Genesis: genesis},
		universe: hex.EncodeToString(universe[:])}, nil
}

func devASCENDSocket(path string) (os.FileInfo, error) {
	uid := uint32(os.Geteuid())
	dir := filepath.Dir(path)
	for parent := dir; ; parent = filepath.Dir(parent) {
		info, err := os.Lstat(parent)
		if err != nil || !info.IsDir() {
			return nil, errDevASCENDUnavailable
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		mode := info.Mode()
		if !ok || (stat.Uid != uid && stat.Uid != 0) || (mode.Perm()&0o022 != 0 && mode&os.ModeSticky == 0) ||
			(parent == dir && (stat.Uid != uid || mode.Perm() != 0o700)) {
			return nil, errDevASCENDUnavailable
		}
		if filepath.Dir(parent) == parent {
			break
		}
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o600 {
		return nil, errDevASCENDUnavailable
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uid {
		return nil, errDevASCENDUnavailable
	}
	return info, nil
}

// prepare must run outside chain, mempool and database locks. Failure,
// including a non-200 reply, is evidence unavailable, never protocol invalidity.
func (c *devASCENDClient) prepare(ctx context.Context, host btchash.Hash) (devASCENDSourceEvidence, error) {
	var zero devASCENDSourceEvidence
	var reply devASCENDReply
	query, err := c.fetchSource(ctx, host, devASCENDURL, &reply)
	if err != nil || reply.devASCENDRequest != query || reply.Universe != c.universe || !reply.validProjection() {
		return zero, errDevASCENDUnavailable
	}
	w, prev, ok := reply.checkOriginal(host)
	if !ok || ctx.Err() != nil {
		return zero, errDevASCENDUnavailable
	}
	return devASCENDSourceEvidence{reply: reply, hostID: host, witnessID: w, solePrevious: prev}, nil
}

// fetchSource shares the same pinned Unix transport and strict JSON contract
// for the explicitly selected private source endpoint. Identity and projection
// checks belong to that endpoint's caller. A non-200 response cannot prepare R.
func (c *devASCENDClient) fetchSource(ctx context.Context, host btchash.Hash, endpoint string, reply any) (devASCENDRequest, error) {
	if c == nil || c.client == nil || ctx == nil || host == (btchash.Hash{}) {
		return devASCENDRequest{}, errDevASCENDUnavailable
	}
	query := c.request
	query.HostTxID = host.String()
	requestBody, err := json.Marshal(query)
	if err != nil {
		return devASCENDRequest{}, errDevASCENDUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(requestBody))
	if err != nil {
		return devASCENDRequest{}, errDevASCENDUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.client.Do(req)
	if err != nil {
		return devASCENDRequest{}, errDevASCENDUnavailable
	}
	defer res.Body.Close()
	media, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || res.StatusCode != http.StatusOK ||
		res.Header.Get("Content-Encoding") != "" || res.ContentLength > devASCENDMaxBody {
		return devASCENDRequest{}, errDevASCENDUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, devASCENDMaxBody+1))
	if err != nil || len(raw) == 0 || len(raw) > devASCENDMaxBody {
		return devASCENDRequest{}, errDevASCENDUnavailable
	}
	if err := json.Unmarshal(raw, reply); err != nil {
		return devASCENDRequest{}, errDevASCENDUnavailable
	}
	// The private server sends exactly json.Marshal of the ordered reply
	// schema, without unknown members, aliases, truncated fields or trailing data.
	canonical, err := json.Marshal(reply)
	if err != nil || !bytes.Equal(raw, canonical) {
		return devASCENDRequest{}, errDevASCENDUnavailable
	}
	return query, nil
}

func devASCENDID(s string) bool {
	if len(s) != 64 {
		return false
	}
	raw, err := hex.DecodeString(s)
	return err == nil && hex.EncodeToString(raw) == s && s != "0000000000000000000000000000000000000000000000000000000000000000"
}

func devASCENDChain(n uint32) bool { return n == devASCENDBTC || n == devASCENDSN || n == devASCENDETH }

func devASCENDTicker(s string) bool {
	if len(s) < 3 || len(s) > 16 {
		return false
	}
	for i := range s {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func (v devASCENDFrontier) valid() bool {
	return v.Height == -1 && v.Hash == "" || v.Height >= 0 && v.Height <= devASCENDMaxHeight && devASCENDID(v.Hash)
}

func (f devASCENDFence) coversBTCASCEND(instance string, height uint64, blockHash string) bool {
	if f.Instance != instance || !devASCENDID(f.ReplayEpoch) || f.Scope != "live" ||
		len(f.Chains) == 0 || len(f.Chains) > 3 {
		return false
	}
	var previousChain uint32
	var btcCovered bool
	for _, v := range f.Chains {
		if !devASCENDChain(v.Chain) || v.Chain <= previousChain || !v.Live.valid() || !v.Stable.valid() || !v.Mature.valid() ||
			v.Stable.Height > v.Live.Height || v.Mature.Height > v.Live.Height ||
			(v.Live.Height == v.Stable.Height && v.Live.Hash != v.Stable.Hash) {
			return false
		}
		if v.Chain == devASCENDBTC {
			btcCovered = v.Live.Height >= int64(height) &&
				(v.Live.Height != int64(height) || v.Live.Hash == blockHash)
		}
		previousChain = v.Chain
	}
	return btcCovered
}

func (b *devASCENDReply) validProjection() bool {
	if len(b.BasketBase) != 0 || !devASCENDID(b.BlockHash) || !devASCENDID(b.ParentHash) || !devASCENDID(b.XAPTxID) ||
		b.XAPTxID == b.HostTxID || b.Height == 0 || b.Height > devASCENDMaxHeight ||
		b.TxIndex == 0 || b.TxIndex >= 1<<16-1 || b.CarrierIndex >= 1<<18 ||
		len(b.Outputs) == 0 || len(b.Outputs) > 256 || b.Deployments == nil || b.Dependencies == nil ||
		!b.Fence.coversBTCASCEND(b.Instance, b.Height, b.BlockHash) {
		return false
	}
	deployments := make(map[string]bool)
	ids := make(map[string]bool)
	var lastTicker string
	for _, d := range b.Deployments {
		if !devASCENDTicker(d.Ticker) || d.Ticker <= lastTicker || d.Chain != devASCENDBTC ||
			!devASCENDID(d.HostTxID) || ids[d.HostTxID] || !devASCENDID(d.BlockHash) ||
			d.Height > b.Height || d.Height == b.Height && d.BlockHash != b.BlockHash || d.Precision > 38 {
			return false
		}
		deployments[d.Ticker], ids[d.HostTxID], lastTicker = true, true, d.Ticker
	}
	if !deployments["gas"] {
		return false
	}
	var previousChain uint32
	for _, d := range b.Dependencies {
		if !devASCENDChain(d.Chain) || d.Chain <= previousChain || !devASCENDID(d.BlockHash) || d.Height > devASCENDMaxHeight ||
			(d.Chain == devASCENDBTC && (d.Height > b.Height || d.Height == b.Height && d.BlockHash != b.BlockHash)) {
			return false
		}
		previousChain = d.Chain
	}
	physical := make(map[uint32]bool)
	var foreign bool
	semi := b.semiETH()
	full := b.fullETH()
	mixedFull := b.mixedFull()
	for i, out := range b.Outputs {
		if mixedFull {
			continue
		}
		if len(out.Assets) == 0 && !(semi && i == 0) && !full {
			return false
		}
		switch out.SpendChain {
		case devASCENDBTC:
			if !out.Physical || out.TxID != b.HostTxID || physical[out.Index] || !btcscript.IsPayToTaproot(out.Lock) {
				return false
			}
			physical[out.Index] = true
		case devASCENDSN, devASCENDETH:
			if out.Physical || out.TxID != b.XAPTxID || out.Index != uint32(i) {
				return false
			}
			if out.SpendChain == devASCENDSN {
				if !btcscript.IsPayToTaproot(out.Lock) {
					return false
				}
			} else if !full {
				var zeroAddress [20]byte
				if len(out.Lock) != 1+len(zeroAddress) || out.Lock[0] != 0x01 || bytes.Equal(out.Lock[1:], zeroAddress[:]) {
					return false
				}
			}
			foreign = true
		default:
			return false
		}
		lastTicker := ""
		for _, a := range out.Assets {
			if !deployments[a.Ticker] || a.Ticker <= lastTicker || len(a.Amount) == 0 || len(a.Amount) > 39 ||
				a.Amount[0] < '1' || a.Amount[0] > '9' {
				return false
			}
			n, ok := new(big.Int).SetString(a.Amount, 10)
			if !ok || n.BitLen() > 128 || n.String() != a.Amount {
				return false
			}
			lastTicker = a.Ticker
		}
	}
	return foreign || mixedFull
}

func (b *devASCENDReply) mixedFull() bool {
	if len(b.Outputs) < 4 || len(b.Outputs) > 5 {
		return false
	}
	var sn, eth int
	for i, out := range b.Outputs {
		if out.Physical || out.TxID != b.XAPTxID || out.Index != uint32(i) || len(out.Lock) != 0 || len(out.Assets) != 0 {
			return false
		}
		if i == 4 {
			return out.SpendChain == devASCENDBTC && sn != 0 && eth != 0
		}
		switch out.SpendChain {
		case devASCENDSN:
			sn++
		case devASCENDETH:
			eth++
		default:
			return false
		}
	}
	return sn != 0 && eth != 0
}

func (b *devASCENDReply) semiETH() bool {
	if len(b.Outputs) != 2 {
		return false
	}
	business, gas := b.Outputs[0], b.Outputs[1]
	return !business.Physical && !gas.Physical && business.SpendChain == devASCENDETH &&
		gas.SpendChain == devASCENDETH && business.Index == 0 && gas.Index == 1 &&
		len(business.Assets) == 0 && len(gas.Assets) == 1 && gas.Assets[0].Ticker == "gas" &&
		bytes.Equal(business.Lock, gas.Lock)
}

func (b *devASCENDReply) fullETH() bool {
	if len(b.Outputs) != 1 {
		return false
	}
	o := b.Outputs[0]
	return !o.Physical && o.SpendChain == devASCENDETH && o.Index == 0 && o.TxID == b.XAPTxID && len(o.Lock) == 0 && len(o.Assets) == 0
}

// checkOriginal returns W at the exact slot after checking both Bitcoin
// commitments and matching the requested H. Copy the literal sole previous
// outpoint when present, without claiming which vins are bonded. This check
// does not prove canonical ancestry or authenticate XAP projections.
func (b *devASCENDReply) checkOriginal(host btchash.Hash) (btchash.Hash, btcwire.OutPoint, bool) {
	var zero btchash.Hash
	var prev btcwire.OutPoint
	tx, w, ok := checkDevASCENDOriginal(b.RawBlock, b.BlockHash, b.ParentHash, b.TxIndex, b.CarrierIndex, host)
	if !ok {
		return zero, prev, false
	}
	for _, out := range b.Outputs {
		if out.Physical && !matchesDevASCENDPhysicalOutput(tx, b.CarrierIndex, &out) {
			return zero, prev, false
		}
	}
	if b.semiETH() {
		var ctx envelope.Context
		ctx.Chain = devASCENDBTC
		if _, err := hex.Decode(ctx.Universe[:], []byte(b.Universe)); err != nil {
			return zero, prev, false
		}
		mixed, err := txcore.ReadBTCMixedTransfer(tx, b.CarrierIndex, ctx, host, devASCENDMaxBody)
		if err != nil {
			return zero, prev, false
		}
		recipient, ok := mixed.SemiETHRecipient()
		lock, err := txcore.EncodeEthereumEOACondition(devASCENDETH, recipient)
		if !ok || err != nil || !bytes.Equal(lock, b.Outputs[0].Lock) {
			return zero, prev, false
		}
	}
	if b.fullETH() {
		ctx := envelope.Context{Chain: devASCENDBTC}
		if _, err := hex.Decode(ctx.Universe[:], []byte(b.Universe)); err != nil {
			return zero, prev, false
		}
		slots := map[byte]uint32{0: devASCENDBTC, 1: devASCENDSN, 2: devASCENDETH}
		mixed, err := txcore.ReadBTCFullMove(tx, b.CarrierIndex, ctx, host, w, slots, devASCENDMaxBody)
		out, full := mixed.FullMoveOutput()
		if err != nil || !full || mixed.TxID().String() != b.XAPTxID || out.Descriptor.SpendChain != devASCENDETH {
			return zero, prev, false
		}
	}
	if len(tx.TxIn) == 1 && tx.TxIn[0] != nil {
		prev = tx.TxIn[0].PreviousOutPoint
	}
	return w, prev, true
}

func matchesDevASCENDPhysicalOutput(tx *btcwire.MsgTx, carrierIndex uint32, out *devASCENDOutput) bool {
	return out.Index != carrierIndex && uint64(out.Index) < uint64(len(tx.TxOut)) &&
		bytes.Equal(out.Lock, tx.TxOut[out.Index].PkScript)
}

// checkDevASCENDOriginal independently binds the pinned source response to
// the actual BTC H, W and carrier in its original raw block. It authenticates
// both block commitments, not canonical ancestry or the XAP proof result.
func checkDevASCENDOriginal(raw []byte, blockHash, parentHash string, txIndex, carrierIndex uint32,
	host btchash.Hash) (*btcwire.MsgTx, btchash.Hash, bool) {

	var zero btchash.Hash
	if len(raw) == 0 || len(raw) > btcwire.MaxBlockPayload {
		return nil, zero, false
	}
	var block btcwire.MsgBlock
	reader := bytes.NewReader(raw)
	if err := block.Deserialize(reader); err != nil || reader.Len() != 0 ||
		block.BlockHash().String() != blockHash || block.Header.PrevBlock.String() != parentHash ||
		txIndex == 0 || uint64(txIndex) >= uint64(len(block.Transactions)) {
		return nil, zero, false
	}
	var canonical bytes.Buffer
	if err := block.Serialize(&canonical); err != nil || !bytes.Equal(canonical.Bytes(), raw) {
		return nil, zero, false
	}
	seen := make(map[btchash.Hash]bool, len(block.Transactions))
	for _, tx := range block.Transactions {
		if tx == nil || len(tx.TxIn) == 0 || len(tx.TxOut) == 0 {
			return nil, zero, false
		}
		for _, in := range tx.TxIn {
			if in == nil {
				return nil, zero, false
			}
		}
		for _, out := range tx.TxOut {
			if out == nil {
				return nil, zero, false
			}
		}
		id := tx.TxHash()
		if seen[id] {
			return nil, zero, false
		}
		seen[id] = true
	}
	wrapped := btcutil.NewBlock(&block)
	if !btcchain.IsCoinBase(wrapped.Transactions()[0]) ||
		btcchain.CalcMerkleRoot(wrapped.Transactions(), false) != block.Header.MerkleRoot ||
		btcchain.ValidateWitnessCommitment(wrapped) != nil {
		return nil, zero, false
	}
	tx := block.Transactions[txIndex]
	h := tx.TxHash()
	if h != host || !tx.HasWitness() || uint64(carrierIndex) >= uint64(len(tx.TxOut)) {
		return nil, zero, false
	}
	script := tx.TxOut[carrierIndex].PkScript
	t := btcscript.MakeScriptTokenizer(0, script)
	if !t.Next() || t.Opcode() != btcscript.OP_RETURN || !t.Next() || !t.Done() ||
		!bytes.HasPrefix(t.Data(), []byte("XAP")) {
		return nil, zero, false
	}
	// Verify the same minimal single data push without imposing relay's
	// OP_RETURN size policy. The source already checked the full envelope.
	n := len(t.Data())
	switch op := t.Opcode(); {
	case n <= 75 && int(op) == n:
	case n > 75 && n <= 255 && op == btcscript.OP_PUSHDATA1:
	case n > 255 && n <= 65535 && op == btcscript.OP_PUSHDATA2:
	case n > 65535 && op == btcscript.OP_PUSHDATA4:
	default:
		return nil, zero, false
	}
	w := tx.WitnessHash()
	if w == zero {
		return nil, zero, false
	}
	return tx, w, true
}
