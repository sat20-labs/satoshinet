package blockchain

import (
	"bytes"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

// These are isolated fixture phases, not a general activation timetable.
const (
	devETHNativeTMode       wire.PrivacyMode = 0x81 // local receipt kind, never SAssets
	devETHPairCombinedHeight               = devBTCNativeStockPOSV2Height + 1
	devETHPairParentHeight                 = devETHNativeStockNativeHeight - 1
	devETHNativeStockNativeHeight           = devBTCNativeStockPOSV2Height + 3
)

func isDevNativeTArrival(mode wire.PrivacyMode) bool {
	return mode == devBTCNativeTMode || mode == devETHNativeTMode
}

// DevETHNativeTRegistrationEnabled is separate from both the original T
// scope and its D3 routes. No caller can turn on two old node modes.
func (b *BlockChain) DevETHNativeTRegistrationEnabled() bool {
	return b != nil && b.devBTCNativeM != nil && b.devBTCNativeM.mode == devETHNativeTMode &&
		!b.devBTCNativeM.indexedETHInbound() && b.devXAPCombined != nil
}

func newDevETHNativeTPairCombined(cfg *DevBTCNativeMConfig, m *devBTCNativeMContext,
	params *chaincfg.Params) (*devXAPCombinedContext, error) {
	old := DevXAPCombinedRegistrationConfig{Socket: cfg.Socket, Instance: m.instance,
		BitcoinGenesis: m.btcGenesis, Universe: m.target.Universe}
	c, err := newDevXAPCombinedContext(&old, params)
	if err != nil {
		return nil, err
	}
	// Derive both domains from the one signed-up source and actual genesis
	// tuple. Neither old standalone scope can open even a partial history.
	c.scope = chainhash.HashH(append([]byte("native-eth-t-pair-combined/v1:"), m.scope[:]...))
	return c, nil
}

func (b *BlockChain) checkDevETHNativeTPairSeal(dbTx database.Tx, allowAbsent bool) error {
	c := dbTx.Metadata().Bucket(devXAPCombinedBucket)
	n := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
	if c == nil && n == nil && allowAbsent {
		return nil
	}
	if c == nil || n == nil || !bytes.Equal(c.Get(devXAPCombinedScope), b.devXAPCombined.scope[:]) ||
		!bytes.Equal(n.Get(devBTCNativeMScopeKey), b.devBTCNativeM.dbScope()) {
		return devBTCNativeMCorruption("paired ETH T and combined scopes are absent or mismatched")
	}
	return nil
}

// Seal before any h33 bytes can be stored, including a raw-only approved
// block. A genesis-only database is the one place a missing seal is allowed.
func (b *BlockChain) sealDevETHNativeTPair() error {
	if !b.DevETHNativeTRegistrationEnabled() {
		return nil
	}
	tip := b.bestChain.Tip()
	return b.db.Update(func(dbTx database.Tx) error {
		meta := dbTx.Metadata()
		if meta.Bucket(devXAPCombinedBucket) != nil || meta.Bucket(devBTCNativeMReceiptBucket) != nil {
			return b.checkDevETHNativeTPairSeal(dbTx, false)
		}
		if tip == nil || tip.height != 0 || tip.hash != *b.chainParams.GenesisHash ||
			!bytes.Equal(dbFetchUtxoStateConsistency(dbTx), tip.hash[:]) {
			return devBTCNativeMCorruption("refusing to pair an existing chain history")
		}
		c, err := meta.CreateBucket(devXAPCombinedBucket)
		if err != nil {
			return err
		}
		n, err := meta.CreateBucket(devBTCNativeMReceiptBucket)
		if err != nil {
			return err
		}
		if err := c.Put(devXAPCombinedScope, b.devXAPCombined.scope[:]); err != nil {
			return err
		}
		return n.Put(devBTCNativeMScopeKey, b.devBTCNativeM.dbScope())
	})
}

// checkDevETHNativeTPhase selects a candidate's real, exact role before
// asking any outside source. It doesn't validate consensus or authorize R.
func (b *BlockChain) checkDevETHNativeTPhase(msg *wire.MsgBlock, height int32) error {
	if !b.DevETHNativeTRegistrationEnabled() {
		return nil
	}
	txs := msg.Transactions
	isNamed := height >= devBTCNativeStockPOSV2Height && height <= devETHNativeStockNativeHeight+1
	if isNamed {
		want := 1
		if height == devETHPairCombinedHeight || height == devETHNativeStockNativeHeight {
			want = 2
		}
		if len(txs) != want || txs[0] == nil || !IsCoinBaseTx(txs[0]) {
			return errDevBTCNativeMUnavailable
		}
		if height == devETHPairCombinedHeight {
			if !sindexer.IsDevBTCETHCombinedMetadata(txs[1]) {
				return errDevBTCNativeMUnavailable
			}
			return nil
		}
		if height == devETHNativeStockNativeHeight {
			if _, err := b.devBTCNativeM.candidate(txs[1], 1); err != nil {
				return err
			}
			return nil
		}
	}
	for _, tx := range txs {
		if tx.IsNativeXAP() || sindexer.HasDevXAPCombinedHint(tx) {
			return errDevBTCNativeMUnavailable
		}
	}
	return nil
}

// Re-check the exact named phases before the ordinary connect path. For h33
// also pin any already-stored full approval while the writer owns the actual
// parent; a raw-only or indexed retry can neither repin nor replace it.
func (b *BlockChain) checkDevETHNativeTPlanPhaseLocked(node *blockNode, block *btcutil.Block,
	plan *devXAPCombinedBlock) error {
	tip := b.bestChain.Tip()
	if tip == nil {
		return errDevBTCNativeMUnavailable
	}
	height := tip.height + 1
	parent := tip
	if node != nil {
		height, parent = node.height, node.parent
	} else if block.MsgBlock().Header.PrevBlock != tip.hash {
		return errDevBTCNativeMUnavailable
	}
	if err := b.checkDevETHNativeTPhase(block.MsgBlock(), height); err != nil {
		return err
	}
	if height < devETHPairCombinedHeight || height > devETHNativeStockNativeHeight+1 {
		return nil
	}
	if parent == nil || parent != tip || block.MsgBlock().Header.PrevBlock != parent.hash {
		return errDevBTCNativeMUnavailable
	}
	if height == devETHNativeStockNativeHeight {
		if !plan.hasNativeM() || len(plan.nativeM) != 1 || !plan.fresh() {
			return errDevBTCNativeMUnavailable
		}
		return nil // the caller rebinds the exact typed candidate and h34 below
	}
	return b.db.View(func(dbTx database.Tx) error {
		if err := b.checkDevETHNativeTPairSeal(dbTx, false); err != nil {
			return err
		}
		switch height {
		case devETHPairCombinedHeight:
			if plan == nil || len(plan.bySlot) != 1 || !plan.contains(1) {
				return errDevBTCNativeMUnavailable
			}
			have, err := dbTx.HasBlock(block.Hash())
			if err != nil || !have {
				return err
			}
			stored, err := dbFetchOwnedDevBTCNativeMBlock(dbTx, block.Hash())
			if err != nil {
				return err
			}
			return b.checkDevBTCNativeMStoredProposal(stored, block, true)
		case devETHPairParentHeight:
			_, err := b.dbDevETHNativeTCombined(dbTx, parent)
			return err
		case devETHNativeStockNativeHeight + 1:
			prior, err := dbFetchBlockByNode(dbTx, parent)
			if err != nil {
				return err
			}
			checked, err := b.dbCommittedDevBTCNativeM(dbTx, parent, prior, true)
			if err != nil {
				return err
			}
			if !checked.hasNativeM() || len(checked.nativeM) != 1 {
				return errDevBTCNativeMUnavailable
			}
		}
		return nil
	})
}

// The h34 parent and the exact h33 receipt are part of the private
// preparation. h34 may be behind the sidecar's current SN head.
type devETHNativeTParent struct {
	hash, bitcoinHost, registration, block chainhash.Hash
	virtual                                wire.OutPoint
}

func (p devETHNativeTParent) valid() bool {
	z := chainhash.Hash{}
	return p.hash != z && p.bitcoinHost != z && p.registration != z && p.block != z && p.hash != p.block &&
		p.virtual.Hash != z && p.virtual.Hash != p.bitcoinHost && p.virtual.Index <= 1
}

// dbDevETHNativeTCombined reads the real cloned archival member, not a
// height-only proxy or another contract's ASCEND state. Caller owns the
// chain view. The committed receipt already proves the old source route.
func (b *BlockChain) dbDevETHNativeTCombined(dbTx database.Tx, node *blockNode) (devXAPCombinedReceipt, error) {
	var zero devXAPCombinedReceipt
	if node == nil || node.height != devETHPairCombinedHeight || !b.bestChain.Contains(node) {
		return zero, errDevBTCNativeMUnavailable
	}
	if err := b.checkDevETHNativeTPairSeal(dbTx, false); err != nil {
		return zero, err
	}
	block, err := dbFetchBlockByNode(dbTx, node)
	if err != nil || *block.Hash() != node.hash || b.checkDevETHNativeTPhase(block.MsgBlock(), node.height) != nil {
		return zero, devBTCNativeMCorruption("paired h33 has no canonical metadata member")
	}
	member := block.MsgBlock().Transactions[1]
	h, ok := sindexer.DevBTCXAPAscendHint(member)
	if !ok || h == (chainhash.Hash{}) {
		return zero, devBTCNativeMCorruption("paired h33 has no BTC source H")
	}
	r, err := dbDevXAPCombinedReceipt(dbTx, h)
	if err != nil {
		return zero, err
	}
	if r == nil || !r.matchesTx(member, 1, node.hash, node.height) ||
		CalcMerkleRoot(block.Transactions(), false) != block.MsgBlock().Header.MerkleRoot ||
		ValidatePOSWitnessCommitment(block, false) != nil {
		return zero, devBTCNativeMCorruption("paired h33 metadata does not match its canonical receipt")
	}
	return *r, nil
}

func (b *BlockChain) dbDevETHNativeTParent(dbTx database.Tx, p *blockNode) (devETHNativeTParent, error) {
	var zero devETHNativeTParent
	if p == nil || p.height != devETHPairParentHeight || !b.bestChain.Contains(p) || p.parent == nil {
		return zero, errDevBTCNativeMUnavailable
	}
	block, err := dbFetchBlockByNode(dbTx, p)
	if err != nil || *block.Hash() != p.hash || block.MsgBlock().Header.PrevBlock != p.parent.hash ||
		b.checkDevETHNativeTPhase(block.MsgBlock(), p.height) != nil ||
		CalcMerkleRoot(block.Transactions(), false) != block.MsgBlock().Header.MerkleRoot ||
		ValidatePOSWitnessCommitment(block, false) != nil {
		return zero, devBTCNativeMCorruption("paired h34 is not the actual successor")
	}
	r, err := b.dbDevETHNativeTCombined(dbTx, p.parent)
	if err != nil {
		return zero, err
	}
	result := devETHNativeTParent{hash: p.hash, bitcoinHost: r.originHost, registration: r.regID,
		block: r.regBlock, virtual: r.xap}
	if !result.valid() {
		return zero, devBTCNativeMCorruption("paired h34 lacks its exact upstream lineage")
	}
	return result, nil
}

// Caller holds chainLock. Only the actual in-memory AND committed direct
// parent can authorize an unlocked Geth/sidecar observation.
func (b *BlockChain) devETHNativeTCurrentParentLocked(p *blockNode) (devETHNativeTParent, error) {
	var result devETHNativeTParent
	if b.posDurabilityErr != nil {
		return result, b.posDurabilityErr
	}
	snapshot := b.BestSnapshot()
	if !b.DevETHNativeTRegistrationEnabled() || p == nil || p != b.bestChain.Tip() || snapshot == nil ||
		p.hash != snapshot.Hash || p.height != snapshot.Height || p.height != devETHPairParentHeight {
		return result, errDevBTCNativeMUnavailable
	}
	err := b.db.View(func(dbTx database.Tx) error {
		durable, err := deserializeBestChainState(dbTx.Metadata().Get(chainStateKeyName))
		if err != nil {
			return err
		}
		if durable.hash != p.hash || durable.height != uint32(p.height) ||
			!bytes.Equal(dbFetchUtxoStateConsistency(dbTx), p.hash[:]) {
			return errDevBTCNativeMUnavailable
		}
		result, err = b.dbDevETHNativeTParent(dbTx, p)
		return err
	})
	return result, err
}

// Reopening verifies the actual typed R and its two source owners. Only
// the exact named successor with authenticated undo permits an absent R.
func (b *BlockChain) dbCheckDevETHNativeTPairHistory(dbTx database.Tx, tip *blockNode, flushed *chainhash.Hash) error {
	if !b.DevETHNativeTRegistrationEnabled() {
		return nil
	}
	if err := b.checkDevETHNativeTPairSeal(dbTx, tip.height == 0); err != nil {
		return err
	}
	spend, err := dbReadDevETHNativeTLocalRecord(dbTx)
	if err != nil {
		return err
	}
	var spent bool
	if tip.height >= devETHNativeTLocalHeight {
		node := tip.Ancestor(devETHNativeTLocalHeight)
		block, err := dbFetchBlockByNode(dbTx, node)
		if err != nil {
			return err
		}
		if b.isDevETHNativeTLocalBlock(block) {
			if tip.hash != *flushed {
				return devBTCNativeMCorruption("native ETH T local spend has a non-atomic UTXO cut")
			}
			if _, err := b.dbCheckDevETHNativeTLocalCommit(dbTx, node, block); err != nil {
				return err
			}
			if err := dbCheckDevETHNativeTLocalOutputs(dbTx, block, node == tip); err != nil {
				return err
			}
			spent = true
		}
	}
	if (spend != nil) != spent {
		return devBTCNativeMCorruption("native ETH T local spend marker has no exact canonical member")
	}
	combined, native := dbTx.Metadata().Bucket(devXAPCombinedBucket), dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
	if combined == nil && native == nil { // the permitted, unsealed fresh genesis
		return nil
	}
	wantCombined, wantNative := 1, 1 // the scopes themselves
	if tip.height >= devETHPairCombinedHeight {
		wantCombined++ // the one BTC to ETH receipt
	}
	if tip.height >= devETHNativeStockNativeHeight {
		wantNative += 3 // the one ETH receipt and its two reverse owners
	}
	// Stop at the first unexpected entry. Actual block reads below
	// independently verify the specific expected keys.
	exactCount := func(b database.Bucket, want int) bool {
		c := b.Cursor()
		got := 0
		for ok := c.First(); ok; ok = c.Next() {
			got++
			if got > want {
				return false
			}
		}
		return got == want
	}
	if !exactCount(combined, wantCombined) || !exactCount(native, wantNative) {
		return devBTCNativeMCorruption("paired history has orphaned or missing receipt ownership")
	}
	if tip.height < devETHPairCombinedHeight {
		return nil
	}
	if tip.hash != *flushed {
		return devBTCNativeMCorruption("paired history is not at its atomic UTXO cut")
	}
	if _, err := b.dbDevETHNativeTCombined(dbTx, tip.Ancestor(devETHPairCombinedHeight)); err != nil {
		return err
	}
	if tip.height >= devETHPairParentHeight {
		if _, err := b.dbDevETHNativeTParent(dbTx, tip.Ancestor(devETHPairParentHeight)); err != nil {
			return err
		}
	}
	if tip.height >= devETHNativeStockNativeHeight {
		node := tip.Ancestor(devETHNativeStockNativeHeight)
		block, err := dbFetchBlockByNode(dbTx, node)
		if err != nil || b.checkDevETHNativeTPhase(block.MsgBlock(), node.height) != nil {
			return devBTCNativeMCorruption("paired h35 has no canonical ETH FE")
		}
		plan, err := b.dbCommittedDevBTCNativeM(dbTx, node, block, !spent)
		if err != nil {
			return err
		}
		if !plan.hasNativeM() || len(plan.nativeM) != 1 || plan.nativeMAt(1) == nil ||
			spent && plan.nativeMAt(1).receipt.id != spend.registration {
			return devBTCNativeMCorruption("paired h35 has no unique ETH receipt for its custody")
		}
		if tip.height > node.height {
			if err := b.dbCheckDevETHNativeTSuccessor(dbTx, node, tip.Ancestor(node.height+1)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *BlockChain) dbCheckDevETHNativeTSuccessor(dbTx database.Tx, node, next *blockNode) error {
	if node == nil || next == nil || next.parent != node || next.height != devETHNativeStockNativeHeight+1 {
		return devBTCNativeMCorruption("Ethereum T archive has no exact canonical child")
	}
	child, err := dbFetchBlockByNode(dbTx, next)
	if err != nil || *child.Hash() != next.hash || child.MsgBlock().Header.PrevBlock != node.hash ||
		b.checkDevETHNativeTPhase(child.MsgBlock(), next.height) != nil ||
		CalcMerkleRoot(child.Transactions(), false) != child.MsgBlock().Header.MerkleRoot ||
		ValidatePOSWitnessCommitment(child, false) != nil {
		return devBTCNativeMCorruption("Ethereum T archive child differs from canonical bytes")
	}
	return nil
}
