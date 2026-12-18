// Copyright (c) 2014-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package mining

import (
	"bytes"
	"container/heap"
	"fmt"
	"slices"
	"time"

	"github.com/sat20-labs/satoshinet/anchortx"
	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	contractapi "github.com/sat20-labs/satoshinet/contract"
	contractcommon "github.com/sat20-labs/satoshinet/contract"
	contractengine "github.com/sat20-labs/satoshinet/contract/engine"
	contractframework "github.com/sat20-labs/satoshinet/contract/framework"
	"github.com/sat20-labs/satoshinet/indexer/common"

	"github.com/sat20-labs/satoshinet/stp"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

const (
	// MinHighPriority is the minimum priority value that allows a
	// transaction to be considered high priority.
	MinHighPriority = btcutil.SatoshiPerBitcoin * 144.0 / 250

	// blockHeaderOverhead is the max number of bytes it takes to serialize
	// a block header and max possible transaction count.
	blockHeaderOverhead = wire.MaxBlockHeaderPayload + wire.MaxVarIntPayload

	// CoinbaseFlags is added to the coinbase script of a generated block
	// and is used to monitor BIP16 support as well as blocks that are
	// generated via btcd.
	CoinbaseFlags = "/satoshinet/"
)

// TxDesc is a descriptor about a transaction in a transaction source along with
// additional metadata.
type TxDesc struct {
	// Tx is the transaction associated with the entry.
	Tx *btcutil.Tx

	// Added is the time when the entry was added to the source pool.
	Added time.Time

	// Height is the block height when the entry was added to the source
	// pool.
	Height int32

	// Fee is the total fee the transaction associated with the entry pays.
	Fee int64

	// FeeRanges is the fee sats ranges the transaction associated with the entry pays.
	FeeAssets wire.TxAssets

	// FeePerKB is the fee the transaction pays in Satoshi per 1000 bytes.
	FeePerKB int64
}

// TxSource represents a source of transactions to consider for inclusion in
// new blocks.
//
// The interface contract requires that all of these methods are safe for
// concurrent access with respect to the source.
type TxSource interface {
	// LastUpdated returns the last time a transaction was added to or
	// removed from the source pool.
	LastUpdated() time.Time

	// MiningDescs returns a slice of mining descriptors for all the
	// transactions in the source pool.
	MiningDescs() []*TxDesc

	// HaveTransaction returns whether or not the passed transaction hash
	// exists in the source pool.
	HaveTransaction(hash *chainhash.Hash) bool

	Count() int
}

// txPrioItem houses a transaction along with extra information that allows the
// transaction to be prioritized and track dependencies on other transactions
// which have not been mined into a block yet.
type txPrioItem struct {
	tx                   *btcutil.Tx
	anchorFundingUtxo    string
	fee                  int64
	priority             float64
	feePerKB             int64
	feeAssets            wire.TxAssets
	contractTx           bool
	protocolFeeCandidate bool
	protocolFeeExempt    bool
	contractPriority     int
	contractTxType       contractcommon.TxType
	contractGasLimit     int64

	// dependsOn holds a map of transaction hashes which this one depends
	// on.  It will only be set when the transaction references other
	// transactions in the source pool and hence must come after them in
	// a block.
	dependsOn map[chainhash.Hash]struct{}
}

// txPriorityQueueLessFunc describes a function that can be used as a compare
// function for a transaction priority queue (txPriorityQueue).
type txPriorityQueueLessFunc func(*txPriorityQueue, int, int) bool

// txPriorityQueue implements a priority queue of txPrioItem elements that
// supports an arbitrary compare function as defined by txPriorityQueueLessFunc.
type txPriorityQueue struct {
	lessFunc txPriorityQueueLessFunc
	items    []*txPrioItem
}

// Len returns the number of items in the priority queue.  It is part of the
// heap.Interface implementation.
func (pq *txPriorityQueue) Len() int {
	return len(pq.items)
}

// Less returns whether the item in the priority queue with index i should sort
// before the item with index j by deferring to the assigned less function.  It
// is part of the heap.Interface implementation.
func (pq *txPriorityQueue) Less(i, j int) bool {
	return pq.lessFunc(pq, i, j)
}

// Swap swaps the items at the passed indices in the priority queue.  It is
// part of the heap.Interface implementation.
func (pq *txPriorityQueue) Swap(i, j int) {
	pq.items[i], pq.items[j] = pq.items[j], pq.items[i]
}

// Push pushes the passed item onto the priority queue.  It is part of the
// heap.Interface implementation.
func (pq *txPriorityQueue) Push(x interface{}) {
	pq.items = append(pq.items, x.(*txPrioItem))
}

// Pop removes the highest priority item (according to Less) from the priority
// queue and returns it.  It is part of the heap.Interface implementation.
func (pq *txPriorityQueue) Pop() interface{} {
	n := len(pq.items)
	item := pq.items[n-1]
	pq.items[n-1] = nil
	pq.items = pq.items[0 : n-1]
	return item
}

// SetLessFunc sets the compare function for the priority queue to the provided
// function.  It also invokes heap.Init on the priority queue using the new
// function so it can immediately be used with heap.Push/Pop.
func (pq *txPriorityQueue) SetLessFunc(lessFunc txPriorityQueueLessFunc) {
	pq.lessFunc = lessFunc
	heap.Init(pq)
}

// txPQByPriority sorts a txPriorityQueue by transaction priority and then fees
// per kilobyte.
func txPQByPriority(pq *txPriorityQueue, i, j int) bool {
	if less, ok := txPQByContractOrdering(pq, i, j); ok {
		return less
	}

	// Using > here so that pop gives the highest priority item as opposed
	// to the lowest.  Sort by priority first, then fee.
	if pq.items[i].priority == pq.items[j].priority {
		return pq.items[i].feePerKB > pq.items[j].feePerKB
	}
	return pq.items[i].priority > pq.items[j].priority

}

// txPQByFee sorts a txPriorityQueue by fees per kilobyte and then transaction
// priority.
func txPQByFee(pq *txPriorityQueue, i, j int) bool {
	if less, ok := txPQByContractOrdering(pq, i, j); ok {
		return less
	}

	// Using > here so that pop gives the highest fee item as opposed
	// to the lowest.  Sort by fee first, then priority.
	if pq.items[i].feePerKB == pq.items[j].feePerKB {
		return pq.items[i].priority > pq.items[j].priority
	}
	return pq.items[i].feePerKB > pq.items[j].feePerKB
}

func txPQByContractOrdering(pq *txPriorityQueue, i, j int) (bool, bool) {
	left := pq.items[i]
	right := pq.items[j]
	var leftHash chainhash.Hash
	if left.tx != nil {
		leftHash = *left.tx.Hash()
	}
	var rightHash chainhash.Hash
	if right.tx != nil {
		rightHash = *right.tx.Hash()
	}
	var leftClass contractframework.TxClass
	if left.contractTx {
		leftClass = contractframework.TxClass{
			TxType:   left.contractTxType,
			Priority: left.contractPriority,
			GasLimit: left.contractGasLimit,
		}
	}
	var rightClass contractframework.TxClass
	if right.contractTx {
		rightClass = contractframework.TxClass{
			TxType:   right.contractTxType,
			Priority: right.contractPriority,
			GasLimit: right.contractGasLimit,
		}
	}
	return contractframework.CompareMiningOrder(
		leftClass,
		rightClass,
		leftHash,
		rightHash,
	)
}

// newTxPriorityQueue returns a new transaction priority queue that reserves the
// passed amount of space for the elements.  The new priority queue uses either
// the txPQByPriority or the txPQByFee compare function depending on the
// sortByFee parameter and is already initialized for use with heap.Push/Pop.
// The priority queue can grow larger than the reserved space, but extra copies
// of the underlying array can be avoided by reserving a sane value.
func newTxPriorityQueue(reserve int, sortByFee bool) *txPriorityQueue {
	pq := &txPriorityQueue{
		items: make([]*txPrioItem, 0, reserve),
	}
	if sortByFee {
		pq.SetLessFunc(txPQByFee)
	} else {
		pq.SetLessFunc(txPQByPriority)
	}
	return pq
}

func contractPrefix(params *chaincfg.Params) string {
	if params == nil || params.Net != wire.MainNet {
		return contractcommon.TestnetContractPrefix
	}
	return contractcommon.MainnetContractPrefix
}

func contractMiningInfo(tx *wire.MsgTx, contractPrefix string) (bool, int, contractcommon.TxType, int64) {
	class, found, err := contractengine.ClassifyTxForBlockOrderWithPrefix(tx, contractPrefix)
	if err == nil && found {
		return true, class.Priority, class.TxType, class.GasLimit
	}
	return false, 0, 0, 0
}

func shouldSkipLowFeeTx(prioItem *txPrioItem, sortedByFee bool, blockPlusTxWeight uint32, policy *Policy) bool {
	if !sortedByFee {
		return false
	}
	if prioItem.contractTx || prioItem.protocolFeeExempt {
		return false
	}
	return prioItem.fee < int64(policy.TxMinFreeFee) &&
		blockPlusTxWeight >= policy.BlockMinWeight
}

// BlockTemplate houses a block that has yet to be solved along with additional
// details about the fees and the number of signature operations for each
// transaction in the block.
type BlockTemplate struct {
	// Block is a block that is ready to be solved by miners.  Thus, it is
	// completely valid with the exception of satisfying the proof-of-work
	// requirement.
	Block *wire.MsgBlock

	// Fees contains the amount of fees each transaction in the generated
	// template pays in base units.  Since the first transaction is the
	// coinbase, the first entry (offset 0) will contain the negative of the
	// sum of the fees of all other transactions.
	Fees []int64

	// SigOpCosts contains the number of signature operations each
	// transaction in the generated template performs.
	SigOpCosts []int64

	// Height is the height at which the block template connects to the main
	// chain.
	Height int32

	// ValidPayAddress indicates whether or not the template coinbase pays
	// to an address or is redeemable by anyone.  See the documentation on
	// NewBlockTemplate for details on which this can be useful to generate
	// templates without a coinbase payment address.
	ValidPayAddress bool

	// WitnessCommitment is a commitment to the witness data (if any)
	// within the block. This field will only be populted once segregated
	// witness has been activated, and the block contains a transaction
	// which has witness data.
	WitnessCommitment []byte
}

// mergeUtxoView adds all of the entries in viewB to viewA.  The result is that
// viewA will contain all of its original entries plus all of the entries
// in viewB.  It will replace any entries in viewB which also exist in viewA
// if the entry in viewA is spent.
func mergeUtxoView(viewA *blockchain.UtxoViewpoint, viewB *blockchain.UtxoViewpoint) {
	viewAEntries := viewA.Entries()
	for outpoint, entryB := range viewB.Entries() {
		if entryA, exists := viewAEntries[outpoint]; !exists ||
			entryA == nil || entryA.IsSpent() {

			viewAEntries[outpoint] = entryB
		}
	}
}

// standardCoinbaseScript returns a standard script suitable for use as the
// signature script of the coinbase transaction of a new block.  In particular,
// it starts with the block height that is required by version 2 blocks and adds
// the extra nonce as well as additional coinbase flags.
func (g *BlkTmplGenerator) standardCoinbaseScript(nextBlockHeight int32, extraNonce uint64) ([]byte, error) {

	data := common.GetScriptSignData(int(nextBlockHeight), extraNonce)
	sig, err := g.coinbaseSigner([]byte(data))
	if err != nil {
		return nil, err
	}
	//sig := CoinbaseFlags

	return txscript.NewScriptBuilder().AddInt64(int64(nextBlockHeight)).
		AddInt64(int64(extraNonce)).AddData([]byte(sig)).
		Script()
}

// createCoinbaseTx returns a coinbase transaction paying an appropriate subsidy
// based on the passed block height to the provided address.  When the address
// is nil, the coinbase transaction will instead be redeemable by anyone.
//
// See the comment for NewBlockTemplate for more information about why the nil
// address handling is useful.
func createCoinbaseTx(params *chaincfg.Params, coinbaseScript []byte, nextBlockHeight int32, addr btcutil.Address) (*btcutil.Tx, error) {
	// Create the script to pay to the provided payment address if one was
	// specified.  Otherwise create a script that allows the coinbase to be
	// redeemable by anyone.
	var pkScript []byte
	if addr != nil {
		var err error
		pkScript, err = txscript.PayToAddrScript(addr)
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		scriptBuilder := txscript.NewScriptBuilder()
		pkScript, err = scriptBuilder.AddOp(txscript.OP_TRUE).Script()
		if err != nil {
			return nil, err
		}
	}

	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(&wire.TxIn{
		// Coinbase transactions have no inputs, so previous outpoint is
		// zero hash and max index.
		PreviousOutPoint: *wire.NewOutPoint(&chainhash.Hash{},
			wire.MaxPrevOutIndex),
		SignatureScript: coinbaseScript,
		Sequence:        wire.MaxTxInSequenceNum,
	})
	tx.AddTxOut(&wire.TxOut{
		//		Value:    blockchain.CalcBlockSubsidy(nextBlockHeight, params),
		Value:    0, // For satoshinet, no award.
		Assets:   wire.TxAssets{},
		PkScript: pkScript,
	})
	return btcutil.NewTx(tx), nil
}

// spendTransaction updates the passed view by marking the inputs to the passed
// transaction as spent.  It also adds all outputs in the passed transaction
// which are not provably unspendable as available unspent transaction outputs.
func spendTransaction(utxoView *blockchain.UtxoViewpoint, tx *btcutil.Tx, height int32) error {
	for _, txIn := range tx.MsgTx().TxIn {
		entry := utxoView.LookupEntry(txIn.PreviousOutPoint)
		if entry != nil {
			entry.Spend()
		}
	}

	utxoView.AddTxOuts(tx, height)
	return nil
}

// logSkippedDeps logs any dependencies which are also skipped as a result of
// skipping a transaction while generating a block template at the trace level.
func logSkippedDeps(tx *btcutil.Tx, deps map[chainhash.Hash]*txPrioItem) {
	if deps == nil {
		return
	}

	for _, item := range deps {
		log.Debugf("Skipping tx %s since it depends on %s\n",
			item.tx.Hash(), tx.Hash())
	}
}

// MinimumMedianTime returns the minimum allowed timestamp for a block building
// on the end of the provided best chain.  In particular, it is one second after
// the median timestamp of the last several blocks per the chain consensus
// rules.
func MinimumMedianTime(chainState *blockchain.BestState) time.Time {
	return chainState.MedianTime.Add(time.Second)
}

// medianAdjustedTime returns the current time adjusted to ensure it is at least
// one second after the median timestamp of the last several blocks per the
// chain consensus rules.
func medianAdjustedTime(chainState *blockchain.BestState, timeSource blockchain.MedianTimeSource) time.Time {
	// The timestamp for the block must not be before the median timestamp
	// of the last several blocks.  Thus, choose the maximum between the
	// current time and one second after the past median time.  The current
	// timestamp is truncated to a second boundary before comparison since a
	// block timestamp does not supported a precision greater than one
	// second.
	newTimestamp := timeSource.AdjustedTime()
	minTimestamp := MinimumMedianTime(chainState)
	if newTimestamp.Before(minTimestamp) {
		newTimestamp = minTimestamp
	}

	return newTimestamp
}

// BlkTmplGenerator provides a type that can be used to generate block templates
// based on a given mining policy and source of transactions to choose from.
// It also houses additional state required in order to ensure the templates
// are built on top of the current best chain and adhere to the consensus rules.
type BlkTmplGenerator struct {
	policy      *Policy
	chainParams *chaincfg.Params
	txSource    TxSource
	chain       *blockchain.BlockChain
	timeSource  blockchain.MedianTimeSource
	sigCache    *txscript.SigCache
	hashCache   *txscript.HashCache

	// Configured before first use; must not change while the generator is in use.
	coinbaseSigner func([]byte) ([]byte, error)
}

// NewBlkTmplGenerator returns a new block template generator for the given
// policy using transactions from the provided transaction source.
//
// The additional state-related fields are required in order to ensure the
// templates are built on top of the current best chain and adhere to the
// consensus rules.
func NewBlkTmplGenerator(policy *Policy, params *chaincfg.Params,
	txSource TxSource, chain *blockchain.BlockChain,
	timeSource blockchain.MedianTimeSource,
	sigCache *txscript.SigCache,
	hashCache *txscript.HashCache) *BlkTmplGenerator {

	return &BlkTmplGenerator{
		policy:         policy,
		chainParams:    params,
		txSource:       txSource,
		chain:          chain,
		timeSource:     timeSource,
		sigCache:       sigCache,
		hashCache:      hashCache,
		coinbaseSigner: stp.SignMsg,
	}
}

// NewBlockTemplate returns a new block template that is ready to be solved
// using the transactions from the passed transaction source pool and a coinbase
// that either pays to the passed address if it is not nil, or a coinbase that
// is redeemable by anyone if the passed address is nil.  The nil address
// functionality is useful since there are cases such as the getblocktemplate
// RPC where external mining software is responsible for creating their own
// coinbase which will replace the one generated for the block template.  Thus
// the need to have configured address can be avoided.
//
// The transactions selected and included are prioritized according to several
// factors.  First, each transaction has a priority calculated based on its
// value, age of inputs, and size.  Transactions which consist of larger
// amounts, older inputs, and small sizes have the highest priority.  Second, a
// fee per kilobyte is calculated for each transaction.  Transactions with a
// higher fee per kilobyte are preferred.  Finally, the block generation related
// policy settings are all taken into account.
//
// Transactions which only spend outputs from other transactions already in the
// block chain are immediately added to a priority queue which either
// prioritizes based on the priority (then fee per kilobyte) or the fee per
// kilobyte (then priority) depending on whether or not the BlockPrioritySize
// policy setting allots space for high-priority transactions.  Transactions
// which spend outputs from other transactions in the source pool are added to a
// dependency map so they can be added to the priority queue once the
// transactions they depend on have been included.
//
// Once the high-priority area (if configured) has been filled with
// transactions, or the priority falls below what is considered high-priority,
// the priority queue is updated to prioritize by fees per kilobyte (then
// priority).
//
// When the fees per kilobyte drop below the TxMinFreeFee policy setting, the
// transaction will be skipped unless the BlockMinSize policy setting is
// nonzero, in which case the block will be filled with the low-fee/free
// transactions until the block size reaches that minimum size.
//
// Any transactions which would cause the block to exceed the BlockMaxSize
// policy setting, exceed the maximum allowed signature operations per block, or
// otherwise cause the block to be invalid are skipped.
//
// Given the above, a block generated by this function is of the following form:
//
//	 -----------------------------------  --  --
//	|      Coinbase Transaction         |   |   |
//	|-----------------------------------|   |   |
//	|                                   |   |   | ----- policy.BlockPrioritySize
//	|   High-priority Transactions      |   |   |
//	|                                   |   |   |
//	|-----------------------------------|   | --
//	|                                   |   |
//	|                                   |   |
//	|                                   |   |--- policy.BlockMaxSize
//	|  Transactions prioritized by fee  |   |
//	|  until <= policy.TxMinFreeFee     |   |
//	|                                   |   |
//	|                                   |   |
//	|                                   |   |
//	|-----------------------------------|   |
//	|  Low-fee/Non high-priority (free) |   |
//	|  transactions (while block size   |   |
//	|  <= policy.BlockMinSize)          |   |
//	 -----------------------------------  --
func (g *BlkTmplGenerator) NewBlockTemplate(payToAddress btcutil.Address) (*BlockTemplate, error) {
	tmpl, err := g.newBlockTemplate(payToAddress, true)
	if blockchain.IsDevXAPCombinedValidationError(err) {
		// A stale or now invalid BTC registration must not stop ordinary
		// block assembly. Retry once without development metadata.
		if fallback, fallbackErr := g.newBlockTemplate(payToAddress, false); fallbackErr == nil {
			return fallback, nil
		}
	}
	return tmpl, err
}

func (g *BlkTmplGenerator) newBlockTemplate(payToAddress btcutil.Address, includeDevXAP bool) (*BlockTemplate, error) {
	// Extend the most recently known best block.
	best := g.chain.BestSnapshot()
	nextBlockHeight := best.Height + 1
	contractsActive := g.chainParams.ContractsActive(nextBlockHeight)

	// Create a standard coinbase transaction paying to the provided
	// address.  NOTE: The coinbase value will be updated to include the
	// fees from the selected transactions later after they have actually
	// been selected.  It is created here to detect any errors early
	// before potentially doing a lot of work below.  The extra nonce helps
	// ensure the transaction is not a duplicate transaction (paying the
	// same value to the same public key address would otherwise be an
	// identical transaction for block version 1).
	commitment, err := g.planOutput(best.Hash, nextBlockHeight)
	if err != nil {
		return nil, err
	}
	extraNonce := uint64(0)
	coinbaseScript, err := g.standardCoinbaseScript(nextBlockHeight, extraNonce)
	if err != nil {
		return nil, err
	}
	coinbaseTx, err := createCoinbaseTx(g.chainParams, coinbaseScript,
		nextBlockHeight, payToAddress)
	if err != nil {
		return nil, err
	}
	if commitment != nil {
		coinbaseTx.MsgTx().AddTxOut(commitment)
	}
	coinbaseSigOpCost := int64(blockchain.CountSigOps(coinbaseTx)) * blockchain.WitnessScaleFactor

	// Get the current source transactions and create a priority queue to
	// hold the transactions which are ready for inclusion into a block
	// along with some priority related and fee metadata.  Reserve the same
	// number of items that are available for the priority queue.  Also,
	// choose the initial sort order for the priority queue based on whether
	// or not there is an area allocated for high-priority transactions.
	sourceTxns := g.txSource.MiningDescs()
	if len(sourceTxns) == 0 && commitment == nil {
		// No any tx in pool
		err := fmt.Errorf("no any new tx in mempool")
		return nil, err
	}
	sortedByFee := g.policy.BlockPrioritySize == 0
	priorityQueue := newTxPriorityQueue(len(sourceTxns), sortedByFee)

	// Create a slice to hold the transactions to be included in the
	// generated block with reserved space.  Also create a utxo view to
	// house all of the input transactions so multiple lookups can be
	// avoided.
	blockTxns := make([]*btcutil.Tx, 0, len(sourceTxns))
	blockTxns = append(blockTxns, coinbaseTx)
	blockUtxos := g.planView()
	blockUtxos.SetBestHash(&best.Hash)

	// dependers is used to track transactions which depend on another
	// transaction in the source pool.  This, in conjunction with the
	// dependsOn map kept with each dependent transaction helps quickly
	// determine which dependent transactions are now eligible for inclusion
	// in the block once each transaction has been included.
	dependers := make(map[chainhash.Hash]map[chainhash.Hash]*txPrioItem)

	// Create slices to hold the fees and number of signature operations
	// for each of the selected transactions and add an entry for the
	// coinbase.  This allows the code below to simply append details about
	// a transaction as it is selected for inclusion in the final block.
	// However, since the total fees aren't known yet, use a dummy value for
	// the coinbase fee which will be updated later.
	txFees := make([]int64, 0, len(sourceTxns)) // It need to fee and fee ranges?
	txSigOpCosts := make([]int64, 0, len(sourceTxns))
	txFees = append(txFees, -1) // Updated once known
	txSigOpCosts = append(txSigOpCosts, coinbaseSigOpCost)

	log.Debugf("Considering %d transactions for inclusion to new block",
		len(sourceTxns))

	contractPrefix := contractPrefix(g.chainParams)
	anchorFundingUtxos := make(map[string]*chainhash.Hash)
	var devXAPRegistrations []*btcutil.Tx

mempoolLoop:
	for _, txDesc := range sourceTxns {
		// A block can't have more than one coinbase or contain
		// non-finalized transactions.
		tx := txDesc.Tx
		if planLocator(tx.MsgTx()) {
			if includeDevXAP && g.chainParams.Net == wire.RegNet {
				devXAPRegistrations = append(devXAPRegistrations, tx)
			}
			continue
		}
		_, ethAnchor := common.DevETHXAPAscendHint(tx.MsgTx())
		_, btcAnchor := common.DevBTCXAPAscendHint(tx.MsgTx())
		nativeAnchor := ethAnchor || btcAnchor && tx.MsgTx().IsNativeXAP()
		if g.chainParams.Net == wire.RegNet && (nativeAnchor || common.IsDevBTCETHCombinedMetadata(tx.MsgTx()) || common.IsDevETHBTCCombinedMetadata(tx.MsgTx())) {
			if includeDevXAP && (nativeAnchor || g.chain.DevXAPCombinedEnabled()) && g.chainParams.POSV2Active(nextBlockHeight) {
				devXAPRegistrations = append(devXAPRegistrations, tx)
			}
			continue // never use legacy Anchor parsing or fee policy
		}
		// Reject unprepared XAP registration candidates before invoking
		// legacy Anchor source lookup, dependency selection or fee policy.
		semiExit := txscript.NativeSemiD3(tx.MsgTx())
		transparentExit := txscript.NativeTransparentD3(tx.MsgTx())
		if common.HasDevXAPCombinedHint(tx.MsgTx()) ||
			common.HasXAPDescendD3Hint(tx.MsgTx()) && !transparentExit && !semiExit && !tx.MsgTx().IsNativeXAPFullMove() {
			continue
		}
		if !contractsActive && contractapi.IsContractTx(tx.MsgTx(), contractPrefix) {
			continue
		}
		if blockchain.IsCoinBase(tx) {
			log.Debugf("Skipping coinbase tx %s", tx.Hash())
			continue
		}
		anchorFundingUtxo := ""
		if blockchain.IsAnchorTx(tx.MsgTx()) {
			lockedInfo, err := anchortx.GetLockedTxInfo(tx.MsgTx(), false, g.chainParams.POSV2Active(nextBlockHeight))
			if err != nil {
				log.Warnf("Skipping invalid anchor tx %s: %v", tx.Hash(), err)
				continue
			}
			anchorFundingUtxo = lockedInfo.Utxo
		}
		if !blockchain.IsFinalizedTransaction(tx, nextBlockHeight,
			g.timeSource.AdjustedTime()) {

			log.Debugf("Skipping non-finalized tx %s", tx.Hash())
			continue
		}

		// Fetch all of the utxos referenced by this transaction.
		// NOTE: This intentionally does not fetch inputs from the
		// mempool since a transaction which depends on other
		// transactions in the mempool must come after those
		// dependencies in the final generated block.
		utxos, err := g.chain.FetchUtxoView(tx)
		if err != nil {
			log.Warnf("Unable to fetch utxo view for tx %s: %v",
				tx.Hash(), err)
			continue
		}

		// Setup dependencies for any transactions which reference
		// other transactions in the mempool so they can be properly
		// ordered below.
		prioItem := &txPrioItem{tx: tx, anchorFundingUtxo: anchorFundingUtxo}
		prioItem.protocolFeeCandidate = blockchain.IsAnchorTx(tx.MsgTx()) || blockchain.IsDeAnchorTx(tx.MsgTx())
		if contractsActive {
			prioItem.contractTx, prioItem.contractPriority, prioItem.contractTxType, prioItem.contractGasLimit = contractMiningInfo(
				tx.MsgTx(), contractPrefix)
		}
		for _, txIn := range tx.MsgTx().TxIn {
			if anchorFundingUtxo != "" {
				break
			}
			originHash := &txIn.PreviousOutPoint.Hash
			entry := utxos.LookupEntry(txIn.PreviousOutPoint)
			if entry == nil || entry.IsSpent() {
				if !g.txSource.HaveTransaction(originHash) {
					log.Debugf("Skipping tx %s because it "+
						"references unspent output %s "+
						"which is not available",
						tx.Hash(), txIn.PreviousOutPoint)
					continue mempoolLoop
				}

				// The transaction is referencing another
				// transaction in the source pool, so setup an
				// ordering dependency.
				deps, exists := dependers[*originHash]
				if !exists {
					deps = make(map[chainhash.Hash]*txPrioItem)
					dependers[*originHash] = deps
				}
				deps[*prioItem.tx.Hash()] = prioItem
				if prioItem.dependsOn == nil {
					prioItem.dependsOn = make(
						map[chainhash.Hash]struct{})
				}
				prioItem.dependsOn[*originHash] = struct{}{}

			}
		}

		// Calculate the final transaction priority using the input
		// value age sum as well as the adjusted transaction size.  The
		// formula is: sum(inputValue * inputAge) / adjustedTxSize
		prioItem.priority = CalcPriority(tx.MsgTx(), utxos,
			nextBlockHeight)

		// Calculate the fee in Satoshi/kB.
		prioItem.feePerKB = txDesc.FeePerKB
		prioItem.feeAssets = txDesc.FeeAssets
		prioItem.fee = txDesc.Fee

		// Add the transaction to the priority queue to mark it ready
		// for inclusion in the block unless it has dependencies.
		if prioItem.dependsOn == nil {
			heap.Push(priorityQueue, prioItem)
		}

		// Merge the referenced outputs from the input transactions to
		// this transaction into the block utxo view.  This allows the
		// code below to avoid a second lookup.
		mergeUtxoView(blockUtxos, utxos)
	}

	log.Debugf("Priority queue len %d, dependers len %d",
		priorityQueue.Len(), len(dependers))

	// The starting block size is the size of the block header plus the max
	// possible transaction count size, plus the size of the coinbase
	// transaction.
	blockWeight := uint32((blockHeaderOverhead * blockchain.WitnessScaleFactor) +
		blockchain.GetTransactionWeight(coinbaseTx))
	if g.chainParams.POSV2Active(nextBlockHeight) {
		// Commitment output + marker/flag + reserved nonce + approval item.
		blockWeight += uint32((8+1+blockchain.CoinbaseWitnessPkScriptLength)*blockchain.WitnessScaleFactor +
			2 + 1 + 1 + blockchain.CoinbaseWitnessDataLen + 1 + common.MaxPOSApprovalSignatureSize)
	}
	blockSigOpCost := coinbaseSigOpCost
	totalFees := int64(0)
	totalFeeAssets := wire.TxAssets{}
	withdrawn := make(map[uint32]bool)

	// Query the version bits state to see if segwit has been activated, if
	// so then this means that we'll include any transactions with witness
	// data in the mempool, and also add the witness commitment as an
	// OP_RETURN output in the coinbase transaction.
	// segwitState, err := g.chain.ThresholdState(chaincfg.DeploymentSegwit)
	// if err != nil {
	// 	return nil, err
	// }
	// segwitActive := segwitState == blockchain.ThresholdActive
	segwitActive := true    // satsnet support segwit always
	witnessIncluded := true //

	// Choose which transactions make it into the block.
	for priorityQueue.Len() > 0 {
		// Grab the highest priority (or highest fee per kilobyte
		// depending on the sort order) transaction.
		prioItem := heap.Pop(priorityQueue).(*txPrioItem)
		tx := prioItem.tx
		withdrawSource, withdraw := txscript.NativeXAPWithdrawSource(tx.MsgTx())
		if withdraw && withdrawn[withdrawSource] {
			continue
		}
		if g.policy.ContractResultBuilder != nil && prioItem.contractTx &&
			prioItem.contractTxType == contractcommon.TxTypeResult {

			log.Debugf("Skipping mempool contract RESULT tx %s; "+
				"mining will generate canonical contract results", tx.Hash())
			continue
		}

		switch {
		// If segregated witness has not been activated yet, then we
		// shouldn't include any witness transactions in the block.
		case !segwitActive && tx.HasWitness():
			log.Debugf("Skipping tx %s because it segwitActive "+
				"is not activated, but the tx has witness", tx.Hash())
			continue

		// Otherwise, Keep track of if we've included a transaction
		// with witness data or not. If so, then we'll need to include
		// the witness commitment as the last output in the coinbase
		// transaction.
		case segwitActive && !witnessIncluded && tx.HasWitness():
			// If we're about to include a transaction bearing
			// witness data, then we'll also need to include a
			// witness commitment in the coinbase transaction.
			// Therefore, we account for the additional weight
			// within the block with a model coinbase tx with a
			// witness commitment.
			coinbaseCopy := btcutil.NewTx(coinbaseTx.MsgTx().Copy())
			coinbaseCopy.MsgTx().TxIn[0].Witness = [][]byte{
				bytes.Repeat([]byte("a"),
					blockchain.CoinbaseWitnessDataLen),
			}
			coinbaseCopy.MsgTx().AddTxOut(&wire.TxOut{
				PkScript: bytes.Repeat([]byte("a"),
					blockchain.CoinbaseWitnessPkScriptLength),
			})

			// In order to accurately account for the weight
			// addition due to this coinbase transaction, we'll add
			// the difference of the transaction before and after
			// the addition of the commitment to the block weight.
			weightDiff := blockchain.GetTransactionWeight(coinbaseCopy) -
				blockchain.GetTransactionWeight(coinbaseTx)

			blockWeight += uint32(weightDiff)

			witnessIncluded = true
		}

		// Grab any transactions which depend on this one.
		deps := dependers[*tx.Hash()]

		// Enforce maximum block size.  Also check for overflow.
		txWeight := uint32(blockchain.GetTransactionWeight(tx))
		blockPlusTxWeight := blockWeight + txWeight
		if blockPlusTxWeight < blockWeight ||
			blockPlusTxWeight >= g.policy.BlockMaxWeight {

			log.Debugf("Skipping tx %s because it would exceed "+
				"the max block weight", tx.Hash())
			logSkippedDeps(tx, deps)
			continue
		}

		// Enforce maximum signature operation cost per block.  Also
		// check for overflow.
		// Native inputs use their dedicated proof/signature verifier. Do
		// not interpret their commitment locks or native witnesses as
		// legacy script programs. Defer their cost until the checked
		// parent-bound result is installed below, as block validation does.
		native := tx.MsgTx().IsNativeXAP()
		var sigOpCost int
		if !native {
			var err error
			sigOpCost, err = blockchain.GetSigOpCost(tx, false,
				blockUtxos, true, segwitActive)
			if err != nil {
				log.Debugf("Skipping tx %s due to error in "+
					"GetSigOpCost: %v", tx.Hash(), err)
				logSkippedDeps(tx, deps)
				continue
			}
		}
		if blockSigOpCost+int64(sigOpCost) < blockSigOpCost ||
			blockSigOpCost+int64(sigOpCost) > blockchain.MaxBlockSigOpsCost {
			log.Debugf("Skipping tx %s because it would "+
				"exceed the maximum sigops per block", tx.Hash())
			logSkippedDeps(tx, deps)
			continue
		}

		// Prioritize by fee per kilobyte once the block is larger than
		// the priority size or there are no more high-priority
		// transactions.
		if !sortedByFee && (blockPlusTxWeight >= g.policy.BlockPrioritySize ||
			prioItem.priority <= MinHighPriority) {

			log.Debugf("Switching to sort by fees per "+
				"kilobyte blockSize %d >= BlockPrioritySize "+
				"%d || priority %.2f <= minHighPriority %.2f",
				blockPlusTxWeight, g.policy.BlockPrioritySize,
				prioItem.priority, MinHighPriority)

			sortedByFee = true
			priorityQueue.SetLessFunc(txPQByFee)

			// Put the transaction back into the priority queue and
			// skip it so it is re-priortized by fees if it won't
			// fit into the high-priority section or the priority
			// is too low.  Otherwise this transaction will be the
			// final one in the high-priority section, so just fall
			// though to the code below so it is added now.
			if blockPlusTxWeight > g.policy.BlockPrioritySize ||
				prioItem.priority < MinHighPriority {

				heap.Push(priorityQueue, prioItem)
				log.Debugf("Skipping tx %s because priority is too low ", tx.Hash())
				continue
			}
		}

		// Ensure the transaction inputs pass all of the necessary
		// preconditions before allowing it to be added to the block.
		if prioItem.protocolFeeCandidate {
			if err := blockchain.CheckTransactionSanity(tx); err != nil {
				log.Debugf("Skipping invalid protocol candidate %s: %v", tx.Hash(), err)
				logSkippedDeps(tx, deps)
				continue
			}
		}
		if native {
			install, err := g.chain.PrepareIndexedNativeSpend(tx)
			if err != nil {
				log.Debugf("Skipping native candidate %s: %v", tx.Hash(), err)
				continue
			}
			if err := install(blockUtxos, nextBlockHeight); err != nil {
				log.Debugf("Skipping native candidate %s: %v", tx.Hash(), err)
				continue
			}
			// Match the checked-native branch in checkConnectBlock:
			// count script bytes, not legacy prevout witness operations.
			sigOpCost, err = blockchain.GetSigOpCost(tx, true, blockUtxos, true, segwitActive)
			if err != nil || blockSigOpCost+int64(sigOpCost) < blockSigOpCost ||
				blockSigOpCost+int64(sigOpCost) > blockchain.MaxBlockSigOpsCost {
				log.Debugf("Skipping native candidate %s due to signature operation cost", tx.Hash())
				logSkippedDeps(tx, deps)
				continue
			}
		}
		validatedFee, validatedFeeAssets, err := blockchain.CheckTransactionInputs(tx, true, nextBlockHeight,
			blockUtxos, g.chainParams)
		if err != nil {
			log.Debugf("Skipping tx %s due to error in "+
				"CheckTransactionInputs: %v", tx.Hash(), err)
			logSkippedDeps(tx, deps)
			continue
		}
		if !blockchain.IsAnchorTx(tx.MsgTx()) {
			err = blockchain.ValidateTxScriptsAtHeight(tx, blockUtxos,
				txscript.StandardVerifyFlags, g.sigCache,
				g.hashCache, g.chainParams, nextBlockHeight)
			if err != nil {
				log.Debugf("Skipping tx %s due to error in "+
					"ValidateTransactionScripts: %v", tx.Hash(), err)
				logSkippedDeps(tx, deps)
				continue
			}
		}
		if prioItem.anchorFundingUtxo != "" {
			info, err := g.chain.FetchAnchorTx(prioItem.anchorFundingUtxo)
			if err != nil {
				log.Warnf("Skipping anchor: cannot verify registration %s: %v", prioItem.anchorFundingUtxo, err)
				logSkippedDeps(tx, deps)
				continue
			}
			if info != nil {
				log.Debugf("Skipping already anchored funding utxo %s", prioItem.anchorFundingUtxo)
				logSkippedDeps(tx, deps)
				continue
			}
			if prevHash, ok := anchorFundingUtxos[prioItem.anchorFundingUtxo]; ok {
				log.Warnf("Skipping duplicate anchor tx %s for funding utxo %s, already selected %s",
					tx.Hash(), prioItem.anchorFundingUtxo, prevHash)
				logSkippedDeps(tx, deps)
				continue
			}
		}
		if prioItem.protocolFeeCandidate {
			prioItem.protocolFeeExempt = prioItem.anchorFundingUtxo != "" ||
				blockchain.CheckDeAnchorFeeExemption(tx.MsgTx(), blockUtxos, g.chainParams) == nil
		}
		// Cached descriptors can order candidates, but never determine
		// fee sufficiency or a protocol exemption.
		prioItem.fee = validatedFee
		// The native tariff was just checked against the actual input and
		// output vectors. Do not apply the legacy sats-only fee floor to a
		// valid native spend paid in GAS; fee assets remain separate below.
		if !tx.MsgTx().IsNativeXAP() && shouldSkipLowFeeTx(prioItem, sortedByFee, blockPlusTxWeight, g.policy) {
			log.Debugf("Skipping tx %s with validated fee %d below the template fee floor", tx.Hash(), validatedFee)
			logSkippedDeps(tx, deps)
			continue
		}

		// The parent-bound validation result, not the mempool descriptor,
		// determines the actual coinbase reward. Keep sats and asset
		// fees separate and abort on invalid aggregation, as block validation does.
		if validatedFee < 0 || totalFees+validatedFee < totalFees {
			return nil, fmt.Errorf("template fee overflow for %s", tx.Hash())
		}
		if err := totalFeeAssets.Merge(validatedFeeAssets); err != nil {
			return nil, fmt.Errorf("template fee asset aggregation for %s: %w", tx.Hash(), err)
		}

		// Spend the transaction inputs in the block utxo view and add
		// an entry for it to ensure any transactions which reference
		// this one have it available as an input and can ensure they
		// aren't double spending.
		if tx.MsgTx().IsNativeXAP() {
			if err := blockUtxos.ConnectIndexedNativeTemplateSpend(tx, nextBlockHeight, g.chainParams); err != nil {
				return nil, err
			}
		} else {
			spendTransaction(blockUtxos, tx, nextBlockHeight)
		}

		// Add the transaction to the block, increment counters, and
		// save the fees and signature operation counts to the block
		// template.
		blockTxns = append(blockTxns, tx)
		if withdraw {
			withdrawn[withdrawSource] = true
		}
		if prioItem.anchorFundingUtxo != "" {
			anchorFundingUtxos[prioItem.anchorFundingUtxo] = tx.Hash()
		}
		blockWeight += txWeight
		blockSigOpCost += int64(sigOpCost)
		totalFees += validatedFee
		txFees = append(txFees, validatedFee)
		txSigOpCosts = append(txSigOpCosts, int64(sigOpCost))

		log.Debugf("Adding tx %s (priority %.2f, feePerKB %d)",
			prioItem.tx.Hash(), prioItem.priority, prioItem.feePerKB)

		// Add transactions which depend on this one (and also do not
		// have any other unsatisified dependencies) to the priority
		// queue.
		for _, item := range deps {
			// Add the transaction to the priority queue if there
			// are no more dependencies after this one.
			delete(item.dependsOn, *tx.Hash())
			if len(item.dependsOn) == 0 {
				heap.Push(priorityQueue, item)
			}
		}
	}

	ts := medianAdjustedTime(best, g.timeSource)
	if contractsActive && g.policy.ContractResultBuilder != nil {
		addedWeight, addedSigOps, resultTxFees, resultTxSigOps,
			addedFees, addedFeeAssets, err := g.addContractResultsToTemplate(
			&blockTxns, coinbaseTx, blockUtxos, nextBlockHeight,
			best.Hash, ts, segwitActive, blockWeight, blockSigOpCost)
		if err != nil {
			return nil, err
		}
		blockWeight += addedWeight
		blockSigOpCost += addedSigOps
		if addedFees < 0 || totalFees+addedFees < totalFees {
			return nil, fmt.Errorf("template contract result fee overflow")
		}
		if err := totalFeeAssets.Merge(addedFeeAssets); err != nil {
			return nil, fmt.Errorf("template contract result fee asset aggregation: %w", err)
		}
		totalFees += addedFees
		txFees = append(txFees, resultTxFees...)
		txSigOpCosts = append(txSigOpCosts, resultTxSigOps...)
	}

	// The account relay returns a conflict key per verified source P:n.
	// Independent registrations can share a block. Keep the old host
	// registration path separate, including its single-candidate policy.
	var selectedDevXAP *btcutil.Tx
	var selectedItems map[chainhash.Hash]bool
	devProbes := 0
	for _, tx := range devXAPRegistrations {
		txWeight := uint32(blockchain.GetTransactionWeight(tx))
		sigOpCost := int64(blockchain.CountSigOps(tx)) * blockchain.WitnessScaleFactor
		weight := blockWeight + txWeight
		if weight < blockWeight || weight >= g.policy.BlockMaxWeight ||
			blockSigOpCost+sigOpCost > blockchain.MaxBlockSigOpsCost {
			continue
		}
		item := planLocator(tx.MsgTx())
		if !item {
			if len(selectedItems) != 0 || devProbes == 2 {
				continue
			}
			devProbes++
		}
		p, err := g.chain.PrepareDevXAPCombinedRelay(tx)
		if g.chain.BestSnapshot().Hash != best.Hash {
			return nil, blockchain.ErrDevXAPCombinedUnavailable
		}
		var key chainhash.Hash
		if err == nil {
			key, _, err = p.Check(tx)
			if err == nil && (planWaiting(p) || item && selectedItems[key]) {
				continue
			}
		}
		if err != nil {
			if !blockchain.IsDevXAPCombinedValidationError(err) {
				return nil, err
			}
			if blockchain.ShouldDiscardDevXAPCombined(err) {
				log.Debugf("Discarding XAP registration %s: %v", tx.Hash(), err)
				g.dropDevXAPTemplateTx(tx)
			} else {
				log.Debugf("Deferring XAP registration %s: %v", tx.Hash(), err)
			}
			continue
		}
		// R is ordinary noncontract metadata. Keep it before the first
		// contract work/result at the exact same slot in the fee arrays.
		slot := len(blockTxns)
		if contractsActive {
			for i, chosen := range blockTxns[1:] {
				_, found, err := contractengine.ClassifyTxForBlockOrder(chosen.MsgTx(), g.chainParams)
				if err != nil {
					return nil, err
				}
				if found {
					slot = i + 1
					break
				}
			}
		}
		selectedDevXAP = tx
		blockTxns = slices.Insert(blockTxns, slot, tx)
		blockWeight = weight
		blockSigOpCost += sigOpCost
		txFees = slices.Insert(txFees, slot, 0)
		txSigOpCosts = slices.Insert(txSigOpCosts, slot, sigOpCost)
		if !item {
			break
		}
		if selectedItems == nil {
			selectedItems = make(map[chainhash.Hash]bool)
		}
		selectedItems[key] = true
	}

	if len(blockTxns) <= 1 && commitment == nil {
		// No transactions fit
		err := fmt.Errorf("no any new tx need to be mining")
		return nil, err
	}

	// Now that the actual transactions have been selected, update the
	// block weight for the real transaction count and coinbase value with
	// the total fees accordingly.
	blockWeight -= wire.MaxVarIntPayload -
		(uint32(wire.VarIntSerializeSize(uint64(len(blockTxns)))) *
			blockchain.WitnessScaleFactor)
	coinbaseTx.MsgTx().TxOut[0].Value += totalFees
	if len(totalFeeAssets) > 0 {
		if err := coinbaseTx.MsgTx().TxOut[0].Assets.Merge(totalFeeAssets); err != nil {
			return nil, fmt.Errorf("merge coinbase fee assets: %w", err)
		}
	}
	txFees[0] = -totalFees

	// If segwit is active and we included transactions with witness data,
	// then we'll need to include a commitment to the witness data in an
	// OP_RETURN output within the coinbase transaction.
	var witnessCommitment []byte
	if witnessIncluded {
		witnessCommitment = AddWitnessCommitment(coinbaseTx, blockTxns)
	}

	// Calculate the required difficulty for the block.  The timestamp
	// is potentially adjusted to ensure it comes after the median time of
	// the last several blocks per the chain consensus rules.
	reqDifficulty, err := g.chain.CalcNextRequiredDifficulty(ts)
	if err != nil {
		return nil, err
	}

	// Calculate the next expected block version based on the state of the
	// rule change deployments.
	nextBlockVersion, err := g.chain.CalcNextBlockVersion()
	if err != nil {
		return nil, err
	}

	// Create a new block ready to be solved.
	var msgBlock wire.MsgBlock
	msgBlock.Header = wire.BlockHeader{
		Version:    nextBlockVersion,
		PrevBlock:  best.Hash,
		MerkleRoot: blockchain.CalcMerkleRoot(blockTxns, false),
		Timestamp:  ts,
		Bits:       reqDifficulty,
	}
	for _, tx := range blockTxns {
		if err := msgBlock.AddTransaction(tx.MsgTx()); err != nil {
			return nil, err
		}
	}

	// Finally, perform a full check on the created block against the chain
	// consensus rules to ensure it properly connects to the current best
	// chain with no issues.
	block := btcutil.NewBlock(&msgBlock)
	block.SetHeight(nextBlockHeight)
	if err := g.chain.CheckConnectBlockTemplate(block); err != nil {
		// A block-level error cannot identify a stale member of a batch.
		if selectedDevXAP != nil && len(selectedItems) <= 1 && blockchain.ShouldDiscardDevXAPCombined(err) &&
			g.chain.BestSnapshot().Hash == best.Hash {
			g.dropDevXAPTemplateTx(selectedDevXAP)
		}
		return nil, err
	}

	if err := g.checkPlan(&msgBlock); err != nil {
		return nil, err
	}

	log.Debugf("Created new block template (%d transactions, %d in fees, %d signature operations cost, %d weight",
		len(msgBlock.Transactions), totalFees, blockSigOpCost, blockWeight)

	return &BlockTemplate{
		Block:             &msgBlock,
		Fees:              txFees,
		SigOpCosts:        txSigOpCosts,
		Height:            nextBlockHeight,
		ValidPayAddress:   payToAddress != nil,
		WitnessCommitment: witnessCommitment,
	}, nil
}

// dropDevXAPTemplateTx removes only a stale, nonauthoritative pool
// candidate; it may be submitted again with new source evidence.
func (g *BlkTmplGenerator) dropDevXAPTemplateTx(tx *btcutil.Tx) {
	if pool, ok := g.txSource.(interface{ RemoveStaleDevXAPCombined(*wire.MsgTx) }); ok {
		pool.RemoveStaleDevXAPCombined(tx.MsgTx())
	}
}

// DiscardDevXAPTemplateRegistrations drops only development metadata
// from a refused proposal's local pool. This writes no rejection cache.
func (g *BlkTmplGenerator) DiscardDevXAPTemplateRegistrations(block *wire.MsgBlock) bool {
	if block == nil {
		return false
	}
	discarded := false
	for _, tx := range block.Transactions {
		_, ethAnchor := common.DevETHXAPAscendHint(tx)
		_, btcAnchor := common.DevBTCXAPAscendHint(tx)
		if planLocator(tx) || ethAnchor || btcAnchor && tx.IsNativeXAP() || g.chain.DevXAPCombinedEnabled() &&
			(common.IsDevBTCETHCombinedMetadata(tx) || common.IsDevETHBTCCombinedMetadata(tx)) {
			g.dropDevXAPTemplateTx(btcutil.NewTx(tx))
			discarded = true
		}
	}
	return discarded
}

func (g *BlkTmplGenerator) addContractResultsToTemplate(blockTxns *[]*btcutil.Tx,
	coinbaseTx *btcutil.Tx, blockUtxos *blockchain.UtxoViewpoint,
	nextBlockHeight int32, prevHash chainhash.Hash, timestamp time.Time, segwitActive bool,
	currentWeight uint32, currentSigOps int64) (
	uint32, int64, []int64, []int64, int64, wire.TxAssets, error) {

	buildResult, err := g.policy.ContractResultBuilder(ContractBuildRequest{
		Txs:        (*blockTxns)[1:],
		CoinbaseTx: coinbaseTx,
		Height:     nextBlockHeight,
		PrevHash:   prevHash,
		Timestamp:  timestamp,
		UtxoView:   blockUtxos,
	})
	if err != nil {
		return 0, 0, nil, nil, 0, nil, fmt.Errorf("contract result builder: %w", err)
	}
	if len(buildResult.ResultTxs) == 0 && buildResult.StateRoot == [32]byte{} {
		return 0, 0, nil, nil, 0, nil, nil
	}

	coinbaseWeightBefore := blockchain.GetTransactionWeight(coinbaseTx)
	if err := contractapi.UpsertCoinbaseStateRoot(coinbaseTx.MsgTx(), buildResult.StateRoot); err != nil {
		return 0, 0, nil, nil, 0, nil, err
	}
	coinbaseTx.ClearHashCache()
	weightAdded := uint32(blockchain.GetTransactionWeight(coinbaseTx) -
		coinbaseWeightBefore)

	var sigOpsAdded int64
	var feesAdded int64
	txFeesAdded := make([]int64, 0, len(buildResult.ResultTxs))
	txSigOpsAdded := make([]int64, 0, len(buildResult.ResultTxs))
	feeAssetsAdded := wire.TxAssets{}
	for _, msgTx := range buildResult.ResultTxs {
		tx := btcutil.NewTx(msgTx)
		if err := mergeMissingContractResultUtxos(blockUtxos, tx, g.fetchUtxoView); err != nil {
			return 0, 0, nil, nil, 0, nil, fmt.Errorf("contract RESULT fetch utxos: %w", err)
		}

		txWeight := uint32(blockchain.GetTransactionWeight(tx))
		if currentWeight+weightAdded+txWeight >= g.policy.BlockMaxWeight {
			return 0, 0, nil, nil, 0, nil, fmt.Errorf("contract RESULT transactions exceed block max weight")
		}
		sigOpCost, err := blockchain.GetSigOpCost(tx, false,
			blockUtxos, true, segwitActive)
		if err != nil {
			return 0, 0, nil, nil, 0, nil, fmt.Errorf("contract RESULT sigops: %w", err)
		}
		if currentSigOps+sigOpsAdded+int64(sigOpCost) > blockchain.MaxBlockSigOpsCost {
			return 0, 0, nil, nil, 0, nil, fmt.Errorf("contract RESULT transactions exceed block sigops limit")
		}
		txFee, feeAssets, err := blockchain.CheckTransactionInputs(tx, true,
			nextBlockHeight, blockUtxos, g.chainParams)
		if err != nil {
			return 0, 0, nil, nil, 0, nil, fmt.Errorf("contract RESULT inputs: %w", err)
		}
		if err := blockchain.ValidateTxScriptsAtHeight(tx, blockUtxos,
			txscript.StandardVerifyFlags, g.sigCache, g.hashCache, g.chainParams, nextBlockHeight); err != nil {
			return 0, 0, nil, nil, 0, nil, fmt.Errorf("contract RESULT scripts: %w", err)
		}
		spendTransaction(blockUtxos, tx, nextBlockHeight)
		*blockTxns = append(*blockTxns, tx)
		weightAdded += txWeight
		sigOpsAdded += int64(sigOpCost)
		if txFee < 0 || feesAdded+txFee < feesAdded {
			return 0, 0, nil, nil, 0, nil, fmt.Errorf("contract RESULT fee overflow")
		}
		if err := feeAssetsAdded.Merge(feeAssets); err != nil {
			return 0, 0, nil, nil, 0, nil, fmt.Errorf("contract RESULT fee asset aggregation: %w", err)
		}
		feesAdded += txFee
		txFeesAdded = append(txFeesAdded, txFee)
		txSigOpsAdded = append(txSigOpsAdded, int64(sigOpCost))
	}
	return weightAdded, sigOpsAdded, txFeesAdded, txSigOpsAdded, feesAdded, feeAssetsAdded, nil
}

func (g *BlkTmplGenerator) fetchUtxoView(tx *btcutil.Tx) (*blockchain.UtxoViewpoint, error) {
	if g == nil || g.chain == nil {
		return nil, nil
	}
	return g.chain.FetchUtxoView(tx)
}

func mergeMissingContractResultUtxos(blockUtxos *blockchain.UtxoViewpoint, tx *btcutil.Tx,
	fetch func(*btcutil.Tx) (*blockchain.UtxoViewpoint, error)) error {

	if blockUtxos == nil || tx == nil || fetch == nil {
		return nil
	}
	missing := false
	for _, txIn := range tx.MsgTx().TxIn {
		entry := blockUtxos.LookupEntry(txIn.PreviousOutPoint)
		if entry == nil || entry.IsSpent() {
			missing = true
			break
		}
	}
	if !missing {
		return nil
	}
	resultUtxos, err := fetch(tx)
	if err != nil || resultUtxos == nil {
		return err
	}
	mergeUtxoView(blockUtxos, resultUtxos)
	return nil
}

// AddWitnessCommitment adds the witness commitment as an OP_RETURN output
// within the coinbase tx.  The raw commitment is returned.
func AddWitnessCommitment(coinbaseTx *btcutil.Tx,
	blockTxns []*btcutil.Tx) []byte {
	if len(coinbaseTx.MsgTx().TxIn[0].Witness) > 1 {
		panic("cannot rebuild commitment after Bootstrap approval")
	}

	// The witness of the coinbase transaction MUST be exactly 32-bytes
	// of all zeroes.
	var witnessNonce [blockchain.CoinbaseWitnessDataLen]byte
	coinbaseTx.MsgTx().TxIn[0].Witness = wire.TxWitness{witnessNonce[:]}

	// Next, obtain the merkle root of a tree which consists of the
	// wtxid of all transactions in the block. The coinbase
	// transaction will have a special wtxid of all zeroes.
	witnessMerkleRoot := blockchain.CalcMerkleRoot(blockTxns, true)

	// The preimage to the witness commitment is:
	// witnessRoot || coinbaseWitness
	var witnessPreimage [64]byte
	copy(witnessPreimage[:32], witnessMerkleRoot[:])
	copy(witnessPreimage[32:], witnessNonce[:])

	// The witness commitment itself is the double-sha256 of the
	// witness preimage generated above. With the commitment
	// generated, the witness script for the output is: OP_RETURN
	// OP_DATA_36 {0xaa21a9ed || witnessCommitment}. The leading
	// prefix is referred to as the "witness magic bytes".
	witnessCommitment := chainhash.DoubleHashB(witnessPreimage[:])
	witnessScript := append(blockchain.WitnessMagicBytes, witnessCommitment...)

	// Finally, create the OP_RETURN carrying witness commitment
	// output as an additional output within the coinbase.
	commitmentOutput := &wire.TxOut{
		Value:    0,
		PkScript: witnessScript,
	}
	coinbaseTx.MsgTx().TxOut = append(coinbaseTx.MsgTx().TxOut,
		commitmentOutput)

	coinbaseTx.ClearHashCache() // The coinbaseTx has changed, clear hash cache

	return witnessCommitment
}

// UpdateBlockTime updates the timestamp in the header of the passed block to
// the current time while taking into account the median time of the last
// several blocks to ensure the new time is after that time per the chain
// consensus rules.  Finally, it will update the target difficulty if needed
// based on the new time for the test networks since their target difficulty can
// change based upon time.
func (g *BlkTmplGenerator) UpdateBlockTime(msgBlock *wire.MsgBlock) error {
	// The new timestamp is potentially adjusted to ensure it comes after
	// the median time of the last several blocks per the chain consensus
	// rules.
	newTime := medianAdjustedTime(g.chain.BestSnapshot(), g.timeSource)
	msgBlock.Header.Timestamp = newTime

	// Recalculate the difficulty if running on a network that requires it.
	if g.chainParams.ReduceMinDifficulty {
		difficulty, err := g.chain.CalcNextRequiredDifficulty(newTime)
		if err != nil {
			return err
		}
		msgBlock.Header.Bits = difficulty
	}

	return nil
}

// UpdateExtraNonce updates the extra nonce in the coinbase script of the passed
// block by regenerating the coinbase script with the passed value and block
// height.  It also recalculates and updates the new merkle root that results
// from changing the coinbase script.
func (g *BlkTmplGenerator) UpdateExtraNonce(msgBlock *wire.MsgBlock, blockHeight int32, extraNonce uint64) error {
	coinbaseScript, err := g.standardCoinbaseScript(blockHeight, extraNonce)
	if err != nil {
		return err
	}
	if len(coinbaseScript) > blockchain.MaxCoinbaseScriptLen {
		return fmt.Errorf("coinbase transaction script length "+
			"of %d is out of range (min: %d, max: %d)",
			len(coinbaseScript), blockchain.MinCoinbaseScriptLen,
			blockchain.MaxCoinbaseScriptLen)
	}
	msgBlock.Transactions[0].TxIn[0].SignatureScript = coinbaseScript

	// TODO(davec): A btcutil.Block should use saved in the state to avoid
	// recalculating all of the other transaction hashes.
	// block.Transactions[0].InvalidateCache()

	// Recalculate the merkle root with the updated extra nonce.
	block := btcutil.NewBlock(msgBlock)
	merkleRoot := blockchain.CalcMerkleRoot(block.Transactions(), false)
	msgBlock.Header.MerkleRoot = merkleRoot
	return nil
}

// BestSnapshot returns information about the current best chain block and
// related state as of the current point in time using the chain instance
// associated with the block template generator.  The returned state must be
// treated as immutable since it is shared by all callers.
//
// This function is safe for concurrent access.
func (g *BlkTmplGenerator) BestSnapshot() *blockchain.BestState {
	return g.chain.BestSnapshot()
}

func (g *BlkTmplGenerator) BlockChain() *blockchain.BlockChain {
	return g.chain
}

// TxSource returns the associated transaction source.
//
// This function is safe for concurrent access.
func (g *BlkTmplGenerator) TxSource() TxSource {
	return g.txSource
}
