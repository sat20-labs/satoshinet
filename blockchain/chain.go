// Copyright (c) 2013-2018 The btcsuite developers
// Copyright (c) 2015-2018 The Decred developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"bytes"
	"container/list"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/sat20-labs/satoshinet/anchortx"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	contractframework "github.com/sat20-labs/satoshinet/contract/framework"
	"github.com/sat20-labs/satoshinet/database"
	scommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/indexer/indexer"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

const (
	// maxOrphanBlocks is the maximum number of orphan blocks that can be
	// queued.
	maxOrphanBlocks = 100
)

// BlockLocator is used to help locate a specific block.  The algorithm for
// building the block locator is to add the hashes in reverse order until
// the genesis block is reached.  In order to keep the list of locator hashes
// to a reasonable number of entries, first the most recent previous 12 block
// hashes are added, then the step is doubled each loop iteration to
// exponentially decrease the number of hashes as a function of the distance
// from the block being located.
//
// For example, assume a block chain with a side chain as depicted below:
//
//	genesis -> 1 -> 2 -> ... -> 15 -> 16  -> 17  -> 18
//	                              \-> 16a -> 17a
//
// The block locator for block 17a would be the hashes of blocks:
// [17a 16a 15 14 13 12 11 10 9 8 7 6 4 genesis]
type BlockLocator []*chainhash.Hash

// orphanBlock represents a block that we don't yet have the parent for.  It
// is a normal block plus an expiration time to prevent caching the orphan
// forever.
type orphanBlock struct {
	block      *btcutil.Block
	expiration time.Time
}

// BestState houses information about the current best block and other info
// related to the state of the main chain as it exists from the point of view of
// the current best block.
//
// The BestSnapshot method can be used to obtain access to this information
// in a concurrent safe manner and the data will not be changed out from under
// the caller when chain state changes occur as the function name implies.
// However, the returned snapshot must be treated as immutable since it is
// shared by all callers.
type BestState struct {
	Hash        chainhash.Hash // The hash of the block.
	Height      int32          // The height of the block.
	RecvTime    int64          // 本地接收到该区块时的时间，内存数据，不持久
	Bits        uint32         // The difficulty bits of the block.
	BlockSize   uint64         // The size of the block.
	BlockWeight uint64         // The weight of the block.
	NumTxns     uint64         // The number of txns in the block.
	TotalTxns   uint64         // The total number of txns in the chain.
	MedianTime  time.Time      // Median time as per CalcPastMedianTime.
}

// newBestState returns a new best stats instance for the given parameters.
func newBestState(node *blockNode, blockSize, blockWeight, numTxns,
	totalTxns uint64, medianTime time.Time) *BestState {

	return &BestState{
		Hash:        node.hash,
		Height:      node.height,
		RecvTime:    time.Now().Unix(),
		Bits:        node.bits,
		BlockSize:   blockSize,
		BlockWeight: blockWeight,
		NumTxns:     numTxns,
		TotalTxns:   totalTxns,
		MedianTime:  medianTime,
	}
}

// BlockChain provides functions for working with the bitcoin block chain.
// It includes functionality such as rejecting duplicate blocks, ensuring blocks
// follow all rules, orphan handling, checkpoint handling, and best chain
// selection with reorganization.
type BlockChain struct {
	plan planConfig
	// The following fields are set when the instance is created and can't
	// be changed afterwards, so there is no need to protect them with a
	// separate mutex.
	checkpoints            []chaincfg.Checkpoint
	checkpointsByHeight    map[int32]*chaincfg.Checkpoint
	db                     database.DB
	chainParams            *chaincfg.Params
	timeSource             MedianTimeSource
	sigCache               *txscript.SigCache
	indexManager           IndexManager
	assetIndexerMgr        *indexer.IndexerMgr
	assetIndexReadiness    AssetIndexReadiness
	contractBlockValidator ContractBlockValidator
	contractStateManager   ContractStateManager
	hashCache              *txscript.HashCache
	interrupt              <-chan struct{}
	validationCache        *blockValidationCache
	devXAPCombined         *devXAPCombinedContext
	devBTCNativeM          *devBTCNativeMContext
	posDurabilityErr       error // chainLock; failed durable commit requires restart/repair

	// The following fields are calculated based upon the provided chain
	// parameters.  They are also set when the instance is created and
	// can't be changed afterwards, so there is no need to protect them with
	// a separate mutex.
	minRetargetTimespan int64 // target timespan / adjustment factor
	maxRetargetTimespan int64 // target timespan * adjustment factor
	blocksPerRetarget   int32 // target timespan / target time per block

	// chainLock protects concurrent access to the vast majority of the
	// fields in this struct below this point.
	chainLock sync.RWMutex

	// pruneTarget is the size in bytes the database targets for when the node
	// is pruned.
	pruneTarget uint64

	// These fields are related to the memory block index.  They both have
	// their own locks, however they are often also protected by the chain
	// lock to help prevent logic races when blocks are being processed.
	//
	// index houses the entire block index in memory.  The block index is
	// a tree-shaped structure.
	//
	// bestChain tracks the current active chain by making use of an
	// efficient chain view into the block index.
	index     *blockIndex
	bestChain *chainView

	// The UTXO state holds a cached view of the UTXO state of the chain.
	// It is protected by the chain lock.
	utxoCache *utxoCache

	// These fields are related to handling of orphan blocks.  They are
	// protected by a combination of the chain lock and the orphan lock.
	orphanLock   sync.RWMutex
	orphans      map[chainhash.Hash]*orphanBlock
	prevOrphans  map[chainhash.Hash][]*orphanBlock
	oldestOrphan *orphanBlock

	// These fields are related to checkpoint handling.  They are protected
	// by the chain lock.
	nextCheckpoint *chaincfg.Checkpoint
	checkpointNode *blockNode

	// The state is used as a fairly efficient way to cache information
	// about the current best chain state that is returned to callers when
	// requested.  It operates on the principle of MVCC such that any time a
	// new block becomes the best block, the state pointer is replaced with
	// a new struct and the old state is left untouched.  In this way,
	// multiple callers can be pointing to different best chain states.
	// This is acceptable for most callers because the state is only being
	// queried at a specific point in time.
	//
	// In addition, some of the fields are stored in the database so the
	// chain state can be quickly reconstructed on load.
	stateLock     sync.RWMutex
	stateSnapshot *BestState
	tipHeight     int

	// The following caches are used to efficiently keep track of the
	// current deployment threshold state of each rule change deployment.
	//
	// This information is stored in the database so it can be quickly
	// reconstructed on load.
	//
	// deploymentCaches caches the current deployment threshold state for
	// blocks in each of the actively defined deployments.
	deploymentCaches []thresholdStateCache

	// The notifications field stores a slice of callbacks to be executed on
	// certain blockchain events.
	notificationsLock sync.RWMutex
	notifications     []NotificationCallback

	onBlockConnected func(int32)
}

// HaveBlock returns whether or not the chain instance has the block represented
// by the passed hash.  This includes checking the various places a block can
// be like part of the main chain, on a side chain, or in the orphan pool.
//
// This function is safe for concurrent access.
func (b *BlockChain) HaveBlock(hash *chainhash.Hash) (bool, error) {
	// An interrupted POS canonical commit is stored, but ordinary inventory
	// must request it again so ProcessBlock can complete its recovery.
	b.chainLock.RLock()
	recoverable := b.recoverablePOSNodeLocked(b.index.LookupNode(hash))
	b.chainLock.RUnlock()
	if recoverable {
		return false, nil
	}
	if hash != nil {
		if _, rejected := b.rejectedBlockError(*hash); rejected {
			return true, nil
		}
	}
	exists, err := b.blockExists(hash)
	if err != nil {
		return false, err
	}
	return exists || b.IsKnownOrphan(hash), nil
}

// IsKnownOrphan returns whether the passed hash is currently a known orphan.
// Keep in mind that only a limited number of orphans are held onto for a
// limited amount of time, so this function must not be used as an absolute
// way to test if a block is an orphan block.  A full block (as opposed to just
// its hash) must be passed to ProcessBlock for that purpose.  However, calling
// ProcessBlock with an orphan that already exists results in an error, so this
// function provides a mechanism for a caller to intelligently detect *recent*
// duplicate orphans and react accordingly.
//
// This function is safe for concurrent access.
func (b *BlockChain) IsKnownOrphan(hash *chainhash.Hash) bool {
	// Protect concurrent access.  Using a read lock only so multiple
	// readers can query without blocking each other.
	b.orphanLock.RLock()
	_, exists := b.orphans[*hash]
	b.orphanLock.RUnlock()

	return exists
}

// GetOrphanRoot returns the head of the chain for the provided hash from the
// map of orphan blocks.
//
// This function is safe for concurrent access.
func (b *BlockChain) GetOrphanRoot(hash *chainhash.Hash) *chainhash.Hash {
	// Protect concurrent access.  Using a read lock only so multiple
	// readers can query without blocking each other.
	b.orphanLock.RLock()
	defer b.orphanLock.RUnlock()

	// Keep looping while the parent of each orphaned block is
	// known and is an orphan itself.
	orphanRoot := hash
	prevHash := hash
	for {
		orphan, exists := b.orphans[*prevHash]
		if !exists {
			break
		}
		orphanRoot = prevHash
		prevHash = &orphan.block.MsgBlock().Header.PrevBlock
	}

	return orphanRoot
}

// removeOrphanBlock removes the passed orphan block from the orphan pool and
// previous orphan index.
func (b *BlockChain) removeOrphanBlock(orphan *orphanBlock) {
	// Protect concurrent access.
	b.orphanLock.Lock()
	defer b.orphanLock.Unlock()

	// Remove the orphan block from the orphan pool.
	orphanHash := orphan.block.Hash()
	delete(b.orphans, *orphanHash)

	// Remove the reference from the previous orphan index too.  An indexing
	// for loop is intentionally used over a range here as range does not
	// reevaluate the slice on each iteration nor does it adjust the index
	// for the modified slice.
	prevHash := &orphan.block.MsgBlock().Header.PrevBlock
	orphans := b.prevOrphans[*prevHash]
	for i := 0; i < len(orphans); i++ {
		hash := orphans[i].block.Hash()
		if hash.IsEqual(orphanHash) {
			copy(orphans[i:], orphans[i+1:])
			orphans[len(orphans)-1] = nil
			orphans = orphans[:len(orphans)-1]
			i--
		}
	}
	b.prevOrphans[*prevHash] = orphans

	// Remove the map entry altogether if there are no longer any orphans
	// which depend on the parent hash.
	if len(b.prevOrphans[*prevHash]) == 0 {
		delete(b.prevOrphans, *prevHash)
	}
}

// addOrphanBlock adds the passed block (which is already determined to be
// an orphan prior calling this function) to the orphan pool.  It lazily cleans
// up any expired blocks so a separate cleanup poller doesn't need to be run.
// It also imposes a maximum limit on the number of outstanding orphan
// blocks and will remove the oldest received orphan block if the limit is
// exceeded.
func (b *BlockChain) addOrphanBlock(block *btcutil.Block) {
	// Remove expired orphan blocks.
	for _, oBlock := range b.orphans {
		if time.Now().After(oBlock.expiration) {
			b.removeOrphanBlock(oBlock)
			continue
		}

		// Update the oldest orphan block pointer so it can be discarded
		// in case the orphan pool fills up.
		if b.oldestOrphan == nil || oBlock.expiration.Before(b.oldestOrphan.expiration) {
			b.oldestOrphan = oBlock
		}
	}

	// Limit orphan blocks to prevent memory exhaustion.
	if len(b.orphans)+1 > maxOrphanBlocks {
		// Remove the oldest orphan to make room for the new one.
		b.removeOrphanBlock(b.oldestOrphan)
		b.oldestOrphan = nil
	}

	// Protect concurrent access.  This is intentionally done here instead
	// of near the top since removeOrphanBlock does its own locking and
	// the range iterator is not invalidated by removing map entries.
	b.orphanLock.Lock()
	defer b.orphanLock.Unlock()

	// Insert the block into the orphan map with an expiration time
	// 1 hour from now.
	expiration := time.Now().Add(time.Hour)
	oBlock := &orphanBlock{
		block:      block,
		expiration: expiration,
	}
	b.orphans[*block.Hash()] = oBlock

	// Add to previous hash lookup index for faster dependency lookups.
	prevHash := &block.MsgBlock().Header.PrevBlock
	b.prevOrphans[*prevHash] = append(b.prevOrphans[*prevHash], oBlock)
}

// SequenceLock represents the converted relative lock-time in seconds, and
// absolute block-height for a transaction input's relative lock-times.
// According to SequenceLock, after the referenced input has been confirmed
// within a block, a transaction spending that input can be included into a
// block either after 'seconds' (according to past median time), or once the
// 'BlockHeight' has been reached.
type SequenceLock struct {
	Seconds     int64
	BlockHeight int32
}

// CalcSequenceLock computes a relative lock-time SequenceLock for the passed
// transaction using the passed UtxoViewpoint to obtain the past median time
// for blocks in which the referenced inputs of the transactions were included
// within. The generated SequenceLock lock can be used in conjunction with a
// block height, and adjusted median block time to determine if all the inputs
// referenced within a transaction have reached sufficient maturity allowing
// the candidate transaction to be included in a block.
//
// This function is safe for concurrent access.
func (b *BlockChain) CalcSequenceLock(tx *btcutil.Tx, utxoView *UtxoViewpoint, mempool bool) (*SequenceLock, error) {
	b.chainLock.Lock()
	defer b.chainLock.Unlock()

	return b.calcSequenceLock(b.bestChain.Tip(), tx, utxoView, mempool)
}

// calcSequenceLock computes the relative lock-times for the passed
// transaction. See the exported version, CalcSequenceLock for further details.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) calcSequenceLock(node *blockNode, tx *btcutil.Tx, utxoView *UtxoViewpoint, mempool bool) (*SequenceLock, error) {
	// A value of -1 for each relative lock type represents a relative time
	// lock value that will allow a transaction to be included in a block
	// at any given height or time. This value is returned as the relative
	// lock time in the case that BIP 68 is disabled, or has not yet been
	// activated.
	sequenceLock := &SequenceLock{Seconds: -1, BlockHeight: -1}

	// The sequence locks semantics are always active for transactions
	// within the mempool.
	csvSoftforkActive := mempool

	// If we're performing block validation, then we need to query the BIP9
	// state.
	if !csvSoftforkActive {
		// Obtain the latest BIP9 version bits state for the
		// CSV-package soft-fork deployment. The adherence of sequence
		// locks depends on the current soft-fork state.
		csvState, err := b.deploymentState(node.parent, chaincfg.DeploymentCSV)
		if err != nil {
			return nil, err
		}
		csvSoftforkActive = csvState == ThresholdActive
	}

	// If the transaction's version is less than 2, and BIP 68 has not yet
	// been activated then sequence locks are disabled. Additionally,
	// sequence locks don't apply to coinbase transactions Therefore, we
	// return sequence lock values of -1 indicating that this transaction
	// can be included within a block at any given height or time.
	mTx := tx.MsgTx()
	sequenceLockActive := uint32(mTx.Version) >= 2 && csvSoftforkActive
	if !sequenceLockActive || IsCoinBase(tx) {
		return sequenceLock, nil
	}

	// Grab the next height from the PoV of the passed blockNode to use for
	// inputs present in the mempool.
	nextHeight := node.height + 1

	for txInIndex, txIn := range mTx.TxIn {
		utxo := utxoView.LookupEntry(txIn.PreviousOutPoint)
		if utxo == nil {
			str := fmt.Sprintf("output %v referenced from "+
				"transaction %s:%d either does not exist or "+
				"has already been spent", txIn.PreviousOutPoint,
				tx.Hash(), txInIndex)
			return sequenceLock, ruleError(ErrMissingTxOut, str)
		}

		// If the input height is set to the mempool height, then we
		// assume the transaction makes it into the next block when
		// evaluating its sequence blocks.
		inputHeight := utxo.BlockHeight()
		if inputHeight == 0x7fffffff {
			inputHeight = nextHeight
		}

		// Given a sequence number, we apply the relative time lock
		// mask in order to obtain the time lock delta required before
		// this input can be spent.
		sequenceNum := txIn.Sequence
		relativeLock := int64(sequenceNum & wire.SequenceLockTimeMask)

		switch {
		// Relative time locks are disabled for this input, so we can
		// skip any further calculation.
		case sequenceNum&wire.SequenceLockTimeDisabled == wire.SequenceLockTimeDisabled:
			continue
		case sequenceNum&wire.SequenceLockTimeIsSeconds == wire.SequenceLockTimeIsSeconds:
			// This input requires a relative time lock expressed
			// in seconds before it can be spent.  Therefore, we
			// need to query for the block prior to the one in
			// which this input was included within so we can
			// compute the past median time for the block prior to
			// the one which included this referenced output.
			prevInputHeight := inputHeight - 1
			if prevInputHeight < 0 {
				prevInputHeight = 0
			}
			blockNode := node.Ancestor(prevInputHeight)
			medianTime := CalcPastMedianTime(blockNode)

			// Time based relative time-locks as defined by BIP 68
			// have a time granularity of RelativeLockSeconds, so
			// we shift left by this amount to convert to the
			// proper relative time-lock. We also subtract one from
			// the relative lock to maintain the original lockTime
			// semantics.
			timeLockSeconds := (relativeLock << wire.SequenceLockTimeGranularity) - 1
			timeLock := medianTime.Unix() + timeLockSeconds
			if timeLock > sequenceLock.Seconds {
				sequenceLock.Seconds = timeLock
			}
		default:
			// The relative lock-time for this input is expressed
			// in blocks so we calculate the relative offset from
			// the input's height as its converted absolute
			// lock-time. We subtract one from the relative lock in
			// order to maintain the original lockTime semantics.
			blockHeight := inputHeight + int32(relativeLock-1)
			if blockHeight > sequenceLock.BlockHeight {
				sequenceLock.BlockHeight = blockHeight
			}
		}
	}

	return sequenceLock, nil
}

// LockTimeToSequence converts the passed relative locktime to a sequence
// number in accordance to BIP-68.
// See: https://github.com/bitcoin/bips/blob/master/bip-0068.mediawiki
//   - (Compatibility)
func LockTimeToSequence(isSeconds bool, locktime uint32) uint32 {
	// If we're expressing the relative lock time in blocks, then the
	// corresponding sequence number is simply the desired input age.
	if !isSeconds {
		return locktime
	}

	// Set the 22nd bit which indicates the lock time is in seconds, then
	// shift the locktime over by 9 since the time granularity is in
	// 512-second intervals (2^9). This results in a max lock-time of
	// 33,553,920 seconds, or 1.1 years.
	return wire.SequenceLockTimeIsSeconds |
		locktime>>wire.SequenceLockTimeGranularity
}

// getReorganizeNodes finds the fork point between the main chain and the passed
// node and returns a list of block nodes that would need to be detached from
// the main chain and a list of block nodes that would need to be attached to
// the fork point (which will be the end of the main chain after detaching the
// returned list of block nodes) in order to reorganize the chain such that the
// passed node is the new end of the main chain.  The lists will be empty if the
// passed node is not on a side chain.
//
// This function may modify node statuses in the block index without flushing.
//
// This function MUST be called with the chain state lock held (for reads).
func (b *BlockChain) getReorganizeNodes(node *blockNode) (*list.List, *list.List) {
	attachNodes := list.New()
	detachNodes := list.New()

	// Do not reorganize to a known invalid chain. Ancestors deeper than the
	// direct parent are checked below but this is a quick check before doing
	// more unnecessary work.
	if b.index.NodeStatus(node.parent).KnownInvalid() {
		b.index.SetStatusFlags(node, statusInvalidAncestor)
		return detachNodes, attachNodes
	}

	// Find the fork point (if any) adding each block to the list of nodes
	// to attach to the main tree.  Push them onto the list in reverse order
	// so they are attached in the appropriate order when iterating the list
	// later.
	forkNode := b.bestChain.FindFork(node)
	invalidChain := false
	for n := node; n != nil && n != forkNode; n = n.parent {
		if b.index.NodeStatus(n).KnownInvalid() {
			invalidChain = true
			break
		}
		attachNodes.PushFront(n)
	}

	// If any of the node's ancestors are invalid, unwind attachNodes, marking
	// each one as invalid for future reference.
	if invalidChain {
		var next *list.Element
		for e := attachNodes.Front(); e != nil; e = next {
			next = e.Next()
			n := attachNodes.Remove(e).(*blockNode)
			b.index.SetStatusFlags(n, statusInvalidAncestor)
		}
		return detachNodes, attachNodes
	}

	// Start from the end of the main chain and work backwards until the
	// common ancestor adding each block to the list of nodes to detach from
	// the main chain.
	for n := b.bestChain.Tip(); n != nil && n != forkNode; n = n.parent {
		detachNodes.PushBack(n)
	}

	return detachNodes, attachNodes
}

// connectBlock handles connecting the passed node/block to the end of the main
// (best) chain.
//
// Passing in a utxo view is optional.  If the passed in utxo view is nil,
// connectBlock will assume that the utxo cache has already connected all the
// txs in the block being connected.
// If a utxo view is passed in, this passed utxo view must have all referenced
// txos the block spends marked as spent and all of the new txos the block creates
// added to it.
//
// The passed stxos slice must be populated with all of the information for the
// spent txos.  This approach is used because the connection validation that
// must happen prior to calling this function requires the same details, so
// it would be inefficient to repeat it.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) connectBlock(node *blockNode, block *btcutil.Block,
	stxos []SpentTxOut, anchorTxInfos []AnchorTxInfo, xap *devXAPCombinedBlock) error {

	return b.connectBlockWithMToT(node, block, stxos, anchorTxInfos, xap, nil)
}

// The controlled M spend provides a completely checked local scratch view.
// It does not use a generic input exception, FastAdd or a KnownValid flag.
func (b *BlockChain) connectBlockWithMToT(node *blockNode, block *btcutil.Block,
	stxos []SpentTxOut, anchorTxInfos []AnchorTxInfo, xap *devXAPCombinedBlock, mToT *devMToTCommit) error {

	return b.connectBlockWithDevSpends(node, block, stxos, anchorTxInfos, xap, mToT, nil)
}

func (b *BlockChain) connectBlockWithDevSpends(node *blockNode, block *btcutil.Block,
	stxos []SpentTxOut, anchorTxInfos []AnchorTxInfo, xap *devXAPCombinedBlock, mToT *devMToTCommit, td3 *devTD3Commit) error {

	return b.connectBlockWithTypedSpends(node, block, stxos, anchorTxInfos, xap, mToT, td3, nil, nil)
}

func (b *BlockChain) connectBlockWithTypedSpends(node *blockNode, block *btcutil.Block,
	stxos []SpentTxOut, anchorTxInfos []AnchorTxInfo, xap *devXAPCombinedBlock, mToT *devMToTCommit, td3 *devTD3Commit,
	ethLocal *devETHNativeTLocalCommit, registrationView *UtxoViewpoint) error {

	// Make sure it's extending the end of the best chain.
	prevHash := &block.MsgBlock().Header.PrevBlock
	if !prevHash.IsEqual(&b.bestChain.Tip().hash) {
		return AssertError("connectBlock must be called with a block " +
			"that extends the main chain")
	}

	// The validated observation has just been consumed in connectBestChain,
	// before UTXO cache effects. Do not begin a source retry after mutation.
	if xap != nil && (xap.hash != node.hash || xap.parent != *prevHash) {
		return b.posStorageError(node.height, AssertError("development XAP admission does not match block commit"))
	}
	if registrationView != nil && (!xap.hasNativeEffects() || mToT != nil || td3 != nil || ethLocal != nil ||
		!b.chainParams.POSV2Active(node.height) && !xap.hasItems()) {
		return AssertError("invalid native registration execution view")
	}
	if ethLocal != nil {
		member, err := devETHNativeTLocalMember(block)
		if !b.isDevETHNativeTLocalBlock(block) || td3 != nil || mToT != nil || xap != nil ||
			len(anchorTxInfos) != 0 || node.height != devETHNativeTLocalHeight || ethLocal.view == nil ||
			b.devBTCNativeM == nil ||
			ethLocal.record.scope != b.devBTCNativeM.scope || *ethLocal.view.BestHash() != node.hash ||
			err != nil || !ethLocal.record.matchesBlock(block, member) {
			return AssertError("native ETH T local spend scratch does not match the exact commit")
		}
		undo, err := encodeDevETHNativeTLocalUndo(stxos)
		if err != nil || !bytes.Equal(undo, ethLocal.undo) {
			return AssertError("native ETH T local spend scratch and typed undo differ")
		}
	} else if td3 != nil {
		member, err := devTD3Member(block)
		if mToT != nil || xap != nil || len(anchorTxInfos) != 0 || node.height != devTD3Height || td3.view == nil ||
			b.devBTCNativeM == nil ||
			td3.record.block != node.hash || td3.record.parent != *prevHash || *td3.view.BestHash() != node.hash ||
			err != nil || !td3.record.matchesBlock(block, member) || len(stxos) != 1 || !stxos[0].NativeT {
			return AssertError("native T D3 scratch does not match the exact commit")
		}
		route, err := devTD3RouteOf(member.MsgTx())
		if err != nil || route != td3.route || route != b.devBTCNativeM.tD3Route() {
			return AssertError("native T D3 scratch does not match the scoped route")
		}
		undo, err := encodeDevTD3Undo(stxos[0])
		if err != nil || !bytes.Equal(undo, td3.undo) {
			return AssertError("native T D3 scratch and typed undo differ")
		}
	} else if mToT != nil {
		member, err := devMToTMember(block)
		if xap != nil || len(anchorTxInfos) != 0 || node.height != devMToTHeight || mToT.view == nil ||
			b.devBTCNativeM == nil || mToT.record.scope != b.devBTCNativeM.scope ||
			mToT.record.block != node.hash || mToT.record.parent != *prevHash || *mToT.view.BestHash() != node.hash ||
			err != nil || mToT.record.spend != *member.Hash() || mToT.record.witness != *member.WitnessHash() ||
			mToT.record.registration != member.MsgTx().TxIn[0].PreviousOutPoint.Hash {
			return AssertError("native M to T scratch does not match the exact commit")
		}
		raw, err := block.Bytes()
		if err != nil || chainhash.HashH(raw) != mToT.record.rawHash {
			return AssertError("native M to T block bytes differ from the checked commit")
		}
		undo, err := serializeSpendJournalEntryWithNativeM(stxos, b.devBTCNativeM.encodeStoredNativeM)
		if err != nil || chainhash.HashH(undo) != mToT.record.journalHash {
			return AssertError("native M to T scratch and typed undo differ")
		}
		out, err := serializeStoredNativeT(member.MsgTx().TxOut[0], node.height, false)
		if err != nil || chainhash.HashH(out) != mToT.record.outputHash {
			return AssertError("native M to T output differs from the checked commit")
		}
	} else if xap == nil {
		if err := b.checkDevXAPPlanBinding(node, block, nil); err != nil {
			return err
		}
	}

	// Bind the entire state delta, not just the proof's member and the
	// serialized journal. All current direct native-spend commit paths
	// must persist exactly the outputs and input debits they validated.
	var nativeView *UtxoViewpoint
	switch {
	case mToT != nil:
		nativeView = mToT.view
	case td3 != nil:
		nativeView = td3.view
	case ethLocal != nil:
		nativeView = ethLocal.view
	case registrationView != nil:
		nativeView = registrationView
	}
	if nativeView != nil {
		if err := checkNativeXAPSpendCommitView(block, nativeView, stxos, xap); err != nil {
			return err
		}
	}

	// Sanity check the correct number of stxos are provided.
	if len(stxos) != countSpentOutputs(block) {
		return AssertError("connectBlock called with inconsistent " +
			"spent transaction out information")
	}

	// Write any block status changes to DB before updating best state.
	err := b.index.flushToDB()
	if err != nil {
		return b.posStorageError(node.height, err)
	}

	// Generate a new best state snapshot that will be used to update the
	// database and later memory if all database updates are successful.
	b.stateLock.RLock()
	curTotalTxns := b.stateSnapshot.TotalTxns
	b.stateLock.RUnlock()
	numTxns := uint64(len(block.MsgBlock().Transactions))
	blockSize := uint64(block.MsgBlock().SerializeSize())
	blockWeight := uint64(GetBlockWeight(block))
	state := newBestState(node, blockSize, blockWeight, numTxns,
		curTotalTxns+numTxns, CalcPastMedianTime(node),
	)

	// Atomically insert info into the database.
	err = b.db.Update(func(dbTx database.Tx) error {
		if mToT != nil || td3 != nil || ethLocal != nil {
			// Unlike the generic staged path, publish neither a raw-only
			// candidate nor its status before the spend is also durable.
			if err := dbStoreDevBTCNativeMBlock(dbTx, block); err != nil {
				return err
			}
			stored := *node
			stored.status |= statusDataStored | statusValid
			if err := dbStoreBlockNode(dbTx, &stored); err != nil {
				return err
			}
		}
		// Record the unique native source before flushing its output.
		// Any failure aborts both writes and canonical best-state progress.
		if err := b.dbConnectDevBTCNativeM(dbTx, block, xap); err != nil {
			return err
		}
		// If the pruneTarget isn't 0, we should attempt to delete older blocks
		// from the database.
		if b.pruneTarget != 0 {
			// When the total block size is under the prune target, prune blocks is
			// a no-op and the deleted hashes are nil.
			deletedHashes, err := dbTx.PruneBlocks(b.pruneTarget)
			if err != nil {
				return err
			}

			// Only attempt to delete if we have any deleted blocks.
			if len(deletedHashes) != 0 {
				// Delete the spend journals of the pruned blocks.
				err = dbPruneSpendJournalEntry(dbTx, deletedHashes)
				if err != nil {
					return err
				}

				// We may need to flush if the prune will delete blocks that
				// are past our last flush block.
				//
				// NOTE: the database will never be inconsistent here as the
				// actual blocks are not deleted until the db.Update returns.
				needsFlush, err := b.flushNeededAfterPrune(deletedHashes)
				if err != nil {
					return err
				}
				if needsFlush {
					// Since the deleted hashes are past our last
					// flush block, flush the utxo cache now.
					err = b.utxoCache.flush(dbTx, FlushRequired, state)
					if err != nil {
						return err
					}
				}
			}
		}

		// Update best block state.
		if b.chainParams.POSV2Active(node.height) || xap.hasItems() {
			if err := b.utxoCache.flush(dbTx, FlushRequired, state); err != nil {
				return err
			}
		}
		err := dbPutBestState(dbTx, state, node.workSum)
		if err != nil {
			return err
		}

		// Add the block hash and height to the block index which tracks
		// the main chain.
		err = dbPutBlockIndex(dbTx, block.Hash(), node.height)
		if err != nil {
			return err
		}
		if mToT != nil {
			// The legacy M-to-T storage scope binds its output to this
			// record, so install the record before storing the UTXO.
			if err := mToT.putRecord(dbTx); err != nil {
				return err
			}
		}
		// The parent cache has been flushed. All checked native effects
		// now use one durable UTXO write; receipt and journal metadata
		// remain in the same database transaction.
		if nativeView != nil {
			var storage *devBTCNativeMContext
			if registrationView != nil || mToT != nil {
				storage = b.devBTCNativeM
			}
			if err := dbPutUtxoViewScoped(dbTx, nativeView, storage); err != nil {
				return err
			}
		}

		// Update the transaction spend journal by adding a record for
		// the block that contains all txos spent by it.
		if ethLocal != nil {
			if err := ethLocal.put(dbTx, block); err != nil {
				return err
			}
		} else if td3 != nil {
			if err := td3.put(dbTx); err != nil {
				return err
			}
		} else {
			err = dbPutSpendJournalEntryScoped(dbTx, block.Hash(), stxos, b.devBTCNativeM)
			if err != nil {
				return err
			}
		}

		if err := b.dbConnectDevXAPCombined(dbTx, xap); err != nil {
			return err
		}
		if b.contractStateManager != nil && b.contractBlockValidator != nil {
			provider, ok := b.contractBlockValidator.(ContractBlockStateProvider)
			if ok {
				if err := b.contractStateManager.StoreContractBlockState(dbTx, block.Hash(), provider); err != nil {
					return err
				}
			}
		}

		// Allow the index manager to call each of the currently active
		// optional indexes with the block being connected so they can
		// update themselves accordingly.
		if b.indexManager != nil {
			err := b.indexManager.ConnectBlock(dbTx, block, stxos)
			if err != nil {
				return err
			}
		}

		// save all anchor info in this block to db
		if len(anchorTxInfos) > 0 {
			for _, info := range anchorTxInfos {
				err = dbPutAnchorTxInfo(dbTx, &info)
				if err != nil {
					return err
				}
			}
		}

		return nil
	})
	if err != nil {
		return b.posStorageError(node.height, err)
	}
	if b.chainParams.POSV2Active(node.height) {
		if err := database.Sync(b.db); err != nil {
			b.posDurabilityErr = fmt.Errorf("POS durable commit failed; restart after repair: %w", err)
			return b.posDurabilityErr
		}
	}
	if releaser, ok := b.contractBlockValidator.(ContractBlockStateReleaser); ok {
		for _, module := range []contractframework.ModuleType{
			contractframework.ModuleTemplate,
			contractframework.ModuleEVM,
			contractframework.ModuleAgent,
		} {
			releaser.ReleaseContractBlockPostState(module, block.Hash())
		}
	}

	// This node is now the end of the best chain.
	if mToT != nil || td3 != nil || ethLocal != nil {
		b.index.Lock()
		node.status |= statusDataStored | statusValid
		b.index.addNode(node)
		b.index.Unlock()
	}
	b.bestChain.SetTip(node)
	if node.Height() > int32(b.tipHeight) {
		b.tipHeight = int(node.Height())
	}

	// Update the state for the best block.  Notice how this replaces the
	// entire struct instead of updating the existing one.  This effectively
	// allows the old version to act as a snapshot which callers can use
	// freely without needing to hold a lock for the duration.  See the
	// comments on the state variable for more details.
	b.stateLock.Lock()
	b.stateSnapshot = state
	b.stateLock.Unlock()

	// Complete the asset index before exposing the new tip to notification
	// callbacks or concurrent proposals. Supplied blocks need no RPC fetch;
	// the node DKVS provider also reads committed contract state locally.
	if b.assetIndexerMgr != nil {
		if td3 != nil {
			b.publishDevNativeBTCD3SatsProjection(block, td3.record)
		}
		b.assetIndexerMgr.ConnectBlock(block.MsgBlock(), int(block.Height()), b.tipHeight)
		if !b.assetIndexerMgr.InternalTipReady(int(node.height), &node.hash) {
			return AssetIndexerNotReadyError{TargetHeight: int(node.height), TargetHash: node.hash}
		}
	}

	// Since we may have changed the UTXO cache, we make sure it didn't exceed its
	// maximum size.  If we're pruned and have flushed already, this will be a no-op.
	err = b.db.Update(func(dbTx database.Tx) error {
		return b.utxoCache.flush(dbTx, FlushIfNeeded, state)
	})
	if err != nil {
		return err
	}

	if b.onBlockConnected != nil {
		b.onBlockConnected(block.Height())
	}

	// Finish this block's cache flush and hook before releasing chainLock.
	// Another block can connect during notification; flushing this block's
	// old snapshot afterwards would rewind the durable UTXO consistency hash.
	// Notification callbacks still run unlocked and are not serialized here.
	func() {
		b.chainLock.Unlock()
		defer b.chainLock.Lock()
		b.sendNotification(NTBlockConnected, block)
	}()
	return nil
}

// disconnectBlock handles disconnecting the passed node/block from the end of
// the main (best) chain.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) disconnectBlock(node *blockNode, block *btcutil.Block, view *UtxoViewpoint) error {
	// Make sure the node being disconnected is the end of the best chain.
	if !node.hash.IsEqual(&b.bestChain.Tip().hash) {
		return AssertError("disconnectBlock must be called with the " +
			"block at the end of the main chain")
	}

	// Load the previous block since some details for it are needed below.
	prevNode := node.parent
	var prevBlock *btcutil.Block
	err := b.db.View(func(dbTx database.Tx) error {
		var err error
		prevBlock, err = dbFetchBlockByNode(dbTx, prevNode)
		return err
	})
	if err != nil {
		return err
	}

	// Write any block status changes to DB before updating best state.
	err = b.index.flushToDB()
	if err != nil {
		return err
	}

	// Generate a new best state snapshot that will be used to update the
	// database and later memory if all database updates are successful.
	b.stateLock.RLock()
	curTotalTxns := b.stateSnapshot.TotalTxns
	b.stateLock.RUnlock()
	numTxns := uint64(len(prevBlock.MsgBlock().Transactions))
	blockSize := uint64(prevBlock.MsgBlock().SerializeSize())
	blockWeight := uint64(GetBlockWeight(prevBlock))
	newTotalTxns := curTotalTxns - uint64(len(block.MsgBlock().Transactions))
	state := newBestState(prevNode, blockSize, blockWeight, numTxns,
		newTotalTxns, CalcPastMedianTime(prevNode))
	local := b.isDevETHNativeTLocalBlock(block)
	// Ordinary native spends and arrivals also restore typed UTXOs and
	// receipts atomically. In particular the legacy asset indexer may stop
	// the node after a reorg, so the canonical undo must already be durable.
	nativeUndo := local || hasNativeXAPBlockTxs(block.MsgBlock())
	if node.height == devTD3Height {
		// Stop exact-block projection before the durable detach, even if the
		// detach fails. The asset index writer is serialized by the manager.
		b.revokeDevNativeBTCD3SatsProjection(node.hash)
	}

	err = b.db.Update(func(dbTx database.Tx) error {
		var stxos []SpentTxOut
		var td3 *btcutil.Tx
		if local {
			var err error
			stxos, err = b.dbCheckDevETHNativeTLocalCommit(dbTx, node, block)
			if err != nil {
				return err
			}
			if err := dbCheckDevETHNativeTLocalOutputs(dbTx, block, true); err != nil {
				return err
			}
			member, err := devETHNativeTLocalMember(block)
			if err != nil {
				return err
			}
			var restored [2]SpentTxOut
			for i, in := range member.MsgTx().TxIn {
				row := view.LookupEntry(in.PreviousOutPoint)
				if row == nil || row.IsSpent() {
					return devBTCNativeMCorruption("ETH T local undo did not restore both actual predecessors")
				}
				restored[i] = row.spentOutput()
			}
			got, a := encodeDevETHNativeTLocalUndo(restored[:])
			want, c := encodeDevETHNativeTLocalUndo(stxos)
			if a != nil || c != nil || !bytes.Equal(got, want) {
				return devBTCNativeMCorruption("ETH T local undo restored different predecessor facts")
			}
			for n := range member.MsgTx().TxOut {
				row := view.LookupEntry(wire.OutPoint{Hash: *member.Hash(), Index: uint32(n)})
				if row == nil || !row.IsSpent() {
					return devBTCNativeMCorruption("ETH T local undo did not remove an actual successor output")
				}
			}
		} else if err := b.dbDisconnectDevBTCNativeM(dbTx, node, block); err != nil {
			return err
		}
		if !local && b.devBTCNativeM.hasDevTD3Block(block) {
			var err error
			td3, err = devTD3Member(block)
			if err != nil {
				return err
			}
			// Check and hold the typed journal while its marker and block
			// index are still present. Use the same owned rows below.
			stxos, err = dbFetchSpendJournalEntryForDisconnectScoped(dbTx, block, b.devBTCNativeM)
			if err != nil || len(stxos) != 1 {
				return devBTCNativeMCorruption("native T D3 disconnect lost its typed journal")
			}
			R := td3.MsgTx().TxIn[0].PreviousOutPoint
			restored := view.LookupEntry(R)
			if restored == nil || restored.IsSpent() {
				return devBTCNativeMCorruption("native T D3 undo did not restore its R")
			}
			got, a := encodeDevTD3Undo(restored.spentOutput())
			want, c := encodeDevTD3Undo(stxos[0])
			if a != nil || c != nil || !bytes.Equal(got, want) {
				return devBTCNativeMCorruption("native T D3 R restore differs from the typed journal")
			}
		}
		// Update best block state.
		err := dbPutBestState(dbTx, state, prevNode.workSum)
		if err != nil {
			return err
		}

		// Remove the block hash and height from the block index which
		// tracks the main chain.
		err = dbRemoveBlockIndex(dbTx, block.Hash(), node.height)
		if err != nil {
			return err
		}

		// Flush the cache on every disconnect.  Since the code for
		// reorganization modifies the database directly, the cache
		// will be left in an inconsistent state if we don't flush it
		// prior to the dbPutUtxoView that happens below.
		err = b.utxoCache.flush(dbTx, FlushRequired, state)
		if err != nil {
			return err
		}

		// Update the utxo set using the state of the utxo view.  This
		// entails restoring all of the utxos spent and removing the new
		// ones created by the block.
		err = dbPutUtxoViewScoped(dbTx, view, b.devBTCNativeM)
		if err != nil {
			return err
		}

		// Before we delete the spend journal entry for this back,
		// we'll fetch it as is so the indexers can utilize if needed.
		if !local && td3 == nil {
			stxos, err = dbFetchSpendJournalEntryForDisconnectScoped(dbTx, block, b.devBTCNativeM)
			if err != nil {
				return err
			}
		}

		// Update the transaction spend journal by removing the record
		// that contains all txos spent by the block.
		err = dbRemoveSpendJournalEntry(dbTx, block.Hash())
		if err != nil {
			return err
		}

		if b.contractStateManager != nil {
			err = b.contractStateManager.DeleteContractBlockState(dbTx, block.Hash(), &prevNode.hash)
			if err != nil {
				return err
			}
		}

		// Allow the index manager to call each of the currently active
		// optional indexes with the block being disconnected so they
		// can update themselves accordingly.
		if b.indexManager != nil {
			err := b.indexManager.DisconnectBlock(dbTx, block, stxos)
			if err != nil {
				return err
			}
		}
		for i, tx := range block.Transactions() {
			if tx.MsgTx().IsNativeXAP() {
				continue // its exact owned receipt and R:0 were handled above
			}
			if h, found := scommon.DevETHBTCCombinedHost(tx.MsgTx()); found {
				if !b.indexedETHBTCEnabled() {
					return ErrDevXAPCombinedDisabled
				}
				if err := dbDisconnectStockCombined(dbTx, block, i, h, true); err != nil {
					return err
				}
				continue
			}
			if h, found := scommon.DevBTCXAPAscendHint(tx.MsgTx()); b.devXAPCombined != nil &&
				found && scommon.IsDevBTCETHCombinedMetadata(tx.MsgTx()) {
				if b.DevBTCETHFullCombinedEnabled() {
					if err := b.dbDisconnectDevBTCETHFull(dbTx, node, block, i, h); err != nil {
						return err
					}
					continue
				}
				if err := dbDisconnectDevXAPCombined(dbTx, block, i, h); err != nil {
					return err
				}
				continue
			}
			if !IsAnchorTx(tx.MsgTx()) {
				continue
			}
			lockedInfo, err := anchortx.GetLockedTxInfo(tx.MsgTx(), false, b.chainParams.POSV2Active(block.Height()))
			if err != nil {
				return err
			}
			err = dbDeleteAnchorTxInfo(dbTx, lockedInfo.Utxo, tx.MsgTx().TxID())
			if err != nil {
				return err
			}
		}
		if local {
			// h35's receipt and its two source owners are still canonical.
			return dbTx.Metadata().DeleteBucket(devETHNativeTLocalBucket)
		}
		if td3 != nil {
			// Undo of this spend only; the v4 birth and its source bond
			// remain canonical until their own older block is detached.
			return dbDeleteDevTD3Record(dbTx, td3)
		}

		return nil
	})
	if err != nil {
		if nativeUndo {
			return b.posStorageError(node.height, err)
		}
		return err
	}
	// Publish native undo only after the restored typed inputs, removed
	// successors, receipt/journal changes and new best state are durable.
	// This mirrors the POS v2 connect boundary and preserves the existing
	// operator-handled legacy indexer reorg policy.
	if nativeUndo {
		if err := database.Sync(b.db); err != nil {
			return b.posStorageError(node.height, err)
		}
	}

	// Prune fully spent entries and mark all entries in the view unmodified
	// now that the modifications have been committed to the database.
	view.commit()

	// This node's parent is now the end of the best chain.
	b.bestChain.SetTip(node.parent)

	// Update the state for the best block.  Notice how this replaces the
	// entire struct instead of updating the existing one.  This effectively
	// allows the old version to act as a snapshot which callers can use
	// freely without needing to hold a lock for the duration.  See the
	// comments on the state variable for more details.
	b.stateLock.Lock()
	b.stateSnapshot = state
	b.stateLock.Unlock()

	// Notify the caller that the block was disconnected from the main
	// chain.  The caller would typically want to react with actions such as
	// updating wallets.
	func() {
		b.chainLock.Unlock()
		defer b.chainLock.Lock()
		b.sendNotification(NTBlockDisconnected, block)
	}()

	return nil
}

// countSpentOutputs returns the number of utxos the passed block spends.
func countSpentOutputs(block *btcutil.Block) int {
	var numSpent int
	for txIndex, tx := range block.Transactions() {
		if !transactionConsumesSpendJournal(tx.MsgTx(), txIndex == 0) {
			continue
		}
		numSpent += len(tx.MsgTx().TxIn)
	}
	return numSpent
}

// reorganizeChain reorganizes the block chain by disconnecting the nodes in the
// detachNodes list and connecting the nodes in the attach list.  It expects
// that the lists are already in the correct order and are in sync with the
// end of the current best chain.  Specifically, nodes that are being
// disconnected must be in reverse order (think of popping them off the end of
// the chain) and nodes the are being attached must be in forwards order
// (think pushing them onto the end of the chain).
//
// This function may modify node statuses in the block index without flushing.
//
// This function never leaves the utxo set in an inconsistent state for block
// disconnects.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) reorganizeChain(detachNodes, attachNodes *list.List) error {
	// Check first that the detach and the attach nodes are valid and they
	// pass verification.
	detachBlocks, attachBlocks, detachSpentTxOuts,
		err := b.verifyReorganizationValidity(detachNodes, attachNodes)
	if err != nil {
		return err
	}

	// Track the old and new best chains heads.
	tip := b.bestChain.Tip()
	oldBest := tip
	newBest := tip

	// Reset the view for the actual connection code below.  This is
	// required because the view was previously modified when checking if
	// the reorg would be successful and the connection code requires the
	// view to be valid from the viewpoint of each block being disconnected.
	view := NewUtxoViewpoint()
	view.SetBestHash(&b.bestChain.Tip().hash)

	// Disconnect blocks from the main chain.
	for i, e := 0, detachNodes.Front(); e != nil; i, e = i+1, e.Next() {
		n := e.Value.(*blockNode)
		block := detachBlocks[i]

		// Load all of the utxos referenced by the block that aren't
		// already in the view.
		err := view.fetchInputUtxos(b.utxoCache, block)
		if err != nil {
			return err
		}

		// Update the view to unspend all of the spent txos and remove
		// the utxos created by the block.
		err = view.disconnectTransactions(
			b.db, block, detachSpentTxOuts[i], b.devBTCNativeM,
		)
		if err != nil {
			return err
		}

		// Update the database and chain state. The cache will be flushed
		// here before the utxoview modifications happen to the database.
		err = b.disconnectBlock(n, block, view)
		if err != nil {
			return err
		}

		newBest = n.parent
	}

	// Set the fork point only if there are nodes to attach since otherwise
	// blocks are only being disconnected and thus there is no fork point.
	var forkNode *blockNode
	if attachNodes.Len() > 0 {
		forkNode = newBest
	}

	disconnectTo := newBest
	if forkNode != nil {
		disconnectTo = forkNode
	}
	if disconnectTo != nil {
		if b.assetIndexerMgr != nil {
			b.assetIndexerMgr.DisconnectBlock(int(disconnectTo.height))
		}
	}

	// Reorg resets the live AIDX to its persisted baseline. Feed missing
	// canonical parents from the local DB before connecting a later child;
	// its ordinary gap-fill RPC would recurse into chainLock here.
	if attachNodes.Len() > 0 {
		if err := b.restoreAssetParentLocked(newBest); err != nil {
			return err
		}
	}

	// Connect the new best chain blocks using the utxocache directly.  It's more
	// efficient and since we already checked that the blocks are correct and that
	// the transactions connect properly, it's ok to access the cache.  If we suddenly
	// crash here, we are able to recover as well.
	for i, e := 0, attachNodes.Front(); e != nil; i, e = i+1, e.Next() {
		n := e.Value.(*blockNode)
		block := attachBlocks[i]

		// Update the cache to mark all utxos referenced by the block
		// as spent and add all transactions being created by this block
		// to it.  Also, provide an stxo slice so the spent txout
		// details are generated.
		stxos := make([]SpentTxOut, 0, countSpentOutputs(block))
		anchorTxInfos := make([]AnchorTxInfo, 0, countSpentOutputs(block))
		err = b.utxoCache.connectTransactions(block, &stxos, &anchorTxInfos, b.chainParams.POSV2Active(block.Height()), nil)
		if err != nil {
			return err
		}

		// Update the database and chain state.
		err = b.connectBlock(n, block, stxos, anchorTxInfos, nil)
		if err != nil {
			return err
		}

		newBest = n
	}

	// Log the point where the chain forked and old and new best chain
	// heads.
	if forkNode != nil {
		log.Infof("REORGANIZE: Chain forks at %v (height %v)", forkNode.hash,
			forkNode.height)
	}
	log.Infof("REORGANIZE: Old best chain head was %v (height %v)",
		&oldBest.hash, oldBest.height)
	log.Infof("REORGANIZE: New best chain head is %v (height %v)",
		newBest.hash, newBest.height)

	return nil
}

// verifyReorganizationValidity will verify that the disconnects and the connects
// that are in the list are able to be processed without mutating the chain.
//
// For the attach nodes, it'll check that each of the blocks are valid and will
// change the status of the block node in the list to invalid if the block fails
// to pass verification.  For the detach nodes, it'll check that the blocks being
// detached and their spend journals are present on the database.
func (b *BlockChain) verifyReorganizationValidity(detachNodes, attachNodes *list.List) (
	[]*btcutil.Block, []*btcutil.Block, [][]SpentTxOut, error) {

	// Nothing to do if no reorganize nodes were provided.
	if detachNodes.Len() == 0 && attachNodes.Len() == 0 {
		return nil, nil, nil, nil
	}

	// Ensure the provided nodes match the current best chain.
	tip := b.bestChain.Tip()
	if detachNodes.Len() != 0 {
		firstDetachNode := detachNodes.Front().Value.(*blockNode)
		if firstDetachNode.hash != tip.hash {
			return nil, nil, nil,
				AssertError(fmt.Sprintf("reorganize nodes to detach are "+
					"not for the current best chain -- first detach node %v, "+
					"current chain %v", &firstDetachNode.hash, &tip.hash))
		}
	}

	// Ensure the provided nodes are for the same fork point.
	if attachNodes.Len() != 0 && detachNodes.Len() != 0 {
		firstAttachNode := attachNodes.Front().Value.(*blockNode)
		lastDetachNode := detachNodes.Back().Value.(*blockNode)
		if firstAttachNode.parent.hash != lastDetachNode.parent.hash {
			return nil, nil, nil,
				AssertError(fmt.Sprintf("reorganize nodes do not have the "+
					"same fork point -- first attach parent %v, last detach "+
					"parent %v", &firstAttachNode.parent.hash,
					&lastDetachNode.parent.hash))
		}
	}

	// All of the blocks to detach and related spend journal entries needed
	// to unspend transaction outputs in the blocks being disconnected must
	// be loaded from the database during the reorg check phase below and
	// then they are needed again when doing the actual database updates.
	// Rather than doing two loads, cache the loaded data into these slices.
	detachBlocks := make([]*btcutil.Block, 0, detachNodes.Len())
	detachSpentTxOuts := make([][]SpentTxOut, 0, detachNodes.Len())
	attachBlocks := make([]*btcutil.Block, 0, attachNodes.Len())

	// Disconnect all of the blocks back to the point of the fork.  This
	// entails loading the blocks and their associated spent txos from the
	// database and using that information to unspend all of the spent txos
	// and remove the utxos created by the blocks.
	view := NewUtxoViewpoint()
	view.SetBestHash(&tip.hash)
	for e := detachNodes.Front(); e != nil; e = e.Next() {
		n := e.Value.(*blockNode)
		var block *btcutil.Block
		err := b.db.View(func(dbTx database.Tx) error {
			var err error
			block, err = dbFetchBlockByNode(dbTx, n)
			return err
		})
		if err != nil {
			return nil, nil, nil, err
		}
		if n.hash != *block.Hash() {
			return nil, nil, nil, AssertError(
				fmt.Sprintf("detach block node hash %v (height "+
					"%v) does not match previous parent block hash %v",
					&n.hash, n.height, block.Hash()))
		}

		// Check canonical birth outputs against the view already rewound
		// through newer blocks. Do this before fetchInputUtxos can insert
		// any outputs of the current block as in-flight predecessors.
		var stxos []SpentTxOut
		err = b.db.View(func(dbTx database.Tx) error {
			if b.DevBTCETHFullCombinedEnabled() {
				for slot, msg := range block.MsgBlock().Transactions {
					if h, ok := DevBTCETHFullStockMember(msg); ok {
						if _, err := b.dbCanonicalDevBTCETHFull(dbTx, n, block, uint32(slot), h); err != nil {
							return err
						}
					}
				}
			}
			if _, err := b.dbCommittedDevNativeAt(dbTx, n, block, true, view); err != nil {
				return err
			}
			// Load the spent outputs of this block in the same local read.
			stxos, err = dbFetchSpendJournalEntryForDisconnectScoped(dbTx, block, b.devBTCNativeM)
			return err
		})
		if err != nil {
			return nil, nil, nil, err
		}
		if err := view.fetchInputUtxos(b.utxoCache, block); err != nil {
			return nil, nil, nil, err
		}

		// Store the loaded block and spend journal entry for later.
		detachBlocks = append(detachBlocks, block)
		detachSpentTxOuts = append(detachSpentTxOuts, stxos)

		err = view.disconnectTransactions(b.db, block, stxos, b.devBTCNativeM)
		if err != nil {
			return nil, nil, nil, err
		}
	}

	// Perform several checks to verify each block that needs to be attached
	// to the main chain can be connected without violating any rules and
	// without actually connecting the block.
	//
	// NOTE: These checks could be done directly when connecting a block,
	// however the downside to that approach is that if any of these checks
	// fail after disconnecting some blocks or attaching others, all of the
	// operations have to be rolled back to get the chain back into the
	// state it was before the rule violation (or other failure).  There are
	// at least a couple of ways accomplish that rollback, but both involve
	// tweaking the chain and/or database.  This approach catches these
	// issues before ever modifying the chain.
	for e := attachNodes.Front(); e != nil; e = e.Next() {
		n := e.Value.(*blockNode)

		var block *btcutil.Block
		err := b.db.View(func(dbTx database.Tx) error {
			var err error
			block, err = dbFetchBlockByNode(dbTx, n)
			return err
		})
		if err != nil {
			return nil, nil, nil, err
		}

		// A stored/previously valid R is not reusable authority.
		// Branch attachment of R is outside the direct-tip development
		// composition. Refuse here, before any canonical detach.
		if err := b.checkDevXAPPlanBinding(n, block, nil); err != nil {
			return nil, nil, nil, err
		}

		// Store the loaded block for later.
		attachBlocks = append(attachBlocks, block)
		if err := b.checkPOSBlockLocked(block, false); err != nil {
			return nil, nil, nil, err
		}

		// Skip checks if node has already been fully validated. Although
		// checkConnectBlock gets skipped, we still need to update the UTXO
		// view.
		if b.index.NodeStatus(n).KnownValid() {
			err = view.fetchInputUtxos(b.utxoCache, block)
			if err != nil {
				return nil, nil, nil, err
			}
			err = view.connectTransactions(block, nil)
			if err != nil {
				return nil, nil, nil, err
			}

			continue
		}

		// Notice the spent txout details are not requested here and
		// thus will not be generated.  This is done because the state
		// is not being immediately written to the database, so it is
		// not needed.
		//
		// In the case the block is determined to be invalid due to a
		// rule violation, mark it as invalid and mark all of its
		// descendants as having an invalid ancestor.
		err = b.checkConnectBlockFor(n, block, view, nil, true)
		if err != nil {
			if _, ok := err.(RuleError); ok {
				b.index.SetStatusFlags(n, statusValidateFailed)
				for de := e.Next(); de != nil; de = de.Next() {
					dn := de.Value.(*blockNode)
					b.index.SetStatusFlags(dn, statusInvalidAncestor)
				}
			}
			return nil, nil, nil, err
		}
		b.index.SetStatusFlags(n, statusValid)
	}

	return detachBlocks, attachBlocks, detachSpentTxOuts, nil
}

// connectBestChain handles connecting the passed block to the chain while
// respecting proper chain selection according to the chain with the most
// proof of work.  In the typical case, the new block simply extends the main
// chain.  However, it may also be extending (or creating) a side chain (fork)
// which may or may not end up becoming the main chain depending on which fork
// cumulatively has the most proof of work.  It returns whether or not the block
// ended up on the main chain (either due to extending the main chain or causing
// a reorganization to become the main chain).
//
// The flags modify the behavior of this function as follows:
//   - BFFastAdd: Avoids several expensive transaction validation operations.
//     This is useful when using checkpoints.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) connectBestChain(node *blockNode, block *btcutil.Block,
	flags BehaviorFlags, validatedXAP *devXAPCombinedBlock, registrationView *UtxoViewpoint) (bool, error) {

	// Only the same call to full validation may supply these XAP rows.
	// Neither a KnownValid status nor BFFastAdd can supply them.
	if err := b.checkDevXAPPlanBinding(node, block, validatedXAP); err != nil {
		return false, err
	}
	fastAdd := flags&BFFastAdd == BFFastAdd

	flushIndexState := func() {
		// Intentionally ignore errors writing updated node status to DB. If
		// it fails to write, it's not the end of the world. If the block is
		// valid, we flush in connectBlock and if the block is invalid, the
		// worst that can happen is we revalidate the block after a restart.
		if writeErr := b.index.flushToDB(); writeErr != nil {
			log.Warnf("Error flushing block index changes to disk: %v",
				writeErr)
		}
	}

	// We are extending the main (best) chain with a new block.  This is the
	// most common case.
	parentHash := &block.MsgBlock().Header.PrevBlock
	if parentHash.IsEqual(&b.bestChain.Tip().hash) {
		// Skip checks if node has already been fully validated.
		fastAdd = fastAdd || b.index.NodeStatus(node).KnownValid()

		// Perform several checks to verify the block can be connected
		// to the main chain without violating any rules and without
		// actually connecting the block.
		if !fastAdd && validatedXAP == nil {
			// We create a viewpoint here to avoid spending or adding new
			// coins to the utxo cache.
			//
			// checkConnectBlock spends and adds utxos before doing the
			// signature validation and if the signature validation fails,
			// we would be forced to undo the utxo cache.
			//
			// TODO (kcalvinalvin): Doing all of the validation before connecting
			// the tx inside check connect block would allow us to pass the utxo
			// cache directly to the check connect block.  This would save on the
			// expensive memory allocation done by fetch input utxos.
			view := NewUtxoViewpoint()
			view.SetBestHash(parentHash)
			err := b.checkConnectBlock(node, block, view, nil)
			if err == nil {
				b.index.SetStatusFlags(node, statusValid)
			} else if ruleErr, ok := err.(RuleError); ok {
				if ruleErr.ErrorCode == ErrAnchorTXVerifyFailed {
					//  如果是Anchor Verify failed，有网络问题的可能， 需要有重新处理的机会， 因此本地将该块删除
					b.index.DeleteNode(node)
					return false, err
				} else {
					b.index.SetStatusFlags(node, statusValidateFailed)
				}
			} else {
				return false, err
			}

			flushIndexState()

			if err != nil {
				return false, err
			}
		}

		// Connect the transactions to the cache.  All the txs are considered valid
		// at this point as they have passed validation or was considered valid already.
		stxos := make([]SpentTxOut, 0, countSpentOutputs(block))
		anchorTxInfos := make([]AnchorTxInfo, 0, countSpentOutputs(block))

		var err error
		if validatedXAP.hasNativeEffects() {
			// Both live acceptance and stored POS recovery provide the
			// freshly verified view. A KnownValid flag is not sufficient.
			if registrationView == nil || registrationView.nativeBlock == nil {
				return false, errDevBTCNativeMUnavailable
			}
			stxos = registrationView.nativeBlock.journal
			for i, tx := range block.Transactions() {
				if validatedXAP.nativeMAt(i) != nil || validatedXAP.contains(i) ||
					!IsAnchorTx(tx.MsgTx()) {
					continue
				}
				// The ordinary anchor metadata path does not consume a
				// local UTXO. Reuse it without replaying the block.
				if err := b.utxoCache.addTxIns(tx, nil, &anchorTxInfos, b.chainParams.POSV2Active(block.Height())); err != nil {
					return false, err
				}
			}
			err = b.connectBlockWithTypedSpends(node, block, stxos, anchorTxInfos, validatedXAP, nil, nil, nil, registrationView)
		} else {
			if registrationView != nil {
				return false, AssertError("unexpected native registration view")
			}
			err = b.utxoCache.connectTransactions(block, &stxos, &anchorTxInfos, b.chainParams.POSV2Active(block.Height()), validatedXAP)
			if err != nil {
				return false, err
			}
			err = b.connectBlock(node, block, stxos, anchorTxInfos, validatedXAP)
		}
		if err != nil {
			// If we got hit with a rule error, then we'll mark
			// that status of the block as invalid and flush the
			// index state to disk before returning with the error.
			if _, ok := err.(RuleError); ok {
				b.index.SetStatusFlags(
					node, statusValidateFailed,
				)
			}

			flushIndexState()

			return false, err
		}

		// If this is fast add, or this block node isn't yet marked as
		// valid, then we'll update its status and flush the state to
		// disk again.
		if fastAdd || !b.index.NodeStatus(node).KnownValid() {
			b.index.SetStatusFlags(node, statusValid)
			flushIndexState()
		}

		return true, nil
	}
	if fastAdd {
		log.Warnf("fastAdd set in the side chain case? %v\n",
			block.Hash())
	}

	// Ordinary branch selection cannot revoke a durably approved POS tip,
	// including via a higher-work fork below the activation height. Explicit
	// administrator recovery still uses reorganizeChain directly.
	if b.chainParams.POSV2Active(b.bestChain.Tip().height) {
		return false, nil
	}

	// We're extending (or creating) a side chain, but the cumulative
	// work for this new side chain is not enough to make it the new chain.
	if node.workSum.Cmp(b.bestChain.Tip().workSum) <= 0 {
		// Log information about how the block is forking the chain.
		fork := b.bestChain.FindFork(node)
		if fork.hash.IsEqual(parentHash) {
			log.Infof("FORK: Block %v forks the chain at height %d"+
				"/block %v, but does not cause a reorganize",
				node.hash, fork.height, fork.hash)
		} else {
			log.Infof("EXTEND FORK: Block %v extends a side chain "+
				"which forks the chain at height %d/block %v",
				node.hash, fork.height, fork.hash)
		}

		return false, nil
	}

	// We're extending (or creating) a side chain and the cumulative work
	// for this new side chain is more than the old best chain, so this side
	// chain needs to become the main chain.  In order to accomplish that,
	// find the common ancestor of both sides of the fork, disconnect the
	// blocks that form the (now) old fork from the main chain, and attach
	// the blocks that form the new chain to the main chain starting at the
	// common ancenstor (the point where the chain forked).
	detachNodes, attachNodes := b.getReorganizeNodes(node)

	// Reorganize the chain.
	log.Infof("REORGANIZE: Block %v is causing a reorganize.", node.hash)
	err := b.reorganizeChain(detachNodes, attachNodes)

	// Either getReorganizeNodes or reorganizeChain could have made unsaved
	// changes to the block index, so flush regardless of whether there was an
	// error. The index would only be dirty if the block failed to connect, so
	// we can ignore any errors writing.
	if writeErr := b.index.flushToDB(); writeErr != nil {
		log.Warnf("Error flushing block index changes to disk: %v", writeErr)
	}

	return err == nil, err
}

// isCurrent returns whether or not the chain believes it is current.  Several
// factors are used to guess, but the key factors that allow the chain to
// believe it is current are:
//   - Latest block height is after the latest checkpoint (if enabled)
//   - Latest block has a timestamp newer than 24 hours ago
//
// This function MUST be called with the chain state lock held (for reads).
func (b *BlockChain) isCurrent() bool {
	// Not current if the latest main (best) chain height is before the
	// latest known good checkpoint (when checkpoints are enabled).
	checkpoint := b.LatestCheckpoint()
	if checkpoint != nil && b.bestChain.Tip().height < checkpoint.Height {
		return false
	}

	// Not current if the latest best block has a timestamp before 24 hours
	// ago.
	//
	// The chain appears to be current if none of the checks reported
	// otherwise.
	// minus24Hours := b.timeSource.AdjustedTime().Add(-24 * time.Hour).Unix()
	// return b.bestChain.Tip().timestamp >= minus24Hours
	return true
}

// IsCurrent returns whether or not the chain believes it is current.  Several
// factors are used to guess, but the key factors that allow the chain to
// believe it is current are:
//   - Latest block height is after the latest checkpoint (if enabled)
//   - Latest block has a timestamp newer than 24 hours ago
//
// This function is safe for concurrent access.
func (b *BlockChain) IsCurrent() bool {
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()

	return b.isCurrent()
}

// BestSnapshot returns information about the current best chain block and
// related state as of the current point in time.  The returned instance must be
// treated as immutable since it is shared by all callers.
//
// This function is safe for concurrent access.
func (b *BlockChain) BestSnapshot() *BestState {
	b.stateLock.RLock()
	snapshot := b.stateSnapshot
	b.stateLock.RUnlock()
	return snapshot
}

// TipStatus is the status of a chain tip.
type TipStatus byte

const (
	// StatusUnknown indicates that the tip status isn't any of the defined
	// statuses.
	StatusUnknown TipStatus = iota

	// StatusActive indicates that the tip is considered active and is in
	// the best chain.
	StatusActive

	// StatusInvalid indicates that this tip or any of the ancestors of this
	// tip are invalid.
	StatusInvalid

	// StatusValidFork is given if:
	// 1: Not a part of the best chain.
	// 2: Is not invalid.
	// 3: Has the block data stored to disk.
	StatusValidFork
)

// String returns the status flags as string.
func (ts TipStatus) String() string {
	switch ts {
	case StatusActive:
		return "active"
	case StatusInvalid:
		return "invalid"
	case StatusValidFork:
		return "valid-fork"
	}
	return fmt.Sprintf("unknown: %b", ts)
}

// ChainTip represents the last block in a branch of the block tree.
type ChainTip struct {
	// Height of the tip.
	Height int32

	// BlockHash hash of the tip.
	BlockHash chainhash.Hash

	// BranchLen is length of the fork point of this chain from the main chain.
	// Returns 0 if the chain tip is a part of the best chain.
	BranchLen int32

	// Status is the validity status of the branch this tip is in.
	Status TipStatus
}

// ChainTips returns all the chain tips the node itself is aware of.  Each tip is
// represented by its height, block hash, branch length, and status.
//
// This function is safe for concurrent access.
func (b *BlockChain) ChainTips() []ChainTip {
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()

	// Grab all the inactive tips.
	tips := b.index.InactiveTips(b.bestChain)

	// Add the current tip.
	tips = append(tips, b.bestChain.Tip())

	chainTips := make([]ChainTip, 0, len(tips))

	// Go through all the tips and grab the height, hash, branch length, and the block
	// status.
	for _, tip := range tips {
		var status TipStatus
		switch {
		// The tip is considered active if it's in the best chain.
		case b.bestChain.Contains(tip):
			status = StatusActive

		// This block or any of the ancestors of this block are invalid.
		case tip.status.KnownInvalid():
			status = StatusInvalid

		// If the tip meets the following criteria:
		// 1: Not a part of the best chain.
		// 2: Is not invalid.
		// 3: Has the block data stored to disk.
		//
		// The tip is considered a valid fork.
		//
		// We can check if a tip is a valid-fork by checking that
		// its data is available. Since the behavior is to give a
		// block node the statusDataStored status once it passes
		// the proof of work checks and basic chain validity checks.
		//
		// We can't use the KnownValid status since it's only given
		// to blocks that passed the validation AND were a part of
		// the bestChain.
		case tip.status.HaveData():
			status = StatusValidFork
		}

		chainTip := ChainTip{
			Height:    tip.height,
			BlockHash: tip.hash,
			BranchLen: tip.height - b.bestChain.FindFork(tip).height,
			Status:    status,
		}

		chainTips = append(chainTips, chainTip)
	}

	return chainTips
}

// HeaderByHash returns the block header identified by the given hash or an
// error if it doesn't exist. Note that this will return headers from both the
// main and side chains.
func (b *BlockChain) HeaderByHash(hash *chainhash.Hash) (wire.BlockHeader, error) {
	node := b.index.LookupNode(hash)
	if node == nil {
		err := fmt.Errorf("block %s is not known", hash)
		return wire.BlockHeader{}, err
	}

	return node.Header(), nil
}

// MainChainHasBlock returns whether or not the block with the given hash is in
// the main chain.
//
// This function is safe for concurrent access.
func (b *BlockChain) MainChainHasBlock(hash *chainhash.Hash) bool {
	node := b.index.LookupNode(hash)
	return node != nil && b.bestChain.Contains(node)
}

// BlockLocatorFromHash returns a block locator for the passed block hash.
// See BlockLocator for details on the algorithm used to create a block locator.
//
// In addition to the general algorithm referenced above, this function will
// return the block locator for the latest known tip of the main (best) chain if
// the passed hash is not currently known.
//
// This function is safe for concurrent access.
func (b *BlockChain) BlockLocatorFromHash(hash *chainhash.Hash) BlockLocator {
	b.chainLock.RLock()
	node := b.index.LookupNode(hash)
	locator := b.bestChain.blockLocator(node)
	b.chainLock.RUnlock()
	return locator
}

// LatestBlockLocator returns a block locator for the latest known tip of the
// main (best) chain.
//
// This function is safe for concurrent access.
func (b *BlockChain) LatestBlockLocator() (BlockLocator, error) {
	b.chainLock.RLock()
	locator := b.bestChain.BlockLocator(nil)
	b.chainLock.RUnlock()
	return locator, nil
}

// BlockHeightByHash returns the height of the block with the given hash in the
// main chain.
//
// This function is safe for concurrent access.
func (b *BlockChain) BlockHeightByHash(hash *chainhash.Hash) (int32, error) {
	node := b.index.LookupNode(hash)
	if node == nil || !b.bestChain.Contains(node) {
		str := fmt.Sprintf("block %s is not in the main chain", hash)
		return 0, errNotInMainChain(str)
	}

	return node.height, nil
}

// BlockHeightByHash returns the height of the block with the given hash in the
// main chain.
//
// This function is safe for concurrent access.
func (b *BlockChain) BlockHeightByHash_AllBlock(hash *chainhash.Hash) (int32, error) {
	node := b.index.LookupNode(hash)
	if node == nil {
		err := fmt.Errorf("block %s is not found", hash)
		return 0, err
	}

	return node.height, nil
}

// BlockHashByHeight returns the hash of the block at the given height in the
// main chain.
//
// This function is safe for concurrent access.
func (b *BlockChain) BlockHashByHeight(blockHeight int32) (*chainhash.Hash, error) {
	node := b.bestChain.NodeByHeight(blockHeight)
	if node == nil {
		str := fmt.Sprintf("no block at height %d exists", blockHeight)
		return nil, errNotInMainChain(str)

	}

	return &node.hash, nil
}

// HeightRange returns a range of block hashes for the given start and end
// heights.  It is inclusive of the start height and exclusive of the end
// height.  The end height will be limited to the current main chain height.
//
// This function is safe for concurrent access.
func (b *BlockChain) HeightRange(startHeight, endHeight int32) ([]chainhash.Hash, error) {
	// Ensure requested heights are sane.
	if startHeight < 0 {
		return nil, fmt.Errorf("start height of fetch range must not "+
			"be less than zero - got %d", startHeight)
	}
	if endHeight < startHeight {
		return nil, fmt.Errorf("end height of fetch range must not "+
			"be less than the start height - got start %d, end %d",
			startHeight, endHeight)
	}

	// There is nothing to do when the start and end heights are the same,
	// so return now to avoid the chain view lock.
	if startHeight == endHeight {
		return nil, nil
	}

	// Grab a lock on the chain view to prevent it from changing due to a
	// reorg while building the hashes.
	b.bestChain.mtx.Lock()
	defer b.bestChain.mtx.Unlock()

	// When the requested start height is after the most recent best chain
	// height, there is nothing to do.
	latestHeight := b.bestChain.tip().height
	if startHeight > latestHeight {
		return nil, nil
	}

	// Limit the ending height to the latest height of the chain.
	if endHeight > latestHeight+1 {
		endHeight = latestHeight + 1
	}

	// Fetch as many as are available within the specified range.
	hashes := make([]chainhash.Hash, 0, endHeight-startHeight)
	for i := startHeight; i < endHeight; i++ {
		hashes = append(hashes, b.bestChain.nodeByHeight(i).hash)
	}
	return hashes, nil
}

// HeightToHashRange returns a range of block hashes for the given start height
// and end hash, inclusive on both ends.  The hashes are for all blocks that are
// ancestors of endHash with height greater than or equal to startHeight.  The
// end hash must belong to a block that is known to be valid.
//
// This function is safe for concurrent access.
func (b *BlockChain) HeightToHashRange(startHeight int32,
	endHash *chainhash.Hash, maxResults int) ([]chainhash.Hash, error) {

	endNode := b.index.LookupNode(endHash)
	if endNode == nil {
		return nil, fmt.Errorf("no known block header with hash %v", endHash)
	}
	if !b.index.NodeStatus(endNode).KnownValid() {
		return nil, fmt.Errorf("block %v is not yet validated", endHash)
	}
	endHeight := endNode.height

	if startHeight < 0 {
		return nil, fmt.Errorf("start height (%d) is below 0", startHeight)
	}
	if startHeight > endHeight {
		return nil, fmt.Errorf("start height (%d) is past end height (%d)",
			startHeight, endHeight)
	}

	resultsLength := int(endHeight - startHeight + 1)
	if resultsLength > maxResults {
		return nil, fmt.Errorf("number of results (%d) would exceed max (%d)",
			resultsLength, maxResults)
	}

	// Walk backwards from endHeight to startHeight, collecting block hashes.
	node := endNode
	hashes := make([]chainhash.Hash, resultsLength)
	for i := resultsLength - 1; i >= 0; i-- {
		hashes[i] = node.hash
		node = node.parent
	}
	return hashes, nil
}

// IntervalBlockHashes returns hashes for all blocks that are ancestors of
// endHash where the block height is a positive multiple of interval.
//
// This function is safe for concurrent access.
func (b *BlockChain) IntervalBlockHashes(endHash *chainhash.Hash, interval int,
) ([]chainhash.Hash, error) {

	endNode := b.index.LookupNode(endHash)
	if endNode == nil {
		return nil, fmt.Errorf("no known block header with hash %v", endHash)
	}
	if !b.index.NodeStatus(endNode).KnownValid() {
		return nil, fmt.Errorf("block %v is not yet validated", endHash)
	}
	endHeight := endNode.height

	resultsLength := int(endHeight) / interval
	hashes := make([]chainhash.Hash, resultsLength)

	b.bestChain.mtx.Lock()
	defer b.bestChain.mtx.Unlock()

	blockNode := endNode
	for index := int(endHeight) / interval; index > 0; index-- {
		// Use the bestChain chainView for faster lookups once lookup intersects
		// the best chain.
		blockHeight := int32(index * interval)
		if b.bestChain.contains(blockNode) {
			blockNode = b.bestChain.nodeByHeight(blockHeight)
		} else {
			blockNode = blockNode.Ancestor(blockHeight)
		}

		hashes[index-1] = blockNode.hash
	}

	return hashes, nil
}

// locateInventory returns the node of the block after the first known block in
// the locator along with the number of subsequent nodes needed to either reach
// the provided stop hash or the provided max number of entries.
//
// In addition, there are two special cases:
//
//   - When no locators are provided, the stop hash is treated as a request for
//     that block, so it will either return the node associated with the stop hash
//     if it is known, or nil if it is unknown
//   - When locators are provided, but none of them are known, nodes starting
//     after the genesis block will be returned
//
// This is primarily a helper function for the locateBlocks and locateHeaders
// functions.
//
// This function MUST be called with the chain state lock held (for reads).
func (b *BlockChain) locateInventory(locator BlockLocator, hashStop *chainhash.Hash, maxEntries uint32) (*blockNode, uint32) {
	// There are no block locators so a specific block is being requested
	// as identified by the stop hash.
	stopNode := b.index.LookupNode(hashStop)
	if len(locator) == 0 {
		if stopNode == nil {
			// No blocks with the stop hash were found so there is
			// nothing to do.
			return nil, 0
		}
		return stopNode, 1
	}

	// Find the most recent locator block hash in the main chain.  In the
	// case none of the hashes in the locator are in the main chain, fall
	// back to the genesis block.
	startNode := b.bestChain.Genesis()
	for _, hash := range locator {
		node := b.index.LookupNode(hash)
		if node != nil && b.bestChain.Contains(node) {
			startNode = node
			break
		}
	}

	// Start at the block after the most recently known block.  When there
	// is no next block it means the most recently known block is the tip of
	// the best chain, so there is nothing more to do.
	startNode = b.bestChain.Next(startNode)
	if startNode == nil {
		log.Debugf("startNode next is nil")
		return nil, 0
	}

	// Calculate how many entries are needed.
	total := uint32((b.bestChain.Tip().height - startNode.height) + 1)
	if stopNode != nil && b.bestChain.Contains(stopNode) &&
		stopNode.height >= startNode.height {

		total = uint32((stopNode.height - startNode.height) + 1)
	}
	if total > maxEntries {
		total = maxEntries
	}

	log.Debugf("Will sync block from : %s, Height: %d, total: %d", startNode.hash.String(), startNode.height, total)

	return startNode, total
}

// locateBlocks returns the hashes of the blocks after the first known block in
// the locator until the provided stop hash is reached, or up to the provided
// max number of block hashes.
//
// See the comment on the exported function for more details on special cases.
//
// This function MUST be called with the chain state lock held (for reads).
func (b *BlockChain) locateBlocks(locator BlockLocator, hashStop *chainhash.Hash, maxHashes uint32) []chainhash.Hash {
	// Find the node after the first known block in the locator and the
	// total number of nodes after it needed while respecting the stop hash
	// and max entries.
	node, total := b.locateInventory(locator, hashStop, maxHashes)
	if total == 0 {
		return nil
	}

	// Populate and return the found hashes.
	hashes := make([]chainhash.Hash, 0, total)
	for i := uint32(0); i < total; i++ {
		log.Debugf("Locate Block Hash: %s, Height: %d", node.hash.String(), node.height)
		hashes = append(hashes, node.hash)
		node = b.bestChain.Next(node)
	}
	return hashes
}

// LocateBlocks returns the hashes of the blocks after the first known block in
// the locator until the provided stop hash is reached, or up to the provided
// max number of block hashes.
//
// In addition, there are two special cases:
//
//   - When no locators are provided, the stop hash is treated as a request for
//     that block, so it will either return the stop hash itself if it is known,
//     or nil if it is unknown
//   - When locators are provided, but none of them are known, hashes starting
//     after the genesis block will be returned
//
// This function is safe for concurrent access.
func (b *BlockChain) LocateBlocks(locator BlockLocator, hashStop *chainhash.Hash, maxHashes uint32) []chainhash.Hash {
	b.chainLock.RLock()
	hashes := b.locateBlocks(locator, hashStop, maxHashes)
	b.chainLock.RUnlock()
	return hashes
}

// locateHeaders returns the headers of the blocks after the first known block
// in the locator until the provided stop hash is reached, or up to the provided
// max number of block headers.
//
// See the comment on the exported function for more details on special cases.
//
// This function MUST be called with the chain state lock held (for reads).
func (b *BlockChain) locateHeaders(locator BlockLocator, hashStop *chainhash.Hash, maxHeaders uint32) []wire.BlockHeader {
	// Find the node after the first known block in the locator and the
	// total number of nodes after it needed while respecting the stop hash
	// and max entries.
	node, total := b.locateInventory(locator, hashStop, maxHeaders)
	if total == 0 {
		return nil
	}

	// Populate and return the found headers.
	headers := make([]wire.BlockHeader, 0, total)
	for i := uint32(0); i < total; i++ {
		headers = append(headers, node.Header())
		node = b.bestChain.Next(node)
	}
	return headers
}

// LocateHeaders returns the headers of the blocks after the first known block
// in the locator until the provided stop hash is reached, or up to a max of
// wire.MaxBlockHeadersPerMsg headers.
//
// In addition, there are two special cases:
//
//   - When no locators are provided, the stop hash is treated as a request for
//     that header, so it will either return the header for the stop hash itself
//     if it is known, or nil if it is unknown
//   - When locators are provided, but none of them are known, headers starting
//     after the genesis block will be returned
//
// This function is safe for concurrent access.
func (b *BlockChain) LocateHeaders(locator BlockLocator, hashStop *chainhash.Hash) []wire.BlockHeader {
	b.chainLock.RLock()
	headers := b.locateHeaders(locator, hashStop, wire.MaxBlockHeadersPerMsg)
	b.chainLock.RUnlock()
	return headers
}

// InvalidateBlock invalidates the requested block and all its descedents.  If a block
// in the best chain is invalidated, the active chain tip will be the parent of the
// invalidated block.
//
// This function is safe for concurrent access.
func (b *BlockChain) InvalidateBlock(hash *chainhash.Hash) error {
	b.chainLock.Lock()
	defer b.chainLock.Unlock()

	node := b.index.LookupNode(hash)
	if node == nil {
		// Return an error if the block doesn't exist.
		return fmt.Errorf("Requested block hash of %s is not found "+
			"and thus cannot be invalidated.", hash)
	}
	if node.height == 0 {
		return fmt.Errorf("Requested block hash of %s is a at height 0 "+
			"and is thus a genesis block and cannot be invalidated.",
			node.hash)
	}

	// Nothing to do if the given block is already invalid.
	if node.status.KnownInvalid() {
		return nil
	}

	// Set the status of the block being invalidated.
	b.index.SetStatusFlags(node, statusValidateFailed)
	b.index.UnsetStatusFlags(node, statusValid)

	// If the block we're invalidating is not on the best chain, we simply
	// mark the block and all its descendants as invalid and return.
	if !b.bestChain.Contains(node) {
		// Grab all the tips excluding the active tip.
		tips := b.index.InactiveTips(b.bestChain)
		for _, tip := range tips {
			// Continue if the given inactive tip is not a descendant of the block
			// being invalidated.
			if !tip.IsAncestor(node) {
				continue
			}

			// Keep going back until we get to the block being invalidated.
			// For each of the parent, we'll unset valid status and set invalid
			// ancestor status.
			for n := tip; n != nil && n != node; n = n.parent {
				// Continue if it's already invalid.
				if n.status.KnownInvalid() {
					continue
				}
				b.index.SetStatusFlags(n, statusInvalidAncestor)
				b.index.UnsetStatusFlags(n, statusValid)
			}
		}

		if writeErr := b.index.flushToDB(); writeErr != nil {
			return fmt.Errorf("Error flushing block index "+
				"changes to disk: %v", writeErr)
		}

		// Return since the block being invalidated is on a side branch.
		// Nothing else left to do.
		return nil
	}

	// If we're here, it means a block from the active chain tip is getting
	// invalidated.
	//
	// Grab all the nodes to detach from the active chain.
	detachNodes := list.New()
	for n := b.bestChain.Tip(); n != nil && n != node; n = n.parent {
		// Continue if it's already invalid.
		if n.status.KnownInvalid() {
			continue
		}

		// Change the status of the block node.
		b.index.SetStatusFlags(n, statusInvalidAncestor)
		b.index.UnsetStatusFlags(n, statusValid)
		detachNodes.PushBack(n)
	}

	// Push back the block node being invalidated.
	detachNodes.PushBack(node)

	// Reorg back to the parent of the block being invalidated.
	// Nothing to attach so just pass an empty list.
	err := b.reorganizeChain(detachNodes, list.New())
	if err != nil {
		return err
	}

	if writeErr := b.index.flushToDB(); writeErr != nil {
		log.Warnf("Error flushing block index changes to disk: %v", writeErr)
	}

	// Grab all the tips.
	tips := b.index.InactiveTips(b.bestChain)
	tips = append(tips, b.bestChain.Tip())

	// Here we'll check if the invalidation of the block in the active tip
	// changes the status of the chain tips.  If a side branch now has more
	// worksum, it becomes the active chain tip.
	var bestTip *blockNode
	for _, tip := range tips {
		// Skip invalid tips as they cannot become the active tip.
		if tip.status.KnownInvalid() {
			continue
		}

		// If we have no best tips, then set this tip as the best tip.
		if bestTip == nil {
			bestTip = tip
		} else {
			// If there is an existing best tip, then compare it
			// against the current tip.
			if tip.workSum.Cmp(bestTip.workSum) == 1 {
				bestTip = tip
			}
		}
	}

	// Return if the best tip is the current tip.
	if bestTip == b.bestChain.Tip() {
		return nil
	}

	// Reorganize to the best tip if a side branch is now the most work tip.
	detachNodes, attachNodes := b.getReorganizeNodes(bestTip)
	err = b.reorganizeChain(detachNodes, attachNodes)

	if writeErr := b.index.flushToDB(); writeErr != nil {
		log.Warnf("Error flushing block index changes to disk: %v", writeErr)
	}

	return err
}

// ReconsiderBlock reconsiders the validity of the block with the given hash.
//
// This function is safe for concurrent access.
func (b *BlockChain) ReconsiderBlock(hash *chainhash.Hash) error {
	b.chainLock.Lock()
	defer b.chainLock.Unlock()

	log.Infof("Reconsidering block_hash=%v", hash[:])

	reconsiderNode := b.index.LookupNode(hash)
	if reconsiderNode == nil {
		// Return an error if the block doesn't exist.
		return fmt.Errorf("requested block hash of %s is not found "+
			"and thus cannot be reconsidered", hash)
	}

	// Nothing to do if the given block is already valid.
	if reconsiderNode.status.KnownValid() {
		log.Infof("block_hash=%x is valid, nothing to reconsider", hash[:])
		return nil
	}

	// Clear the status of the block being reconsidered.
	b.index.UnsetStatusFlags(reconsiderNode, statusInvalidAncestor)
	b.index.UnsetStatusFlags(reconsiderNode, statusValidateFailed)

	// Grab all the tips.
	tips := b.index.InactiveTips(b.bestChain)
	tips = append(tips, b.bestChain.Tip())

	log.Debugf("Examining inactive chain tips for reconsideration")

	// Go through all the tips and unset the status for all the descendents of the
	// block being reconsidered.
	var reconsiderTip *blockNode
	for _, tip := range tips {
		// Continue if the given inactive tip is not a descendant of the block
		// being invalidated.
		if !tip.IsAncestor(reconsiderNode) {
			// Set as the reconsider tip if the block node being reconsidered
			// is a tip.
			if tip == reconsiderNode {
				reconsiderTip = reconsiderNode
			}
			continue
		}

		// Mark the current tip as the tip being reconsidered.
		reconsiderTip = tip

		// Unset the status of all the parents up until it reaches the block
		// being reconsidered.
		for n := tip; n != nil && n != reconsiderNode; n = n.parent {
			b.index.UnsetStatusFlags(n, statusInvalidAncestor)
		}
	}

	// Compare the cumulative work for the branch being reconsidered.
	bestTipWork := b.bestChain.Tip().workSum
	if reconsiderTip.workSum.Cmp(bestTipWork) <= 0 {
		log.Debugf("Tip to reconsider has less cumulative work than current "+
			"chain tip: %v vs %v", reconsiderTip.workSum, bestTipWork)
		return nil
	}

	// If the reconsider tip has a higher cumulative work, then reorganize
	// to it after checking the validity of the nodes.
	detachNodes, attachNodes := b.getReorganizeNodes(reconsiderTip)

	// We're checking if the reorganization that'll happen is actually valid.
	// While this is called in reorganizeChain, we call it beforehand as the error
	// returned from reorganizeChain doesn't differentiate between actual disconnect/
	// connect errors or whether the branch we're trying to fork to is invalid.
	//
	// The block status changes here without being flushed so we immediately flush
	// the blockindex after we call this function.
	_, _, _, err := b.verifyReorganizationValidity(detachNodes, attachNodes)
	if writeErr := b.index.flushToDB(); writeErr != nil {
		log.Warnf("Error flushing block index changes to disk: %v", writeErr)
	}
	if err != nil {
		if err == ErrDevXAPCombinedUnavailable || err == ErrDevXAPCombinedDisabled ||
			errors.Is(err, errDevBTCNativeMUnavailable) || errors.Is(err, errDevBTCNativeMDisabled) {
			return err
		}
		// If we errored out during the verification of the reorg branch,
		// it's ok to return nil as we reconsidered the block and determined
		// that it's invalid.
		return nil
	}

	return b.reorganizeChain(detachNodes, attachNodes)
}

// IndexManager provides a generic interface that the is called when blocks are
// connected and disconnected to and from the tip of the main chain for the
// purpose of supporting optional indexes.
type IndexManager interface {
	// Init is invoked during chain initialize in order to allow the index
	// manager to initialize itself and any indexes it is managing.  The
	// channel parameter specifies a channel the caller can close to signal
	// that the process should be interrupted.  It can be nil if that
	// behavior is not desired.
	Init(*BlockChain, <-chan struct{}) error

	// ConnectBlock is invoked when a new block has been connected to the
	// main chain. The set of output spent within a block is also passed in
	// so indexers can access the previous output scripts input spent if
	// required.
	ConnectBlock(database.Tx, *btcutil.Block, []SpentTxOut) error

	// DisconnectBlock is invoked when a block has been disconnected from
	// the main chain. The set of outputs scripts that were spent within
	// this block is also returned so indexers can clean up the prior index
	// state for this block.
	DisconnectBlock(database.Tx, *btcutil.Block, []SpentTxOut) error
}

// ContractBlockValidator validates all enabled contract execution engines for
// a block after its input UTXOs have been loaded into the view.
type ContractBlockValidator interface {
	ValidateContractBlock(block *btcutil.Block, view *UtxoViewpoint) error
}

// AssetIndexReadiness exposes the canonical in-memory asset-index tip used by
// contract consensus validation.
type AssetIndexReadiness interface {
	GetInternalTip() (int, chainhash.Hash, bool)
	InternalTipReady(height int, hash *chainhash.Hash) bool
	EnsureInternalTip(height int, hash *chainhash.Hash, tip int) error
	WaitForInternalTip(height int, hash *chainhash.Hash, interrupt <-chan struct{}) error
}

// ContractBlockStateProvider is optionally implemented by a
// ContractBlockValidator that can expose post-state generated during block
// validation without requiring blockchain to know any concrete contract engine
// store type.
type ContractBlockStateProvider interface {
	ContractBlockPostState(module contractframework.ModuleType, hash *chainhash.Hash) (contractframework.EngineState, bool)
}

// ContractBlockStateReleaser releases transient validation snapshots only
// after the enclosing block database transaction has committed successfully.
type ContractBlockStateReleaser interface {
	ReleaseContractBlockPostState(module contractframework.ModuleType, hash *chainhash.Hash)
}

// ContractStateManager persists and rolls back contract post-state snapshots.
// The implementation lives outside blockchain so concrete contract engine state
// codecs stay in the contract package tree.
type ContractStateManager interface {
	StoreContractBlockState(database.Tx, *chainhash.Hash, ContractBlockStateProvider) error
	DeleteContractBlockState(database.Tx, *chainhash.Hash, *chainhash.Hash) error
}

// Config is a descriptor which specifies the blockchain instance configuration.
type Config struct {
	planConfig
	// DB defines the database which houses the blocks and will be used to
	// store all metadata created by this package such as the utxo set.
	//
	// This field is required.
	DB database.DB

	// The maximum size in bytes of the UTXO cache.
	//
	// This field is required.
	UtxoCacheMaxSize uint64

	// Interrupt specifies a channel the caller can close to signal that
	// long running operations, such as catching up indexes or performing
	// database migrations, should be interrupted.
	//
	// This field can be nil if the caller does not desire the behavior.
	Interrupt <-chan struct{}

	// ChainParams identifies which chain parameters the chain is associated
	// with.
	//
	// This field is required.
	ChainParams *chaincfg.Params

	// Checkpoints hold caller-defined checkpoints that should be added to
	// the default checkpoints in ChainParams.  Checkpoints must be sorted
	// by height.
	//
	// This field can be nil if the caller does not wish to specify any
	// checkpoints.
	Checkpoints []chaincfg.Checkpoint

	// TimeSource defines the median time source to use for things such as
	// block processing and determining whether or not the chain is current.
	//
	// The caller is expected to keep a reference to the time source as well
	// and add time samples from other peers on the network so the local
	// time is adjusted to be in agreement with other peers.
	TimeSource MedianTimeSource

	// SigCache defines a signature cache to use when when validating
	// signatures.  This is typically most useful when individual
	// transactions are already being validated prior to their inclusion in
	// a block such as what is usually done via a transaction memory pool.
	//
	// This field can be nil if the caller is not interested in using a
	// signature cache.
	SigCache *txscript.SigCache

	// IndexManager defines an index manager to use when initializing the
	// chain and connecting and disconnecting blocks.
	//
	// This field can be nil if the caller does not wish to make use of an
	// index manager.
	IndexManager IndexManager

	AssetIndexManager *indexer.IndexerMgr

	// AssetIndexReadiness may be supplied independently in tests. Production
	// defaults it to AssetIndexManager.
	AssetIndexReadiness AssetIndexReadiness

	// ContractBlockValidator optionally validates all contract execution
	// engines through a single external interface.
	ContractBlockValidator ContractBlockValidator

	// ContractStateManager optionally persists contract post-states generated
	// by ContractBlockValidator during block connection and removes them during
	// disconnect.
	ContractStateManager ContractStateManager

	// HashCache defines a transaction hash mid-state cache to use when
	// validating transactions. This cache has the potential to greatly
	// speed up transaction validation as re-using the pre-calculated
	// mid-state eliminates the O(N^2) validation complexity due to the
	// SigHashAll flag.
	//
	// This field can be nil if the caller is not interested in using a
	// signature cache.
	HashCache *txscript.HashCache

	// Prune specifies the target database usage (in bytes) the database
	// will target for with block files.  Prune at 0 specifies that no
	// blocks will be deleted.
	Prune uint64

	// OnBlockConnected is called after a best-chain block, optional indexes,
	// SatoshiNet indexer, and UTXO cache flush have completed.
	OnBlockConnected func(int32)

	// DevXAPCombinedRegistration is nil for normal node startup. An isolated
	// composition must explicitly supply its pinned development BTC source.
	DevXAPCombinedRegistration *DevXAPCombinedRegistrationConfig

	// DevBTCNativeM enables only the isolated native M block application.
	// It is not supplied by ordinary startup or implied by RegNet alone.
	DevBTCNativeM *DevBTCNativeMConfig
}

// New returns a BlockChain instance using the provided configuration details.
func New(config *Config) (*BlockChain, error) {
	// Enforce required config fields.
	if config.DB == nil {
		return nil, AssertError("blockchain.New database is nil")
	}
	if config.ChainParams == nil {
		return nil, AssertError("blockchain.New chain parameters nil")
	}
	if config.TimeSource == nil {
		return nil, AssertError("blockchain.New timesource is nil")
	}

	// Generate a checkpoint by height map from the provided checkpoints
	// and assert the provided checkpoints are sorted by height as required.
	var checkpointsByHeight map[int32]*chaincfg.Checkpoint
	var prevCheckpointHeight int32
	if config.ChainParams.Net == wire.RegNet {
		prevCheckpointHeight = -1 // Permit this network's genesis checkpoint.
	}
	if len(config.Checkpoints) > 0 {
		checkpointsByHeight = make(map[int32]*chaincfg.Checkpoint)
		for i := range config.Checkpoints {
			checkpoint := &config.Checkpoints[i]
			if checkpoint.Height <= prevCheckpointHeight {
				return nil, AssertError("blockchain.New " +
					"checkpoints are not sorted by height")
			}

			checkpointsByHeight[checkpoint.Height] = checkpoint
			prevCheckpointHeight = checkpoint.Height
		}
	}

	params := config.ChainParams
	indexedETH := config.DevBTCNativeM != nil && config.DevBTCNativeM.ArrivalMode == DevETHNativeArrivalT &&
		config.DevBTCNativeM.IndexerEndpoint != ""
	if config.DevBTCNativeM != nil && (config.Prune != 0 ||
		config.DevXAPCombinedRegistration != nil && (!indexedETH || config.DevXAPCombinedRegistration.BTCETHFull != nil)) {
		return nil, fmt.Errorf("native M development requires its own unpruned database and admission profile")
	}
	if indexedETH && config.DevXAPCombinedRegistration != nil {
		a, c := config.DevBTCNativeM, config.DevXAPCombinedRegistration
		if a.Instance != c.Instance || a.Universe != c.Universe || a.BitcoinGenesis != c.BitcoinGenesis {
			return nil, fmt.Errorf("ETH inbound and BTC registration require the same XAP instance")
		}
	}
	if config.DevXAPCombinedRegistration != nil && config.DevXAPCombinedRegistration.BTCETHFull != nil && config.Prune != 0 {
		return nil, fmt.Errorf("BTC to ETH combined F development requires an unpruned database")
	}
	devXAP, err := newDevXAPCombinedContext(config.DevXAPCombinedRegistration, params)
	if err != nil {
		return nil, err
	}
	devM, err := newDevBTCNativeMContext(config.DevBTCNativeM, params)
	if err != nil {
		return nil, err
	}
	if indexedETH && config.DevXAPCombinedRegistration != nil {
		cfg := config.DevBTCNativeM
		source := DevBTCNativeMConfig{
			ArrivalMode: DevBTCNativeArrivalT, Socket: config.DevXAPCombinedRegistration.Socket,
			Instance: cfg.Instance, BitcoinGenesis: cfg.BitcoinGenesis, Universe: cfg.Universe,
			TxVersion: cfg.TxVersion, FirstHeight: cfg.FirstHeight,
		}
		devM.source, err = openDevBTCNativeMSource(source)
		if err != nil {
			return nil, err
		}
	}
	targetTimespan := int64(params.TargetTimespan / time.Second)
	targetTimePerBlock := int64(params.TargetTimePerBlock / time.Second)
	adjustmentFactor := params.RetargetAdjustmentFactor
	plan, err := config.planConfig.pin(params)
	if err != nil {
		return nil, err
	}
	b := BlockChain{
		plan:                   plan,
		checkpoints:            config.Checkpoints,
		checkpointsByHeight:    checkpointsByHeight,
		db:                     config.DB,
		chainParams:            params,
		timeSource:             config.TimeSource,
		sigCache:               config.SigCache,
		indexManager:           config.IndexManager,
		assetIndexerMgr:        config.AssetIndexManager,
		assetIndexReadiness:    config.AssetIndexReadiness,
		contractBlockValidator: config.ContractBlockValidator,
		contractStateManager:   config.ContractStateManager,
		interrupt:              config.Interrupt,
		validationCache:        newBlockValidationCache(),
		devXAPCombined:         devXAP,
		devBTCNativeM:          devM,
		minRetargetTimespan:    targetTimespan / adjustmentFactor,
		maxRetargetTimespan:    targetTimespan * adjustmentFactor,
		blocksPerRetarget:      int32(targetTimespan / targetTimePerBlock),
		index:                  newBlockIndex(config.DB, params),
		utxoCache:              newUtxoCache(config.DB, config.UtxoCacheMaxSize),
		hashCache:              config.HashCache,
		bestChain:              newChainView(nil),
		onBlockConnected:       config.OnBlockConnected,
		orphans:                make(map[chainhash.Hash]*orphanBlock),
		prevOrphans:            make(map[chainhash.Hash][]*orphanBlock),
		deploymentCaches:       newThresholdCaches(chaincfg.DefinedDeployments),
		pruneTarget:            config.Prune,
	}
	if devM.hasDevBTCNativeMStorage() || devM != nil && devM.fManifest != nil {
		b.utxoCache.nativeStorage = devM
	}
	if b.assetIndexReadiness == nil && b.assetIndexerMgr != nil {
		b.assetIndexReadiness = b.assetIndexerMgr
	}

	// Ensure all the deployments are synchronized with our clock if
	// needed.
	for _, deployment := range b.chainParams.Deployments {
		deploymentStarter := deployment.DeploymentStarter
		if clockStarter, ok := deploymentStarter.(chaincfg.ClockConsensusDeploymentStarter); ok {
			clockStarter.SynchronizeClock(&b)
		}

		deploymentEnder := deployment.DeploymentEnder
		if clockEnder, ok := deploymentEnder.(chaincfg.ClockConsensusDeploymentEnder); ok {
			clockEnder.SynchronizeClock(&b)
		}
	}

	// Initialize the chain state from the passed database.  When the db
	// does not yet contain any chain state, both it and the chain state
	// will be initialized to contain only the genesis block.
	if err := b.checkDevXAPCombinedDBScope(); err != nil {
		return nil, err
	}
	if err := b.pinPlanM(); err != nil {
		return nil, err
	}
	if err := b.checkDevBTCNativeMDBScope(); err != nil {
		return nil, err
	}
	if b.DevETHNativeTRegistrationEnabled() {
		if err := b.db.View(func(dbTx database.Tx) error { return b.checkDevETHNativeTPairSeal(dbTx, true) }); err != nil {
			return nil, err
		}
	}
	if err := b.initChainState(); err != nil {
		return nil, err
	}
	if b.DevBTCETHFullCombinedEnabled() {
		if err := b.db.View(func(dbTx database.Tx) error {
			return b.checkDevBTCETHFullHistory(dbTx, b.bestChain.Tip())
		}); err != nil {
			return nil, err
		}
	}
	if b.DevETHNativeTRegistrationEnabled() {
		tip := b.bestChain.Tip()
		if err := b.db.View(func(dbTx database.Tx) error {
			return b.checkDevETHNativeTPairSeal(dbTx, tip != nil && tip.height == 0 && tip.hash == *b.chainParams.GenesisHash)
		}); err != nil {
			return nil, err
		}
	}

	// Perform any upgrades to the various chain-specific buckets as needed.
	if err := b.maybeUpgradeDbBuckets(config.Interrupt); err != nil {
		return nil, err
	}

	// Initialize and catch up all of the currently active optional indexes
	// as needed.
	if config.IndexManager != nil {
		err := config.IndexManager.Init(&b, config.Interrupt)
		if err != nil {
			return nil, err
		}
	}

	// Initialize rule change threshold state caches.
	if err := b.initThresholdCaches(); err != nil {
		return nil, err
	}

	// Make sure the utxo state is catched up if it was left in an inconsistent
	// state.
	bestNode := b.bestChain.Tip()
	var committedTD3Block *btcutil.Block
	var committedTD3 devTD3Record
	if err := b.initConsistentState(bestNode, config.Interrupt, func(block *btcutil.Block, record devTD3Record) {
		committedTD3Block, committedTD3 = block, record
	}); err != nil {
		return nil, err
	}
	if err := b.sealDevBTCETHFullScope(); err != nil {
		return nil, err
	}
	if err := b.sealDevETHNativeTPair(); err != nil {
		return nil, err
	}
	log.Infof("Chain state (height %d, hash %v, totaltx %d, work %v)",
		bestNode.height, bestNode.hash, b.stateSnapshot.TotalTxns,
		bestNode.workSum)

	b.ShowAllUtxo()

	// Advertise the already checked restart fact only after chain startup
	// has succeeded and before the asset indexer starts RPC catch-up.
	if committedTD3Block != nil {
		b.publishDevNativeBTCD3SatsProjection(committedTD3Block, committedTD3)
	}
	return &b, nil
}

// CachedStateSize returns the total size of the cached state of the blockchain
// in bytes.
func (b *BlockChain) CachedStateSize() uint64 {
	b.chainLock.Lock()
	defer b.chainLock.Unlock()
	return b.utxoCache.totalMemoryUsage()
}

func (b *BlockChain) ShowAllUtxo() {
	log.Debugf("**************************************")
	log.Debugf("ShowAllUtxo")
	log.Debugf("Last Flush Time: %s", b.utxoCache.lastFlushTime.Format(time.DateTime))
	for index, entrymap := range b.utxoCache.cachedEntries.maps {
		log.Debugf("Map index: %d", index)
		for outpoint, entry := range entrymap {
			hash := outpoint.Hash.String()
			log.Debugf("Utxo: %s:%d", hash, outpoint.Index)
			log.Debugf("Amount: %d", entry.amount)
			for _, asset := range entry.txAssets {
				log.Debugf("Assets Name: [%s,%s,%s]", asset.Name.Protocol, asset.Name.Type, asset.Name.Ticker)
				log.Debugf("Assets Amount: [%s]", asset.Amount.String())
				log.Debugf("Assets BindingSat: [%d]", asset.BindingSat)
			}
			log.Debugf("pkScript: %x", entry.pkScript)
			log.Debugf("blockHeight: %x", entry.blockHeight)
		}

	}
}
