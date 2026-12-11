//go:build rpctest && (darwin || linux)

package blockchain

import (
	"bytes"
	"context"
	"math"
	"time"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/wire"
)

// devMToTPreparedBlock records one successful, non-admitting preparation.
// The owned raw block and its actual FF slot must be rebound before any use
// under chainLock. This does not authorize a spend or establish validity of
// the candidate's native sats, sequence locks, contract state or UTXO effects.
type devMToTPreparedBlock struct {
	raw                               []byte
	loc                               wire.TxLoc
	parent, hash, host, id, witnessID   chainhash.Hash
	parentHeight                       int32
	proposal                           bool
	best                               *BestState
	validUntil                         time.Time
}

// prepareDevMToTBlock is deliberately limited to one real FF at slot one,
// following a stock coinbase. The caller selects proposal (one nonce item)
// or final (nonce and Bootstrap approval); the witness never selects the mode.
// The exact whole block, rather than a caller's decoded transaction, binds the
// preparation. No generic validation, status or storage path calls this yet.
func (b *BlockChain) prepareDevMToTBlock(ctx context.Context, parentHeight int32,
	parentHash, host, blockHash chainhash.Hash, raw []byte, proposal bool) (*devMToTPreparedBlock, error) {

	if b == nil || b.devBTCNativeM == nil || b.chainParams == nil {
		return nil, errDevBTCNativeMDisabled
	}
	m, params := b.devBTCNativeM, b.chainParams
	if m.mode != wire.PrivacyModeSemi || m.firstHeight != devBTCNativeStockPOSV2Height ||
		m.version != wire.TxVersion || params.Net != wire.RegNet || params.GenesisHash == nil ||
		*params.GenesisHash != *chaincfg.RegressionNetParams.GenesisHash ||
		params.POSV2Height != devBTCNativeStockPOSV2Height {
		return nil, errDevBTCNativeMDisabled
	}
	if _, ok := m.source.(*devNativeMBridgeSource); !ok || ctx == nil ||
		parentHeight <= m.firstHeight || parentHeight == math.MaxInt32 ||
		parentHash == (chainhash.Hash{}) || host == (chainhash.Hash{}) || blockHash == (chainhash.Hash{}) ||
		len(raw) == 0 || len(raw) > wire.MaxBlockPayload {
		return nil, errDevBTCNativeMUnavailable
	}
	work, cancel := context.WithTimeout(ctx, devXAPCombinedPreparationTimeout)
	defer cancel()
	if err := work.Err(); err != nil {
		return nil, err
	}

	owned := bytes.Clone(raw)
	block, err := btcutil.NewBlockFromBytes(owned)
	if err != nil {
		return nil, err
	}
	msg := block.MsgBlock()
	if msg.Header.PrevBlock != parentHash || msg.BlockHash() != blockHash || *block.Hash() != blockHash {
		return nil, errDevBTCNativeMUnavailable
	}
	block.SetHeight(parentHeight + 1)
	txs := block.Transactions()
	if len(txs) != 2 || txs[0].MsgTx().IsNativeXAP() || !IsCoinBase(txs[0]) ||
		!txs[1].MsgTx().IsNativeXAPSemiSpend() || IsCoinBase(txs[1]) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	if err := CheckTransactionSanity(txs[0]); err != nil {
		return nil, err
	}
	if err := CheckBlockHeaderSanity(&msg.Header, params.PowLimit, b.timeSource, BFNone); err != nil {
		return nil, err
	}
	witnessItems := 2
	if proposal {
		witnessItems = 1
	}
	if len(txs[0].MsgTx().TxIn[0].Witness) != witnessItems || msg.SerializeSizeStripped() > MaxBlockBaseSize {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	locs, err := block.TxLoc()
	if err != nil || len(locs) != 2 {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	loc := locs[1]
	if loc.TxStart < 0 || loc.TxStart > len(owned) || loc.TxLen <= 0 || loc.TxLen > len(owned)-loc.TxStart {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	ff := owned[loc.TxStart : loc.TxStart+loc.TxLen]
	full, err := wire.ParseNativeXAPSemiSpendFull(ff, m.target, m.version, devMToTFullLimit)
	if err != nil {
		return nil, err
	}
	id, witnessID := full.TxID(), full.WitnessID()
	if id == (chainhash.Hash{}) || witnessID == (chainhash.Hash{}) || *txs[1].Hash() != id ||
		*txs[1].WitnessHash() != witnessID || *txs[0].Hash() == id || !bytes.Equal(ff, full.FullBytes()) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	var canonical bytes.Buffer
	if err := msg.Serialize(&canonical); err != nil || !bytes.Equal(canonical.Bytes(), owned) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}

	best, err := b.repinDevMToTBlock(work, block, owned, parentHeight, parentHash, blockHash, nil, proposal)
	if err != nil {
		return nil, err
	}
	// This single check uses the actual local ownership path and protected
	// proof service. No chain, database, asset index or miner lock spans it.
	proofErr := b.CheckDevNativeMToTHandoff(work, parentHeight, parentHash, host, ff)
	if _, err := b.repinDevMToTBlock(work, block, owned, parentHeight, parentHash, blockHash, best, proposal); err != nil {
		return nil, err
	}
	if proofErr != nil {
		return nil, proofErr
	}
	until, _ := work.Deadline()
	return &devMToTPreparedBlock{raw: owned, loc: loc, parent: parentHash, hash: blockHash,
		host: host, id: id, witnessID: witnessID, parentHeight: parentHeight, proposal: proposal,
		best: best, validUntil: until}, nil
}

func (b *BlockChain) repinDevMToTBlock(ctx context.Context, block *btcutil.Block, raw []byte,
	parentHeight int32, parentHash, blockHash chainhash.Hash, expected *BestState, proposal bool) (*BestState, error) {

	// The stock Context checks update deployment caches and require the
	// writer lock. This is only the local ready-parent path, not a repair
	// operation or a call to any outside checker.
	b.chainLock.Lock()
	defer b.chainLock.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	parent, err := b.nativeXAPLiveParentLocked(parentHeight, parentHash)
	if err != nil {
		return nil, err
	}
	best := b.BestSnapshot()
	if expected != nil && best != expected {
		return nil, nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
	}
	if b.assetIndexerMgr == nil || b.assetIndexReadiness != b.assetIndexerMgr ||
		!b.assetIndexerMgr.InternalTipReady(int(parentHeight), &parentHash) || b.assetIndexerMgr.GetSeqMgr() == nil {
		return nil, AssetIndexerNotReadyError{TargetHeight: int(parentHeight), TargetHash: parentHash}
	}
	if err := b.db.View(func(dbTx database.Tx) error {
		if err := checkNativeXAPDurableParent(dbTx, parent); err != nil {
			return err
		}
		have, err := dbTx.HasBlock(&blockHash)
		if err != nil || !have {
			return err
		}
		// A retry of a saved approval must use its exact final bytes, not
		// a fresh signature or an unsigned alternate sharing its header.
		if proposal {
			return errDevBTCNativeMUnavailable
		}
		stored, err := dbTx.FetchBlock(&blockHash)
		if err != nil {
			return err
		}
		if !bytes.Equal(stored, raw) {
			return errDevBTCNativeMUnavailable
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if err := b.checkBlockContextFor(block, parent, BFNone, proposal); err != nil {
		return nil, err
	}
	return best, ctx.Err()
}
