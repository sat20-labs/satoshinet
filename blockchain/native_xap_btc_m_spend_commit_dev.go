//go:build rpctest && (darwin || linux)

package blockchain

import (
	"bytes"
	"context"
	"time"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	scommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

// QuoteDevNativeMToTSats is for the controlled stock coinbase builder. The
// consensus path recomputes this from the actual current UTXOs. No proof,
// reservation or permission to sign follows from this amount.
func (b *BlockChain) QuoteDevNativeMToTSats(ctx context.Context, parentHeight int32,
	parent, host, registration chainhash.Hash, raw []byte) (int64, error) {
	if b == nil || b.devBTCNativeM == nil || ctx == nil || parentHeight != devMToTHeight-1 ||
		len(raw) == 0 || len(raw) > devMToTFullLimit {
		return 0, errDevBTCNativeMUnavailable
	}
	m := b.devBTCNativeM
	if m.mode != wire.PrivacyModeSemi || m.firstHeight != devBTCNativeStockPOSV2Height || m.version != wire.TxVersion {
		return 0, errDevBTCNativeMDisabled
	}
	var member wire.MsgTx
	if err := member.DeserializeBytes(raw); err != nil {
		return 0, err
	}
	if err := checkDevMToTMemberShape(&member); err != nil {
		return 0, err
	}
	full, err := wire.ParseNativeXAPSemiSpendFull(raw, m.target, m.version, devMToTFullLimit)
	if err != nil {
		return 0, err
	}
	if member.WitnessHash() != full.WitnessID() {
		return 0, wire.ErrInvalidNativeXAPFrame
	}
	registered, previous, err := b.readDevMToTPrevouts(ctx, parentHeight, parent, host, member.TxIn)
	if err != nil {
		return 0, err
	}
	if registered != (wire.OutPoint{Hash: registration}) || registered != member.TxIn[0].PreviousOutPoint {
		return 0, wire.ErrInvalidNativeXAPFrame
	}
	ordered := make([]*wire.TxOut, len(member.TxIn))
	for i, in := range member.TxIn {
		ordered[i] = previous[in.PreviousOutPoint]
		if ordered[i] == nil {
			return 0, errDevBTCNativeMUnavailable
		}
	}
	fee, err := devMToTSatFee(&member, ordered[1].Value)
	if err != nil {
		return 0, err
	}
	if err := checkNativeXAPSatsNetworkFee(&member, ordered, uint64(parentHeight)+1, fee); err != nil {
		return 0, err
	}
	return fee, nil
}

// ApproveDevNativeMToTBlock is the isolated fixture's only unsigned path.
// It does not widen ordinary POS approval, RPC submission, relay or mempool.
func (b *BlockChain) ApproveDevNativeMToTBlock(ctx context.Context, parentHeight int32,
	parent, host, registration chainhash.Hash, raw []byte, bootstrap string,
	sign func([]byte) ([]byte, error)) (*btcutil.Block, error) {
	if sign == nil || bootstrap == "" || len(raw) > wire.MaxBlockPayload {
		return nil, errDevBTCNativeMUnavailable
	}
	var hdr wire.BlockHeader
	if err := hdr.Deserialize(bytes.NewReader(raw)); err != nil {
		return nil, err
	}
	return b.applyDevMToTBlock(ctx, parentHeight, parent, host, registration, hdr.BlockHash(), raw, bootstrap, sign)
}

// AcceptDevNativeMToTBlock receives the Bootstrap's actual finalized block
// on the separately pinned, owner-controlled Core fixture.
func (b *BlockChain) AcceptDevNativeMToTBlock(ctx context.Context, parentHeight int32,
	parent, host, registration, hash chainhash.Hash, raw []byte) (*btcutil.Block, error) {
	return b.applyDevMToTBlock(ctx, parentHeight, parent, host, registration, hash, raw, "", nil)
}

// CheckDevNativeMToTCommit verifies the exact durable result without a retry,
// reconnect or another protected proof read. Used only for fixture ACKs.
func (b *BlockChain) CheckDevNativeMToTCommit(ctx context.Context, parent, host, registration, hash chainhash.Hash,
	raw []byte) error {
	block, err := b.readDevMToTBlock(ctx, parent, host, registration, hash, raw, false)
	if err == nil && block == nil {
		return errDevBTCNativeMUnavailable
	}
	return err
}

func (b *BlockChain) applyDevMToTBlock(ctx context.Context, parentHeight int32,
	parentHash, host, registration, hash chainhash.Hash, raw []byte, bootstrap string,
	sign func([]byte) ([]byte, error)) (*btcutil.Block, error) {
	if b == nil || b.devBTCNativeM == nil || parentHeight != devMToTHeight-1 || ctx == nil ||
		registration == (chainhash.Hash{}) || len(raw) == 0 || len(raw) > wire.MaxBlockPayload {
		return nil, errDevBTCNativeMUnavailable
	}
	// Require the verified current codec before doing any source work.
	// The receipt, proof and durable undo all use that same slot binding.
	if _, err := b.devBTCNativeM.nativeMStorageCodec(); err != nil {
		return nil, err
	}
	proposal := sign != nil
	owned := bytes.Clone(raw)
	cutoff, cancel := context.WithTimeout(ctx, devXAPCombinedPreparationTimeout)
	defer cancel()
	if err := cutoff.Err(); err != nil {
		return nil, err
	}
	if committed, err := b.readDevMToTBlock(cutoff, parentHash, host, registration, hash, owned, proposal); err != nil || committed != nil {
		return committed, err
	}
	// The exact FF ownership and protected proof are obtained once, with
	// no chain, miner, asset-index or database lock in the caller.
	prepared, err := b.prepareDevMToTBlock(cutoff, parentHeight, parentHash, host, hash, owned, proposal)
	if err != nil {
		return nil, err
	}
	b.chainLock.Lock()
	defer b.chainLock.Unlock()
	if err := cutoff.Err(); err != nil {
		return nil, err
	}
	parent, err := b.nativeXAPLiveParentLocked(parentHeight, parentHash)
	if err != nil {
		return nil, err
	}
	if prepared.best != b.BestSnapshot() || !time.Now().Before(prepared.validUntil) ||
		b.assetIndexerMgr == nil || b.assetIndexReadiness != b.assetIndexerMgr ||
		!b.assetIndexerMgr.InternalTipReady(int(parentHeight), &parentHash) {
		return nil, nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
	}
	block, err := btcutil.NewBlockFromBytes(prepared.raw)
	if err != nil {
		return nil, err
	}
	block.SetHeight(parentHeight + 1)
	member, err := devMToTMember(block)
	if err != nil || *block.Hash() != prepared.hash || block.MsgBlock().Header.PrevBlock != prepared.parent ||
		*member.Hash() != prepared.id || *member.WitnessHash() != prepared.witnessID ||
		member.MsgTx().TxIn[0].PreviousOutPoint != (wire.OutPoint{Hash: registration}) || prepared.host != host ||
		prepared.proposal != proposal || prepared.parentHeight != parentHeight {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	locs, err := block.TxLoc()
	if err != nil || len(locs) != 2 || locs[1] != prepared.loc {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	seq := b.assetIndexerMgr.GetSeqMgr()
	if seq == nil {
		return nil, errDevBTCNativeMUnavailable
	}
	producer, approver, _, err := seq.POSMiningInfo(block.MsgBlock().Transactions[0], int(block.Height()))
	if err != nil || producer != approver || proposal && approver != bootstrap {
		return nil, errDevBTCNativeMUnavailable
	}
	node := b.index.LookupNode(&hash)
	if node == nil {
		node = newBlockNode(&block.MsgBlock().Header, parent)
	} else if node.parent != parent || node.height != block.Height() || b.index.NodeStatus(node).KnownInvalid() || proposal {
		return nil, errDevBTCNativeMUnavailable
	}
	view, stxos, err := b.checkDevMToTScratch(node, block, member, prepared.raw[prepared.loc.TxStart:prepared.loc.TxStart+prepared.loc.TxLen], host, registration)
	if err != nil {
		b.releaseContractPostState(block.Hash())
		return nil, err
	}
	defer b.releaseContractPostState(&hash)
	if proposal {
		// Use the actual Bootstrap signature over the stock approval message.
		// Only the coinbase's second witness item changes; FF is kept exact.
		if err := cutoff.Err(); err != nil {
			return nil, err
		}
		original := block.MsgBlock()
		approved := original.Copy()
		sig, err := sign(scommon.POSApprovalMessage(b.chainParams.Net, block.Height(), hash))
		if err != nil {
			return nil, err
		}
		in := approved.Transactions[0].TxIn[0]
		in.Witness = append(in.Witness, bytes.Clone(sig))
		block = btcutil.NewBlock(approved)
		block.SetHeight(parentHeight + 1)
		if err := b.CheckDevXAPStoredProposal(approved, original); err != nil {
			return nil, err
		}
	}
	if err := b.checkBlockContextFor(block, parent, BFNone, false); err != nil {
		return nil, err
	}
	committedBytes, err := block.Bytes()
	if err != nil {
		return nil, err
	}
	out, err := serializeStoredNativeT(member.MsgTx().TxOut[0], block.Height(), false)
	if err != nil {
		return nil, err
	}
	journal, err := serializeSpendJournalEntryWithNativeM(stxos, b.devBTCNativeM.encodeStoredNativeM)
	if err != nil {
		return nil, err
	}
	commit := &devMToTCommit{view: view, record: devMToTRecord{scope: b.devBTCNativeM.scope,
		block: hash, parent: parentHash, host: host, registration: registration,
		spend: prepared.id, witness: prepared.witnessID, rawHash: chainhash.HashH(committedBytes),
		outputHash: chainhash.HashH(out), journalHash: chainhash.HashH(journal)}}
	if err := cutoff.Err(); err != nil {
		return nil, err
	}
	if !time.Now().Before(prepared.validUntil) || b.BestSnapshot() != prepared.best || b.assetIndexerMgr.GetSeqMgr() != seq ||
		!b.assetIndexerMgr.InternalTipReady(int(parentHeight), &parentHash) {
		return nil, nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
	}
	if err := b.connectBlockWithMToT(node, block, stxos, nil, nil, commit); err != nil {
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

// checkDevMToTScratch runs only after same-FF proof and key-path ownership.
// No network, generic legacy override, or cache mutation is performed here.
func (b *BlockChain) checkDevMToTScratch(node *blockNode, block *btcutil.Block, member *btcutil.Tx,
	verifiedFull []byte, host, registration chainhash.Hash) (*UtxoViewpoint, []SpentTxOut, error) {
	view := NewUtxoViewpoint()
	view.SetBestHash(&node.parent.hash)
	var origin *devBTCNativeMOperation
	if err := b.db.View(func(dbTx database.Tx) error {
		if err := checkNativeXAPDurableParent(dbTx, node.parent); err != nil {
			return err
		}
		var err error
		origin, err = b.dbDevMToTOrigin(dbTx, node.parent, host, registration)
		if err != nil {
			return err
		}
		if row, err := dbReadDevMToTRecord(dbTx); err != nil || row != nil {
			if err != nil {
				return err
			}
			return devBTCNativeMCorruption("native M to T commit already exists at its parent")
		}
		reader, err := b.nativeXAPParentUTXOs(dbTx, b.devBTCNativeM)
		if err != nil {
			return err
		}
		rows, err := reader.loadInputs(view, member.MsgTx(), node.height)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.NativeT {
				return ruleError(ErrBadTxInput, "native M to T cannot consume a transparent native asset")
			}
		}
		for _, tx := range block.Transactions() {
			if err := reader.checkOutputs(tx); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	tx := member.MsgTx()
	undo := []SpentTxOut{view.LookupEntry(tx.TxIn[0].PreviousOutPoint).spentOutput(),
		view.LookupEntry(tx.TxIn[1].PreviousOutPoint).spentOutput()}
	if err := checkDevMToTUndo(b.devBTCNativeM, origin, tx, undo, b.chainParams.CoinbaseMaturity); err != nil {
		return nil, nil, err
	}
	m := b.devBTCNativeM
	slots := nativeSpendLocalSlots(tx, m.mStorage.spendChainSlot)
	id := origin.receipt.outpoint()
	var accepted *nativeXAPParentSnapshot
	err := b.db.View(func(dbTx database.Tx) error {
		var err error
		accepted, err = b.nativeXAPParentSnapshotFromView(dbTx, node.parent, m.target, view, tx.TxIn, []nativeXAPAcceptedPrevious{{
			original: nativeXAPOriginal{outpoint: id, birth: m.target, spendChain: m.target.ExecChain,
				hostTxID: id.Hash, height: uint32(origin.receipt.height), blockHash: origin.receipt.block},
			output: *origin.outputs[id.Index],
		}}, nil, slots)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	prepared, err := prepareNativeXAPInputs(node.parent, view, m.target, tx.TxIn, accepted, b.chainParams, slots)
	if err != nil {
		return nil, nil, err
	}
	fee, err := devMToTSatFee(tx, undo[1].Amount)
	if err != nil {
		return nil, nil, err
	}
	reward, ok := addNativeXAPSatValue(CalcBlockSubsidy(node.height, b.chainParams), fee)
	if !ok {
		return nil, nil, ruleError(ErrBadCoinbaseValue, "native M to T coinbase reward is out of range")
	}
	coinbase := block.MsgBlock().Transactions[0]
	if err := checkCoinbaseFees(coinbase, reward, nil); err != nil {
		return nil, nil, err
	}
	var payout int64
	for _, out := range coinbase.TxOut {
		payout += out.Value // stock coinbase transaction sanity checked the amount bounds
	}
	if payout != reward {
		return nil, nil, ruleError(ErrBadCoinbaseValue, "controlled native M to T reward must include the actual fee")
	}
	checked, err := view.prepareVerifiedNativeXAPSpend(block.Transactions()[1], verifiedFull, node.height, slots, prepared, fee, nil)
	if err != nil {
		return nil, nil, err
	}
	stxos, err := b.connectVerifiedNativeXAPBlock(node, block, view, []*nativeXAPCheckedSpend{checked})
	if err != nil {
		return nil, nil, err
	}
	return view, stxos, nil
}

func (b *BlockChain) readDevMToTBlock(ctx context.Context, parent, host, registration, hash chainhash.Hash,
	raw []byte, proposal bool) (*btcutil.Block, error) {
	if b == nil || ctx == nil || len(raw) == 0 || len(raw) > wire.MaxBlockPayload {
		return nil, errDevBTCNativeMUnavailable
	}
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()
	if b.posDurabilityErr != nil {
		return nil, b.posDurabilityErr
	}
	node := b.index.LookupNode(&hash)
	if node == nil || !b.bestChain.Contains(node) {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if node.height != devMToTHeight || node.parent == nil || node.parent.hash != parent {
		return nil, errDevBTCNativeMUnavailable
	}
	var stored *btcutil.Block
	if err := b.db.View(func(dbTx database.Tx) error {
		r, err := dbReadDevMToTRecord(dbTx)
		if err != nil {
			return err
		}
		if r == nil || r.host != host || r.registration != registration || r.block != hash {
			return errDevBTCNativeMUnavailable
		}
		if err := checkNativeXAPDurableParent(dbTx, b.bestChain.Tip()); err != nil {
			return err
		}
		stored, err = dbFetchOwnedDevBTCNativeMBlock(dbTx, &hash)
		if err != nil {
			return err
		}
		stored.SetHeight(node.height)
		return b.dbCheckDevMToTCommit(dbTx, node, stored, nil, node == b.bestChain.Tip())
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
	} else if storedRaw, err := stored.Bytes(); err != nil || !bytes.Equal(raw, storedRaw) {
		return nil, errDevBTCNativeMUnavailable
	}
	return stored, ctx.Err()
}
