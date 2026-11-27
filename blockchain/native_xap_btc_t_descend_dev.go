//go:build rpctest && (darwin || linux)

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

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	scommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

const (
	devTD3SourceURL = "http://xap-dev-ascend.invalid/btc-ascend/native-t-btc-d3"
	devTD3SourceTag = "xap/dev/btc-native-t-d3/v1\x00"
)

// The bounded T route uses the same exact request framing as the older M
// route, under a distinct request domain. It authenticates only the known
// mature R, its Bitcoin source and the terms for this particular FF.
type devTD3SourceReply struct {
	devMToTProofReply
	Gas         devASCENDDeployment   `json:"gas"`
	Fee         string                `json:"fee"`
	Deployments []devASCENDDeployment `json:"deployments,omitempty"`
}

func (r *devTD3SourceReply) requestDigest() string { return r.RequestSHA }

type devTD3GasTerms struct {
	parentHeight int
	parentHash   chainhash.Hash
	ctx          wire.NativeXAPContext
	deployments  []nativeXAPDeploymentRef // exact order of the owned R:0 basket
	fee          *big.Int
}

func (t *devTD3GasTerms) GetInternalTip() (int, chainhash.Hash, bool) {
	return t.parentHeight, t.parentHash, true
}

func (t *devTD3GasTerms) lookupNativeXAPPrevious([32]byte, wire.OutPoint) (*nativeXAPAcceptedPrevious, error) {
	return nil, errDevBTCNativeMUnavailable // local R must come from the node
}

func (t *devTD3GasTerms) lookupNativeXAPDeployment(universe [32]byte, name wire.AssetName) (nativeXAPDeploymentRef, error) {
	if universe == t.ctx.Universe {
		for _, d := range t.deployments {
			if d.name == name {
				return d, nil
			}
		}
	}
	return nativeXAPDeploymentRef{}, errDevBTCNativeMUnavailable
}

func (b *BlockChain) readDevTD3Terms(ctx context.Context, p *devNativeTBTCDescendParent, ff []byte,
	route devTD3Route) (*devTD3GasTerms, error) {
	m := b.devBTCNativeM
	if m.tD3Route() != route {
		return nil, errDevBTCNativeMUnavailable
	}
	source, ok := m.source.(*devNativeTBridgeSource)
	if !ok || source == nil {
		return nil, errDevBTCNativeMUnavailable
	}
	client := source.get()
	if client == nil || client.request.Instance != m.instance || client.request.Genesis != m.btcGenesis ||
		client.universe != hex.EncodeToString(m.target.Universe[:]) {
		return nil, errDevBTCNativeMUnavailable
	}
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil || nonce == ([32]byte{}) {
		return nil, errDevBTCNativeMUnavailable
	}
	q := devMToTProofRequest{Version: devMToTProofVersion, Nonce: hex.EncodeToString(nonce[:]),
		Instance: m.instance, Universe: client.universe, BTCGenesis: m.btcGenesis, SNGenesis: b.chainParams.GenesisHash.String(),
		HostTxID: p.originHost.String(), Parent: devMToTProofPoint{Height: uint64(p.parentHeight), Hash: p.parentHash.String()},
		RegistrationID: p.registration.Hash.String(), Full: ff}
	request := any(q)
	targetURL, digestTag := devTD3SourceURL, devTD3SourceTag
	switch route {
	case devTD3BTCRoute:
	case devTD3ETHRoute:
		if !devASCENDID(m.ethGenesis) {
			return nil, errDevBTCNativeMUnavailable
		}
		request = devTETHD3Request(q, m.ethGenesis)
		targetURL, digestTag = devTETHD3SourceURL, devTETHD3SourceTag
	default:
		return nil, errDevBTCNativeMUnavailable
	}
	var r devTD3SourceReply
	if err := client.readDevTD3Transcript(ctx, targetURL, digestTag, request, &r); err != nil {
		return nil, err
	}
	old := &DevBTCNativeMRegistrationRecord{OriginHostTxID: p.originHost.String(), OriginWTxID: p.originWitness.String(),
		OriginHeight: p.originHeight, OriginBlockHash: p.originBlock.String(), OriginParentHash: p.originParent.String(),
		OriginTxIndex: p.originSlot, OriginCarrierIndex: p.originCarrier, XAPTxID: p.original.Hash.String(), XAPVout: p.original.Index,
		SourceSpends:     []DevBTCNativeMRegistrationSpend{{TxID: p.bonded.Hash.String(), Vout: p.bonded.Index}},
		RegistrationTxID: q.RegistrationID, RegistrationHeight: p.birthHeight,
		RegistrationBlockHash: p.birthHash.String(), RegistrationParentHash: p.birthParent.String(),
		RegistrationTxIndex: p.birthSlot, ConfirmationBlockHash: p.birthChild.String()}
	if !r.matches(q, old, p.full.TxID(), p.full.WitnessID()) || r.Origin.Admission != r.Origin.Current ||
		p.birthHeight+1 != p.parentHeight || p.birthChild != p.parentHash ||
		route == devTD3ETHRoute && !devTETHD3Fence(r.Fence) {
		return nil, errDevBTCNativeMUnavailable
	}
	if !devTD3BTCMature(r.Fence, r.Origin) {
		return nil, errDevBTCNativeMUnavailable
	}
	return projectDevTD3Terms(m.target, p, &r, route)
}

type devTD3Transcript interface {
	requestDigest() string
}

func (c *devASCENDClient) readDevTD3Transcript(ctx context.Context, url, tag string, request any, reply devTD3Transcript) error {
	body, err := json.Marshal(request)
	if err != nil || len(body) > devMToTRequestLimit {
		return errDevBTCNativeMUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return errDevBTCNativeMUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.client.Do(req) // original private inode-pinned ASCEND client
	if err != nil {
		return errDevBTCNativeMUnavailable
	}
	defer res.Body.Close()
	media, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || res.StatusCode != http.StatusOK ||
		len(res.Header.Values("Content-Encoding")) != 0 || res.ContentLength > devMToTReplyLimit {
		return errDevBTCNativeMUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, devMToTReplyLimit+1))
	if err != nil || len(raw) == 0 || len(raw) > devMToTReplyLimit || json.Unmarshal(raw, reply) != nil {
		return errDevBTCNativeMUnavailable
	}
	canonical, err := json.Marshal(reply)
	digest := sha256.Sum256(append([]byte(tag), body...))
	if err != nil || !bytes.Equal(raw, canonical) || reply.requestDigest() != hex.EncodeToString(digest[:]) || ctx.Err() != nil {
		return errDevBTCNativeMUnavailable
	}
	return nil
}

func devTD3BTCMature(fence devASCENDFence, origin devMToTOrigin) bool {
	var mature bool
	for _, c := range fence.Chains {
		if c.Chain == devASCENDBTC {
			mature = c.Live.Height >= int64(origin.Depth.Height) && c.Mature.Height >= int64(origin.Current.Height) &&
				(c.Live.Height != int64(origin.Depth.Height) || c.Live.Hash == origin.Depth.Hash) &&
				(c.Mature.Height != int64(origin.Current.Height) || c.Mature.Hash == origin.Current.Hash)
		}
	}
	return mature
}

// The caller already authenticated the exact request, Full, origin and
// retained parent through the scoped source. Only the pinned deployment
// vector can interpret this owned R:0; no fact comes from the export.
func projectDevTD3Terms(ctx wire.NativeXAPContext, p *devNativeTBTCDescendParent, r *devTD3SourceReply,
	route devTD3Route) (*devTD3GasTerms, error) {

	if p == nil || p.tx == nil || r == nil {
		return nil, errDevBTCNativeMUnavailable
	}
	terms, err := projectDevTD3HeldTerms(ctx, p, r.Origin.Current, r.Gas, r.Deployments, r.Fee, route)
	if err != nil {
		return nil, err
	}
	_, data, _ := p.tx.NativeXAPFields()
	if !bytes.Equal(data, append(binary.AppendUvarint(nil, terms.fee.Uint64()), 0, 0)) {
		return nil, errDevBTCNativeMUnavailable
	}
	return terms, nil
}

func projectDevTD3HeldTerms(ctx wire.NativeXAPContext, p *devNativeTBTCDescendParent, origin devMToTOccurrence,
	gas devASCENDDeployment, deployments []devASCENDDeployment, feeText string, route devTD3Route) (*devTD3GasTerms, error) {
	if p == nil || p.previous == nil || route != devTD3BTCRoute && route != devTD3ETHRoute {
		return nil, errDevBTCNativeMUnavailable
	}
	legacy := devTD3GasOnlyBasket(p.previous.Assets)
	ordinaryCount := 0
	for _, a := range p.previous.Assets {
		if a.Name.Ticker != "gas" {
			ordinaryCount++
		}
	}
	if len(p.previous.Assets) == 0 || (!legacy && route != devTD3BTCRoute) ||
		gas.Ticker != "gas" || len(deployments) != ordinaryCount {
		return nil, errDevBTCNativeMUnavailable
	}
	fee, feeOK := new(big.Int).SetString(feeText, 10)
	// A native DeAnchor is free after complete verification. The source
	// cannot set a nonzero fee, even if the wire amount fits uint64.
	if !feeOK || fee.Sign() != 0 || feeText != "0" {
		return nil, errDevBTCNativeMUnavailable
	}
	byTicker := map[string]devASCENDDeployment{"gas": gas}
	last := ""
	for _, d := range deployments {
		if d.Ticker == "gas" || d.Ticker <= last {
			return nil, errDevBTCNativeMUnavailable
		}
		byTicker[d.Ticker], last = d, d.Ticker
	}
	terms := &devTD3GasTerms{parentHeight: int(p.parentHeight), parentHash: p.parentHash, ctx: ctx, fee: fee,
		deployments: make([]nativeXAPDeploymentRef, 0, len(p.previous.Assets))}
	seen := make(map[chainhash.Hash]bool, len(byTicker))
	for _, a := range p.previous.Assets {
		d, ok := byTicker[a.Name.Ticker]
		if !ok || d.Chain != devASCENDBTC || !devASCENDID(d.HostTxID) || !devASCENDID(d.BlockHash) ||
			d.Height > origin.Height || d.Height == origin.Height && d.BlockHash != origin.Hash ||
			d.Precision > 38 || a.Amount.Precision != int(d.Precision) {
			return nil, errDevBTCNativeMUnavailable
		}
		deploy, err := chainhash.NewHashFromStr(d.HostTxID)
		if err != nil || seen[*deploy] {
			return nil, errDevBTCNativeMUnavailable
		}
		ref := nativeXAPDeploymentRef{name: a.Name, precision: d.Precision, hostChain: [2]byte{0, devASCENDBTC}, hostTxID: *deploy}
		seen[*deploy] = true
		terms.deployments = append(terms.deployments, ref)
	}
	return terms, nil
}

func (b *BlockChain) ApproveDevTD3Block(ctx context.Context, P, R chainhash.Hash, raw []byte, bootstrap string,
	sign func([]byte) ([]byte, error)) (*btcutil.Block, error) {
	return b.approveDevTD3Block(ctx, P, R, raw, bootstrap, sign, devTD3BTCRoute)
}

func (b *BlockChain) approveDevTD3Block(ctx context.Context, P, R chainhash.Hash, raw []byte, bootstrap string,
	sign func([]byte) ([]byte, error), route devTD3Route) (*btcutil.Block, error) {
	if sign == nil || bootstrap == "" || len(raw) > wire.MaxBlockPayload {
		return nil, errDevBTCNativeMUnavailable
	}
	var hdr wire.BlockHeader
	if err := hdr.Deserialize(bytes.NewReader(raw)); err != nil {
		return nil, err
	}
	return b.applyDevTD3Block(ctx, P, R, hdr.BlockHash(), raw, bootstrap, sign, route)
}

func (b *BlockChain) AcceptDevTD3Block(ctx context.Context, P, R, B chainhash.Hash, raw []byte) (*btcutil.Block, error) {
	return b.applyDevTD3Block(ctx, P, R, B, raw, "", nil, devTD3BTCRoute)
}

func (b *BlockChain) CheckDevTD3Commit(ctx context.Context, P, R, B chainhash.Hash, raw []byte) error {
	return b.checkDevTD3Commit(ctx, P, R, B, raw, devTD3BTCRoute)
}

func (b *BlockChain) checkDevTD3Commit(ctx context.Context, P, R, B chainhash.Hash, raw []byte, route devTD3Route) error {
	stored, err := b.readDevTD3Block(ctx, P, R, B, raw, false, route)
	if err == nil && stored == nil {
		return errDevBTCNativeMUnavailable
	}
	return err
}

func (b *BlockChain) applyDevTD3Block(ctx context.Context, P, R, B chainhash.Hash, raw []byte, bootstrap string,
	sign func([]byte) ([]byte, error), route devTD3Route) (*btcutil.Block, error) {
	if b == nil || !b.DevBTCNativeTRegistrationEnabled() || ctx == nil || len(raw) == 0 || len(raw) > wire.MaxBlockPayload ||
		P == (chainhash.Hash{}) || R == (chainhash.Hash{}) || B == (chainhash.Hash{}) || b.devBTCNativeM.tD3Route() != route {
		return nil, errDevBTCNativeMUnavailable
	}
	proposal := sign != nil
	owned := bytes.Clone(raw)
	work, cancel := context.WithTimeout(ctx, devXAPCombinedPreparationTimeout)
	defer cancel()
	if err := work.Err(); err != nil {
		return nil, err
	}
	if stored, err := b.readDevTD3Block(work, P, R, B, owned, proposal, route); err != nil || stored != nil {
		return stored, err
	}
	block, err := btcutil.NewBlockFromBytes(owned)
	if err != nil {
		return nil, err
	}
	block.SetHeight(devTD3Height)
	member, err := devTD3Member(block)
	if err != nil || *block.Hash() != B || block.MsgBlock().Header.PrevBlock != P ||
		member.MsgTx().TxIn[0].PreviousOutPoint != (wire.OutPoint{Hash: R}) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	if actual, err := devTD3RouteOf(member.MsgTx()); err != nil || actual != route {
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
	if len(coinbase.MsgTx().TxIn[0].Witness) != items || block.MsgBlock().SerializeSizeStripped() > MaxBlockBaseSize ||
		*member.Hash() == *coinbase.Hash() {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	locs, err := block.TxLoc()
	if err != nil || len(locs) != 2 {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	loc := locs[1]
	if loc.TxStart < 0 || loc.TxStart > len(owned) || loc.TxLen <= 0 || loc.TxLen > devMToTFullLimit || loc.TxLen > len(owned)-loc.TxStart {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	var canonical bytes.Buffer
	if err := block.MsgBlock().Serialize(&canonical); err != nil || !bytes.Equal(canonical.Bytes(), owned) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	ff := owned[loc.TxStart : loc.TxStart+loc.TxLen]
	best, err := b.repinDevMToTBlock(work, block, owned, devTD3Height-1, P, B, nil, proposal)
	if err != nil {
		return nil, err
	}
	p, err := b.readDevNativeTBTCDescendParent(work, devTD3Height-1, P, ff)
	if err != nil {
		return nil, err
	}
	if p.registration.Hash != R || p.birthHeight != devTD3Height-2 || p.birthSlot != 1 || p.birthChild != P ||
		p.full.TxID() != *member.Hash() || p.full.WitnessID() != *member.WitnessHash() || !bytes.Equal(p.full.FullBytes(), ff) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	// The ordinary basket has source/verification terms only. Do not
	// admit it until both live and cold effective processing are enabled.
	if route == devTD3BTCRoute && !devTD3GasOnlyBasket(p.previous.Assets) {
		return nil, errDevBTCNativeMUnavailable
	}
	// No chain/DB/AIDX/miner lock covers either this protected source read
	// or the actual independently checked native P2TR witness.
	terms, heldErr := b.readDevTD3Terms(work, p, ff, route)
	if heldErr == nil {
		assets := make(map[wire.AssetName]txscript.NativeXAPRegisteredAsset, len(terms.deployments))
		for _, d := range terms.deployments {
			assets[d.name] = txscript.NativeXAPRegisteredAsset{
				Deployment: txscript.NativeXAPDeployment{Chain: d.hostChain, HostTxID: d.hostTxID.String()}, Precision: d.precision,
			}
		}
		prev := map[wire.OutPoint]txscript.NativeXAPPrevout{p.registration: {Output: p.previous, Assets: assets}}
		heldErr = txscript.CheckNativeXAPTransparentKeyPathSignatures(ff, terms.ctx, b.devBTCNativeM.version,
			p.full.TxID(), p.full.WitnessID(), prev, devMToTFullLimit)
	}
	if _, err := b.repinDevMToTBlock(work, block, owned, devTD3Height-1, P, B, best, proposal); err != nil {
		return nil, err
	}
	if heldErr != nil {
		return nil, heldErr
	}
	return b.commitDevTD3Block(work, block, member, best, p, terms, bootstrap, sign, route)
}

func (b *BlockChain) commitDevTD3Block(ctx context.Context, block *btcutil.Block, member *btcutil.Tx,
	best *BestState, p *devNativeTBTCDescendParent, terms *devTD3GasTerms, bootstrap string,
	sign func([]byte) ([]byte, error), route devTD3Route) (*btcutil.Block, error) {
	b.chainLock.Lock()
	defer b.chainLock.Unlock()
	parent, err := b.devMToTLiveParentLocked(p.parentHeight, p.parentHash)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.BestSnapshot() != best || b.assetIndexerMgr == nil || b.assetIndexReadiness != b.assetIndexerMgr ||
		!b.assetIndexerMgr.InternalTipReady(int(parent.height), &parent.hash) {
		return nil, nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
	}
	seq := b.assetIndexerMgr.GetSeqMgr()
	if seq == nil {
		return nil, errDevBTCNativeMUnavailable
	}
	producer, approver, _, err := seq.POSMiningInfo(block.MsgBlock().Transactions[0], int(block.Height()))
	if err != nil || producer != approver || sign != nil && approver != bootstrap {
		return nil, errDevBTCNativeMUnavailable
	}
	B := *block.Hash()
	node := b.index.LookupNode(&B)
	if node == nil {
		node = newBlockNode(&block.MsgBlock().Header, parent)
	} else if node.parent != parent || node.height != block.Height() || b.index.NodeStatus(node).KnownInvalid() || sign != nil {
		return nil, errDevBTCNativeMUnavailable
	}
	view, stxos, err := b.checkDevTD3Scratch(node, block, member, p, terms, route)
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
		sig, err := sign(scommon.POSApprovalMessage(b.chainParams.Net, block.Height(), B))
		if err != nil {
			return nil, err
		}
		in := approved.Transactions[0].TxIn[0]
		in.Witness = append(in.Witness, bytes.Clone(sig))
		if err := b.CheckDevXAPStoredProposal(approved, original); err != nil {
			return nil, err
		}
		block = btcutil.NewBlock(approved)
		block.SetHeight(devTD3Height)
	}
	if err := b.checkBlockContextFor(block, parent, BFNone, false); err != nil {
		return nil, err
	}
	raw, err := block.Bytes()
	if err != nil {
		return nil, err
	}
	undo, err := encodeDevTD3Undo(stxos[0])
	if err != nil {
		return nil, err
	}
	commit := &devTD3Commit{view: view, undo: undo, route: route, record: devTD3Record{scope: b.devBTCNativeM.scope,
		block: B, parent: parent.hash, host: p.originHost, registration: p.registration.Hash,
		spend: p.full.TxID(), witness: p.full.WitnessID(), rawHash: chainhash.HashH(raw), undoHash: chainhash.HashH(undo)}}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.BestSnapshot() != best || b.assetIndexerMgr.GetSeqMgr() != seq ||
		!b.assetIndexerMgr.InternalTipReady(int(parent.height), &parent.hash) {
		return nil, nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
	}
	if err := b.connectBlockWithDevSpends(node, block, stxos, nil, nil, nil, commit); err != nil {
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

func (b *BlockChain) checkDevTD3Scratch(node *blockNode, block *btcutil.Block, member *btcutil.Tx,
	p *devNativeTBTCDescendParent, terms *devTD3GasTerms, route devTD3Route) (*UtxoViewpoint, []SpentTxOut, error) {
	view := NewUtxoViewpoint()
	view.SetBestHash(&node.parent.hash)
	if err := b.db.View(func(dbTx database.Tx) error {
		if err := checkDevMToTDurableParent(dbTx, node.parent); err != nil {
			return err
		}
		if dbHasDevTD3Record(dbTx) {
			return devBTCNativeMCorruption("native T D3 commit is already present at its parent")
		}
		origin, err := b.dbDevTD3Origin(dbTx, node.parent, p.originHost, p.registration.Hash)
		if err != nil {
			return err
		}
		o, r := origin.receipt.origin, origin.receipt
		if r.block != p.birthHash || r.parent != p.birthParent || r.height != p.birthHeight || r.slot != p.birthSlot ||
			o.host != p.originHost || o.witness != p.originWitness || o.block != p.originBlock || o.parent != p.originParent ||
			o.height != p.originHeight || o.slot != p.originSlot || o.carrier != p.originCarrier || o.point != p.original || o.spends[0] != p.bonded {
			return errDevBTCNativeMUnavailable
		}
		utxos := dbTx.Metadata().Bucket(utxoSetBucketName)
		if utxos == nil {
			return devBTCNativeMCorruption("missing native T D3 parent UTXO bucket")
		}
		read := func(id wire.OutPoint) (*UtxoEntry, error) {
			if row, found := b.utxoCache.cachedEntries.get(id); found {
				return row, nil
			}
			return dbFetchUtxoEntry(dbTx, utxos, id)
		}
		row, err := read(p.registration)
		if err != nil {
			return err
		}
		if row == nil || row.IsSpent() || !row.IsNativeXAPTransparent() {
			return ruleError(ErrMissingTxOut, "native T D3 R:0 is not unspent on the current parent")
		}
		live, a := encodeDevTD3Undo(row.spentOutput())
		want, c := serializeStoredNativeT(p.previous, p.birthHeight, false)
		if a != nil || c != nil || !bytes.Equal(live, want) {
			return devBTCNativeMCorruption("native T D3 live R changed after ownership preflight")
		}
		view.entries[p.registration] = row.Clone()
		coinbase := block.Transactions()[0]
		for i, out := range coinbase.MsgTx().TxOut {
			if txscript.IsUnspendable(out.PkScript) {
				continue
			}
			row, err := read(wire.OutPoint{Hash: *coinbase.Hash(), Index: uint32(i)})
			if err != nil {
				return err
			}
			if row != nil && !row.IsSpent() {
				return ruleError(ErrOverwriteTx, "native T D3 coinbase would overwrite an unspent output")
			}
		}
		row, err = read(wire.OutPoint{Hash: *member.Hash()})
		if err != nil {
			return err
		}
		if row != nil && !row.IsSpent() {
			return ruleError(ErrOverwriteTx, "native T D3 cannot have a local output")
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	// This is the real local R, not the BTC P:n provenance from its v4 birth.
	from := &nativeXAPOriginal{outpoint: p.registration, birth: terms.ctx, spendChain: terms.ctx.ExecChain,
		hostTxID: p.registration.Hash, height: uint32(p.birthHeight), blockHash: p.birthHash}
	prior := &nativeXAPPreparedInputs{byID: map[wire.OutPoint]int{p.registration: 0},
		ordered: []nativeXAPPreparedInput{{id: p.registration, previous: p.previous, original: from,
			deployments: terms.deployments}}}
	tx := member.MsgTx()
	// Scratch validates the complete BTC basket independently of the
	// stricter Gas-only gates on admission, commit and archive access.
	actual, err := readDevTD3RouteShape(tx)
	if err != nil || actual != route || route != b.devBTCNativeM.tD3Route() {
		return nil, nil, wire.ErrInvalidNativeXAPFrame
	}
	if route == devTD3BTCRoute {
		outputs, err := preflightNativeXAPTransparentBTCDescendOutputs(node.parent, tx, prior)
		if err != nil || len(outputs) != 1 || outputs[0].vout != 0 ||
			outputs[0].target.Destination != devASCENDChainBTCForTD3 || outputs[0].target.OutPoint.Index == ^uint32(0) {
			return nil, nil, wire.ErrInvalidNativeXAPFrame
		}
	}
	// ETH has only its exact signed PayScript, checked by the named route.
	// Both routes still check the full prior/outgoing basket and precision.
	baskets, err := projectNativeXAPTransparentBaskets(node.parent, terms.ctx, tx, prior, terms)
	if err != nil {
		return nil, nil, err
	}
	if err := checkNativeXAPTransparentConservation(baskets, [2]byte{0, terms.ctx.ExecChain[1]}); err != nil {
		return nil, nil, err
	}
	_, data, _ := tx.NativeXAPFields()
	// A validated native DeAnchor preserves every asset including GAS.
	// The signed fee, ExtraFee and recovery count are all zero.
	feeData := binary.AppendUvarint(nil, terms.fee.Uint64())
	if terms.fee.Sign() != 0 || !bytes.Equal(data, append(feeData, 0, 0)) {
		return nil, nil, ruleError(ErrBadFees, "native T D3 must declare zero fees")
	}
	if sats, err := nativeXAPSatDelta(tx, prior); err != nil || sats != 0 {
		return nil, nil, ruleError(ErrBadFees, "native T D3 has no SatoshiNet fee")
	}
	if err := checkCoinbaseFees(block.MsgBlock().Transactions[0], CalcBlockSubsidy(node.height, b.chainParams), nil); err != nil {
		return nil, nil, err
	}
	if (CountSigOps(block.Transactions()[0])+CountSigOps(member))*WitnessScaleFactor > MaxBlockSigOpsCost {
		return nil, nil, ruleError(ErrTooManySigOps, "native T D3 block exceeds the sigop limit")
	}
	lock, err := b.calcSequenceLock(node, member, view, false)
	if err != nil {
		return nil, nil, err
	}
	if !SequenceLockActive(lock, node.height, CalcPastMedianTime(node.parent)) {
		return nil, nil, ruleError(ErrUnfinalizedTx, "native T D3 sequence is not final")
	}
	if b.chainParams.ContractsActive(node.height) {
		if err := b.validateContractBlockFor(block, view, false); err != nil {
			return nil, nil, err
		}
	}
	stxos, err := view.connectDevTD3(block, member, route)
	return view, stxos, err
}

func (b *BlockChain) readDevTD3Block(ctx context.Context, P, R, B chainhash.Hash, raw []byte, proposal bool,
	route devTD3Route) (*btcutil.Block, error) {
	if b == nil || !b.DevBTCNativeTRegistrationEnabled() || ctx == nil || len(raw) == 0 || len(raw) > wire.MaxBlockPayload ||
		b.devBTCNativeM.tD3Route() != route {
		return nil, errDevBTCNativeMUnavailable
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
	if ctx.Err() != nil || node.height != devTD3Height || node.parent == nil || node.parent.hash != P {
		return nil, errDevBTCNativeMUnavailable
	}
	var stored *btcutil.Block
	if err := b.db.View(func(dbTx database.Tx) error {
		if err := checkDevMToTDurableParent(dbTx, b.bestChain.Tip()); err != nil {
			return err
		}
		var err error
		stored, err = dbFetchOwnedDevBTCNativeMBlock(dbTx, &B)
		if err != nil {
			return err
		}
		stored.SetHeight(node.height)
		if err := b.dbCheckDevTD3Commit(dbTx, node, stored); err != nil {
			return err
		}
		member := stored.MsgBlock().Transactions[1]
		if member.TxIn[0].PreviousOutPoint != (wire.OutPoint{Hash: R}) {
			return errDevBTCNativeMUnavailable
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if proposal {
		proposed, err := btcutil.NewBlockFromBytes(raw)
		if err != nil {
			return nil, err
		}
		if err := b.CheckDevXAPStoredProposal(stored.MsgBlock(), proposed.MsgBlock()); err != nil {
			return nil, err
		}
	} else if storedRaw, err := stored.Bytes(); err != nil || !bytes.Equal(storedRaw, raw) {
		return nil, errDevBTCNativeMUnavailable
	}
	return stored, ctx.Err()
}
