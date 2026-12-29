//go:build xap_plan_chain

package blockchain

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"github.com/sat20-labs/satoshinet/contract"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	common "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// Prepared outside the chain lock, bound to one block and one source view.
// Only the existing Anchor index and native T UTXO are persisted.
type planItems struct {
	backing          map[string]xwire.Backing
	payouts          map[wire.OutPoint]*wire.TxOut
	items            map[int]AnchorTxInfo
	historical       bool // enabled only at the signed block import entry
	btcHead, ethHead indexapi.Frontier
	wait             bool
}

type planRelay struct {
	head, ethHead indexapi.Frontier
	wait          bool
}

func (r planRelay) isItem() bool { return r.head.Hash != "" }
func (p *DevXAPCombinedRelay) itemCurrent() bool {
	return p.chain.planCurrent(p.parentHash, p.parentHeight+1, p.head, p.ethHead)
}

func (b *BlockChain) planCurrent(parent chainhash.Hash, height int32, head, ethHead indexapi.Frontier) bool {
	if !b.itemView(parent, height, head) {
		return false
	}
	v, err := b.plan.XAPPlan.Current()
	if err != nil {
		return false
	}
	if _, err := v.Ready(b.plan.XAPPlan.Chains, chainview.Point{Height: uint64(height - 1), Hash: parent}); err != nil {
		return false
	}
	btcOK, ethOK := false, ethHead.Hash == ""
	for _, h := range v.Hosts {
		switch h.Chain {
		case envelope.PlanBTC:
			btcOK = h.Observed.Height == uint64(head.Height) && indexapi.Hex(h.Observed.Hash) == head.Hash
		case uint32(common.DevXAPETHChain):
			if ethHead.Hash != "" {
				ethOK = h.Applied.Height == uint64(ethHead.Height) && indexapi.Hex(h.Applied.Hash) == ethHead.Hash
			}
		}
	}
	return btcOK && ethOK
}

// PlanMature is for template selection only. Block validation uses its
// own coinbase commitment and a fresh source read.
func (p *DevXAPCombinedRelay) PlanMature() bool { return !p.wait }

func (cfg planConfig) supportsItem(tx *wire.MsgTx) bool {
	_, ok := common.PlanLocator(tx)
	return ok && cfg.XAPPlan != nil && cfg.XAPPlan.Export != nil
}

func (b *BlockChain) prepareItemRelay(tx *btcutil.Tx) (*DevXAPCombinedRelay, error) {
	best := b.BestSnapshot()
	height := best.Height + 1
	if !b.plan.active(height) {
		return nil, ErrDevXAPCombinedDisabled
	}
	tips, err := b.plan.tips(best.Hash, height)
	if err != nil {
		return nil, err
	}
	p, err := b.resolveItems(newItemPlan(best.Hash, height), tips, []*wire.MsgTx{tx.MsgTx()})
	if err != nil {
		return nil, err
	}
	for _, tip := range tips {
		if tip.Chain == envelope.PlanBTC && tip.Height != uint64(p.btcHead.Height) ||
			tip.Chain == uint32(common.DevXAPETHChain) && p.ethHead.Hash != "" && tip.Height != uint64(p.ethHead.Height) {
			return nil, ErrDevXAPCombinedUnavailable
		}
	}
	if err := p.checkItem(1, tx); err != nil {
		return nil, err
	}
	// The pool keys conflicts by the same source P:n used for settlement.
	key := sha256.Sum256([]byte(p.items[1].LockedUtxo))
	relay := &DevXAPCombinedRelay{chain: b, parentHash: best.Hash, parentHeight: best.Height,
		host: key, txid: tx.MsgTx().TxHash(), wtxid: tx.MsgTx().WitnessHash(), validUntil: p.validUntil,
		planRelay: planRelay{head: p.btcHead, ethHead: p.ethHead, wait: p.wait}}
	if !relay.itemCurrent() {
		return nil, ErrDevXAPCombinedUnavailable
	}
	return relay, nil
}

func newItemPlan(parent chainhash.Hash, height int32) *devXAPCombinedBlock {
	return &devXAPCombinedBlock{parent: parent, height: height,
		planItems: planItems{items: make(map[int]AnchorTxInfo)}, nativeM: make(map[uint32]*devBTCNativeMOperation)}
}

func (p *devXAPCombinedBlock) hasItems() bool {
	return p != nil && p.items != nil && (len(p.items) != 0 || p.payouts != nil || p.hasNativeSpends())
}
func (p *devXAPCombinedBlock) itemAt(i int) bool {
	return p.hasItems() && p.items[i].LockedUtxo != ""
}

func (cfg planConfig) itemProposal(block *wire.MsgBlock) bool {
	return cfg.XAPPlan != nil && cfg.XAPPlan.Export != nil && cfg.hasPlanMember(block)
}

func (cfg planConfig) hasPlanMember(block *wire.MsgBlock) bool {
	if block != nil {
		for _, tx := range block.Transactions {
			if _, ok := common.PlanLocator(tx); ok || cfg.pays(tx) || cfg.XAPPlan != nil && contract.MarketResult(tx) {
				return true
			}
			// An extra source field invalidates the locator. Do not then
			// treat the member as a block with no registrations.
			if cfg.XAPPlan != nil && cfg.XAPPlan.Export != nil && tx != nil &&
				len(tx.TxIn) == 1 && tx.TxIn[0] != nil && IsAnchorTx(tx) &&
				(tx.IsNativeXAP() || common.HasXAPDescendD3Hint(tx)) {
				return true
			}
		}
	}
	return false
}

// Same native T storage profile. A different scope prevents opening the
// temporary account database with the older bonded-source verifier.
func (cfg planConfig) itemScope() []byte {
	if cfg.XAPPlan == nil || cfg.XAPPlan.Export == nil {
		return nil
	}
	u, err := envelope.NetworkUniverse(envelope.PlanNetwork)
	if err != nil {
		return nil
	}
	if cfg.XAPPlan.M != nil {
		return cfg.XAPPlan.semiScope(u)
	}
	h := sha256.New()
	h.Write([]byte("xap/" + envelope.PlanName + "/account/btc-anchor/"))
	h.Write(u[:])
	h.Write(cfg.XAPPlan.ConfigID[:])
	h.Write(cfg.XAPPlan.PoolOwner[:])
	return h.Sum([]byte{devBTCNativeTProfileTag})
}

func (cfg planConfig) matchesScope(scope []byte) bool {
	return len(scope) != 0 && bytes.Equal(scope, cfg.itemScope())
}

func (b *BlockChain) prepareItems(block *wire.MsgBlock, historical bool) (*devXAPCombinedBlock, error) {
	if !b.plan.hasPlanMember(block) {
		return nil, nil
	}
	source := b.plan.XAPPlan
	if source == nil || source.Export == nil {
		return nil, ErrDevXAPCombinedDisabled
	}
	best := b.BestSnapshot()
	if block.Header.PrevBlock != best.Hash || len(block.Transactions) < 2 || block.Transactions[0] == nil || !IsCoinBaseTx(block.Transactions[0]) {
		return nil, chainview.ErrNotReady
	}
	if !b.plan.active(best.Height + 1) {
		return nil, ErrDevXAPCombinedDisabled
	}
	p := newItemPlan(best.Hash, best.Height+1)
	p.hash = block.BlockHash()
	p.historical = historical
	tips, err := chainview.ReadCommitment(source.Chains, uint64(p.height), block.Transactions[0].TxOut)
	if err != nil {
		return nil, err
	}
	p, err = b.resolveItems(p, tips, block.Transactions[1:])
	if err == nil && p.wait {
		return nil, chainview.ErrNotReady
	}
	return p, err
}

// A published snapshot may be newer than the historical commitment. It
// must still cover the debited source block and be bound to this parent.
func (b *BlockChain) itemView(parent chainhash.Hash, height int32, head indexapi.Frontier) bool {
	source := b.plan.XAPPlan
	if source == nil || source.Origin == nil || height < 1 || head.Height < 0 || head.Hash == "" {
		return false
	}
	point, actual, err := source.Origin()
	return err == nil && point.Height == uint64(height-1) && point.Hash == parent && actual == head
}

// The shared anchor index uses outpoint-sized keys. Derive a stable
// global key from the canonical name only. Neither host nor arrival
// order can create a second key for the same ticker.
func nameKey(name string) string {
	digest := sha256.Sum256([]byte(name))
	return "xap:name:" + hex.EncodeToString(digest[:])
}

func disconnectName(db database.Tx, tx *wire.MsgTx) (bool, error) {
	name, ok := common.RegistrationName(tx)
	if !ok {
		return false, nil
	}
	key := nameKey(name)
	prev, err := dbFetchAnchorTxInfo(db, key)
	if err != nil {
		return true, err
	}
	id := tx.TxHash().String()
	if prev == nil || prev.AnchorTxid != id || prev.LockedUtxo != key || !bytes.Equal(prev.WitnessScript, tx.TxIn[0].SignatureScript) {
		return true, chainview.ErrHistory
	}
	return true, dbDeleteAnchorTxInfo(db, key, id)
}

func planItemKey(chain uint32, out string) string {
	if chain == uint32(common.DevXAPETHChain) {
		return "xap:eth:" + out
	}
	return "xap:btc:" + out
}

// All ETH registrations and historical withdrawals in a block must
// use the same external branch until commit.
func (p *planItems) bindETH(head indexapi.Frontier) error {
	if head.Height < 0 || head.Hash == "" || p.ethHead.Hash != "" && p.ethHead != head {
		return chainview.ErrNotReady
	}
	p.ethHead = head
	return nil
}

// A reorg can leave the BTC head and the native parent unchanged.
func (b *BlockChain) ethItemView(parent chainhash.Hash, height int32, head indexapi.Frontier) bool {
	if head.Hash == "" {
		return true
	}
	source := b.plan.XAPPlan
	if source == nil || source.ETHOrigin == nil || height < 1 || head.Height < 0 {
		return false
	}
	point, actual, err := source.ETHOrigin()
	return err == nil && point.Height == uint64(height-1) && point.Hash == parent && actual == head
}

// The pool and block paths verify the same signed original and consume
// the same P:n. A premature but otherwise valid item can wait in the pool.
func (b *BlockChain) resolveItems(p *devXAPCombinedBlock, tips []chainview.Observation, members []*wire.MsgTx) (*devXAPCombinedBlock, error) {
	source := b.plan.XAPPlan
	active := make(map[uint32]uint64)
	for _, tip := range tips {
		active[tip.Chain] = tip.Height
	}
	u, err := envelope.NetworkUniverse(envelope.PlanNetwork)
	if err != nil {
		return nil, err
	}
	if _, ok := active[envelope.PlanBTC]; !ok {
		return nil, chainview.ErrNotReady
	}
	ctx, cancel := context.WithTimeout(context.Background(), devXAPCombinedPreparationTimeout)
	defer cancel()
	p.validUntil, _ = ctx.Deadline()
	type sourceID struct {
		chain uint32
		host  xwire.TxID
	}
	verified := make(map[sourceID]accountbtc.ExportTerms)
	seen := make(map[xwire.OutPoint]bool)
	names := make(map[string]bool)
	withdrawn := make(map[uint32]bool)
	for i, tx := range members {
		slot := i + 1
		if contract.MarketResult(tx) {
			if err := b.planResult(p, tx); err != nil {
				return nil, err
			}
			continue
		}
		if b.plan.pays(tx) {
			if chain, ok := txscript.NativeXAPWithdrawSource(tx); ok {
				if withdrawn[chain] {
					return nil, rejectDevXAPCombined("repeated withdrawal for source chain")
				}
				withdrawn[chain] = true
			}
			checked, err := b.planSpend(btcutil.NewTx(tx), p, tips)
			if err != nil {
				return nil, err
			}
			if p.nativeSpends == nil {
				p.nativeSpends = make(map[uint32]*nativeXAPCheckedSpend)
			}
			p.nativeSpends[uint32(slot)] = checked
			continue
		}
		ref, ok := common.PlanLocator(tx)
		if !ok {
			if tx == nil || IsAnchorTx(tx) || tx.IsNativeXAP() || common.HasXAPDescendD3Hint(tx) {
				return nil, rejectDevXAPCombined("unverified registration member")
			}
			continue
		}
		key := sourceID{ref.Chain, ref.Hash}
		terms, ok := verified[key]
		if !ok {
			e, err := source.Export(ctx, ref.Chain, ref.Hash.String())
			if err != nil {
				return nil, err
			}
			if e.Status.Rules.Bitcoin.Universe != u || e.Status.Head.Height < 0 ||
				p.btcHead.Hash != "" && p.btcHead != e.Status.Head {
				return nil, chainview.ErrNotReady
			}
			p.btcHead = e.Status.Head
			tip, enabled := active[ref.Chain]
			depth, err := chainview.Depth(byte(ref.Chain >> 8))
			if !enabled || err != nil {
				return nil, chainview.ErrNotReady
			}
			if name, isName := common.RegistrationName(tx); isName {
				a, err := common.ResolveName(ref.Chain, ref.Hash.String(), name, e)
				if err != nil || names[name] {
					return nil, rejectDevXAPCombined("invalid or repeated ticker registration")
				}
				if ref.Chain == envelope.PlanETH {
					if err := p.bindETH(e.ETHHead); err != nil {
						return nil, err
					}
				}
				// Test the earliest possible window for a queued candidate.
				// Mining and block validation replace it with the actual observation.
				if a.Height > ^uint64(0)-depth {
					return nil, rejectDevXAPCombined("invalid deployment height")
				}
				if tip < a.Height+depth {
					p.wait = true
				}
				id := tx.TxHash().String()
				a.Listing.Height, a.Listing.TxID, a.Listing.Tip = uint64(p.height), id, max(tip, a.Height+depth)
				if _, err := a.OpensAt(); err != nil {
					return nil, rejectDevXAPCombined("invalid ticker opening")
				}
				names[name] = true
				p.items[slot] = AnchorTxInfo{LockedUtxo: nameKey(name), AnchorTxid: id, WitnessScript: bytes.Clone(tx.TxIn[0].SignatureScript)}
				continue
			}
			var at uint64
			terms, at, err = common.ResolvePlanSource(ref.Chain, ref.Hash.String(), e)
			if err != nil {
				return nil, err
			}
			if ref.Chain == uint32(common.DevXAPETHChain) {
				if err := p.bindETH(e.ETHHead); err != nil {
					return nil, err
				}
			}
			if tip < depth || at > tip-depth {
				p.wait = true
			}
			verified[key] = terms
		}
		out, err := common.CheckPlanAnchor(tx, terms)
		if err != nil || seen[out] {
			return nil, rejectDevXAPCombined("wrong or repeated external source output")
		}
		seen[out] = true
		if _, ok := active[terms.Body.Outputs[out.Index].SpendChain]; !tx.IsNativeXAP() && !ok {
			return nil, chainview.ErrNotReady
		}
		id := tx.TxHash()
		p.items[slot] = AnchorTxInfo{LockedUtxo: planItemKey(ref.Chain, out.String()),
			AnchorTxid: id.String(), WitnessScript: bytes.Clone(tx.TxIn[0].SignatureScript)}
		if tx.IsNativeXAP() {
			mode := devBTCNativeTMode
			if tx.TxOut[0].SAssets != nil {
				profile := b.plan.XAPPlan.M
				if profile == nil || terms.NativeSlot != profile.Slot() {
					return nil, rejectDevXAPCombined("native private profile unavailable")
				}
				switch {
				case tx.TxOut[0].IsFAnchor():
					if !profile.UsesBaskets() || profile.Full() == nil {
						return nil, rejectDevXAPCombined("native F profile unavailable")
					}
					mode = wire.PrivacyModeFull
				case terms.NativeCAt(out.Index) != nil, terms.NativeM != nil, terms.Body.Outputs[out.Index].NativeBasketM():
					mode = wire.PrivacyModeSemi
				default:
					return nil, rejectDevXAPCombined("invalid native private receipt")
				}
			} else if ref.Chain == uint32(common.DevXAPETHChain) {
				mode = devETHNativeTMode
			}
			p.nativeM[uint32(slot)] = &devBTCNativeMOperation{outputs: []*wire.TxOut{cloneNativeXAPPrevious(tx.TxOut[0])},
				receipt: devBTCNativeMReceipt{slot: uint32(slot), id: id, parent: p.parent, block: p.hash,
					height: p.height, mode: mode}}
		}
	}
	if !b.itemView(p.parent, p.height, p.btcHead) || !b.ethItemView(p.parent, p.height, p.ethHead) {
		return nil, chainview.ErrNotReady
	}
	if err := b.checkUnusedItems(p); err != nil {
		return nil, err
	}
	return p, ctx.Err()
}

func (p *devXAPCombinedBlock) checkItem(i int, tx *btcutil.Tx) error {
	info, ok := p.items[i]
	if !ok || tx == nil || tx.MsgTx() == nil || tx.MsgTx().HasWitness() ||
		tx.MsgTx().IsNativeXAP() != (p.nativeMAt(i) != nil) ||
		tx.MsgTx().TxHash().String() != info.AnchorTxid || tx.Hash().String() != info.AnchorTxid ||
		!IsAnchorTx(tx.MsgTx()) || !bytes.Equal(tx.MsgTx().TxIn[0].SignatureScript, info.WitnessScript) {
		return rejectDevXAPCombined("registration differs from checked source")
	}
	return nil
}

func (b *BlockChain) checkItems(node *blockNode, block *btcutil.Block, p *devXAPCombinedBlock) error {
	if !p.hasItems() || node == nil || node.parent == nil || b.plan.XAPPlan == nil ||
		node.parent != b.bestChain.Tip() || node.parent.hash != p.parent || node.height != p.height ||
		node.hash != p.hash || block.MsgBlock().BlockHash() != p.hash || *block.Hash() != p.hash ||
		block.Height() != p.height || block.MsgBlock().Header.PrevBlock != p.parent ||
		p.wait || !p.fresh() || !b.itemView(p.parent, p.height, p.btcHead) || !b.ethItemView(p.parent, p.height, p.ethHead) {
		return chainview.ErrNotReady
	}
	payments := 0
	for i, tx := range block.Transactions() {
		if p.itemAt(i) {
			if err := p.checkItem(i, tx); err != nil {
				return err
			}
		} else if checked := p.nativeSpendAt(i); checked != nil {
			if i == 0 || checked.parent != p.parent || checked.height != p.height || !b.plan.pays(tx.MsgTx()) {
				return chainview.ErrHistory
			}
			if err := checkIndexedNativeMember(tx, checked); err != nil {
				return err
			}
			payments++
		} else if IsAnchorTx(tx.MsgTx()) || tx.MsgTx().IsNativeXAP() {
			return rejectDevXAPCombined("missing registration evidence")
		}
	}
	if payments != len(p.nativeSpends) {
		return chainview.ErrHistory
	}
	return b.checkUnusedItems(p)
}

func (b *BlockChain) checkUnusedItems(p *devXAPCombinedBlock) error {
	return b.db.View(func(tx database.Tx) error {
		for _, a := range p.items {
			prev, err := dbFetchAnchorTxInfo(tx, a.LockedUtxo)
			if err != nil {
				return err
			}
			if prev != nil {
				return rejectDevXAPCombined("registration already exists")
			}
		}
		return nil
	})
}

func (b *BlockChain) commitItems(tx database.Tx, block *btcutil.Block, p *devXAPCombinedBlock) error {
	if !p.fresh() || p.wait || !b.itemView(p.parent, p.height, p.btcHead) || !b.ethItemView(p.parent, p.height, p.ethHead) {
		return chainview.ErrNotReady
	}
	bucket, err := tx.Metadata().CreateBucketIfNotExists(devBTCNativeMReceiptBucket)
	if err != nil {
		return err
	}
	if pinned := bucket.Get(devBTCNativeMScopeKey); pinned == nil {
		if err := bucket.Put(devBTCNativeMScopeKey, b.plan.itemScope()); err != nil {
			return err
		}
	} else if !b.plan.matchesScope(pinned) {
		return ErrDevXAPCombinedDisabled
	}
	if block.MsgBlock().BlockHash() != p.hash {
		return chainview.ErrHistory
	}
	for i, member := range block.Transactions() {
		if !p.itemAt(i) {
			continue
		}
		if err := p.checkItem(i, member); err != nil {
			return err
		}
		a := p.items[i]
		prev, err := dbFetchAnchorTxInfo(tx, a.LockedUtxo)
		if err != nil {
			return err
		}
		if prev != nil {
			return rejectDevXAPCombined("duplicate source at commit")
		}
		if err := dbPutAnchorTxInfo(tx, &a); err != nil {
			return err
		}
	}
	return nil
}

func IsPlanAnchor(tx *wire.MsgTx) bool { _, ok := common.PlanLocator(tx); return ok }
