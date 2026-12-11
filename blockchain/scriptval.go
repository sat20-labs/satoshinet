// Copyright (c) 2013-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"fmt"
	"math"
	"runtime"
	"time"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	contractcommon "github.com/sat20-labs/satoshinet/contract"
	contractengine "github.com/sat20-labs/satoshinet/contract"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

// txValidateItem holds a transaction along with which input to validate.
type txValidateItem struct {
	txInIndex int
	txIn      *wire.TxIn
	tx        *btcutil.Tx
	sigHashes *txscript.TxSigHashes
}

// txValidator provides a type which asynchronously validates transaction
// inputs.  It provides several channels for communication and a processing
// function that is intended to be in run multiple goroutines.
type txValidator struct {
	validateChan   chan *txValidateItem
	quitChan       chan struct{}
	resultChan     chan error
	utxoView       *UtxoViewpoint
	flags          txscript.ScriptFlags
	sigCache       *txscript.SigCache
	hashCache      *txscript.HashCache
	contractPrefix string
}

// sendResult sends the result of a script pair validation on the internal
// result channel while respecting the quit channel.  This allows orderly
// shutdown when the validation process is aborted early due to a validation
// error in one of the other goroutines.
func (v *txValidator) sendResult(result error) {
	select {
	case v.resultChan <- result:
	case <-v.quitChan:
	}
}

// validateHandler consumes items to validate from the internal validate channel
// and returns the result of the validation on the internal result channel. It
// must be run as a goroutine.
func (v *txValidator) validateHandler() {
out:
	for {
		select {
		case txVI := <-v.validateChan:
			// Ensure the referenced input utxo is available.
			txIn := txVI.txIn
			utxo := v.utxoView.LookupEntry(txIn.PreviousOutPoint)
			if utxo == nil {
				str := fmt.Sprintf("unable to find unspent "+
					"output %v referenced from "+
					"transaction %s:%d",
					txIn.PreviousOutPoint, txVI.tx.Hash(),
					txVI.txInIndex)
				err := ruleError(ErrMissingTxOut, str)
				v.sendResult(err)
				break out
			}

			// Create a new script engine for the script pair.
			sigScript := txIn.SignatureScript
			witness := txIn.Witness
			pkScript := utxo.PkScript()
			if isContractPkScriptForPrefix(pkScript, v.contractPrefix) {
				inputScripts, err := contractInputScripts(txVI.tx.MsgTx(), v.utxoView)
				if err == nil {
					_, err = contractengine.ValidateResultContractSpend(
						txVI.tx.MsgTx(), inputScripts, v.contractPrefix)
				}
				if err != nil {
					str := fmt.Sprintf("input %s:%d references invalid "+
						"contract spend %v: %v",
						txVI.tx.Hash(), txVI.txInIndex,
						txIn.PreviousOutPoint, err)
					err := ruleError(ErrScriptValidation, str)
					v.sendResult(err)
					break out
				}
				v.sendResult(nil)
				continue
			}
			inputAmount := utxo.Amount()
			txAssets := utxo.TxAssets()
			vm, err := txscript.NewEngine(
				pkScript, txVI.tx.MsgTx(), txVI.txInIndex,
				v.flags, v.sigCache, txVI.sigHashes,
				inputAmount, txAssets, v.utxoView,
			)
			if err != nil {
				str := fmt.Sprintf("failed to parse input "+
					"%s:%d which references output %v - "+
					"%v (input witness %x, input script "+
					"bytes %x, prev output script bytes %x)",
					txVI.tx.Hash(), txVI.txInIndex,
					txIn.PreviousOutPoint, err, witness,
					sigScript, pkScript)
				err := ruleError(ErrScriptMalformed, str)
				v.sendResult(err)
				break out
			}

			// Execute the script pair.
			if err := vm.Execute(); err != nil {
				str := fmt.Sprintf("failed to validate input "+
					"%s:%d which references output %v - "+
					"%v (input witness %x, input script "+
					"bytes %x, prev output script bytes %x)",
					txVI.tx.Hash(), txVI.txInIndex,
					txIn.PreviousOutPoint, err, witness,
					sigScript, pkScript)
				err := ruleError(ErrScriptValidation, str)
				v.sendResult(err)
				break out
			}

			// Validation succeeded.
			v.sendResult(nil)

		case <-v.quitChan:
			break out
		}
	}
}

func contractInputScripts(tx *wire.MsgTx, utxoView *UtxoViewpoint) (map[wire.OutPoint][]byte, error) {
	inputScripts := make(map[wire.OutPoint][]byte, len(tx.TxIn))
	for i, txIn := range tx.TxIn {
		if txIn == nil {
			return nil, fmt.Errorf("nil input %d", i)
		}
		entry := utxoView.LookupEntry(txIn.PreviousOutPoint)
		if entry == nil {
			return nil, fmt.Errorf("missing input script for %v",
				txIn.PreviousOutPoint)
		}
		inputScripts[txIn.PreviousOutPoint] = entry.PkScript()
	}
	return inputScripts, nil
}

// Validate validates the scripts for all of the passed transaction inputs using
// multiple goroutines.
func (v *txValidator) Validate(items []*txValidateItem) error {
	if len(items) == 0 {
		return nil
	}

	// A contract input validates the entire Result against the current view.
	// Keep one such job per transaction for this invocation; ordinary inputs
	// and missing entries still require their individual validation jobs.
	contractTxs := make(map[*btcutil.Tx]struct{})
	filtered := items[:0]
	for _, item := range items {
		entry := v.utxoView.LookupEntry(item.txIn.PreviousOutPoint)
		if entry != nil && isContractPkScriptForPrefix(entry.PkScript(), v.contractPrefix) {
			if _, exists := contractTxs[item.tx]; exists {
				continue
			}
			contractTxs[item.tx] = struct{}{}
		}
		filtered = append(filtered, item)
	}
	items = filtered

	// Limit the number of goroutines to do script validation based on the
	// number of processor cores.  This helps ensure the system stays
	// reasonably responsive under heavy load.
	maxGoRoutines := runtime.NumCPU() * 3
	if maxGoRoutines <= 0 {
		maxGoRoutines = 1
	}
	if maxGoRoutines > len(items) {
		maxGoRoutines = len(items)
	}

	// Start up validation handlers that are used to asynchronously
	// validate each transaction input.
	for i := 0; i < maxGoRoutines; i++ {
		go v.validateHandler()
	}

	// Validate each of the inputs.  The quit channel is closed when any
	// errors occur so all processing goroutines exit regardless of which
	// input had the validation error.
	numInputs := len(items)
	currentItem := 0
	processedItems := 0
	for processedItems < numInputs {
		// Only send items while there are still items that need to
		// be processed.  The select statement will never select a nil
		// channel.
		var validateChan chan *txValidateItem
		var item *txValidateItem
		if currentItem < numInputs {
			validateChan = v.validateChan
			item = items[currentItem]
		}

		select {
		case validateChan <- item:
			currentItem++

		case err := <-v.resultChan:
			processedItems++
			if err != nil {
				close(v.quitChan)
				return err
			}
		}
	}

	close(v.quitChan)
	return nil
}

// newTxValidator returns a new instance of txValidator to be used for
// validating transaction scripts asynchronously.
func newTxValidator(utxoView *UtxoViewpoint, flags txscript.ScriptFlags,
	sigCache *txscript.SigCache, hashCache *txscript.HashCache,
	contractPrefix string) *txValidator {

	return &txValidator{
		validateChan:   make(chan *txValidateItem),
		quitChan:       make(chan struct{}),
		resultChan:     make(chan error),
		utxoView:       utxoView,
		sigCache:       sigCache,
		hashCache:      hashCache,
		flags:          flags,
		contractPrefix: contractPrefix,
	}
}

func isContractPkScriptForPrefix(pkScript []byte, prefix string) bool {
	if prefix == "" {
		return false
	}
	_, ok, _ := contractcommon.ParseContractPkScript(pkScript, prefix)
	return ok
}

func contractSpendPrefix(params *chaincfg.Params, height int32) string {
	if !params.ContractsActive(height) {
		return ""
	}
	return contractValidationPrefixForParams(params)
}

// ValidateTransactionScripts validates the scripts for the passed transaction
// using multiple goroutines.
func ValidateTransactionScripts(tx *btcutil.Tx, utxoView *UtxoViewpoint,
	flags txscript.ScriptFlags, sigCache *txscript.SigCache,
	hashCache *txscript.HashCache) error {

	return validateTxScripts(tx, utxoView, flags, sigCache, hashCache, contractcommon.TestnetContractPrefix)
}

// ValidateTxScriptsAtHeight uses the contract spend rules for the candidate block.
func ValidateTxScriptsAtHeight(tx *btcutil.Tx, utxoView *UtxoViewpoint,
	flags txscript.ScriptFlags, sigCache *txscript.SigCache, hashCache *txscript.HashCache,
	params *chaincfg.Params, height int32) error {

	if tx.MsgTx().IsNativeXAP() {
		if utxoView == nil { return ruleError(ErrBadTxOutValue, wire.ErrNativeXAPWireDisabled.Error()) }
		return utxoView.checkNativeXAPCheckedSpend(tx,height,utxoView.nativeSpends[*tx.Hash()])
	}
	return validateTxScripts(tx, utxoView, flags, sigCache, hashCache, contractSpendPrefix(params, height))
}

func validateTxScripts(tx *btcutil.Tx, utxoView *UtxoViewpoint, flags txscript.ScriptFlags,
	sigCache *txscript.SigCache, hashCache *txscript.HashCache, prefix string) error {
	if err := checkLegacyScriptInputTypes(tx.MsgTx(), utxoView); err != nil {
		return err
	}

	// First determine if segwit is active according to the scriptFlags. If
	// it isn't then we don't need to interact with the HashCache.
	segwitActive := flags&txscript.ScriptVerifyWitness == txscript.ScriptVerifyWitness

	// If the hashcache doesn't yet has the sighash midstate for this
	// transaction, then we'll compute them now so we can re-use them
	// amongst all worker validation goroutines.
	if segwitActive && tx.MsgTx().HasWitness() &&
		!hashCache.ContainsHashes(tx.Hash()) {
		hashCache.AddSigHashes(tx.MsgTx(), utxoView)
	}

	var cachedHashes *txscript.TxSigHashes
	if segwitActive && tx.MsgTx().HasWitness() {
		// The same pointer to the transaction's sighash midstate will
		// be re-used amongst all validation goroutines. By
		// pre-computing the sighash here instead of during validation,
		// we ensure the sighashes
		// are only computed once.
		cachedHashes, _ = hashCache.GetSigHashes(tx.Hash())
	}

	// Collect all of the transaction inputs and required information for
	// validation.
	txIns := tx.MsgTx().TxIn
	txValItems := make([]*txValidateItem, 0, len(txIns))
	for txInIdx, txIn := range txIns {
		// Skip coinbases.
		if txIn.PreviousOutPoint.Index == math.MaxUint32 {
			continue
		}

		txVI := &txValidateItem{
			txInIndex: txInIdx,
			txIn:      txIn,
			tx:        tx,
			sigHashes: cachedHashes,
		}
		txValItems = append(txValItems, txVI)
	}

	// Validate all of the inputs.
	validator := newTxValidator(utxoView, flags, sigCache, hashCache, prefix)
	return validator.Validate(txValItems)
}

// Never build ordinary sighash snapshots from a typed previous output.
func checkLegacyScriptInputTypes(tx *wire.MsgTx, view *UtxoViewpoint) error {
	for _, in := range tx.TxIn {
		if in != nil {
			if err := rejectLegacyNativeMInput(view.LookupEntry(in.PreviousOutPoint)); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkBlockScripts executes and validates the scripts for all transactions in
// the passed block using multiple goroutines.
func checkBlockScripts(block *btcutil.Block, utxoView *UtxoViewpoint,
	scriptFlags txscript.ScriptFlags, sigCache *txscript.SigCache,
	hashCache *txscript.HashCache, params *chaincfg.Params) error {
	return checkBlockScriptsWithNativeSpends(block, utxoView, scriptFlags, sigCache, hashCache, params, nil)
}

// Native spends already authenticated and connected by the transaction loop
// must not be interpreted as legacy witness programs. The set is local to
// that loop, not inferred from transaction type or supplied by a peer.
func checkBlockScriptsWithNativeSpends(block *btcutil.Block, utxoView *UtxoViewpoint,
	scriptFlags txscript.ScriptFlags, sigCache *txscript.SigCache,
	hashCache *txscript.HashCache, params *chaincfg.Params, nativeApplied map[*btcutil.Tx]bool) error {

	// First determine if segwit is active according to the scriptFlags. If
	// it isn't then we don't need to interact with the HashCache.
	segwitActive := scriptFlags&txscript.ScriptVerifyWitness == txscript.ScriptVerifyWitness

	// Collect all of the transaction inputs and required information for
	// validation for all transactions in the block into a single slice.
	numInputs := 0
	for _, tx := range block.Transactions() {
		numInputs += len(tx.MsgTx().TxIn)
	}
	txValItems := make([]*txValidateItem, 0, numInputs)
	for _, tx := range block.Transactions() {
		if nativeApplied[tx] {
			if !tx.MsgTx().IsNativeXAP() {
				return AssertError("non-native transaction in authenticated native spend set")
			}
			continue
		}
		// CheckTransactionInputs validates the Anchor. Its synthetic input
		// has no previous output for ordinary witness sighash calculation.
		if IsAnchorTx(tx.MsgTx()) {
			continue
		}
		if err := checkLegacyScriptInputTypes(tx.MsgTx(), utxoView); err != nil {
			return err
		}
		hash := tx.Hash()

		// If the HashCache is present, and it doesn't yet contain the
		// partial sighashes for this transaction, then we add the
		// sighashes for the transaction. This allows us to take
		// advantage of the potential speed savings due to the new
		// digest algorithm (BIP0143).
		if segwitActive && tx.HasWitness() && hashCache != nil &&
			!hashCache.ContainsHashes(hash) {

			hashCache.AddSigHashes(tx.MsgTx(), utxoView)
		}

		var cachedHashes *txscript.TxSigHashes
		if segwitActive && tx.HasWitness() {
			if hashCache != nil {
				cachedHashes, _ = hashCache.GetSigHashes(hash)
			} else {
				cachedHashes = txscript.NewTxSigHashes(
					tx.MsgTx(), utxoView,
				)
			}
		}

		for txInIdx, txIn := range tx.MsgTx().TxIn {
			// Skip coinbases.
			if txIn.PreviousOutPoint.Index == wire.MaxPrevOutIndex {
				// coinbase index
				continue
			}
			if txIn.PreviousOutPoint.Index == wire.AnchorTxOutIndex {
				// anchor index
				continue
			}

			txVI := &txValidateItem{
				txInIndex: txInIdx,
				txIn:      txIn,
				tx:        tx,
				sigHashes: cachedHashes,
			}
			txValItems = append(txValItems, txVI)
		}
	}

	// Validate all of the inputs.
	validator := newTxValidator(utxoView, scriptFlags, sigCache, hashCache,
		contractSpendPrefix(params, block.Height()))
	start := time.Now()
	if err := validator.Validate(txValItems); err != nil {
		return err
	}
	elapsed := time.Since(start)

	log.Tracef("block %v took %v to verify", block.Hash(), elapsed)

	// If the HashCache is present, once we have validated the block, we no
	// longer need the cached hashes for these transactions, so we purge
	// them from the cache.
	if segwitActive && hashCache != nil {
		for _, tx := range block.Transactions() {
			if tx.MsgTx().HasWitness() {
				hashCache.PurgeSigHashes(tx.Hash())
			}
		}
	}

	return nil
}
