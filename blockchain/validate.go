// Copyright (c) 2013-2017 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"math/big"
	"strings"
	"time"

	"github.com/sat20-labs/satoshinet/anchortx"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	contractcommon "github.com/sat20-labs/satoshinet/contract"
	contractengine "github.com/sat20-labs/satoshinet/contract/engine"
	"github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

const (
	// MaxTimeOffsetSeconds is the maximum number of seconds a block time
	// is allowed to be ahead of the current time.  This is currently 2
	// hours.
	MaxTimeOffsetSeconds = 2 * 60 * 60

	// MinCoinbaseScriptLen is the minimum length a coinbase script can be.
	MinCoinbaseScriptLen = 2

	// MaxCoinbaseScriptLen is the maximum length a coinbase script can be.
	MaxCoinbaseScriptLen = 100

	// medianTimeBlocks is the number of previous blocks which should be
	// used to calculate the median time used to validate block timestamps.
	medianTimeBlocks = 11

	// serializedHeightVersion is the block version which changed block
	// coinbases to start with the serialized block height.
	serializedHeightVersion = 2

	// SatoshiNet creates no BTC. Coinbase may collect transaction fees only.
	baseSubsidy = 0

	// coinbaseHeightAllocSize is the amount of bytes that the
	// ScriptBuilder will allocate when validating the coinbase height.
	coinbaseHeightAllocSize = 5
)

var (
	// zeroHash is the zero value for a chainhash.Hash and is defined as
	// a package level variable to avoid the need to create a new instance
	// every time a check is needed.
	zeroHash chainhash.Hash

	// block91842Hash is one of the two nodes which violate the rules
	// set forth in BIP0030.  It is defined as a package level variable to
	// avoid the need to create a new instance every time a check is needed.
	block91842Hash = newHashFromStr("00000000000a4d0a398161ffc163c503763b1f4360639393e0e4c8e300e0caec")

	// block91880Hash is one of the two nodes which violate the rules
	// set forth in BIP0030.  It is defined as a package level variable to
	// avoid the need to create a new instance every time a check is needed.
	block91880Hash = newHashFromStr("00000000000743f190a18c5577a3c2d2a1f610ae9601ac046a38084ccb7cd721")
)

// isNullOutpoint determines whether or not a previous transaction output point
// is set.
func isNullOutpoint(outpoint *wire.OutPoint) bool {
	if outpoint.Index == math.MaxUint32 && outpoint.Hash == zeroHash {
		return true
	}
	return false
}

// ShouldHaveSerializedBlockHeight determines if a block should have a
// serialized block height embedded within the scriptSig of its
// coinbase transaction. Judgement is based on the block version in the block
// header. Blocks with version 2 and above satisfy this criteria. See BIP0034
// for further information.
func ShouldHaveSerializedBlockHeight(header *wire.BlockHeader) bool {
	return header.Version >= serializedHeightVersion
}

// IsCoinBaseTx determines whether or not a transaction is a coinbase.  A coinbase
// is a special transaction created by miners that has no inputs.  This is
// represented in the block chain by a transaction with a single input that has
// a previous output transaction index set to the maximum value along with a
// zero hash.
//
// This function only differs from IsCoinBase in that it works with a raw wire
// transaction as opposed to a higher level util transaction.
func IsCoinBaseTx(msgTx *wire.MsgTx) bool {
	// A coin base must only have one transaction input.
	if len(msgTx.TxIn) != 1 {
		return false
	}

	// The previous output of a coin base must have a max value index and
	// a zero hash.
	prevOut := &msgTx.TxIn[0].PreviousOutPoint
	if prevOut.Index != math.MaxUint32 || prevOut.Hash != zeroHash {
		return false
	}

	return true
}

// IsAnchorTx determines whether or not a transaction is a anchor tx.  A AnchorTx
// is a special transaction created by lnd that has no inputs in sats net, it can be
// verify with scrript in input in btc net.  This is
// represented in the block chain by a transaction with a single input that has
// a previous output transaction index set to 0xfffffffe along with a
// zero hash.
//
// This function only differs from IsAnchorTx in that it works with a raw wire
// transaction as opposed to a higher level util transaction.
func IsAnchorTx(msgTx *wire.MsgTx) bool {
	// A coin base must only have one transaction input.
	if len(msgTx.TxIn) != 1 {
		return false
	}

	// The previous output of a coin base must have a max value index and
	// a zero hash.
	prevOut := &msgTx.TxIn[0].PreviousOutPoint
	if prevOut.Index != wire.AnchorTxOutIndex || prevOut.Hash != zeroHash {
		return false
	}

	return true
}

// IsDeAnchorTx determines whether or not a transaction is a deAnchor tx.  A deAnchorTx
// is a special transaction created by lnd that freeze some assets in op_return output
func IsDeAnchorTx(msgTx *wire.MsgTx) bool {
	// 目前限制deanchor的输出，最多三个输出
	if msgTx.IsNativeXAP() || msgTx.HasSUTXOOutputs() || len(msgTx.TxOut) > 3 {
		return false
	}
	// 第一个输出可能是正常输出
	// 一定有一个 deAnchor 输出和一个附加信息输出

	for _, txOut := range msgTx.TxOut {
		ctype, _, err := common.ReadDataFromNullDataScript(txOut.PkScript)
		if err != nil {
			continue
		}
		if ctype == common.CONTENT_TYPE_DESCENDING {
			if txOut.Value >= 330 || (len(txOut.Assets) > 0 && txOut.Assets[0].Amount.Sign() > 0) {
				return true
			}
		}
	}

	return false
}

// IsCoinBase determines whether or not a transaction is a coinbase.  A coinbase
// is a special transaction created by miners that has no inputs.  This is
// represented in the block chain by a transaction with a single input that has
// a previous output transaction index set to the maximum value along with a
// zero hash.
//
// This function only differs from IsCoinBaseTx in that it works with a higher
// level util transaction as opposed to a raw wire transaction.
func IsCoinBase(tx *btcutil.Tx) bool {
	return IsCoinBaseTx(tx.MsgTx())
}

// SequenceLockActive determines if a transaction's sequence locks have been
// met, meaning that all the inputs of a given transaction have reached a
// height or time sufficient for their relative lock-time maturity.
func SequenceLockActive(sequenceLock *SequenceLock, blockHeight int32,
	medianTimePast time.Time) bool {

	// If either the seconds, or height relative-lock time has not yet
	// reached, then the transaction is not yet mature according to its
	// sequence locks.
	if sequenceLock.Seconds >= medianTimePast.Unix() ||
		sequenceLock.BlockHeight >= blockHeight {
		return false
	}

	return true
}

// IsFinalizedTransaction determines whether or not a transaction is finalized.
func IsFinalizedTransaction(tx *btcutil.Tx, blockHeight int32, blockTime time.Time) bool {
	msgTx := tx.MsgTx()

	// Lock time of zero means the transaction is finalized.
	lockTime := msgTx.LockTime
	if lockTime == 0 {
		return true
	}

	// The lock time field of a transaction is either a block height at
	// which the transaction is finalized or a timestamp depending on if the
	// value is before the txscript.LockTimeThreshold.  When it is under the
	// threshold it is a block height.
	blockTimeOrHeight := int64(0)
	if lockTime < txscript.LockTimeThreshold {
		blockTimeOrHeight = int64(blockHeight)
	} else {
		blockTimeOrHeight = blockTime.Unix()
	}
	if int64(lockTime) < blockTimeOrHeight {
		return true
	}

	// At this point, the transaction's lock time hasn't occurred yet, but
	// the transaction might still be finalized if the sequence number
	// for all transaction inputs is maxed out.
	for _, txIn := range msgTx.TxIn {
		if txIn.Sequence != math.MaxUint32 {
			return false
		}
	}
	return true
}

// isBIP0030Node returns whether or not the passed node represents one of the
// two blocks that violate the BIP0030 rule which prevents transactions from
// overwriting old ones.
func isBIP0030Node(node *blockNode) bool {
	if node.height == 91842 && node.hash.IsEqual(block91842Hash) {
		return true
	}

	if node.height == 91880 && node.hash.IsEqual(block91880Hash) {
		return true
	}

	return false
}

// CalcBlockSubsidy returns the subsidy amount a block at the provided height
// should have. This is mainly used for determining how much the coinbase for
// newly generated blocks awards as well as validating the coinbase for blocks
// has the expected value.
//
// The subsidy is halved every SubsidyReductionInterval blocks.  Mathematically
// this is: baseSubsidy / 2^(height/SubsidyReductionInterval)
//
// At the target block generation rate for the main network, this is
// approximately every 4 years.
func CalcBlockSubsidy(height int32, chainParams *chaincfg.Params) int64 {
	if chainParams.SubsidyReductionInterval == 0 {
		return baseSubsidy
	}

	// Equivalent to: baseSubsidy / 2^(height/subsidyHalvingInterval)
	return baseSubsidy >> uint(height/chainParams.SubsidyReductionInterval)
}

// CheckTransactionSanity performs some preliminary checks on a transaction to
// ensure it is sane.  These checks are context free.
func CheckTransactionSanity(tx *btcutil.Tx) error {
	msgTx := tx.MsgTx()
	if msgTx.IsNativeXAP() {
		return ruleError(ErrBadTxOutValue, wire.ErrNativeXAPWireDisabled.Error())
	}
	if msgTx.HasSUTXOOutputs() {
		return ruleError(ErrBadTxOutValue, wire.ErrUnencodedSUTXOOutput.Error())
	}
	// The stock combined carrier may be checked for syntax here, but only
	// its separate, source-verified admission path can authorize it. Do not
	// treat a standalone XAP D3 as an ordinary output or legacy STP exit.
	if (common.HasDevXAPCombinedHint(msgTx) || common.HasXAPDescendD3Hint(msgTx)) &&
		!common.IsDevBTCETHCombinedMetadata(msgTx) && !common.IsDevETHBTCCombinedMetadata(msgTx) {
		return ruleError(ErrDevXAPCombinedInvalid, "XAP registration requires the authenticated native path")
	}

	// A transaction must have at least one input.
	if len(msgTx.TxIn) == 0 {
		return ruleError(ErrNoTxInputs, "transaction has no inputs")
	}

	// A transaction must have at least one output.
	if len(msgTx.TxOut) == 0 {
		return ruleError(ErrNoTxOutputs, "transaction has no outputs")
	}

	// mapping transactions have no inputs.
	// if IsAnchorTx(msgTx) {
	// 	// Check anchor input
	// 	err := anchortx.CheckAnchorTxValid(msgTx)
	// 	if err != nil {
	// 		return err
	// 	}
	// }

	// A transaction must not exceed the maximum allowed block payload when
	// serialized.
	serializedTxSize := tx.MsgTx().SerializeSizeStripped()
	if serializedTxSize > MaxBlockBaseSize {
		str := fmt.Sprintf("serialized transaction is too big - got "+
			"%d, max %d", serializedTxSize, MaxBlockBaseSize)
		return ruleError(ErrTxTooBig, str)
	}

	// Ensure the transaction amounts are in range.  Each transaction
	// output must not be negative or more than the max allowed per
	// transaction.  Also, the total of all outputs must abide by the same
	// restrictions.  All amounts in a transaction are in a unit value known
	// as a satoshi.  One bitcoin is a quantity of satoshi as defined by the
	// SatoshiPerBitcoin constant.
	var totalSatoshi int64
	for _, txOut := range msgTx.TxOut {
		if err := checkAssetOutput(txOut); err != nil {
			return err
		}
		satoshi := txOut.Value
		if satoshi < 0 {
			str := fmt.Sprintf("transaction output has negative "+
				"value of %v", satoshi)
			return ruleError(ErrBadTxOutValue, str)
		}
		if satoshi > btcutil.MaxSatoshi {
			str := fmt.Sprintf("transaction output value is "+
				"higher than max allowed value: %v > %v ",
				satoshi, btcutil.MaxSatoshi)
			return ruleError(ErrBadTxOutValue, str)
		}

		// Two's complement int64 overflow guarantees that any overflow
		// is detected and reported.  This is impossible for Bitcoin, but
		// perhaps possible if an alt increases the total money supply.
		totalSatoshi += satoshi
		if totalSatoshi < 0 {
			str := fmt.Sprintf("total value of all transaction "+
				"outputs exceeds max allowed value of %v",
				btcutil.MaxSatoshi)
			return ruleError(ErrBadTxOutValue, str)
		}
		if totalSatoshi > btcutil.MaxSatoshi {
			str := fmt.Sprintf("total value of all transaction "+
				"outputs is %v which is higher than max "+
				"allowed value of %v", totalSatoshi,
				btcutil.MaxSatoshi)
			return ruleError(ErrBadTxOutValue, str)
		}

		// TxAssets is a canonical ordered set.  Keep wire decoding limited
		// to decoding and enforce the transaction-level invariant here so
		// both mempool admission and block validation reject malformed asset
		// lists.  Strict ordering also rejects duplicate asset names without
		// allocating a side map.
		for i := 1; i < len(txOut.Assets); i++ {
			prev := txOut.Assets[i-1].Name
			curr := txOut.Assets[i].Name

			if prev == curr {
				str := fmt.Sprintf("transaction output contains duplicate asset %s",
					curr.String())
				return ruleError(ErrBadTxOutValue, str)
			}
			if prev.Protocol > curr.Protocol ||
				(prev.Protocol == curr.Protocol && prev.Type > curr.Type) ||
				(prev.Protocol == curr.Protocol && prev.Type == curr.Type &&
					prev.Ticker > curr.Ticker) {

				str := fmt.Sprintf("transaction output assets are not canonically sorted: %s before %s",
					prev.String(), curr.String())
				return ruleError(ErrBadTxOutValue, str)
			}
		}
	}

	// Check for duplicate transaction inputs.
	existingTxOut := make(map[wire.OutPoint]struct{})
	for _, txIn := range msgTx.TxIn {
		if _, exists := existingTxOut[txIn.PreviousOutPoint]; exists {
			return ruleError(ErrDuplicateTxInputs, "transaction "+
				"contains duplicate inputs")
		}
		existingTxOut[txIn.PreviousOutPoint] = struct{}{}
	}

	// Coinbase script length must be between min and max length.
	if IsCoinBase(tx) {
		slen := len(msgTx.TxIn[0].SignatureScript)
		if slen < MinCoinbaseScriptLen || slen > MaxCoinbaseScriptLen {
			str := fmt.Sprintf("coinbase transaction script length "+
				"of %d is out of range (min: %d, max: %d)",
				slen, MinCoinbaseScriptLen, MaxCoinbaseScriptLen)
			return ruleError(ErrBadCoinbaseScriptLen, str)
		}
	} else {
		// Previous transaction outputs referenced by the inputs to this
		// transaction must not be null.
		for _, txIn := range msgTx.TxIn {
			if isNullOutpoint(&txIn.PreviousOutPoint) {
				return ruleError(ErrBadTxInput, "transaction "+
					"input refers to previous output that "+
					"is null")
			}
		}
	}

	for _, txIn := range msgTx.TxIn {
		if txscript.IsEnvelope(txIn.SignatureScript) {
			return ruleError(ErrOrdinalsNotAllowed, "inscription detected in input script")
		}
		// Witness 也要检查
		for _, wit := range txIn.Witness {
			if txscript.IsEnvelope(wit) {
				return ruleError(ErrOrdinalsNotAllowed, "inscription detected in witness")
			}
		}
	}

	return nil
}

// checkProofOfWork ensures the block header bits which indicate the target
// difficulty is in min/max range and that the block hash is less than the
// target difficulty as claimed.
//
// The flags modify the behavior of this function as follows:
//   - BFNoPoWCheck: The check to ensure the block hash is less than the target
//     difficulty is not performed.
func checkProofOfWork(header *wire.BlockHeader, powLimit *big.Int, flags BehaviorFlags) error {
	// The target difficulty must be larger than zero.
	target := CompactToBig(header.Bits)
	if target.Sign() <= 0 {
		str := fmt.Sprintf("block target difficulty of %064x is too low",
			target)
		return ruleError(ErrUnexpectedDifficulty, str)
	}

	// The target difficulty must be less than the maximum allowed.
	if target.Cmp(powLimit) > 0 {
		str := fmt.Sprintf("block target difficulty of %064x is "+
			"higher than max of %064x", target, powLimit)
		return ruleError(ErrUnexpectedDifficulty, str)
	}

	// The block hash must be less than the claimed target unless the flag
	// to avoid proof of work checks is set.
	if flags&BFNoPoWCheck != BFNoPoWCheck {
		// The block hash must be less than the claimed target.
		hash := header.BlockHash()
		hashNum := HashToBig(&hash)
		if hashNum.Cmp(target) > 0 {
			str := fmt.Sprintf("block hash of %064x is higher than "+
				"expected max of %064x", hashNum, target)
			return ruleError(ErrHighHash, str)
		}
	}

	return nil
}

// CheckProofOfWork ensures the block header bits which indicate the target
// difficulty is in min/max range and that the block hash is less than the
// target difficulty as claimed.
func CheckProofOfWork(block *btcutil.Block, powLimit *big.Int) error {
	return checkProofOfWork(&block.MsgBlock().Header, powLimit, BFNone)
}

// CountSigOps returns the number of signature operations for all transaction
// input and output scripts in the provided transaction.  This uses the
// quicker, but imprecise, signature operation counting mechanism from
// txscript.
func CountSigOps(tx *btcutil.Tx) int {
	msgTx := tx.MsgTx()

	// Accumulate the number of signature operations in all transaction
	// inputs.
	totalSigOps := 0
	for _, txIn := range msgTx.TxIn {
		numSigOps := txscript.GetSigOpCount(txIn.SignatureScript)
		totalSigOps += numSigOps
	}

	// Accumulate the number of signature operations in all transaction
	// outputs.
	for _, txOut := range msgTx.TxOut {
		numSigOps := txscript.GetSigOpCount(txOut.PkScript)
		totalSigOps += numSigOps
	}

	return totalSigOps
}

// CountP2SHSigOps returns the number of signature operations for all input
// transactions which are of the pay-to-script-hash type.  This uses the
// precise, signature operation counting mechanism from the script engine which
// requires access to the input transaction scripts.
func CountP2SHSigOps(tx *btcutil.Tx, isCoinBaseTx bool, utxoView *UtxoViewpoint) (int, error) {
	// Coinbase transactions have no interesting inputs.
	if isCoinBaseTx {
		return 0, nil
	}

	// Accumulate the number of signature operations in all transaction
	// inputs.
	msgTx := tx.MsgTx()
	totalSigOps := 0
	for txInIndex, txIn := range msgTx.TxIn {
		// Ensure the referenced input transaction is available.
		utxo := utxoView.LookupEntry(txIn.PreviousOutPoint)
		if utxo == nil || utxo.IsSpent() {
			str := fmt.Sprintf("output %v referenced from "+
				"transaction %s:%d either does not exist or "+
				"has already been spent", txIn.PreviousOutPoint,
				tx.Hash(), txInIndex)
			return 0, ruleError(ErrMissingTxOut, str)
		}

		// We're only interested in pay-to-script-hash types, so skip
		// this input if it's not one.
		pkScript := utxo.PkScript()
		if !txscript.IsPayToScriptHash(pkScript) {
			continue
		}

		// Count the precise number of signature operations in the
		// referenced public key script.
		sigScript := txIn.SignatureScript
		numSigOps := txscript.GetPreciseSigOpCount(sigScript, pkScript,
			true)

		// We could potentially overflow the accumulator so check for
		// overflow.
		lastSigOps := totalSigOps
		totalSigOps += numSigOps
		if totalSigOps < lastSigOps {
			str := fmt.Sprintf("the public key script from output "+
				"%v contains too many signature operations - "+
				"overflow", txIn.PreviousOutPoint)
			return 0, ruleError(ErrTooManySigOps, str)
		}
	}

	return totalSigOps, nil
}

// CheckBlockHeaderSanity performs some preliminary checks on a block header to
// ensure it is sane before continuing with processing.  These checks are
// context free.
//
// The flags do not modify the behavior of this function directly, however they
// are needed to pass along to checkProofOfWork.
func CheckBlockHeaderSanity(header *wire.BlockHeader, powLimit *big.Int,
	timeSource MedianTimeSource, flags BehaviorFlags) error {

	// Ensure the proof of work bits in the block header is in min/max range
	// and the block hash is less than the target value described by the
	// bits.
	// err := checkProofOfWork(header, powLimit, flags)
	// if err != nil {
	// 	return err
	// }

	// A block timestamp must not have a greater precision than one second.
	// This check is necessary because Go time.Time values support
	// nanosecond precision whereas the consensus rules only apply to
	// seconds and it's much nicer to deal with standard Go time values
	// instead of converting to seconds everywhere.
	if !header.Timestamp.Equal(time.Unix(header.Timestamp.Unix(), 0)) {
		str := fmt.Sprintf("block timestamp of %v has a higher "+
			"precision than one second", header.Timestamp)
		return ruleError(ErrInvalidTime, str)
	}

	// Ensure the block time is not too far in the future.
	maxTimestamp := timeSource.AdjustedTime().Add(time.Second *
		MaxTimeOffsetSeconds)
	if header.Timestamp.After(maxTimestamp) {
		str := fmt.Sprintf("block timestamp of %v is too far in the "+
			"future", header.Timestamp)
		return ruleError(ErrTimeTooNew, str)
	}

	return nil
}

// checkBlockSanity performs some preliminary checks on a block to ensure it is
// sane before continuing with block processing.  These checks are context free.
//
// The flags do not modify the behavior of this function directly, however they
// are needed to pass along to checkBlockHeaderSanity.
func checkBlockSanity(block *btcutil.Block, powLimit *big.Int, timeSource MedianTimeSource, flags BehaviorFlags) error {
	return checkBlockSanityForNativeM(block, powLimit, timeSource, flags, nil)
}

// The private precheck recognizes the pinned M shape before source work.
// It does not grant admission; the locked plan binding must still succeed.
func checkBlockSanityForNativeM(block *btcutil.Block, powLimit *big.Int, timeSource MedianTimeSource,
	flags BehaviorFlags, nativeM *devBTCNativeMContext, prepared ...*devXAPCombinedBlock) error {

	msgBlock := block.MsgBlock()
	header := &msgBlock.Header
	err := CheckBlockHeaderSanity(header, powLimit, timeSource, flags)
	if err != nil {
		return err
	}

	// A block must have at least one transaction.
	numTx := len(msgBlock.Transactions)
	if numTx == 0 {
		return ruleError(ErrNoTransactions, "block does not contain "+
			"any transactions")
	}

	// A block must not have more transactions than the max block payload or
	// else it is certainly over the weight limit.
	if numTx > MaxBlockBaseSize {
		str := fmt.Sprintf("block contains too many transactions - "+
			"got %d, max %d", numTx, MaxBlockBaseSize)
		return ruleError(ErrBlockTooBig, str)
	}

	// A block must not exceed the maximum allowed block payload when
	// serialized.
	serializedSize := msgBlock.SerializeSizeStripped()
	if serializedSize > MaxBlockBaseSize {
		str := fmt.Sprintf("serialized block is too big - got %d, "+
			"max %d", serializedSize, MaxBlockBaseSize)
		return ruleError(ErrBlockTooBig, str)
	}

	// The first transaction in a block must be a coinbase.
	transactions := block.Transactions()
	if !IsCoinBase(transactions[0]) {
		return ruleError(ErrFirstTxNotCoinbase, "first transaction in "+
			"block is not a coinbase")
	}

	// A block must not have more than one coinbase.
	for i, tx := range transactions[1:] {
		if IsCoinBase(tx) {
			str := fmt.Sprintf("block contains second coinbase at "+
				"index %d", i+1)
			return ruleError(ErrMultipleCoinbases, str)
		}
	}

	// Do some preliminary checks on each transaction to ensure they are
	// sane before continuing.
	for i, tx := range transactions {
		if len(prepared) == 1 && prepared[0].itemAt(i) {
			if err := prepared[0].checkItem(i, tx); err != nil {
				return err
			}
			continue
		}
		if len(prepared) == 1 && prepared[0].nativeSpendAt(i) != nil {
			if err := checkIndexedNativeMember(tx, prepared[0].nativeSpendAt(i)); err != nil {
				return err
			}
			continue
		}
		if nativeM != nil && tx.MsgTx().IsNativeXAP() {
			if _, err := nativeM.candidate(tx.MsgTx(), i); err != nil {
				return err
			}
			continue
		}
		err := CheckTransactionSanity(tx)
		if err != nil {
			return err
		}
	}

	// Build merkle tree and ensure the calculated merkle root matches the
	// entry in the block header.  This also has the effect of caching all
	// of the transaction hashes in the block to speed up future hash
	// checks.  Bitcoind builds the tree here and checks the merkle root
	// after the following checks, but there is no reason not to check the
	// merkle root matches here.
	calcMerkleRoot := CalcMerkleRoot(block.Transactions(), false)
	if !header.MerkleRoot.IsEqual(&calcMerkleRoot) {
		str := fmt.Sprintf("block merkle root is invalid - block "+
			"header indicates %v, but calculated value is %v",
			header.MerkleRoot, calcMerkleRoot)
		return ruleError(ErrBadMerkleRoot, str)
	}

	// Check for duplicate transactions.  This check will be fairly quick
	// since the transaction hashes are already cached due to building the
	// merkle tree above.
	existingTxHashes := make(map[chainhash.Hash]struct{})
	for _, tx := range transactions {
		hash := tx.Hash()
		if _, exists := existingTxHashes[*hash]; exists {
			str := fmt.Sprintf("block contains duplicate "+
				"transaction %v", hash)
			return ruleError(ErrDuplicateTx, str)
		}
		existingTxHashes[*hash] = struct{}{}
	}

	// The number of signature operations must be less than the maximum
	// allowed per block.
	totalSigOps := 0
	for _, tx := range transactions {
		// We could potentially overflow the accumulator so check for
		// overflow.
		lastSigOps := totalSigOps
		totalSigOps += (CountSigOps(tx) * WitnessScaleFactor)
		if totalSigOps < lastSigOps || totalSigOps > MaxBlockSigOpsCost {
			str := fmt.Sprintf("block contains too many signature "+
				"operations - got %v, max %v", totalSigOps,
				MaxBlockSigOpsCost)
			return ruleError(ErrTooManySigOps, str)
		}
	}

	return nil
}

// CheckBlockSanity performs some preliminary checks on a block to ensure it is
// sane before continuing with block processing.  These checks are context free.
func CheckBlockSanity(block *btcutil.Block, powLimit *big.Int, timeSource MedianTimeSource) error {
	return checkBlockSanity(block, powLimit, timeSource, BFNone)
}

func (b *BlockChain) checkBlockSanityForPrepared(block *btcutil.Block, flags BehaviorFlags, p *devXAPCombinedBlock) error {
	var nativeM *devBTCNativeMContext
	if p.hasNativeM() {
		nativeM = b.devBTCNativeM
	}
	return checkBlockSanityForNativeM(block, b.chainParams.PowLimit, b.timeSource, flags, nativeM, p)
}

// ExtractCoinbaseHeight attempts to extract the height of the block from the
// scriptSig of a coinbase transaction.  Coinbase heights are only present in
// blocks of version 2 or later.  This was added as part of BIP0034.
func ExtractCoinbaseHeight(coinbaseTx *btcutil.Tx) (int32, error) {
	sigScript := coinbaseTx.MsgTx().TxIn[0].SignatureScript
	if len(sigScript) < 1 {
		str := "the coinbase signature script for blocks of " +
			"version %d or greater must start with the " +
			"length of the serialized block height"
		str = fmt.Sprintf(str, serializedHeightVersion)
		return 0, ruleError(ErrMissingCoinbaseHeight, str)
	}

	// Detect the case when the block height is a small integer encoded with
	// as single byte.
	opcode := int(sigScript[0])
	if opcode == txscript.OP_0 {
		return 0, nil
	}
	if opcode >= txscript.OP_1 && opcode <= txscript.OP_16 {
		return int32(opcode - (txscript.OP_1 - 1)), nil
	}

	// Otherwise, the opcode is the length of the following bytes which
	// encode in the block height.
	serializedLen := int(sigScript[0])
	if len(sigScript[1:]) < serializedLen {
		str := "the coinbase signature script for blocks of " +
			"version %d or greater must start with the " +
			"serialized block height"
		str = fmt.Sprintf(str, serializedLen)
		return 0, ruleError(ErrMissingCoinbaseHeight, str)
	}

	// We use 4 bytes here since it saves us allocations. We use a stack
	// allocation rather than a heap allocation here.
	var serializedHeightBytes [4]byte
	copy(serializedHeightBytes[:], sigScript[1:serializedLen+1])

	serializedHeight := int32(
		binary.LittleEndian.Uint32(serializedHeightBytes[:]),
	)

	if err := compareScript(serializedHeight, sigScript); err != nil {
		return 0, err
	}

	return serializedHeight, nil
}

// CheckSerializedHeight checks if the signature script in the passed
// transaction starts with the serialized block height of wantHeight.
func CheckSerializedHeight(coinbaseTx *btcutil.Tx, wantHeight int32) error {
	serializedHeight, err := ExtractCoinbaseHeight(coinbaseTx)
	if err != nil {
		return err
	}

	if serializedHeight != wantHeight {
		str := fmt.Sprintf("the coinbase signature script serialized "+
			"block height is %d when %d was expected",
			serializedHeight, wantHeight)
		return ruleError(ErrBadCoinbaseHeight, str)
	}
	return nil
}

func compareScript(height int32, script []byte) error {
	scriptBuilder := txscript.NewScriptBuilder(
		txscript.WithScriptAllocSize(coinbaseHeightAllocSize),
	)
	scriptHeight, err := scriptBuilder.AddInt64(
		int64(height),
	).Script()
	if err != nil {
		return err
	}

	if !bytes.HasPrefix(script, scriptHeight) {
		str := fmt.Sprintf("the coinbase signature script does not "+
			"minimally encode the height %d", height)
		return ruleError(ErrBadCoinbaseHeight, str)
	}

	return nil
}

// CheckBlockHeaderContext performs several validation checks on the block header
// which depend on its position within the block chain.
//
// The flags modify the behavior of this function as follows:
//   - BFFastAdd: All checks except those involving comparing the header against
//     the checkpoints are not performed.
//
// The skipCheckpoint boolean is used so that libraries can skip the checkpoint
// sanity checks.
//
// This function MUST be called with the chain state lock held (for writes).
// NOTE: Ignore the above lock requirement if this function is not passed a
// *Blockchain instance as the ChainCtx argument.
func CheckBlockHeaderContext(header *wire.BlockHeader, prevNode HeaderCtx,
	flags BehaviorFlags, c ChainCtx, skipCheckpoint bool) error {

	fastAdd := flags&BFFastAdd == BFFastAdd
	if !fastAdd {
		// Ensure the difficulty specified in the block header matches
		// the calculated difficulty based on the previous block and
		// difficulty retarget rules.
		expectedDifficulty, err := calcNextRequiredDifficulty(
			prevNode, header.Timestamp, c,
		)
		if err != nil {
			return err
		}
		blockDifficulty := header.Bits
		if blockDifficulty != expectedDifficulty {
			str := "block difficulty of %d is not the expected value of %d"
			str = fmt.Sprintf(str, blockDifficulty, expectedDifficulty)
			return ruleError(ErrUnexpectedDifficulty, str)
		}

		// Ensure the timestamp for the block header is after the
		// median time of the last several blocks (medianTimeBlocks).
		medianTime := CalcPastMedianTime(prevNode)
		if !header.Timestamp.After(medianTime) {
			str := "block timestamp of %v is not after expected %v"
			str = fmt.Sprintf(str, header.Timestamp, medianTime)
			return ruleError(ErrTimeTooOld, str)
		}
	}

	// The height of this block is one more than the referenced previous
	// block.
	blockHeight := prevNode.Height() + 1

	// Reject outdated block versions once a majority of the network
	// has upgraded.  These were originally voted on by BIP0034,
	// BIP0065, and BIP0066.
	params := c.ChainParams()
	if header.Version < 2 && blockHeight >= params.BIP0034Height ||
		header.Version < 3 && blockHeight >= params.BIP0066Height ||
		header.Version < 4 && blockHeight >= params.BIP0065Height {

		str := "new blocks with version %d are no longer valid"
		str = fmt.Sprintf(str, header.Version)
		return ruleError(ErrBlockVersionTooOld, str)
	}

	if skipCheckpoint {
		// If the caller wants us to skip the checkpoint checks, we'll
		// return early.
		return nil
	}

	// Ensure chain matches up to predetermined checkpoints.
	blockHash := header.BlockHash()
	if !c.VerifyCheckpoint(blockHeight, &blockHash) {
		str := fmt.Sprintf("block at height %d does not match "+
			"checkpoint hash", blockHeight)
		return ruleError(ErrBadCheckpoint, str)
	}

	// Find the previous checkpoint and prevent blocks which fork the main
	// chain before it.  This prevents storage of new, otherwise valid,
	// blocks which build off of old blocks that are likely at a much easier
	// difficulty and therefore could be used to waste cache and disk space.
	checkpointNode, err := c.FindPreviousCheckpoint()
	if err != nil {
		return err
	}
	if checkpointNode != nil && blockHeight < checkpointNode.Height() {
		str := fmt.Sprintf("block at height %d forks the main chain "+
			"before the previous checkpoint at height %d",
			blockHeight, checkpointNode.Height())
		return ruleError(ErrForkTooOld, str)
	}

	return nil
}

func checkContractBlockOrder(block *btcutil.Block, params *chaincfg.Params) error {
	if err := contractengine.CheckBlockOrder(block, params); err != nil {
		return ruleError(ErrInvalidEVMBlock, err.Error())
	}
	return nil
}

func checkEVMBlockOrder(block *btcutil.Block, params *chaincfg.Params) error {
	return checkContractBlockOrder(block, params)
}

// checkBlockContext performs several validation checks on the block which depend
// on its position within the block chain.
//
// The flags modify the behavior of this function as follows:
//   - BFFastAdd: The transaction are not checked to see if they are finalized
//     and the somewhat expensive BIP0034 validation is not performed.
//
// The flags are also passed to checkBlockHeaderContext.  See its documentation
// for how the flags modify its behavior.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) checkBlockContext(block *btcutil.Block, prevNode *blockNode, flags BehaviorFlags) error {
	return b.checkBlockContextFor(block, prevNode, flags, false)
}

func (b *BlockChain) checkBlockContextFor(block *btcutil.Block, prevNode *blockNode, flags BehaviorFlags, proposal bool) error {
	// Perform all block header related validation checks.
	header := &block.MsgBlock().Header
	err := CheckBlockHeaderContext(header, prevNode, flags, b, false)
	if err != nil {
		return err
	}

	if err := b.plan.historical(block.MsgBlock(), prevNode.height+1); err != nil {
		return err
	}

	if b.chainParams.ContractsActive(prevNode.height + 1) {
		if err := checkContractBlockOrder(block, b.chainParams); err != nil {
			return err
		}
	}

	// 检查是不是由正确的miner挖出来的块，需要先确定这个block的高度
	if b.chainParams.POSV2Active(prevNode.height + 1) {
		block.SetHeight(prevNode.height + 1)
		if err := b.checkPOSBlockLocked(block, proposal); err != nil {
			return err
		}
	} else if b.assetIndexerMgr != nil {
		err = b.assetIndexerMgr.CheckBlockMiningInfo(block)
		if err != nil {
			return err
		}
	}

	fastAdd := flags&BFFastAdd == BFFastAdd
	if !fastAdd {
		// Obtain the latest state of the deployed CSV soft-fork in
		// order to properly guard the new validation behavior based on
		// the current BIP 9 version bits state.
		csvState, err := b.deploymentState(prevNode, chaincfg.DeploymentCSV)
		if err != nil {
			return err
		}

		// Once the CSV soft-fork is fully active, we'll switch to
		// using the current median time past of the past block's
		// timestamps for all lock-time based checks.
		blockTime := header.Timestamp
		if csvState == ThresholdActive {
			blockTime = CalcPastMedianTime(prevNode)
		}

		// The height of this block is one more than the referenced
		// previous block.
		blockHeight := prevNode.height + 1

		// Ensure all transactions in the block are finalized.
		for _, tx := range block.Transactions() {
			if !IsFinalizedTransaction(tx, blockHeight,
				blockTime) {

				str := fmt.Sprintf("block contains unfinalized "+
					"transaction %v", tx.Hash())
				return ruleError(ErrUnfinalizedTx, str)
			}
		}

		// Ensure coinbase starts with serialized block heights for
		// blocks whose version is the serializedHeightVersion or newer
		// once a majority of the network has upgraded.  This is part of
		// BIP0034.
		if ShouldHaveSerializedBlockHeight(header) &&
			blockHeight >= b.chainParams.BIP0034Height {

			coinbaseTx := block.Transactions()[0]
			err := CheckSerializedHeight(coinbaseTx, blockHeight)
			if err != nil {
				return err
			}
		}

		// Query for the Version Bits state for the segwit soft-fork
		// deployment. If segwit is active, we'll switch over to
		// enforcing all the new rules.
		segwitState, err := b.deploymentState(prevNode,
			chaincfg.DeploymentSegwit)
		if err != nil {
			return err
		}

		// If segwit is active, then we'll need to fully validate the
		// new witness commitment for adherence to the rules.
		if segwitState == ThresholdActive && !b.chainParams.POSV2Active(blockHeight) {
			// Validate the witness commitment (if any) within the
			// block.  This involves asserting that if the coinbase
			// contains the special commitment output, then this
			// merkle root matches a computed merkle root of all
			// the wtxid's of the transactions within the block. In
			// addition, various other checks against the
			// coinbase's witness stack.
			if err := ValidateWitnessCommitment(block); err != nil {
				return err
			}

			// Once the witness commitment, witness nonce, and sig
			// op cost have been validated, we can finally assert
			// that the block's weight doesn't exceed the current
			// consensus parameter.
			blockWeight := GetBlockWeight(block)
			if blockWeight > MaxBlockWeight {
				str := fmt.Sprintf("block's weight metric is "+
					"too high - got %v, max %v",
					blockWeight, MaxBlockWeight)
				return ruleError(ErrBlockWeightTooHigh, str)
			}
		}
	}

	return nil
}

// checkBIP0030 ensures blocks do not contain duplicate transactions which
// 'overwrite' older transactions that are not fully spent.  This prevents an
// attack where a coinbase and all of its dependent transactions could be
// duplicated to effectively revert the overwritten transactions to a single
// confirmation thereby making them vulnerable to a double spend.
//
// For more details, see
// https://github.com/bitcoin/bips/blob/master/bip-0030.mediawiki and
// http://r6.ca/blog/20120206T005236Z.html.
//
// This function MUST be called with the chain state lock held (for reads).
func (b *BlockChain) checkBIP0030(node *blockNode, block *btcutil.Block, view *UtxoViewpoint) error {
	// Fetch utxos for all of the transaction outputs in this block.
	// Typically, there will not be any utxos for any of the outputs.
	fetch := make([]wire.OutPoint, 0, len(block.Transactions()))
	for _, tx := range block.Transactions() {
		prevOut := wire.OutPoint{Hash: *tx.Hash()}
		for txOutIdx := range tx.MsgTx().TxOut {
			prevOut.Index = uint32(txOutIdx)
			fetch = append(fetch, prevOut)
		}
	}
	err := view.fetchUtxos(b.utxoCache, fetch)
	if err != nil {
		return err
	}

	// Duplicate transactions are only allowed if the previous transaction
	// is fully spent.
	for _, outpoint := range fetch {
		utxo := view.LookupEntry(outpoint)
		if utxo != nil && !utxo.IsSpent() {
			str := fmt.Sprintf("tried to overwrite transaction %v "+
				"at block height %d that is not fully spent",
				outpoint.Hash, utxo.BlockHeight())
			return ruleError(ErrOverwriteTx, str)
		}
	}

	return nil
}

// CheckTransactionInputs performs a series of checks on the inputs to a
// transaction to ensure they are valid.  An example of some of the checks
// include verifying all inputs exist, ensuring the coinbase seasoning
// requirements are met, detecting double spends, validating all values and fees
// are in the legal range and the total output amount doesn't exceed the input
// amount, and verifying the signatures to prove the spender was the owner of
// the bitcoins and therefore allowed to spend them.  As it checks the inputs,
// it also calculates the total fees for the transaction and returns that value.
//
// NOTE: The transaction MUST have already been sanity checked with the
// CheckTransactionSanity function prior to calling this function.
func CheckTransactionInputs(tx *btcutil.Tx, isNew bool, txHeight int32, utxoView *UtxoViewpoint, chainParams *chaincfg.Params) (int64, wire.TxAssets, error) {
	var plan planConfig
	if utxoView != nil {
		plan = utxoView.plan
	}
	return plan.checkInputs(tx, isNew, txHeight, utxoView, chainParams, nil)
}

func (p planConfig) checkInputs(tx *btcutil.Tx, isNew bool, txHeight int32,
	utxoView *UtxoViewpoint, chainParams *chaincfg.Params, ordinaryFees *int64) (int64, wire.TxAssets, error) {
	// Coinbase transactions have no inputs.
	msgTx := tx.MsgTx()
	if msgTx.IsNativeXAP() {
		// Native execution is available only with the exact locally
		// verified result installed for this parent and Full.
		if utxoView == nil {
			return 0, nil, ruleError(ErrBadTxOutValue, wire.ErrNativeXAPWireDisabled.Error())
		}
		checked := utxoView.nativeSpends[*tx.Hash()]
		if err := utxoView.checkNativeXAPCheckedSpend(tx, txHeight, checked); err != nil {
			return 0, nil, err
		}
		return checked.sats, checked.assets.Clone(), nil
	}
	// A verified combined registration is handled by the block admission
	// plan before this ordinary-input path. Its shape alone grants no
	// exemption and must never be checked as a legacy Anchor or DeAnchor.
	if common.HasDevXAPCombinedHint(msgTx) || common.HasXAPDescendD3Hint(msgTx) {
		return 0, nil, ruleError(ErrDevXAPCombinedInvalid, "XAP registration lacks authenticated admission")
	}
	if IsCoinBaseTx(msgTx) {
		return 0, nil, nil
	}

	// mapping transactions have anchor inputs.
	if IsAnchorTx(msgTx) {
		// Check anchor input
		_, err := anchortx.CheckAnchorTxValid(msgTx, isNew, chainParams.POSV2Active(txHeight))
		if err != nil {
			str := fmt.Sprintf("invalid anchor tx with %s, %v", tx.Hash(), err)
			return 0, nil, ruleError(ErrAnchorTXVerifyFailed, str)
		}
		return 0, nil, nil
	}

	if err := checkTransactionAssetBindings(msgTx, utxoView); err != nil {
		return 0, nil, err
	}

	var totalSatoshiIn int64
	var totalInTxAssets wire.TxAssets
	for txInIndex, txIn := range msgTx.TxIn {
		// Ensure the referenced input transaction is available.
		utxo := utxoView.LookupEntry(txIn.PreviousOutPoint)
		if utxo == nil || utxo.IsSpent() {
			str := fmt.Sprintf("output %v referenced from "+
				"transaction %s:%d either does not exist or "+
				"has already been spent", txIn.PreviousOutPoint,
				tx.Hash(), txInIndex)
			return 0, nil, ruleError(ErrMissingTxOut, str)
		}

		// Ensure the transaction is not spending coins which have not
		// yet reached the required coinbase maturity.
		if utxo.IsCoinBase() {
			originHeight := utxo.BlockHeight()
			blocksSincePrev := txHeight - originHeight
			coinbaseMaturity := int32(chainParams.CoinbaseMaturity)
			if blocksSincePrev < coinbaseMaturity {
				str := fmt.Sprintf("tried to spend coinbase "+
					"transaction output %v from height %v "+
					"at height %v before required maturity "+
					"of %v blocks", txIn.PreviousOutPoint,
					originHeight, txHeight,
					coinbaseMaturity)
				return 0, nil, ruleError(ErrImmatureSpend, str)
			}
		}

		// Ensure the transaction amounts are in range.  Each of the
		// output values of the input transactions must not be negative
		// or more than the max allowed per transaction.  All amounts in
		// a transaction are in a unit value known as a satoshi.  One
		// bitcoin is a quantity of satoshi as defined by the
		// SatoshiPerBitcoin constant.
		originTxSatoshi := utxo.Amount()
		utxoTxAssets := utxo.TxAssets()
		if originTxSatoshi < 0 {
			str := fmt.Sprintf("transaction output has negative "+
				"value of %v", btcutil.Amount(originTxSatoshi))
			return 0, nil, ruleError(ErrBadTxOutValue, str)
		}
		if originTxSatoshi > btcutil.MaxSatoshi {
			str := fmt.Sprintf("transaction output value is "+
				"higher than max allowed value: %v > %v ",
				btcutil.Amount(originTxSatoshi),
				btcutil.MaxSatoshi)
			return 0, nil, ruleError(ErrBadTxOutValue, str)
		}

		// The total of all outputs must not be more than the max
		// allowed per transaction.  Also, we could potentially overflow
		// the accumulator so check for overflow.
		lastSatoshiIn := totalSatoshiIn
		totalSatoshiIn += originTxSatoshi
		//totalInSatsRange = append(totalInSatsRange, utxoSatsRanges...)
		//totalInSatsRange = wire.TxRangesAppend(totalInSatsRange, utxoSatsRanges)
		if err := totalInTxAssets.Merge(utxoTxAssets); err != nil {
			return 0, nil, ruleError(ErrBadTxOutValue, fmt.Sprintf("invalid input asset aggregation: %v", err))
		}
		if totalSatoshiIn < lastSatoshiIn ||
			totalSatoshiIn > btcutil.MaxSatoshi {
			str := fmt.Sprintf("total value of all transaction "+
				"inputs is %v which is higher than max "+
				"allowed value of %v", totalSatoshiIn,
				btcutil.MaxSatoshi)
			return 0, nil, ruleError(ErrBadTxOutValue, str)
		}
	}

	// Calculate the total output amount for this transaction.  It is safe
	// to ignore overflow and out of range errors here because those error
	// conditions would have already been caught by checkTransactionSanity.
	var totalSatoshiOut int64
	var err error

	//logTxRanges("totalInSatsRange", totalInSatsRange)
	//logTxAssets("input total assets", totalInTxAssets)

	//totalOutSatsRange := make([]wire.SatsRange, 0)
	for index, txOut := range tx.MsgTx().TxOut {
		// Check output asset
		//currnetOutputSatsRange, err := totalInSatsRange.Pickup(
		//	totalSatoshiOut, txOut.Value)
		//logTxRanges("txOut.SatsRanges", txOut.SatsRanges)
		//logTxAssets(fmt.Sprintf("output %d assets", index), totalInTxAssets)

		err = totalInTxAssets.Split(txOut.Assets)

		if err != nil {
			str := fmt.Sprintf("invalid TxOut asset with index %d, (%s)", index, err.Error())
			return 0, nil, ruleError(ErrBadFees, str)
		}

		//logTxRanges("Subtract success: New totalInSatsRange", totalInSatsRange)

		// if currnetOutputSatsRange.EqualSatRanges(txOut.SatsRanges) == false {
		// 	str := fmt.Sprintf("invalid TxOut sats range with index %d", index)
		// 	return 0, nil, ruleError(ErrBadFees, str)
		// }

		totalSatoshiOut += txOut.Value
		//totalInSatsRange = append(totalInSatsRange, txOut.SatsRanges...)
	}

	// Ensure the transaction does not spend more than its inputs.
	if totalSatoshiIn < totalSatoshiOut {
		str := fmt.Sprintf("total value of all transaction inputs for "+
			"transaction %v is %v which is less than the amount "+
			"spent of %v", tx.Hash(), totalSatoshiIn, totalSatoshiOut)
		return 0, nil, ruleError(ErrSpendTooHigh, str)
	}

	// NOTE: bitcoind checks if the transaction fees are < 0 here, but that
	// is an impossible condition because of the check above that ensures
	// the inputs are >= the outputs.
	txFeeInSatoshi := totalSatoshiIn - totalSatoshiOut
	//feeRanges := RangesRemind(totalInSatsRange, totalOutSatsRange)
	// feeRanges, err := totalInSatsRange.Pickup(totalSatoshiOut, txFeeInSatoshi)
	// if err != nil {
	// 	str := fmt.Sprintf("Pickup fee ranges error: %v", err)
	// 	re

	// feeRanges 是totalInSatsRange减去所有的out后剩余的sats范围
	feeTxAssets := totalInTxAssets
	if err := checkContractBaseGasFee(msgTx, feeTxAssets, txHeight, chainParams); err != nil {
		return 0, nil, err
	}
	if err := p.ordinaryFee(msgTx, txHeight, utxoView, chainParams, txFeeInSatoshi, ordinaryFees); err != nil {
		return 0, nil, err
	}
	// rangeSize := RangesSize(feeRanges)
	// if txFeeInSatoshi != rangeSize {
	// 	str := fmt.Sprintf("total fee is not match with fee ranges "+
	// 		"transaction %v fee is %v , the fee ranges is %v", tx.Hash(), txFeeInSatoshi, feeRanges)
	// 	return 0, nil, ruleError(ErrBadFees, str)
	// }
	return txFeeInSatoshi, feeTxAssets, nil
}

// The caller holds chainLock. Historical exceptions are fixed consensus
// inputs, independent of peer heights, sync status and the acceptance entry.
func (b *BlockChain) checkAnchorTxsUnique(block *btcutil.Block) error {
	return b.checkLegacyAnchorTxsUnique(block, nil)
}

func (b *BlockChain) checkLegacyAnchorTxsUnique(block *btcutil.Block, xap *devXAPCombinedBlock) error {
	// TODO: 测试网重建后删除。仅兼容既有 H1708/H1709 中重复的同一
	// Anchor，不将 replay 放行范围随 peer 宣告高度扩展到未来区块。
	legacySameAnchor := b.chainParams.Net == wire.TestNet &&
		((block.Height() == 1708 && block.Hash().String() == "ac11b5d39e67af3ea2177150be8021a969383c7528675e97a4c6c93ce4785964") ||
			(block.Height() == 1709 && block.Hash().String() == "7120c6cb241034f458893b38d7a01e8c8b65fd7962c0b42ac76e526ea355ef30"))
	// TODO: 测试网重建后删除此特例。仅批准既有 H1748 区块中的指定
	// Anchor 重用 funding UTXO；其脚本、签名、资产及合约校验仍正常执行。
	legacy1748 := b.chainParams.Net == wire.TestNet && block.Height() == 1748 &&
		block.Hash().String() == "af898ea0b898e1e93024aef9e39aefd26077421666eabbac37f14f7743fa712e"
	approved1748Anchor := func(txid string) bool {
		return legacy1748 && (txid == "12818525d7a1a6801dce1143e03c2b4bea6f59c8e76c2e7dad1cb6f2fff094e7" ||
			txid == "ffd55194f0dae8daf18b1831fda96257cd73ad835869838cc49c1cf1f6bcbd49")
	}
	seen := make(map[string]*chainhash.Hash)
	for i, tx := range block.Transactions() {
		if xap.contains(i) || xap.nativeMAt(i) != nil || !IsAnchorTx(tx.MsgTx()) {
			continue
		}

		lockedInfo, err := anchortx.GetLockedTxInfo(tx.MsgTx(), false, b.chainParams.POSV2Active(block.Height()))
		if err != nil {
			str := fmt.Sprintf("invalid anchor tx with %s, %v", tx.Hash(), err)
			return ruleError(ErrAnchorTXVerifyFailed, str)
		}
		if prevHash, ok := seen[lockedInfo.Utxo]; ok {
			if prevHash.IsEqual(tx.Hash()) || !approved1748Anchor(prevHash.String()) || !approved1748Anchor(tx.MsgTx().TxID()) {
				str := fmt.Sprintf("block contains duplicate anchor funding utxo %s in tx %s and %s",
					lockedInfo.Utxo, prevHash, tx.Hash())
				return ruleError(ErrAnchorTXVerifyFailed, str)
			}
		}
		seen[lockedInfo.Utxo] = tx.Hash()

		info, err := b.FetchAnchorTx(lockedInfo.Utxo)
		if err != nil {
			return fmt.Errorf("cannot verify anchor registration %s: %w", lockedInfo.Utxo, err)
		}
		if info != nil {
			if legacySameAnchor && tx.MsgTx().TxID() == "2025513a5ad2bdb180bc1d239915fa813237f9c6724acfcaf5ae02971d803215" && info.AnchorTxid == tx.MsgTx().TxID() {
				continue
			}
			if approved1748Anchor(info.AnchorTxid) && approved1748Anchor(tx.MsgTx().TxID()) {
				continue
			}
			// H1748 的 rarepizza Anchor 复用了 H1747 已锚定的 funding
			// UTXO。仅放行此固定交易及其已批准历史记录；重建测试网后删除。
			if legacy1748 && tx.MsgTx().TxID() == "5da834f2e726daac5341dec4d7ce20c906969ac8517fb3b7f776b703b72030e9" &&
				(info.AnchorTxid == "5387e75dbb0b585ee6aa43cef65fe55854485202ca2cd4b6c10fb36fea04d89e" || info.AnchorTxid == tx.MsgTx().TxID()) {
				continue
			}
			str := fmt.Sprintf("anchor funding utxo %s already anchored by tx %s", lockedInfo.Utxo, info.AnchorTxid)
			return ruleError(ErrAnchorTXVerifyFailed, str)
		}
	}
	return nil
}

func checkContractBaseGasFee(tx *wire.MsgTx, feeAssets wire.TxAssets, height int32, params *chaincfg.Params) error {
	if !params.ContractsActive(height) {
		return nil
	}
	class, found, err := contractengine.ClassifyTxForBlockOrder(tx, params)
	if err != nil || !found || !class.IsWork() {
		return err
	}
	if class.TxType == contractcommon.TxTypeInvoke {
		hasPayload, err := contractcommon.HasContractPayload(tx)
		if err != nil {
			return err
		}
		if !hasPayload {
			return nil
		}
		// TODO 最好不要特殊处理
		if class.ContractType == contractcommon.ContractTypeAgent && isAgentConfirmInvokeTx(tx) {
			return nil
		}
	}
	var baseGas int64
	switch class.TxType {
	case contractcommon.TxTypeDeploy:
		baseGas = contractcommon.DeployBaseGas
	case contractcommon.TxTypeInvoke:
		baseGas = contractcommon.InvokeBaseGas
	default:
		return nil
	}
	if height < 0 {
		height = 0
	}
	required, err := contractcommon.GasFeeDecimalAtHeight(baseGas, uint64(height))
	if err != nil {
		return ruleError(ErrBadFees, fmt.Sprintf("contract base gas fee error: %v", err))
	}
	if required == nil || required.Sign() == 0 {
		return nil
	}
	gasAssetName := contractGasAssetNameForParams(params)
	assetName := wire.NewAssetNameFromString(gasAssetName)
	if assetName == nil {
		return ruleError(ErrBadFees, fmt.Sprintf("invalid contract gas asset %q", gasAssetName))
	}
	asset, err := feeAssets.Find(assetName)
	if err != nil || asset == nil || asset.Amount.Cmp(required) < 0 {
		return ruleError(ErrBadFees, fmt.Sprintf("contract %d requires at least %s %s base gas fee",
			class.TxType, required, gasAssetName))
	}
	return nil
}

func isAgentConfirmInvokeTx(tx *wire.MsgTx) bool {
	if tx == nil {
		return false
	}
	payload := make([]byte, 0)
	for _, txOut := range tx.TxOut {
		if txOut == nil {
			continue
		}
		txType, content, err := contractcommon.ReadNullDataScript(txOut.PkScript)
		if err != nil {
			continue
		}
		if txType != contractcommon.TxTypeInvoke {
			return false
		}
		payload = append(payload, content...)
	}
	if len(payload) == 0 {
		return false
	}
	invoke, err := contractcommon.DecodeInvokePayload(payload)
	if err != nil {
		return false
	}
	return strings.TrimSpace(invoke.Action) == contractcommon.AgentInvokeAPIConfirm
}

func contractGasAssetNameForParams(params *chaincfg.Params) string {
	net := wire.TestNet
	if params != nil {
		net = params.Net
	}
	return contractcommon.GasAssetNameForNet(net)
}

func logTxAssets(desc string, assets wire.TxAssets) {
	if desc != "" {
		log.Debugf("       	TxAssets desc: %s", desc)
	}
	log.Debugf("       	TxAssets count: %d", len(assets))
	for index, asset := range assets {
		log.Debugf("		---------------------------------")
		log.Debugf("			TxAssets index: %d", index)
		log.Debugf("			TxAssets Name Protocol: %s", asset.Name.Protocol)
		log.Debugf("			TxAssets Name Type: %s", asset.Name.Type)
		log.Debugf("			TxAssets Name Ticker: %s", asset.Name.Ticker)
		log.Debugf("			TxAssets Amount: %s", asset.Amount.String())
		log.Debugf("			TxAssets BindingSat: %d", asset.BindingSat)
	}

}

// func RangesRemind(totalInSatsRange []wire.SatsRange, totalOutSatsRange []wire.SatsRange) []wire.SatsRange {
// 	var feeRanges []wire.SatsRange
// 	for i := range totalInSatsRange {
// 		feeRanges = append(feeRanges, wire.SatsRange{
// 			Start: totalInSatsRange[i].Start - totalOutSatsRange[i].Start,
// 			Size:  totalInSatsRange[i].Size - totalOutSatsRange[i].Size,
// 		})
// 	}
// 	return feeRanges
// }

// func RangesSize(feeRanges []wire.SatsRange) int64 {
// 	rangeSize := int64(0)
// 	for i := range feeRanges {
// 		rangeSize += int64(feeRanges[i].Size)
// 	}

// 	return rangeSize
// }

func checkCoinbaseFees(coinbaseTx *wire.MsgTx, expectedSatoshiOut int64,
	expectedFeeAssets wire.TxAssets) error {

	var totalSatoshiOut int64
	totalAssetOut := wire.TxAssets{}
	for _, txOut := range coinbaseTx.TxOut {
		if err := checkCoinbaseAssetBindings(txOut.Assets, expectedFeeAssets); err != nil {
			return err
		}
		totalSatoshiOut += txOut.Value
		if err := totalAssetOut.Merge(txOut.Assets); err != nil {
			str := fmt.Sprintf("coinbase transaction has invalid asset outputs: %v",
				err)
			return ruleError(ErrBadCoinbaseValue, str)
		}
	}

	if totalSatoshiOut > expectedSatoshiOut {
		str := fmt.Sprintf("coinbase transaction for block pays %v "+
			"which is more than expected value of %v",
			totalSatoshiOut, expectedSatoshiOut)
		return ruleError(ErrBadCoinbaseValue, str)
	}

	remainingFeeAssets := expectedFeeAssets.Clone()
	if err := remainingFeeAssets.Split(totalAssetOut); err != nil {
		str := fmt.Sprintf("coinbase transaction asset fees %v exceed "+
			"expected fee assets %v", totalAssetOut, expectedFeeAssets)
		return ruleError(ErrBadCoinbaseValue, str)
	}

	return nil
}

// checkConnectBlock performs several checks to confirm connecting the passed
// block to the chain represented by the passed view does not violate any rules.
// In addition, the passed view is updated to spend all of the referenced
// outputs and add all of the new utxos created by block.  Thus, the view will
// represent the state of the chain as if the block were actually connected and
// consequently the best hash for the view is also updated to passed block.
//
// An example of some of the checks performed are ensuring connecting the block
// would not cause any duplicate transaction hashes for old transactions that
// aren't already fully spent, double spends, exceeding the maximum allowed
// signature operations per block, invalid values in relation to the expected
// block subsidy, or fail transaction script validation.
//
// The CheckConnectBlockTemplate function makes use of this function to perform
// the bulk of its work.  The only difference is this function accepts a node
// which may or may not require reorganization to connect it to the main chain
// whereas CheckConnectBlockTemplate creates a new node which specifically
// connects to the end of the current main chain and then calls this function
// with that node.
//
// This function MUST be called with the chain state lock held (for writes).
func (b *BlockChain) checkConnectBlock(node *blockNode, block *btcutil.Block, view *UtxoViewpoint, stxos *[]SpentTxOut) error {
	return b.checkConnectBlockFor(node, block, view, stxos, false)
}

func (b *BlockChain) checkConnectBlockFor(node *blockNode, block *btcutil.Block, view *UtxoViewpoint, stxos *[]SpentTxOut, branch bool) error {
	return b.checkConnectBlockForPrepared(node, block, view, stxos, branch, nil)
}

func (b *BlockChain) checkConnectBlockForPrepared(node *blockNode, block *btcutil.Block, view *UtxoViewpoint,
	stxos *[]SpentTxOut, branch bool, xap *devXAPCombinedBlock) error {
	// If the side chain blocks end up in the database, a call to
	// CheckBlockSanity should be done here in case a previous version
	// allowed a block that is no longer valid.  However, since the
	// implementation only currently uses memory for the side chain blocks,
	// it isn't currently necessary.

	// The coinbase for the Genesis block is not spendable, so just return
	// an error now.
	if node.hash.IsEqual(b.chainParams.GenesisHash) {
		str := "the coinbase for the genesis block is not spendable"
		return ruleError(ErrMissingTxOut, str)
	}

	// Ensure the view is for the node being checked.
	parentHash := &block.MsgBlock().Header.PrevBlock
	if !view.BestHash().IsEqual(parentHash) {
		return AssertError(fmt.Sprintf("inconsistent view when "+
			"checking block connection: best hash is %v instead "+
			"of expected %v", view.BestHash(), parentHash))
	}

	if err := b.checkDevXAPPlanBinding(node, block, xap); err != nil {
		return err
	}
	if err := b.checkDevXAPCombinedUniqueness(node.parent, xap); err != nil {
		return err
	}
	if xap.hasNativeM() {
		if err := b.checkDevBTCNativeMUniqueness(node.parent, xap); err != nil {
			return err
		}
		if err := b.utxoCache.checkLegacyNativeMBlock(block, xap); err != nil {
			return err
		}
	}

	// BIP0030 added a rule to prevent blocks which contain duplicate
	// transactions that 'overwrite' older transactions which are not fully
	// spent.  See the documentation for checkBIP0030 for more details.
	//
	// There are two blocks in the chain which violate this rule, so the
	// check must be skipped for those blocks.  The isBIP0030Node function
	// is used to determine if this block is one of the two blocks that must
	// be skipped.
	//
	// In addition, as of BIP0034, duplicate coinbases are no longer
	// possible due to its requirement for including the block height in the
	// coinbase and thus it is no longer possible to create transactions
	// that 'overwrite' older ones.  Therefore, only enforce the rule if
	// BIP0034 is not yet active.  This is a useful optimization because the
	// BIP0030 check is expensive since it involves a ton of cache misses in
	// the utxoset.
	if !isBIP0030Node(node) && (node.height < b.chainParams.BIP0034Height) {
		err := b.checkBIP0030(node, block, view)
		if err != nil {
			return err
		}
	}

	// Load all of the utxos referenced by the inputs for all transactions
	// in the block don't already exist in the utxo view from the cache.
	//
	// These utxo entries are needed for verification of things such as
	// transaction inputs, counting pay-to-script-hashes, and scripts.
	err := view.fetchInputUtxos(b.utxoCache, block)
	if err != nil {
		return err
	}
	if xap.hasNativeSpends() {
		for i, tx := range block.Transactions() {
			if checked := xap.nativeSpendAt(i); checked != nil {
				if err := view.installCheckedNativeXAPSpend(tx, node.height, checked); err != nil {
					return err
				}
			}
		}
	}
	if b.chainParams.ContractsActive(node.height) {
		if err := b.validateContractBlockFor(block, view, branch); err != nil {
			return err
		}
	}
	if err := b.checkLegacyAnchorTxsUnique(block, xap); err != nil {
		return err
	}
	return b.checkConnectBlockTransactions(node, block, view, stxos, xap)
}

// checkConnectBlockTransactions is the shared execution loop after admission,
// parent binding, overwrite checks and input loading. Native candidates may
// enter only with fully authenticated spends installed on this exact view.
// The ordinary block entry retains its independent admission checks.
func (b *BlockChain) checkConnectBlockTransactions(node *blockNode, block *btcutil.Block,
	view *UtxoViewpoint, stxos *[]SpentTxOut, xap *devXAPCombinedBlock) error {
	// The private working view is the sole source of verified spend results.
	// Derive their actual block membership before applying any effects. A
	// registration and a spend must never authorize the same transaction.
	// This does not authenticate admission: the caller must still complete
	// the independent source, signature and proof checks before installation.
	if err := checkNativeXAPRegistrationMembers(block, xap); err != nil {
		return err
	}
	nativeChecked := make(map[*btcutil.Tx]bool, len(view.nativeSpends))
	nativeShapes := make(map[chainhash.Hash]nativeSpendShape, len(view.nativeSpends))
	seenNative := make(map[chainhash.Hash]struct{}, len(view.nativeSpends))
	for i, tx := range block.Transactions() {
		if tx == nil || tx.MsgTx() == nil {
			return wire.ErrInvalidNativeXAPFrame
		}
		op := xap.nativeMAt(i)
		registered := xap.contains(i) || op != nil
		id := *tx.Hash()
		checked, installed := view.nativeSpends[id]
		if !installed {
			if tx.MsgTx().IsNativeXAP() && !registered {
				return ruleError(ErrBadTxOutValue, wire.ErrNativeXAPWireDisabled.Error())
			}
			continue
		}
		if i == 0 || registered || !tx.MsgTx().IsNativeXAP() {
			return AssertError("verified native spend overlaps another block operation")
		}
		if _, duplicate := seenNative[id]; duplicate {
			return ruleError(ErrOverwriteTx, "duplicate verified native spend in block")
		}
		if err := view.checkNativeXAPCheckedSpend(tx, node.height, checked); err != nil {
			return err
		}
		shape, err := checkNativeSpendShape(tx, checked.slots)
		if err != nil {
			return err
		}
		nativeShapes[id] = shape
		seenNative[id] = struct{}{}
		nativeChecked[tx] = true
	}
	if len(seenNative) != len(view.nativeSpends) {
		return AssertError("verified native spend absent from block")
	}
	if len(nativeChecked) != 0 {
		// Native spends currently require mature parent UTXOs. Enforce
		// this once in the actual common block executor, including blocks
		// with ordinary transactions or authenticated registrations.
		// No earlier transaction may consume one of these inputs, and no
		// later transaction may reuse it. Check before any state mutation.
		created := make(map[chainhash.Hash]struct{}, len(block.Transactions()))
		nativeInputs := make(map[wire.OutPoint]struct{})
		for _, tx := range block.Transactions() {
			id := *tx.Hash()
			if _, duplicate := created[id]; duplicate {
				return ruleError(ErrOverwriteTx, "duplicate transaction in native spend block")
			}
			created[id] = struct{}{}
			if !nativeChecked[tx] {
				continue
			}
			for _, in := range tx.MsgTx().TxIn {
				id := in.PreviousOutPoint
				if _, duplicate := nativeInputs[id]; duplicate {
					return ruleError(ErrDuplicateTxInputs, "duplicate verified native block input")
				}
				nativeInputs[id] = struct{}{}
			}
			lock, err := b.calcSequenceLock(node, tx, view, false)
			if err != nil {
				return err
			}
			if !SequenceLockActive(lock, node.height, CalcPastMedianTime(node.parent)) {
				return ruleError(ErrUnfinalizedTx, "native XAP spend sequence is not final")
			}
		}
		for id := range nativeInputs {
			if _, here := created[id.Hash]; here {
				return ruleError(ErrBadTxInput, "native spend must consume a parent output")
			}
		}
		for i, tx := range block.Transactions() {
			if nativeChecked[tx] || xap.contains(i) || xap.nativeMAt(i) != nil ||
				!transactionConsumesSpendJournal(tx.MsgTx(), i == 0) {
				continue
			}
			for _, in := range tx.MsgTx().TxIn {
				if in == nil {
					return wire.ErrInvalidNativeXAPFrame
				}
				if _, duplicate := nativeInputs[in.PreviousOutPoint]; duplicate {
					return ruleError(ErrDuplicateTxInputs, "ordinary and native transactions share a block input")
				}
			}
		}
	}

	// BIP0016 describes a pay-to-script-hash type that is considered a
	// "standard" type.  The rules for this BIP only apply to transactions
	// after the timestamp defined by txscript.Bip16Activation.  See
	// https://en.bitcoin.it/wiki/BIP_0016 for more details.
	enforceBIP0016 := node.timestamp >= txscript.Bip16Activation.Unix()

	// Query for the Version Bits state for the segwit soft-fork
	// deployment. If segwit is active, we'll switch over to
	// enforcing all the new rules.
	segwitState, err := b.deploymentState(node.parent, chaincfg.DeploymentSegwit)
	if err != nil {
		return err
	}
	enforceSegWit := segwitState == ThresholdActive

	// The number of signature operations must be less than the maximum
	// allowed per block.  Note that the preliminary sanity checks on a
	// block also include a check similar to this one, but this check
	// expands the count to include a precise count of pay-to-script-hash
	// signature operations in each of the input transaction public key
	// scripts.
	transactions := block.Transactions()
	sigView := marketSigops(view, nativeChecked, node.height)
	totalSigOpCost := 0
	for i, tx := range transactions {
		// Since the first (and only the first) transaction has
		// already been verified to be a coinbase transaction,
		// use i == 0 as an optimization for the flag to
		// countP2SHSigOps for whether or not the transaction is
		// a coinbase transaction rather than having to do a
		// full coinbase check again.
		// The authenticated registration has no prevout or locking
		// script to execute. Count its ordinary script bytes, not a
		// fictitious P2SH or SegWit input.
		sigOpCost, err := GetSigOpCost(tx, i == 0 || xap.contains(i) || xap.nativeMAt(i) != nil || nativeChecked[tx], sigView, enforceBIP0016,
			enforceSegWit)
		if err != nil {
			return err
		}

		// Check for overflow or going over the limits.  We have to do
		// this on every loop iteration to avoid overflow.
		lastSigOpCost := totalSigOpCost
		totalSigOpCost += sigOpCost
		if totalSigOpCost < lastSigOpCost || totalSigOpCost > MaxBlockSigOpsCost {
			str := fmt.Sprintf("block contains too many "+
				"signature operations - got %v, max %v",
				totalSigOpCost, MaxBlockSigOpsCost)
			return ruleError(ErrTooManySigOps, str)
		}
	}

	// Perform several checks on the inputs for each transaction.  Also
	// accumulate the total fees.  This could technically be combined with
	// the loop above instead of running another loop over the transactions,
	// but by separating it we can avoid running the more expensive (though
	// still relatively cheap as compared to running the scripts) checks
	// against all the inputs when the signature operations are out of
	// bounds.
	var totalFees, ordinaryFees int64
	totalFeeAssets := wire.TxAssets{}
	nativeApplied := make(map[*btcutil.Tx]bool, len(nativeChecked))
	// Native execution always retains its actual undo rows, even during
	// template validation. Keep them private until the entire block passes.
	var nativeJournal []SpentTxOut
	journal := stxos
	nativeEffects := len(nativeChecked) != 0 || xap.hasNativeM()
	if nativeEffects {
		journal = &nativeJournal
	}
	for i, tx := range transactions {
		if op := xap.nativeMAt(i); op != nil {
			// The synthetic ASCEND input is not an SN outpoint and pays
			// nothing here. Create each actual native R:vout.
			for i, out := range op.outputs {
				id := wire.OutPoint{Hash: op.receipt.id, Index: uint32(i)}
				view.addTxOut(id, cloneNativeXAPPrevious(out), false, node.height)
				if isDevNativeTArrival(nativeArrivalUTXOMode(op.receipt.mode, out)) {
					entry := view.LookupEntry(id)
					if entry == nil {
						return AssertError("native T scratch view is missing its planned output")
					}
					entry.markNativeXAPTransparent()
				}
			}
			continue
		}
		if xap.contains(i) {
			// Only the witnessed, source-verified registration checked
			// above has no SatoshiNet input, balance, or network fee.
			continue
		}
		txFee, feeAssets, err := b.plan.checkInputs(tx, false, node.height, view,
			b.chainParams, &ordinaryFees)
		if err != nil {
			return err
		}

		// Sum the total fees and ensure we don't overflow the
		// accumulator.
		lastTotalFees := totalFees
		totalFees += txFee
		if err := totalFeeAssets.Merge(feeAssets); err != nil {
			return ruleError(ErrBadFees, fmt.Sprintf("invalid block fee asset aggregation: %v", err))
		}
		if totalFees < lastTotalFees {
			return ruleError(ErrBadFees, "total fees for block "+
				"overflows accumulator")
		}

		// Add all of the outputs for this transaction which are not
		// provably unspendable as available utxos.  Also, the passed
		// spent txos slice is updated to contain an entry for each
		// spent txout in the order each transaction spends them.
		err = view.connectTransaction(tx, node.height, journal)
		if err != nil {
			return err
		}
		if err := xap.installPayouts(tx.MsgTx(), view); err != nil {
			return err
		}
		if nativeChecked[tx] {
			nativeApplied[tx] = true
		}
	}
	if len(nativeApplied) != len(nativeChecked) {
		return AssertError("authenticated native spend absent from block execution")
	}

	expectedSatoshiOut := CalcBlockSubsidy(node.height, b.chainParams) +
		totalFees
	if len(nativeChecked) != 0 {
		var ok bool
		expectedSatoshiOut, ok = addNativeXAPSatValue(CalcBlockSubsidy(node.height, b.chainParams), totalFees)
		if !ok {
			return ruleError(ErrBadFees, "native XAP block fee total is out of range")
		}
	}
	if err := checkCoinbaseFees(transactions[0].MsgTx(), expectedSatoshiOut,
		totalFeeAssets); err != nil {
		return err
	}
	if xap.hasItems() && xap.hasNativeSpends() && !planReward(transactions[0].MsgTx(), totalFeeAssets, expectedSatoshiOut) {
		return ruleError(ErrBadCoinbaseValue, "coinbase must collect the actual native T fee")
	}
	if ordinaryFees > 0 {
		// Other transaction classes keep their existing settlement rules.
		for _, out := range transactions[0].MsgTx().TxOut {
			ordinaryFees -= out.Value
		}
		if ordinaryFees > 0 {
			return ruleError(ErrBadCoinbaseValue, "coinbase omits ordinary SatoshiNet fees")
		}
	}

	// Don't run scripts if this node is before the latest known good
	// checkpoint since the validity is verified via the checkpoints (all
	// transactions are included in the merkle root hash and any changes
	// will therefore be detected by the next checkpoint).  This is a huge
	// optimization because running the scripts is the most time consuming
	// portion of block handling.
	checkpoint := b.LatestCheckpoint()
	runScripts := true
	if checkpoint != nil && node.height <= checkpoint.Height {
		runScripts = false
	}

	// Blocks created after the BIP0016 activation time need to have the
	// pay-to-script-hash checks enabled.
	var scriptFlags txscript.ScriptFlags
	if enforceBIP0016 {
		scriptFlags |= txscript.ScriptBip16
	}

	// Enforce DER signatures for block versions 3+ once the historical
	// activation threshold has been reached.  This is part of BIP0066.
	blockHeader := &block.MsgBlock().Header
	if blockHeader.Version >= 3 && node.height >= b.chainParams.BIP0066Height {
		scriptFlags |= txscript.ScriptVerifyDERSignatures
	}

	// Enforce CHECKLOCKTIMEVERIFY for block versions 4+ once the historical
	// activation threshold has been reached.  This is part of BIP0065.
	if blockHeader.Version >= 4 && node.height >= b.chainParams.BIP0065Height {
		scriptFlags |= txscript.ScriptVerifyCheckLockTimeVerify
	}

	// Enforce CHECKSEQUENCEVERIFY during all block validation checks once
	// the soft-fork deployment is fully active.
	csvState, err := b.deploymentState(node.parent, chaincfg.DeploymentCSV)
	if err != nil {
		return err
	}
	if csvState == ThresholdActive {
		// If the CSV soft-fork is now active, then modify the
		// scriptFlags to ensure that the CSV op code is properly
		// validated during the script checks below.
		scriptFlags |= txscript.ScriptVerifyCheckSequenceVerify

		// We obtain the MTP of the *previous* block in order to
		// determine if transactions in the current block are final.
		medianTime := CalcPastMedianTime(node.parent)

		// Additionally, if the CSV soft-fork package is now active,
		// then we also enforce the relative sequence number based
		// lock-times within the inputs of all transactions in this
		// candidate block.
		for i, tx := range block.Transactions() {
			if xap.nativeMAt(i) != nil {
				continue // no local input has a relative sequence lock
			}
			// A transaction can only be included within a block
			// once the sequence locks of *all* its inputs are
			// active.
			sequenceLock, err := b.calcSequenceLock(node, tx, view,
				false)
			if err != nil {
				return err
			}
			if !SequenceLockActive(sequenceLock, node.height,
				medianTime) {
				str := fmt.Sprintf("block contains " +
					"transaction whose input sequence " +
					"locks are not met")
				return ruleError(ErrUnfinalizedTx, str)
			}
		}
	}

	// Enforce the segwit soft-fork package once the soft-fork has shifted
	// into the "active" version bits state.
	if enforceSegWit {
		scriptFlags |= txscript.ScriptVerifyWitness
		scriptFlags |= txscript.ScriptStrictMultiSig
	}

	// Before we execute the main scripts, we'll also check to see if
	// taproot is active or not.
	taprootState, err := b.deploymentState(
		node.parent, chaincfg.DeploymentTaproot,
	)
	if err != nil {
		return err
	}
	if taprootState == ThresholdActive {
		scriptFlags |= txscript.ScriptVerifyTaproot
	}

	// Now that the inexpensive checks are done and have passed, verify the
	// transactions are actually allowed to spend the coins by running the
	// expensive ECDSA signature check scripts.  Doing this last helps
	// prevent CPU exhaustion attacks.
	if runScripts {
		err := checkBlockScriptsWithNativeSpends(block, view, scriptFlags, b.sigCache,
			b.hashCache, b.chainParams, nativeApplied)
		if err != nil {
			return err
		}
	}

	if !xap.fresh() {
		return ErrDevXAPCombinedUnavailable
	}
	// Update the best hash for view to include this block since all of its
	// transactions have been connected.
	view.SetBestHash(&node.hash)
	if nativeEffects {
		if err := checkNativeXAPBlockEffects(block, view, nativeJournal, nativeShapes, xap); err != nil {
			return err
		}
		view.nativeBlock = checkedNativeXAPBlockEffects(block, nativeShapes, nativeJournal)
		if stxos != nil {
			*stxos = append(*stxos, nativeJournal...)
		}
	}

	return nil
}

// CheckConnectBlockTemplate fully validates that connecting the passed block to
// the main chain does not violate any consensus rules, aside from the proof of
// work requirement. The block must connect to the current tip of the main chain.
//
// This function is safe for concurrent access.
func (b *BlockChain) CheckConnectBlockTemplate(block *btcutil.Block) error {
	for {
		if err := b.waitForDirectTipReadiness(block); err != nil {
			return err
		}
		xap, err := b.prepareDevXAPBlock(block, BFNoPoWCheck, true)
		if err != nil {
			return err
		}
		actual := block
		if rawOnly := xap.nativeMRawRetry(); rawOnly != nil {
			actual = rawOnly
		}
		b.chainLock.Lock()
		if !b.directTipReadinessLocked(actual) {
			b.chainLock.Unlock()
			continue
		}
		err = b.checkConnectBlockTemplateLocked(actual, xap)
		if err == nil {
			b.rememberPreparedBlock(*block.Hash(), block.MsgBlock().Header.PrevBlock)
		} else {
			b.releaseContractPostState(block.Hash())
		}
		b.chainLock.Unlock()
		return err
	}
}

// checkConnectBlockTemplateLocked performs template validation after the
// external readiness wait and locked final check.
func (b *BlockChain) checkConnectBlockTemplateLocked(block *btcutil.Block, xap *devXAPCombinedBlock) error {
	_, err := b.checkConnectBlockTemplateViewLocked(block, xap)
	return err
}

func (b *BlockChain) checkConnectBlockTemplateViewLocked(block *btcutil.Block, xap *devXAPCombinedBlock) (*UtxoViewpoint, error) {

	// Skip the proof of work check as this is just a block template.
	flags := BFNoPoWCheck

	// This only checks whether the block can be connected to the tip of the
	// current chain.
	tip := b.bestChain.Tip()
	header := block.MsgBlock().Header
	if tip.hash != header.PrevBlock {
		str := fmt.Sprintf("previous block must be the current chain tip %v, "+
			"instead got %v", tip.hash, header.PrevBlock)
		return nil, ruleError(ErrPrevBlockNotBest, str)
	}

	err := b.checkBlockSanityForPrepared(block, flags, xap)
	if err != nil {
		return nil, err
	}

	block.SetHeight(tip.height + 1)
	err = b.checkBlockContextFor(block, tip, flags, true)
	if err != nil {
		return nil, err
	}

	// Leave the spent txouts entry nil in the state since the information
	// is not needed and thus extra work can be avoided.
	view := NewUtxoViewpoint()
	view.SetBestHash(&tip.hash)
	newNode := newBlockNode(&header, tip)
	block.SetHeight(newNode.height)
	if err := b.checkConnectBlockForPrepared(newNode, block, view, nil, false, xap); err != nil {
		return nil, err
	}
	return view, nil
}

func (b *BlockChain) validateContractBlock(block *btcutil.Block, view *UtxoViewpoint) error {
	return b.validateContractBlockFor(block, view, false)
}

func (b *BlockChain) validateContractBlockFor(block *btcutil.Block, view *UtxoViewpoint, branch bool) error {
	if b.contractBlockValidator != nil {
		if err := b.requireContractParentReadyFor(block, branch); err != nil {
			return err
		}
		return b.contractBlockValidator.ValidateContractBlock(block, view)
	}
	return nil
}

func (b *BlockChain) validateEVMBlock(block *btcutil.Block, view *UtxoViewpoint) error {
	return b.validateContractBlock(block, view)
}

// ChainParams returns the Blockchain's configured chaincfg.Params.
//
// NOTE: Part of the ChainCtx interface.
func (b *BlockChain) ChainParams() *chaincfg.Params {
	return b.chainParams
}

// BlocksPerRetarget returns the number of blocks before retargeting occurs.
//
// NOTE: Part of the ChainCtx interface.
func (b *BlockChain) BlocksPerRetarget() int32 {
	return b.blocksPerRetarget
}

// MinRetargetTimespan returns the minimum amount of time to use in the
// difficulty calculation.
//
// NOTE: Part of the ChainCtx interface.
func (b *BlockChain) MinRetargetTimespan() int64 {
	return b.minRetargetTimespan
}

// MaxRetargetTimespan returns the maximum amount of time to use in the
// difficulty calculation.
//
// NOTE: Part of the ChainCtx interface.
func (b *BlockChain) MaxRetargetTimespan() int64 {
	return b.maxRetargetTimespan
}

// VerifyCheckpoint checks that the height and hash match the stored
// checkpoints.
//
// NOTE: Part of the ChainCtx interface.
func (b *BlockChain) VerifyCheckpoint(height int32,
	hash *chainhash.Hash) bool {

	return b.verifyCheckpoint(height, hash)
}

// FindPreviousCheckpoint finds the checkpoint we've encountered during
// validation.
//
// NOTE: Part of the ChainCtx interface.
func (b *BlockChain) FindPreviousCheckpoint() (HeaderCtx, error) {
	checkpoint, err := b.findPreviousCheckpoint()
	if err != nil {
		return nil, err
	}

	if checkpoint == nil {
		// This check is necessary because if we just return the nil
		// blockNode as a HeaderCtx, a caller performing a nil-check
		// will fail. This is a quirk of go where a nil value stored in
		// an interface is different from the actual nil interface.
		return nil, nil
	}

	return checkpoint, err
}

// A compile-time assertion to ensure BlockChain implements the ChainCtx
// interface.
var _ ChainCtx = (*BlockChain)(nil)
