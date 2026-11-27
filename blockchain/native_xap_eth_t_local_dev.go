//go:build rpctest && (darwin || linux)

package blockchain

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/big"
	"mime"
	"net/http"
	"time"

	chainidentity "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

const (
	devETHNativeTLocalURL    = "http://xap-dev-ascend.invalid/eth-ascend/local-t-spend"
	devETHNativeTLocalTag    = "xap/dev/native-eth-t-local-spend/v1\x00"
	devETHNativeTLocalReqCap = 64 << 10
	devETHNativeTLocalResCap = 16 << 10
)

type devETHNativeTLocalRequest struct {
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
	Full           []byte         `json:"full"`
}

type devETHNativeTLocalOriginal struct {
	HostTxID     string                            `json:"host_txid"`
	Height       uint64                            `json:"height"`
	BlockHash    string                            `json:"block_hash"`
	ParentHash   string                            `json:"parent_hash"`
	TxIndex      uint32                            `json:"tx_index"`
	ReceiptSHA   string                            `json:"receipt_sha256"`
	XAPTxID      string                            `json:"xap_txid"`
	XAPVout      uint32                            `json:"xap_vout"`
	SourceSpends [2]DevBTCNativeMRegistrationSpend `json:"source_spends"`
	Depth        devASCENDPoint                    `json:"depth"`
}

type devETHNativeTLocalRegistration struct {
	TxID                  string `json:"txid"`
	WTxID                 string `json:"wtxid"`
	Vout                  uint32 `json:"vout"`
	BlockHash             string `json:"block_hash"`
	ParentHash            string `json:"parent_hash"`
	Height                uint64 `json:"height"`
	TxIndex               uint32 `json:"tx_index"`
	ConfirmationBlockHash string `json:"confirmation_block_hash"`
}

type devETHNativeTLocalReply struct {
	Version      uint32                         `json:"version"`
	RequestSHA   string                         `json:"request_sha256"`
	Parent       devASCENDPoint                 `json:"parent"`
	Original     devETHNativeTLocalOriginal     `json:"original"`
	Antecedent   devETHNativeTAntecedent        `json:"antecedent"`
	Registration devETHNativeTLocalRegistration `json:"registration"`
	TxID         string                         `json:"txid"`
	WTxID        string                         `json:"wtxid"`
	Deployments  [2]devASCENDDeployment         `json:"deployments"`
	Fee          string                         `json:"fee"`
	Fence        devASCENDFence                 `json:"fence"`
}

// Private, owned preflight material, not durable authority or a commit token.
// A future block caller still needs the stock context/sequence/contract
// checks, a live rebind under the writer and its own atomic spend journal.
type devETHNativeTLocalPrepared struct {
	profile  *devBTCNativeMContext
	parent   *blockNode
	origin   devBTCNativeMReceipt
	tx       *wire.MsgTx
	frame    *wire.NativeXAPFrame
	previous [2]*wire.TxOut
	satsFee  int64
	undo     []byte
}

func (b *BlockChain) readDevETHNativeTLocalParent(ctx context.Context, P, N chainhash.Hash,
	raw []byte) (*devETHNativeTLocalPrepared, error) {

	if ctx == nil || !b.DevETHNativeTRegistrationEnabled() || len(raw) == 0 || len(raw) > devETHNativeTLocalLimit ||
		P == (chainhash.Hash{}) || N == (chainhash.Hash{}) {
		return nil, errDevBTCNativeMUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	profile := b.devBTCNativeM
	full := bytes.Clone(raw)
	tx, frame, err := wire.ParseNativeXAPTransparentFull(full, profile.target, profile.version, devETHNativeTLocalLimit)
	if err != nil {
		return nil, err
	}
	if _, err := devETHNativeTLocalShape(tx); err != nil {
		return nil, err
	}
	R := tx.TxIn[0].PreviousOutPoint.Hash
	if frame.TxID() != N || frame.WitnessID() == (chainhash.Hash{}) ||
		frame.TxID() == frame.WitnessID() || frame.TxID() == R || !bytes.Equal(frame.FullBytes(), full) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}

	b.chainLock.RLock()
	defer b.chainLock.RUnlock()
	parent, err := b.devMToTLiveParentLocked(devETHNativeTLocalHeight-1, P)
	if err != nil {
		return nil, err
	}
	p := &devETHNativeTLocalPrepared{profile: profile, parent: parent, tx: tx, frame: frame}
	err = b.db.View(func(dbTx database.Tx) error {
		if err := checkDevMToTDurableParent(dbTx, parent); err != nil {
			return err
		}
		if old, err := dbReadDevETHNativeTLocalRecord(dbTx); err != nil || old != nil {
			if err != nil {
				return err
			}
			return devBTCNativeMCorruption("native ETH T local spend has a commit at its unspent parent")
		}
		// The control frame names only N. Obtain original H from the
		// actual owned FE at the canonical P36 parent, not caller input.
		if parent.parent == nil || parent.parent.height != devETHNativeStockNativeHeight {
			return errDevBTCNativeMUnavailable
		}
		birth, err := dbFetchOwnedDevBTCNativeMBlock(dbTx, &parent.parent.hash)
		if err != nil {
			return err
		}
		txs := birth.MsgBlock().Transactions
		if len(txs) != 2 || txs[1] == nil || txs[1].TxHash() != R {
			return errDevBTCNativeMUnavailable
		}
		H, ok := sindexer.DevETHXAPAscendHint(txs[1])
		if !ok {
			return errDevBTCNativeMUnavailable
		}
		op, err := b.dbDevETHNativeTLocalOrigin(dbTx, parent, H, R)
		if err != nil {
			return err
		}
		p.origin = op.receipt
		utxos := dbTx.Metadata().Bucket(utxoSetBucketName)
		if utxos == nil {
			return devBTCNativeMCorruption("missing native ETH T local spend parent UTXO bucket")
		}
		var stxos [2]SpentTxOut
		for i, vin := range tx.TxIn {
			id := vin.PreviousOutPoint
			entry, cached := b.utxoCache.cachedEntries.get(id)
			if !cached {
				entry, err = dbFetchUtxoEntry(dbTx, utxos, id)
				if err != nil {
					return err
				}
			}
			// Cached tombstones are authoritative, not a disk fallback.
			if entry == nil || entry.IsSpent() {
				return ruleError(ErrMissingTxOut, "native ETH T local spend input is not unspent at P36")
			}
			stxos[i] = entry.spentOutput()
			if (i == 0) != stxos[i].NativeT || stxos[i].SAssets != nil {
				return ruleError(ErrBadTxInput, "native ETH T local spend input has the wrong custody type")
			}
			assets := entry.TxAssets()
			p.previous[i] = &wire.TxOut{Value: entry.Amount(), PkScript: bytes.Clone(entry.PkScript()),
				Assets: assets.Clone()}
		}
		got, a := serializeStoredNativeT(p.previous[0], stxos[0].Height, stxos[0].IsCoinBase)
		want, c := serializeStoredNativeT(op.output, op.receipt.height, false)
		if a != nil || c != nil || !bytes.Equal(got, want) {
			return devBTCNativeMCorruption("native ETH T local spend live R differs from its archived output")
		}
		if err := b.checkDevETHNativeTLocalFunding(dbTx, parent, tx.TxIn[1].PreviousOutPoint, stxos[1]); err != nil {
			return err
		}
		p.satsFee, err = devMToTSatFee(tx, stxos[1].Amount) // actual sats, separate from XAP Gas
		if err != nil {
			return err
		}
		p.undo, err = encodeDevETHNativeTLocalUndo(stxos[:])
		if err != nil {
			return err
		}
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	return p, nil
}

func (p *devETHNativeTLocalPrepared) sourceRequest(nonce [32]byte, sn *chainhash.Hash) devETHNativeTLocalRequest {
	m := p.profile
	return devETHNativeTLocalRequest{Version: 1, Nonce: hex.EncodeToString(nonce[:]), Instance: m.instance,
		Universe: hex.EncodeToString(m.target.Universe[:]), BTCGenesis: m.btcGenesis,
		SNGenesis: sn.String(), ETHGenesis: m.ethSourceGenesis, HostTxID: p.origin.origin.host.String(),
		Parent: devASCENDPoint{Chain: devASCENDSN, Height: uint64(p.parent.height), BlockHash: p.parent.hash.String()},
		RegistrationID: p.origin.id.String(), Full: p.frame.FullBytes()}
}

func (c *devASCENDClient) readDevETHNativeTLocalReply(ctx context.Context,
	q devETHNativeTLocalRequest) (devETHNativeTLocalReply, error) {

	var zero devETHNativeTLocalReply
	if ctx == nil || c == nil || c.client == nil || c.request.Instance != q.Instance || c.request.Genesis != q.BTCGenesis ||
		c.universe != q.Universe || !devASCENDID(q.Nonce) || len(q.Full) == 0 || len(q.Full) > devETHNativeTLocalLimit {
		return zero, errDevASCENDUnavailable
	}
	raw, err := json.Marshal(q)
	if err != nil || len(raw) > devETHNativeTLocalReqCap {
		return zero, errDevASCENDUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, devETHNativeTLocalURL, bytes.NewReader(raw))
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.client.Do(req) // the existing UID/inode-pinned private Unix client
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	defer res.Body.Close()
	media, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || res.StatusCode != http.StatusOK ||
		len(res.Header.Values("Content-Encoding")) != 0 || res.ContentLength > devETHNativeTLocalResCap {
		return zero, errDevASCENDUnavailable
	}
	out, err := io.ReadAll(io.LimitReader(res.Body, devETHNativeTLocalResCap+1))
	var r devETHNativeTLocalReply
	if err != nil || len(out) == 0 || len(out) > devETHNativeTLocalResCap || json.Unmarshal(out, &r) != nil {
		return zero, errDevASCENDUnavailable
	}
	canon, err := json.Marshal(r)
	digest := sha256.Sum256(append([]byte(devETHNativeTLocalTag), raw...))
	if err != nil || !bytes.Equal(out, canon) || r.Version != q.Version || r.Parent != q.Parent ||
		r.RequestSHA != hex.EncodeToString(digest[:]) || ctx.Err() != nil {
		return zero, errDevASCENDUnavailable
	}
	return r, nil
}

type devETHNativeTLocalTerms struct {
	parent      *blockNode
	universe    [32]byte
	deployments [2]nativeXAPDeploymentRef
}

func (t *devETHNativeTLocalTerms) GetInternalTip() (int, chainhash.Hash, bool) {
	return int(t.parent.height), t.parent.hash, true
}

func (*devETHNativeTLocalTerms) lookupNativeXAPPrevious([32]byte, wire.OutPoint) (*nativeXAPAcceptedPrevious, error) {
	return nil, errDevBTCNativeMUnavailable
}

func (t *devETHNativeTLocalTerms) lookupNativeXAPDeployment(universe [32]byte, name wire.AssetName) (nativeXAPDeploymentRef, error) {
	if universe != t.universe {
		return nativeXAPDeploymentRef{}, errDevBTCNativeMUnavailable
	}
	for _, d := range t.deployments {
		if d.name == name {
			return d, nil
		}
	}
	return nativeXAPDeploymentRef{}, errDevBTCNativeMUnavailable
}

func (p *devETHNativeTLocalPrepared) checkDevETHNativeTLocalTerms(q devETHNativeTLocalRequest, r devETHNativeTLocalReply) error {
	o := p.origin.origin
	if o.eth == nil || len(o.spends) != 2 || r.TxID != p.frame.TxID().String() || r.WTxID != p.frame.WitnessID().String() {
		return errDevASCENDUnavailable
	}
	origin := devETHNativeTLocalOriginal{HostTxID: o.host.String(), Height: uint64(o.height),
		BlockHash: o.block.String(), ParentHash: o.parent.String(), TxIndex: o.slot,
		ReceiptSHA: hex.EncodeToString(o.eth.receiptSHA[:]), XAPTxID: o.point.Hash.String(), XAPVout: o.point.Index,
		Depth: r.Original.Depth}
	for i, v := range o.spends {
		origin.SourceSpends[i] = DevBTCNativeMRegistrationSpend{TxID: v.Hash.String(), Vout: v.Index}
	}
	depth := r.Original.Depth
	reg := devETHNativeTLocalRegistration{TxID: p.origin.id.String(), WTxID: p.origin.id.String(), Vout: 0,
		BlockHash: p.origin.block.String(), ParentHash: p.origin.parent.String(), Height: uint64(p.origin.height),
		TxIndex: p.origin.slot, ConfirmationBlockHash: p.parent.hash.String()}
	if r.Original != origin || r.Antecedent != o.eth.upstream.ancestryJSON() || r.Registration != reg ||
		depth.Chain != devASCENDETH || depth.Height != origin.Height+128 || depth.Height > devASCENDMaxHeight ||
		!devASCENDID(depth.BlockHash) || depth.BlockHash == origin.BlockHash {
		return errDevASCENDUnavailable
	}
	f := r.Fence
	if f.Instance != q.Instance || f.Scope != "live" || !devASCENDID(f.ReplayEpoch) || len(f.Chains) != 3 {
		return errDevASCENDUnavailable
	}
	for i, chain := range [...]uint32{devASCENDBTC, devASCENDSN, devASCENDETH} {
		v := f.Chains[i]
		if v.Chain != chain || !v.Live.valid() || !v.Stable.valid() || !v.Mature.valid() ||
			v.Stable.Height > v.Live.Height || v.Mature.Height > v.Live.Height ||
			v.Stable.Height == v.Live.Height && v.Stable.Hash != v.Live.Hash ||
			v.Mature.Height == v.Live.Height && v.Mature.Hash != v.Live.Hash {
			return errDevASCENDUnavailable
		}
	}
	cover := func(h devASCENDFrontier, n uint64, hash string) bool {
		return h.Height >= int64(n) && (h.Height != int64(n) || h.Hash == hash)
	}
	if !cover(f.Chains[1].Live, q.Parent.Height, q.Parent.BlockHash) ||
		!cover(f.Chains[2].Live, depth.Height, depth.BlockHash) ||
		!cover(f.Chains[2].Mature, origin.Height, origin.BlockHash) {
		return errDevASCENDUnavailable
	}
	terms := &devETHNativeTLocalTerms{parent: p.parent, universe: p.profile.target.Universe}
	assetMap := make(map[wire.AssetName]txscript.NativeXAPRegisteredAsset, len(r.Deployments))
	var gas nativeXAPDeploymentRef
	for i, d := range r.Deployments {
		a := p.previous[0].Assets[i]
		if d.Ticker != a.Name.Ticker || d.Chain != devASCENDBTC || int(d.Precision) != a.Amount.Precision ||
			d.Height == 0 || d.Height > devASCENDMaxHeight || !devASCENDID(d.HostTxID) || !devASCENDID(d.BlockHash) ||
			!cover(f.Chains[0].Mature, d.Height, d.BlockHash) ||
			i == 1 && (d.HostTxID == r.Deployments[0].HostTxID || d.Ticker == r.Deployments[0].Ticker) {
			return errDevASCENDUnavailable
		}
		id, err := chainhash.NewHashFromStr(d.HostTxID)
		if err != nil {
			return errDevASCENDUnavailable
		}
		ref := nativeXAPDeploymentRef{name: a.Name, precision: d.Precision,
			hostChain: [2]byte{0, devASCENDBTC}, hostTxID: *id}
		terms.deployments[i] = ref
		assetMap[a.Name] = txscript.NativeXAPRegisteredAsset{
			Deployment: txscript.NativeXAPDeployment{Chain: ref.hostChain, HostTxID: id.String()}, Precision: ref.precision}
		if d.Ticker == "gas" {
			gas = ref
		}
	}

	first, second := p.tx.TxIn[0].PreviousOutPoint, p.tx.TxIn[1].PreviousOutPoint
	ctx := p.profile.target
	prepared := &nativeXAPPreparedInputs{byID: map[wire.OutPoint]int{first: 0, second: 1},
		ordered: []nativeXAPPreparedInput{
			{id: first, previous: p.previous[0], deployments: terms.deployments[:],
				original: &nativeXAPOriginal{outpoint: first, birth: ctx, spendChain: ctx.ExecChain,
					hostTxID: first.Hash, height: uint32(p.origin.height), blockHash: p.origin.block}},
			{id: second, previous: p.previous[1]},
		}}
	baskets, err := projectNativeXAPTransparentBaskets(p.parent, ctx, p.tx, prepared, terms)
	if err != nil {
		return err
	}
	delta, err := nativeXAPTransparentTransferGasDelta(baskets, gas.id())
	if err != nil {
		return err
	}
	// Same stock RegNet unit rates as the existing one-entry named T lane:
	// one T note plus one unit per registered asset entry. Plain sats are
	// not XAP notes. The private issuer independently quotes its FeePolicy.
	var units uint64
	for _, in := range baskets.inputs {
		if len(in.entries) != 0 {
			units += 1 + uint64(len(in.entries))
		}
	}
	for _, out := range baskets.outputs {
		if len(out) != 0 {
			units += 1 + uint64(len(out))
		}
	}
	got, err := devETHNativeTLocalShape(p.tx)
	quote := new(big.Int).SetUint64(units)
	if err != nil || got != units || quote.String() != r.Fee || delta.Cmp(quote) != 0 {
		return ruleError(ErrBadFees, "native ETH T local spend Gas differs from the signed fee and the actual quote")
	}
	if sats, err := nativeXAPSatDelta(p.tx, prepared); err != nil || sats != p.satsFee {
		return ruleError(ErrBadFees, "native ETH T local spend sats differ from actual parent funding")
	}
	signatures := map[wire.OutPoint]txscript.NativeXAPPrevout{
		first: {Output: p.previous[0], Assets: assetMap}, second: {Output: p.previous[1]},
	}
	return txscript.CheckNativeXAPTransparentKeyPathSignatures(p.frame.FullBytes(), ctx, p.profile.version,
		p.frame.TxID(), p.frame.WitnessID(), signatures, devETHNativeTLocalLimit)
}

// Both named peers obtain a fresh response from the same enrolled private
// issuer. No network or native ownership signature check takes a chain lock.
func (b *BlockChain) prepareDevETHNativeTLocalSpend(work context.Context,
	P, N chainhash.Hash, raw []byte) (*devETHNativeTLocalPrepared, error) {

	if work == nil || !b.DevETHNativeTRegistrationEnabled() {
		return nil, errDevBTCNativeMUnavailable
	}
	source, ok := b.devBTCNativeM.source.(*devETHNativeTLocalSource)
	if !ok || source == nil {
		return nil, errDevBTCNativeMUnavailable
	}
	p, err := b.readDevETHNativeTLocalParent(work, P, N, raw)
	if err != nil {
		return nil, err
	}
	issuer := source.get()
	if issuer == nil {
		return nil, errDevBTCNativeMUnavailable
	}
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil || nonce == ([32]byte{}) {
		return nil, errDevASCENDUnavailable
	}
	q := p.sourceRequest(nonce, b.chainParams.GenesisHash)
	r, err := issuer.readDevETHNativeTLocalReply(work, q)
	if err != nil {
		return nil, err
	}
	check := p.checkDevETHNativeTLocalTerms(q, r)
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()
	if err := work.Err(); err != nil {
		return nil, err
	}
	current, err := b.devMToTLiveParentLocked(p.parent.height, P)
	if err != nil || current != p.parent || b.devBTCNativeM != p.profile {
		return nil, errDevBTCNativeMUnavailable
	}
	if err := b.db.View(func(tx database.Tx) error { return checkDevMToTDurableParent(tx, current) }); err != nil {
		return nil, err
	}
	if check != nil {
		return nil, check
	}
	return p, work.Err()
}

// QuoteDevETHTLocalSats supplies only real parent-bound sats for the stock
// coinbase assembler. The full at-parent source/authorization follows again
// at approval and independently at Core intake.
func (b *BlockChain) QuoteDevETHTLocalSats(ctx context.Context, P, N chainhash.Hash, raw []byte) (int64, error) {
	p, err := b.readDevETHNativeTLocalParent(ctx, P, N, raw)
	if err != nil {
		return 0, err
	}
	return p.satsFee, nil
}

func (b *BlockChain) ApproveDevETHTLocalBlock(ctx context.Context, P, N chainhash.Hash, raw []byte,
	bootstrap string, sign func([]byte) ([]byte, error)) (*btcutil.Block, error) {

	if sign == nil || bootstrap != chainidentity.GetBootstrapPubKey() || len(raw) == 0 || len(raw) > wire.MaxBlockPayload {
		return nil, errDevBTCNativeMUnavailable
	}
	var h wire.BlockHeader
	if err := h.Deserialize(bytes.NewReader(raw)); err != nil {
		return nil, err
	}
	return b.applyDevETHNativeTLocalBlock(ctx, P, N, h.BlockHash(), raw, bootstrap, sign)
}

func (b *BlockChain) AcceptDevETHTLocalBlock(ctx context.Context, P, N, B chainhash.Hash, raw []byte) (*btcutil.Block, error) {
	return b.applyDevETHNativeTLocalBlock(ctx, P, N, B, raw, "", nil)
}

func (b *BlockChain) CheckDevETHTLocalCommit(ctx context.Context, P, N, B chainhash.Hash, raw []byte) error {
	stored, err := b.readDevETHNativeTLocalBlock(ctx, P, N, B, raw, false)
	if err == nil && stored == nil {
		return errDevBTCNativeMUnavailable
	}
	return err
}

func (b *BlockChain) applyDevETHNativeTLocalBlock(ctx context.Context, P, N, B chainhash.Hash, raw []byte,
	bootstrap string, sign func([]byte) ([]byte, error)) (*btcutil.Block, error) {

	if ctx == nil || !b.DevETHNativeTRegistrationEnabled() || len(raw) == 0 || len(raw) > wire.MaxBlockPayload ||
		P == (chainhash.Hash{}) || N == (chainhash.Hash{}) || B == (chainhash.Hash{}) {
		return nil, errDevBTCNativeMUnavailable
	}
	work, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	owned, proposal := bytes.Clone(raw), sign != nil
	if stored, err := b.readDevETHNativeTLocalBlock(work, P, N, B, owned, proposal); err != nil || stored != nil {
		return stored, err
	}
	block, err := btcutil.NewBlockFromBytes(owned)
	if err != nil {
		return nil, err
	}
	block.SetHeight(devETHNativeTLocalHeight)
	member, err := devETHNativeTLocalMember(block)
	if err != nil || *block.Hash() != B || block.MsgBlock().Header.PrevBlock != P || *member.Hash() != N ||
		block.MsgBlock().SerializeSizeStripped() > MaxBlockBaseSize {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	coinbase := block.Transactions()[0]
	if err := CheckTransactionSanity(coinbase); err != nil {
		return nil, err
	}
	if err := CheckBlockHeaderSanity(&block.MsgBlock().Header, b.chainParams.PowLimit, b.timeSource, BFNone); err != nil {
		return nil, err
	}
	items := 2
	if proposal {
		items = 1
	}
	if len(coinbase.MsgTx().TxIn[0].Witness) != items || *coinbase.Hash() == N {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	locs, err := block.TxLoc()
	if err != nil || len(locs) != 2 {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	loc := locs[1]
	if loc.TxStart < 0 || loc.TxStart > len(owned) || loc.TxLen <= 0 || loc.TxLen > devETHNativeTLocalLimit ||
		loc.TxLen > len(owned)-loc.TxStart {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	var canonical bytes.Buffer
	if err := block.MsgBlock().Serialize(&canonical); err != nil || !bytes.Equal(canonical.Bytes(), owned) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	best, err := b.repinDevMToTBlock(work, block, owned, devETHNativeTLocalHeight-1, P, B, nil, proposal)
	if err != nil {
		return nil, err
	}
	ff := owned[loc.TxStart : loc.TxStart+loc.TxLen]
	p, checked := b.prepareDevETHNativeTLocalSpend(work, P, N, ff)
	if _, err := b.repinDevMToTBlock(work, block, owned, devETHNativeTLocalHeight-1, P, B, best, proposal); err != nil {
		return nil, err
	}
	if checked != nil {
		return nil, checked
	}
	if p.frame.WitnessID() != *member.WitnessHash() || !bytes.Equal(p.frame.FullBytes(), ff) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	return b.commitDevETHNativeTLocalBlock(work, best, block, member, p, bootstrap, sign)
}

func (b *BlockChain) commitDevETHNativeTLocalBlock(ctx context.Context, best *BestState,
	block *btcutil.Block, member *btcutil.Tx, p *devETHNativeTLocalPrepared,
	bootstrap string, sign func([]byte) ([]byte, error)) (*btcutil.Block, error) {

	b.chainLock.Lock()
	defer b.chainLock.Unlock()
	parent, err := b.devMToTLiveParentLocked(p.parent.height, p.parent.hash)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if parent != p.parent || b.BestSnapshot() != best || b.devBTCNativeM != p.profile ||
		b.assetIndexerMgr == nil || b.assetIndexReadiness != b.assetIndexerMgr ||
		!b.assetIndexerMgr.InternalTipReady(int(parent.height), &parent.hash) {
		return nil, nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
	}
	seq := b.assetIndexerMgr.GetSeqMgr()
	if seq == nil {
		return nil, errDevBTCNativeMUnavailable
	}
	producer, approver, _, err := seq.POSMiningInfo(block.MsgBlock().Transactions[0], int(block.Height()))
	if err != nil || approver != chainidentity.GetBootstrapPubKey() || producer != approver ||
		sign != nil && approver != bootstrap {
		return nil, errDevBTCNativeMUnavailable
	}
	B := *block.Hash()
	node := b.index.LookupNode(&B)
	if node == nil {
		node = newBlockNode(&block.MsgBlock().Header, parent)
	} else if sign != nil || node.parent != parent || node.height != block.Height() || b.index.NodeStatus(node).KnownInvalid() {
		return nil, errDevBTCNativeMUnavailable
	}
	view, stxos, err := b.checkDevETHNativeTLocalScratch(node, block, member, p)
	defer b.releaseContractPostState(&B)
	if err != nil {
		return nil, err
	}
	if sign != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		original := block.MsgBlock()
		approved := original.Copy()
		sig, err := sign(sindexer.POSApprovalMessage(b.chainParams.Net, block.Height(), B))
		if err != nil {
			return nil, err
		}
		in := approved.Transactions[0].TxIn[0]
		in.Witness = append(in.Witness, bytes.Clone(sig))
		if err := b.CheckDevXAPStoredProposal(approved, original); err != nil {
			return nil, err
		}
		block = btcutil.NewBlock(approved)
		block.SetHeight(devETHNativeTLocalHeight)
	}
	if err := b.checkBlockContextFor(block, parent, BFNone, false); err != nil {
		return nil, err
	}
	if err := b.checkDevETHNativeTLocalApproval(block, node.height); err != nil {
		return nil, err
	}
	raw, err := block.Bytes()
	if err != nil {
		return nil, err
	}
	commit := &devETHNativeTLocalCommit{view: view, undo: p.undo, record: devETHNativeTLocalRecord{
		scope: p.profile.scope, block: B, parent: parent.hash, host: p.origin.origin.host, registration: p.origin.id,
		spend: p.frame.TxID(), witness: p.frame.WitnessID(), rawHash: chainhash.HashH(raw), undoHash: chainhash.HashH(p.undo),
	}}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.BestSnapshot() != best || b.assetIndexerMgr.GetSeqMgr() != seq ||
		!b.assetIndexerMgr.InternalTipReady(int(parent.height), &parent.hash) {
		return nil, nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
	}
	if err := b.connectBlockWithTypedSpends(node, block, stxos, nil, nil, nil, nil, commit); err != nil {
		return nil, err
	}
	if err := b.finishBlockAcceptance(block); err != nil {
		return nil, err
	}
	if !b.bestChain.Contains(node) {
		return nil, errDevBTCNativeMUnavailable
	}
	return block, nil
}

// The chain writer owns this last rebind. No source calls or generic native
// exception may run here. Both actual prevouts must still match the journal
// bytes that were checked outside the writer.
func (b *BlockChain) checkDevETHNativeTLocalScratch(node *blockNode, block *btcutil.Block,
	member *btcutil.Tx, p *devETHNativeTLocalPrepared) (*UtxoViewpoint, []SpentTxOut, error) {

	view := NewUtxoViewpoint()
	view.SetBestHash(&node.parent.hash)
	err := b.db.View(func(dbTx database.Tx) error {
		if err := checkDevMToTDurableParent(dbTx, node.parent); err != nil {
			return err
		}
		if r, err := dbReadDevETHNativeTLocalRecord(dbTx); err != nil || r != nil {
			if err != nil {
				return err
			}
			return devBTCNativeMCorruption("native ETH T local spend marker already exists at its parent")
		}
		op, err := b.dbDevETHNativeTLocalOrigin(dbTx, node.parent, p.origin.origin.host, p.origin.id)
		if err != nil {
			return err
		}
		if op.receipt.block != p.origin.block || op.receipt.parent != p.origin.parent {
			return errDevBTCNativeMUnavailable
		}
		utxos := dbTx.Metadata().Bucket(utxoSetBucketName)
		if utxos == nil {
			return devBTCNativeMCorruption("missing native ETH T local spend current UTXOs")
		}
		read := func(id wire.OutPoint) (*UtxoEntry, error) {
			if row, cached := b.utxoCache.cachedEntries.get(id); cached {
				return row, nil
			}
			return dbFetchUtxoEntry(dbTx, utxos, id)
		}
		var inputs [2]SpentTxOut
		for i, vin := range member.MsgTx().TxIn {
			id := vin.PreviousOutPoint
			row, err := read(id)
			if err != nil {
				return err
			}
			if row == nil || row.IsSpent() || row.IsNativeXAPTransparent() != (i == 0) || row.sAssets != nil {
				return ruleError(ErrMissingTxOut, "native ETH T local spend current predecessor has changed")
			}
			inputs[i] = row.spentOutput()
			own := row.Clone()
			own.pkScript = bytes.Clone(own.pkScript)
			own.txAssets = own.txAssets.Clone()
			view.entries[id] = own
		}
		undo, err := encodeDevETHNativeTLocalUndo(inputs[:])
		if err != nil || !bytes.Equal(undo, p.undo) {
			return devBTCNativeMCorruption("native ETH T local spend exact input rows changed after preflight")
		}
		for _, tx := range block.Transactions() {
			for i, out := range tx.MsgTx().TxOut {
				if txscript.IsUnspendable(out.PkScript) {
					continue
				}
				row, err := read(wire.OutPoint{Hash: *tx.Hash(), Index: uint32(i)})
				if err != nil {
					return err
				}
				if row != nil && !row.IsSpent() {
					return ruleError(ErrOverwriteTx, "native ETH T local spend would overwrite an unspent output")
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	if err := b.checkDevETHNativeTLocalCoinbase(block, p.satsFee); err != nil {
		return nil, nil, err
	}
	if (CountSigOps(block.Transactions()[0])+CountSigOps(member))*WitnessScaleFactor > MaxBlockSigOpsCost {
		return nil, nil, ruleError(ErrTooManySigOps, "native ETH T local spend exceeds the sigop limit")
	}
	lock, err := b.calcSequenceLock(node, member, view, false)
	if err != nil {
		return nil, nil, err
	}
	if !SequenceLockActive(lock, node.height, CalcPastMedianTime(node.parent)) {
		return nil, nil, ruleError(ErrUnfinalizedTx, "native ETH T local spend sequence is not final")
	}
	if b.chainParams.ContractsActive(node.height) {
		if err := b.validateContractBlockFor(block, view, false); err != nil {
			return nil, nil, err
		}
	}
	stxos, err := view.connectDevETHNativeTLocal(block, member)
	return view, stxos, err
}

func (b *BlockChain) readDevETHNativeTLocalBlock(ctx context.Context, P, N, B chainhash.Hash,
	raw []byte, proposal bool) (*btcutil.Block, error) {

	if ctx == nil || !b.DevETHNativeTRegistrationEnabled() || len(raw) == 0 || len(raw) > wire.MaxBlockPayload ||
		P == (chainhash.Hash{}) || N == (chainhash.Hash{}) || B == (chainhash.Hash{}) {
		return nil, errDevBTCNativeMUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()
	if b.posDurabilityErr != nil {
		return nil, b.posDurabilityErr
	}
	node := b.index.LookupNode(&B)
	if node == nil || !b.bestChain.Contains(node) {
		return nil, nil
	}
	if node.height != devETHNativeTLocalHeight || node.parent == nil || node.parent.hash != P {
		return nil, errDevBTCNativeMUnavailable
	}
	var block *btcutil.Block
	if err := b.db.View(func(dbTx database.Tx) error {
		tip := b.bestChain.Tip()
		if err := checkDevMToTDurableParent(dbTx, tip); err != nil {
			return err
		}
		var err error
		block, err = dbFetchOwnedDevBTCNativeMBlock(dbTx, &B)
		if err != nil {
			return err
		}
		block.SetHeight(node.height)
		if _, err := b.dbCheckDevETHNativeTLocalCommit(dbTx, node, block); err != nil {
			return err
		}
		if block.MsgBlock().Transactions[1].TxHash() != N {
			return errDevBTCNativeMUnavailable
		}
		return dbCheckDevETHNativeTLocalOutputs(dbTx, block, node == tip)
	}); err != nil {
		return nil, err
	}
	if proposal {
		draft, err := btcutil.NewBlockFromBytes(raw)
		if err != nil {
			return nil, err
		}
		var canonical bytes.Buffer
		if err := draft.MsgBlock().Serialize(&canonical); err != nil || !bytes.Equal(raw, canonical.Bytes()) {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
		if err := b.CheckDevXAPStoredProposal(block.MsgBlock(), draft.MsgBlock()); err != nil {
			return nil, err
		}
	} else if got, err := block.Bytes(); err != nil || !bytes.Equal(raw, got) {
		return nil, errDevBTCNativeMUnavailable
	}
	return block, ctx.Err()
}
