// Copyright (c) 2015-2017 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"math/big"
	"sync"
	"time"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/wire"
)

const (
	// blockHdrSize is the size of a block header.  This is simply the
	// constant from wire and is only provided here for convenience since
	// wire.MaxBlockHeaderPayload is quite long.
	blockHdrSize = wire.MaxBlockHeaderPayload

	// latestUtxoSetBucketVersion is the current version of the utxo set
	// bucket that is used to track all unspent outputs.
	latestUtxoSetBucketVersion = 2

	// latestSpendJournalBucketVersion is the current version of the spend
	// journal bucket that is used to track all spent transactions for use
	// in reorgs.
	latestSpendJournalBucketVersion = 1
)

var (
	// blockIndexBucketName is the name of the db bucket used to house to the
	// block headers and contextual information.
	blockIndexBucketName = []byte("blockheaderidx")

	// hashIndexBucketName is the name of the db bucket used to house to the
	// block hash -> block height index.
	hashIndexBucketName = []byte("hashidx")

	// heightIndexBucketName is the name of the db bucket used to house to
	// the block height -> block hash index.
	heightIndexBucketName = []byte("heightidx")

	// chainStateKeyName is the name of the db key used to store the best
	// chain state.
	chainStateKeyName = []byte("chainstate")

	// utxoStateConsistencyKeyName is the name of the db key used to store the
	// consistency status of the utxo state.
	utxoStateConsistencyKeyName = []byte("utxostateconsistency")

	// spendJournalVersionKeyName is the name of the db key used to store
	// the version of the spend journal currently in the database.
	spendJournalVersionKeyName = []byte("spendjournalversion")

	// spendJournalBucketName is the name of the db bucket used to house
	// transactions outputs that are spent in each block.
	spendJournalBucketName = []byte("spendjournal")

	// utxoSetVersionKeyName is the name of the db key used to store the
	// version of the utxo set currently in the database.
	utxoSetVersionKeyName = []byte("utxosetversion")

	// utxoSetBucketName is the name of the db bucket used to house the
	// unspent transaction output set.
	utxoSetBucketName = []byte("utxosetv2")

	// anchorTxInfoBucketName is the name of the db bucket used to house the
	// anchor tx info set.
	anchorTxInfoBucketName = []byte("anchortxinfo")

	// byteOrder is the preferred byte order used for serializing numeric
	// fields for storage in the database.
	byteOrder = binary.LittleEndian
)

// errNotInMainChain signifies that a block hash or height that is not in the
// main chain was requested.
type errNotInMainChain string

// Error implements the error interface.
func (e errNotInMainChain) Error() string {
	return string(e)
}

// isNotInMainChainErr returns whether or not the passed error is an
// errNotInMainChain error.
func isNotInMainChainErr(err error) bool {
	_, ok := err.(errNotInMainChain)
	return ok
}

// errDeserialize signifies that a problem was encountered when deserializing
// data.
type errDeserialize string

// Error implements the error interface.
func (e errDeserialize) Error() string {
	return string(e)
}

// isDeserializeErr returns whether or not the passed error is an errDeserialize
// error.
func isDeserializeErr(err error) bool {
	_, ok := err.(errDeserialize)
	return ok
}

// isDbBucketNotFoundErr returns whether or not the passed error is a
// database.Error with an error code of database.ErrBucketNotFound.
func isDbBucketNotFoundErr(err error) bool {
	dbErr, ok := err.(database.Error)
	return ok && dbErr.ErrorCode == database.ErrBucketNotFound
}

// dbFetchVersion fetches an individual version with the given key from the
// metadata bucket.  It is primarily used to track versions on entities such as
// buckets.  It returns zero if the provided key does not exist.
func dbFetchVersion(dbTx database.Tx, key []byte) uint32 {
	serialized := dbTx.Metadata().Get(key)
	if serialized == nil {
		return 0
	}

	return byteOrder.Uint32(serialized)
}

// dbPutVersion uses an existing database transaction to update the provided
// key in the metadata bucket to the given version.  It is primarily used to
// track versions on entities such as buckets.
func dbPutVersion(dbTx database.Tx, key []byte, version uint32) error {
	var serialized [4]byte
	byteOrder.PutUint32(serialized[:], version)
	return dbTx.Metadata().Put(key, serialized[:])
}

// dbFetchOrCreateVersion uses an existing database transaction to attempt to
// fetch the provided key from the metadata bucket as a version and in the case
// it doesn't exist, it adds the entry with the provided default version and
// returns that.  This is useful during upgrades to automatically handle loading
// and adding version keys as necessary.
func dbFetchOrCreateVersion(dbTx database.Tx, key []byte, defaultVersion uint32) (uint32, error) {
	version := dbFetchVersion(dbTx, key)
	if version == 0 {
		version = defaultVersion
		err := dbPutVersion(dbTx, key, version)
		if err != nil {
			return 0, err
		}
	}

	return version, nil
}

// -----------------------------------------------------------------------------
// The transaction spend journal consists of an entry for each block connected
// to the main chain which contains the transaction outputs the block spends
// serialized such that the order is the reverse of the order they were spent.
//
// This is required because reorganizing the chain necessarily entails
// disconnecting blocks to get back to the point of the fork which implies
// unspending all of the transaction outputs that each block previously spent.
// Since the utxo set, by definition, only contains unspent transaction outputs,
// the spent transaction outputs must be resurrected from somewhere.  There is
// more than one way this could be done, however this is the most straight
// forward method that does not require having a transaction index and unpruned
// blockchain.
//
// NOTE: This format is NOT self describing.  The additional details such as
// the number of entries (transaction inputs) are expected to come from the
// block itself and the utxo set (for legacy entries).  The rationale in doing
// this is to save space.  This is also the reason the spent outputs are
// serialized in the reverse order they are spent because later transactions are
// allowed to spend outputs from earlier ones in the same block.
//
// The reserved field below used to keep track of the version of the containing
// transaction when the height in the header code was non-zero, however the
// height is always non-zero now, but keeping the extra reserved field allows
// backwards compatibility.
//
// The serialized format is:
//
//   [<header code><reserved><compressed txout>],...
//
//   Field                Type     Size
//   header code          VLQ      variable
//   reserved             byte     1
//   compressed txout
//     compressed amount  VLQ      variable
//     compressed script  []byte   variable
//
// The serialized header code format is:
//   bit 0 - containing transaction is a coinbase
//   bits 1-x - height of the block that contains the spent txout
//
// Example 1:
// From block 170 in main blockchain.
//
//    1300320511db93e1dcdb8a016b49840f8c53bc1eb68a382e97b1482ecad7b148a6909a5c
//    <><><------------------------------------------------------------------>
//     | |                                  |
//     | reserved                  compressed txout
//    header code
//
//  - header code: 0x13 (coinbase, height 9)
//  - reserved: 0x00
//  - compressed txout 0:
//    - 0x32: VLQ-encoded compressed amount for 5000000000 (50 BTC)
//    - 0x05: special script type pay-to-pubkey
//    - 0x11...5c: x-coordinate of the pubkey
//
// Example 2:
// Adapted from block 100025 in main blockchain.
//
//    8b99700091f20f006edbc6c4d31bae9f1ccc38538a114bf42de65e868b99700086c64700b2fb57eadf61e106a100a7445a8c3f67898841ec
//    <----><><----------------------------------------------><----><><---------------------------------------------->
//     |    |                         |                        |    |                         |
//     |    reserved         compressed txout                  |    reserved         compressed txout
//    header code                                          header code
//
//  - Last spent output:
//    - header code: 0x8b9970 (not coinbase, height 100024)
//    - reserved: 0x00
//    - compressed txout:
//      - 0x91f20f: VLQ-encoded compressed amount for 34405000000 (344.05 BTC)
//      - 0x00: special script type pay-to-pubkey-hash
//      - 0x6e...86: pubkey hash
//  - Second to last spent output:
//    - header code: 0x8b9970 (not coinbase, height 100024)
//    - reserved: 0x00
//    - compressed txout:
//      - 0x86c647: VLQ-encoded compressed amount for 13761000000 (137.61 BTC)
//      - 0x00: special script type pay-to-pubkey-hash
//      - 0xb2...ec: pubkey hash
// -----------------------------------------------------------------------------

// SpentTxOut contains a spent transaction output and potentially additional
// contextual information such as whether or not it was contained in a coinbase
// transaction, the version of the transaction it was contained in, and which
// block height the containing transaction was included in.  As described in
// the comments above, the additional contextual information will only be valid
// when this spent txout is spending the last unspent output of the containing
// transaction.
type SpentTxOut struct {
	// Amount is the amount of the output.
	Amount int64

	// Assets is the Tx Assets of the output.
	Assets wire.TxAssets
	// SAssets is the native typed alternative, never an ordinary zero-sat
	// output. The reverse journal preserves its complete output payload.
	SAssets *wire.SOutput

	// PkScript is the public key script for the output.
	PkScript []byte

	// Height is the height of the block containing the creating tx.
	Height int32

	// Denotes if the creating tx is a coinbase.
	IsCoinBase bool

	// NativeT is decoded only by an exact committed native T D3 journal.
	NativeT bool
}

// transactionConsumesSpendJournal reports whether a transaction consumes
// ordinary UTXOs whose complete state must be recorded for disconnect/reorg.
// Coinbase and SatoshiNet anchor transactions create outputs without spending
// entries from the local UTXO set, so every journal path must exclude them.
func transactionConsumesSpendJournal(tx *wire.MsgTx, isCoinbase bool) bool {
	return tx != nil && !isCoinbase && !IsAnchorTx(tx)
}

// FetchSpendJournal attempts to retrieve the spend journal, or the set of
// outputs spent for the target block. This provides a view of all the outputs
// that will be consumed once the target block is connected to the end of the
// main chain.
//
// This function is safe for concurrent access.
func (b *BlockChain) FetchSpendJournal(targetBlock *btcutil.Block) ([]SpentTxOut, error) {
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()

	var spendEntries []SpentTxOut
	err := b.db.View(func(dbTx database.Tx) error {
		var err error

		spendEntries, err = dbFetchSpendJournalEntryScoped(dbTx, targetBlock, b.devBTCNativeM)
		return err
	})
	if err != nil {
		return nil, err
	}

	return spendEntries, nil
}

// spentTxOutHeaderCode returns the calculated header code to be used when
// serializing the provided stxo entry.
func spentTxOutHeaderCode(stxo *SpentTxOut) uint64 {
	// As described in the serialization format comments, the header code
	// encodes the height shifted over one bit and the coinbase flag in the
	// lowest bit.
	headerCode := uint64(stxo.Height) << 1
	if stxo.IsCoinBase {
		headerCode |= 0x01
	}

	return headerCode
}

// spentTxOutSerializeSize returns the number of bytes it would take to
// serialize the passed stxo according to the format described above.
func spentTxOutSerializeSize(stxo *SpentTxOut) int {
	size := serializeSizeVLQ(spentTxOutHeaderCode(stxo))
	if stxo.Height > 0 {
		// The legacy v1 spend journal format conditionally tracked the
		// containing transaction version when the height was non-zero,
		// so this is required for backwards compat.
		size += serializeSizeVLQ(0)
	}
	return size + compressedTxOutSize(uint64(stxo.Amount), stxo.Assets, stxo.PkScript)
}

// putSpentTxOut serializes the passed stxo according to the format described
// above directly into the passed target byte slice.  The target byte slice must
// be at least large enough to handle the number of bytes returned by the
// SpentTxOutSerializeSize function or it will panic.
func putSpentTxOut(target []byte, stxo *SpentTxOut) int {
	headerCode := spentTxOutHeaderCode(stxo)
	offset := putVLQ(target, headerCode)
	if stxo.Height > 0 {
		// The legacy v1 spend journal format conditionally tracked the
		// containing transaction version when the height was non-zero,
		// so this is required for backwards compat.
		offset += putVLQ(target[offset:], 0)
	}
	return offset + putCompressedTxOut(target[offset:], uint64(stxo.Amount), stxo.Assets,
		stxo.PkScript)
}

// decodeSpentTxOut decodes the passed serialized stxo entry, possibly followed
// by other data, into the passed stxo struct.  It returns the number of bytes
// read.
func decodeSpentTxOut(serialized []byte, stxo *SpentTxOut) (int, error) {
	return decodeSpentTxOutWithNativeM(serialized, stxo, decodeStoredNativeM)
}

func decodeSpentTxOutWithNativeM(serialized []byte, stxo *SpentTxOut,
	decodeM func([]byte) (*wire.TxOut, int32, int, error)) (int, error) {
	return decodeSpentTxOutWithNativeOutputs(serialized, stxo, decodeM, false)
}

func decodeSpentTxOutWithNativeOutputs(serialized []byte, stxo *SpentTxOut,
	decodeM func([]byte) (*wire.TxOut, int32, int, error), allowT bool) (int, error) {

	// Ensure there are bytes to decode.
	if len(serialized) == 0 {
		return 0, errDeserialize("no serialized bytes")
	}

	// Deserialize the header code.
	code, offset, err := decodeStoredOutputHeader(serialized)
	if err != nil {
		return offset, err
	}
	if code == storedNativeMCode {
		if isStoredNativeTRecord(serialized) {
			if !allowT {
				return offset, errDeserialize("native T spend requires its scoped journal")
			}
			out, height, n, err := decodeStoredNativeTOutputPrefix(serialized)
			if err != nil {
				return offset, err
			}
			*stxo = SpentTxOut{NativeT: true, Amount: out.Value, Assets: out.Assets, PkScript: out.PkScript, Height: height}
			return n, nil
		}
		out, height, n, err := decodeM(serialized)
		if err != nil {
			return offset, err
		}
		if out == nil || out.SAssets == nil || out.Value != 0 || len(out.Assets) != 0 || height <= 0 ||
			n <= 0 || n > len(serialized) {
			return offset, errDeserialize("invalid scoped private spend journal row")
		}
		*stxo = SpentTxOut{SAssets: out.SAssets, PkScript: out.PkScript, Height: height}
		return n, nil
	}
	if offset >= len(serialized) {
		return offset, errDeserialize("unexpected end of data after " +
			"header code")
	}

	// Decode the header code.
	//
	// Bit 0 indicates containing transaction is a coinbase.
	// Bits 1-x encode height of containing transaction.
	isCoinBase := code&0x01 != 0
	height := int32(code >> 1)
	if height > 0 {
		// The legacy v1 spend journal format conditionally tracked the
		// containing transaction version when the height was non-zero,
		// so this is required for backwards compat.
		_, bytesRead, err := deserializeVLQChecked(serialized[offset:])
		offset += bytesRead
		if err != nil {
			return offset, err
		}
		if offset >= len(serialized) {
			return offset, errDeserialize("unexpected end of data " +
				"after reserved")
		}
	}

	// Decode the compressed txout.
	amount, assets, pkScript, bytesRead, err := decodeCompressedTxOut(
		serialized[offset:])
	offset += bytesRead
	if err != nil {
		return offset, errDeserialize(fmt.Sprintf("unable to decode "+
			"txout: %v", err))
	}
	*stxo = SpentTxOut{Amount: int64(amount), Assets: assets, PkScript: pkScript,
		Height: height, IsCoinBase: isCoinBase}
	return offset, nil
}

// deserializeSpendJournalEntry decodes the passed serialized byte slice into a
// slice of spent txouts according to the format described in detail above.
//
// Since the serialization format is not self describing, as noted in the
// format comments, this function also requires the transactions that spend the
// txouts.
func deserializeSpendJournalEntry(serialized []byte, txns []*wire.MsgTx) ([]SpentTxOut, error) {
	return deserializeSpendJournalEntryForDB(serialized, txns, true)
}

func deserializeSpendJournalEntryForDB(serialized []byte, txns []*wire.MsgTx, modern bool) ([]SpentTxOut, error) {
	return deserializeSpendJournalEntryWithNativeM(serialized, txns, modern, decodeStoredNativeM)
}

func deserializeSpendJournalEntryWithNativeM(serialized []byte, txns []*wire.MsgTx, modern bool,
	decodeM func([]byte) (*wire.TxOut, int32, int, error)) ([]SpentTxOut, error) {
	return deserializeSpendJournalEntryWithNativeOutputs(serialized, txns, modern, decodeM, false)
}

func deserializeSpendJournalEntryWithNativeOutputs(serialized []byte, txns []*wire.MsgTx, modern bool,
	decodeM func([]byte) (*wire.TxOut, int32, int, error), allowT bool) ([]SpentTxOut, error) {

	// Calculate the total number of stxos using the same transaction
	// classification as connect and disconnect.
	var numStxos int
	for _, tx := range txns {
		if !transactionConsumesSpendJournal(tx, false) {
			continue
		}
		numStxos += len(tx.TxIn)
	}

	// When a block has no spent txouts there is nothing to serialize.
	if len(serialized) == 0 {
		// Ensure the block actually has no stxos.  This should never
		// happen unless there is database corruption or an empty entry
		// erroneously made its way into the database.
		if numStxos != 0 {
			return nil, AssertError(fmt.Sprintf("mismatched spend "+
				"journal serialization - no serialization for "+
				"expected %d stxos", numStxos))
		}

		return nil, nil
	}

	// Loop backwards through all transactions so everything is read in
	// reverse order to match the serialization order.
	stxoIdx := numStxos - 1
	offset := 0
	stxos := make([]SpentTxOut, numStxos)
	for txIdx := len(txns) - 1; txIdx > -1; txIdx-- {
		tx := txns[txIdx]
		if !transactionConsumesSpendJournal(tx, false) {
			continue
		}

		// Loop backwards through all of the transaction inputs and read
		// the associated stxo.
		for txInIdx := len(tx.TxIn) - 1; txInIdx > -1; txInIdx-- {
			txIn := tx.TxIn[txInIdx]
			stxo := &stxos[stxoIdx]
			stxoIdx--

			n, err := decodeSpentTxOutWithNativeOutputs(serialized[offset:], stxo, decodeM, allowT && modern)
			offset += n
			if err != nil {
				return nil, errDeserialize(fmt.Sprintf("unable "+
					"to decode stxo for %v: %v",
					txIn.PreviousOutPoint, err))
			}
			if !modern && (stxo.SAssets != nil || stxo.NativeT) {
				return nil, errDeserialize("native spend requires the complete-assets journal marker")
			}
			if (stxo.SAssets != nil || stxo.NativeT) && !validNativeOutputKey(txIn.PreviousOutPoint) {
				return nil, errDeserialize("invalid native spend journal outpoint")
			}
			// The journal describes the actual predecessor, not the
			// output tier or witness alternative of its consuming tx.
			// Scope-specific codecs above authenticate the storage grammar;
			// route-specific rollback checks still validate the exact rows.
			// Never attach native custody to a legacy transaction.
			if (stxo.SAssets != nil || stxo.NativeT) && !tx.IsNativeXAP() {
				return nil, errDeserialize("native undo attached to non-native spend")
			}
		}
	}
	if modern && offset != len(serialized) {
		return nil, errDeserialize("trailing bytes after complete spend journal")
	}
	if !modern && offset < len(serialized) && bytes.HasPrefix(serialized[offset:], []byte(storedNativeMHeader)) {
		return nil, errDeserialize("unexpected native M entry in legacy spend journal")
	}

	return stxos, nil
}

// serializeSpendJournalEntry serializes all of the passed spent txouts into a
// single byte slice according to the format described in detail above.
func serializeSpendJournalEntry(stxos []SpentTxOut) []byte {
	raw, err := serializeSpendJournalEntryChecked(stxos)
	if err != nil {
		// The byte-only helper is for legacy fixtures. The database caller
		// returns the checked error and never writes a partial journal.
		panic(err)
	}
	return raw
}

func serializeSpendJournalEntryChecked(stxos []SpentTxOut) ([]byte, error) {
	return serializeSpendJournalEntryWithNativeM(stxos, serializeStoredNativeM)
}

func serializeSpendJournalEntryWithNativeM(stxos []SpentTxOut,
	encodeM func(*wire.TxOut, int32, bool) ([]byte, error)) ([]byte, error) {
	return serializeSpendJournalEntryWithNativeOutputs(stxos, encodeM, false)
}

func serializeSpendJournalEntryWithNativeOutputs(stxos []SpentTxOut,
	encodeM func(*wire.TxOut, int32, bool) ([]byte, error), allowT bool) ([]byte, error) {

	if len(stxos) == 0 {
		return nil, nil
	}

	// Calculate the size needed to serialize the entire journal entry.
	var size int
	var native map[int][]byte
	for i := range stxos {
		stxo := &stxos[i]
		var n int
		if stxo.NativeT || stxo.SAssets != nil {
			encode := encodeM
			if stxo.NativeT {
				if !allowT || stxo.SAssets != nil {
					return nil, AssertError("native T requires an exact scoped spend journal")
				}
				encode = serializeStoredNativeTOutput
			}
			raw, err := encode(&wire.TxOut{Value: stxo.Amount, Assets: stxo.Assets,
				PkScript: stxo.PkScript, SAssets: stxo.SAssets}, stxo.Height, stxo.IsCoinBase)
			if err != nil {
				return nil, fmt.Errorf("serialize native spent output %d: %w", i, err)
			}
			if native == nil {
				native = make(map[int][]byte)
			}
			native[i], n = raw, len(raw)
		} else {
			n = spentTxOutSerializeSize(stxo)
		}
		if n < 0 || n > math.MaxInt-size {
			return nil, AssertError("spend journal size overflow")
		}
		size += n
	}
	serialized := make([]byte, size)

	// Serialize each individual stxo directly into the slice in reverse
	// order one after the other.
	var offset int
	for i := len(stxos) - 1; i > -1; i-- {
		if raw := native[i]; raw != nil {
			offset += copy(serialized[offset:], raw)
		} else {
			offset += putSpentTxOut(serialized[offset:], &stxos[i])
		}
	}

	return serialized, nil
}

// dbFetchSpendJournalEntry fetches the spend journal entry for the passed block
// and deserializes it into a slice of spent txout entries.
//
// NOTE: Legacy entries will not have the coinbase flag or height set unless it
// was the final output spend in the containing transaction.  It is up to the
// caller to handle this properly by looking the information up in the utxo set.
func dbFetchSpendJournalEntry(dbTx database.Tx, block *btcutil.Block) ([]SpentTxOut, error) {
	return dbFetchSpendJournalEntryScoped(dbTx, block, nil)
}

func dbFetchSpendJournalEntryScoped(dbTx database.Tx, block *btcutil.Block, m *devBTCNativeMContext) ([]SpentTxOut, error) {
	// Exclude the coinbase transaction since it can't spend anything.
	spendBucket := dbTx.Metadata().Bucket(spendJournalBucketName)
	typedETHLocal := false
	if devETHNativeTLocalBlockSlot(block) {
		_, ethPair := dbDevETHNativeTLocalScope(dbTx)
		typedETHLocal = ethPair || dbTx.Metadata().Bucket(devETHNativeTLocalBucket) != nil
	}
	typedD3 := !typedETHLocal && m.hasDevTD3Block(block) && (m != nil || dbHasDevTD3Record(dbTx))
	if typedETHLocal && spendBucket == nil {
		return nil, devBTCNativeMCorruption("missing native ETH T local spend journal bucket")
	}
	if typedD3 && spendBucket == nil {
		return nil, devBTCNativeMCorruption("missing native T D3 journal bucket")
	}
	serialized := spendBucket.Get(block.Hash()[:])
	blockTxns := block.MsgBlock().Transactions[1:]
	marker := spendBucket.Get(spendJournalAssetsKey(block.Hash()))
	modern := bytes.Equal(marker, []byte{1})
	if marker != nil && !modern {
		return nil, database.Error{ErrorCode: database.ErrCorruption,
			Description: fmt.Sprintf("unknown spend journal marker for %v", block.Hash())}
	}
	if typedETHLocal {
		return dbReadDevETHNativeTLocalUndo(dbTx, block, serialized, modern)
	}
	if typedD3 {
		return dbReadDevTD3Undo(dbTx, block, serialized, modern)
	}
	decodeM := decodeStoredNativeM
	if m.privateStorage(dbTx) {
		decodeM = func(raw []byte) (*wire.TxOut, int32, int, error) {
			if !modern {
				return nil, 0, 0, errDeserialize("native private spend requires the complete-assets journal marker")
			}
			slot, err := m.nativeXAPStorageSlot(dbTx)
			if err != nil {
				return nil, 0, 0, err
			}
			return decodeStoredNativePrivateForSlot(raw, slot)
		}
	}
	// Decode each actual input row using the pinned storage scope and its
	// stored tier. Exact historical D3/ETH-local readers remain above.
	stxos, err := deserializeSpendJournalEntryWithNativeOutputs(serialized, blockTxns, modern, decodeM, nativeXAPAllowsTStorage(dbTx, m))
	if err != nil {
		// Ensure any deserialization errors are returned as database
		// corruption errors.
		if isDeserializeErr(err) {
			return nil, database.Error{
				ErrorCode: database.ErrCorruption,
				Description: fmt.Sprintf("corrupt spend "+
					"information for %v: %v", block.Hash(),
					err),
			}
		}

		return nil, err
	}

	return stxos, nil
}

// dbPutSpendJournalEntry uses an existing database transaction to update the
// spend journal entry for the given block hash using the provided slice of
// spent txouts.   The spent txouts slice must contain an entry for every txout
// the transactions in the block spend in the order they are spent.
func dbPutSpendJournalEntry(dbTx database.Tx, blockHash *chainhash.Hash, stxos []SpentTxOut) error {
	return dbPutSpendJournalEntryScoped(dbTx, blockHash, stxos, nil)
}

func dbPutSpendJournalEntryScoped(dbTx database.Tx, blockHash *chainhash.Hash, stxos []SpentTxOut, m *devBTCNativeMContext) error {
	spendBucket := dbTx.Metadata().Bucket(spendJournalBucketName)
	encodeM := serializeStoredNativeM
	if m.privateStorage(dbTx) {
		encodeM = func(out *wire.TxOut, height int32, coinbase bool) ([]byte, error) {
			slot, err := m.nativeXAPStorageSlot(dbTx)
			if err != nil {
				return nil, err
			}
			return encodeStoredNativePrivateForSlot(out, height, coinbase, slot)
		}
	}
	serialized, err := serializeSpendJournalEntryWithNativeOutputs(stxos, encodeM, nativeXAPAllowsTStorage(dbTx, m))
	if err != nil {
		return err
	}
	if err := spendBucket.Put(blockHash[:], serialized); err != nil {
		return err
	}
	return spendBucket.Put(spendJournalAssetsKey(blockHash), []byte{1})
}

// dbRemoveSpendJournalEntry uses an existing database transaction to remove the
// spend journal entry for the passed block hash.
func dbRemoveSpendJournalEntry(dbTx database.Tx, blockHash *chainhash.Hash) error {
	spendBucket := dbTx.Metadata().Bucket(spendJournalBucketName)
	if err := spendBucket.Delete(blockHash[:]); err != nil {
		return err
	}
	return spendBucket.Delete(spendJournalAssetsKey(blockHash))
}

// dbPruneSpendJournalEntry uses an existing database transaction to remove all
// the spend journal entries for the pruned blocks.
func dbPruneSpendJournalEntry(dbTx database.Tx, blockHashes []chainhash.Hash) error {
	spendBucket := dbTx.Metadata().Bucket(spendJournalBucketName)

	for _, blockHash := range blockHashes {
		err := spendBucket.Delete(blockHash[:])
		if err != nil {
			return err
		}
		if err := spendBucket.Delete(spendJournalAssetsKey(&blockHash)); err != nil {
			return err
		}
	}

	return nil
}

// -----------------------------------------------------------------------------
// The unspent transaction output (utxo) set consists of an entry for each
// unspent output using a format that is optimized to reduce space using domain
// specific compression algorithms.  This format is a slightly modified version
// of the format used in Bitcoin Core.
//
// Each entry is keyed by an outpoint as specified below.  It is important to
// note that the key encoding uses a VLQ, which employs an MSB encoding so
// iteration of utxos when doing byte-wise comparisons will produce them in
// order.
//
// The serialized key format is:
//   <hash><output index>
//
//   Field                Type             Size
//   hash                 chainhash.Hash   chainhash.HashSize
//   output index         VLQ              variable
//
// The serialized value format is:
//
//   <header code><compressed txout>
//
//   Field                Type     Size
//   header code          VLQ      variable
//   compressed txout
//     compressed amount  VLQ      variable
//     compressed script  []byte   variable
//
// The serialized header code format is:
//   bit 0 - containing transaction is a coinbase
//   bits 1-x - height of the block that contains the unspent txout
//
// Example 1:
// From tx in main blockchain:
// Blk 1, 0e3e2357e806b6cdb1f70b54c3a3a17b6714ee1f0e68bebb44a74b1efd512098:0
//
//    03320496b538e853519c726a2c91e61ec11600ae1390813a627c66fb8be7947be63c52
//    <><------------------------------------------------------------------>
//     |                                          |
//   header code                         compressed txout
//
//  - header code: 0x03 (coinbase, height 1)
//  - compressed txout:
//    - 0x32: VLQ-encoded compressed amount for 5000000000 (50 BTC)
//    - 0x04: special script type pay-to-pubkey
//    - 0x96...52: x-coordinate of the pubkey
//
// Example 2:
// From tx in main blockchain:
// Blk 113931, 4a16969aa4764dd7507fc1de7f0baa4850a246de90c45e59a3207f9a26b5036f:2
//
//    8cf316800900b8025be1b3efc63b0ad48e7f9f10e87544528d58
//    <----><------------------------------------------>
//      |                             |
//   header code             compressed txout
//
//  - header code: 0x8cf316 (not coinbase, height 113931)
//  - compressed txout:
//    - 0x8009: VLQ-encoded compressed amount for 15000000 (0.15 BTC)
//    - 0x00: special script type pay-to-pubkey-hash
//    - 0xb8...58: pubkey hash
//
// Example 3:
// From tx in main blockchain:
// Blk 338156, 1b02d1c8cfef60a189017b9a420c682cf4a0028175f2f563209e4ff61c8c3620:22
//
//    a8a2588ba5b9e763011dd46a006572d820e448e12d2bbb38640bc718e6
//    <----><-------------------------------------------------->
//      |                             |
//   header code             compressed txout
//
//  - header code: 0xa8a258 (not coinbase, height 338156)
//  - compressed txout:
//    - 0x8ba5b9e763: VLQ-encoded compressed amount for 366875659 (3.66875659 BTC)
//    - 0x01: special script type pay-to-script-hash
//    - 0x1d...e6: script hash
// -----------------------------------------------------------------------------

// maxUint32VLQSerializeSize is the maximum number of bytes a max uint32 takes
// to serialize as a VLQ.
var maxUint32VLQSerializeSize = serializeSizeVLQ(1<<32 - 1)

// outpointKeyPool defines a concurrent safe free list of byte slices used to
// provide temporary buffers for outpoint database keys.
var outpointKeyPool = sync.Pool{
	New: func() interface{} {
		b := make([]byte, chainhash.HashSize+maxUint32VLQSerializeSize)
		return &b // Pointer to slice to avoid boxing alloc.
	},
}

// outpointKey returns a key suitable for use as a database key in the utxo set
// while making use of a free list.  A new buffer is allocated if there are not
// already any available on the free list.  The returned byte slice should be
// returned to the free list by using the recycleOutpointKey function when the
// caller is done with it _unless_ the slice will need to live for longer than
// the caller can calculate such as when used to write to the database.
func outpointKey(outpoint wire.OutPoint) *[]byte {
	// A VLQ employs an MSB encoding, so they are useful not only to reduce
	// the amount of storage space, but also so iteration of utxos when
	// doing byte-wise comparisons will produce them in order.
	key := outpointKeyPool.Get().(*[]byte)
	idx := uint64(outpoint.Index)
	*key = (*key)[:chainhash.HashSize+serializeSizeVLQ(idx)]
	copy(*key, outpoint.Hash[:])
	putVLQ((*key)[chainhash.HashSize:], idx)
	return key
}

// recycleOutpointKey puts the provided byte slice, which should have been
// obtained via the outpointKey function, back on the free list.
func recycleOutpointKey(key *[]byte) {
	outpointKeyPool.Put(key)
}

// utxoEntryHeaderCode returns the calculated header code to be used when
// serializing the provided utxo entry.
func utxoEntryHeaderCode(entry *UtxoEntry) (uint64, error) {
	if entry.IsSpent() {
		return 0, AssertError("attempt to serialize spent utxo header")
	}

	// As described in the serialization format comments, the header code
	// encodes the height shifted over one bit and the coinbase flag in the
	// lowest bit.
	headerCode := uint64(entry.BlockHeight()) << 1
	if entry.IsCoinBase() {
		headerCode |= 0x01
	}

	return headerCode, nil
}

// serializeUtxoEntry returns the entry serialized to a format that is suitable
// for long-term storage.  The format is described in detail above.
func serializeUtxoEntry(entry *UtxoEntry) ([]byte, error) {
	return serializeUtxoEntryScoped(nil, entry)
}

func serializeUtxoEntryScoped(dbTx database.Tx, entry *UtxoEntry) ([]byte, error) {
	return serializeUtxoEntryForNative(dbTx, entry, nil)
}

func serializeUtxoEntryForNative(dbTx database.Tx, entry *UtxoEntry, m *devBTCNativeMContext) ([]byte, error) {
	// Spent outputs have no serialization.
	if entry.IsSpent() {
		return nil, nil
	}
	if entry.IsNativeXAPTransparent() {
		if !nativeXAPAllowsTStorage(dbTx, m) {
			return nil, AssertError("native T UTXO requires its pinned storage profile")
		}
		return serializeStoredNativeTOutput(&wire.TxOut{Value: entry.amount, Assets: entry.txAssets,
			PkScript: entry.pkScript, SAssets: entry.sAssets}, entry.blockHeight, entry.IsCoinBase())
	}
	if entry.sAssets != nil {
		slot, err := m.nativeXAPStorageSlot(dbTx)
		if err != nil {
			return nil, err
		}
		out := &wire.TxOut{Value: entry.amount, Assets: entry.txAssets, PkScript: entry.pkScript, SAssets: entry.sAssets}
		return encodeStoredNativePrivateForSlot(out, entry.blockHeight, entry.IsCoinBase(), slot)
	}

	// Encode the header code.
	headerCode, err := utxoEntryHeaderCode(entry)
	if err != nil {
		return nil, err
	}

	// Calculate the size needed to serialize the entry.
	size := serializeSizeVLQ(headerCode) +
		compressedTxOutSize(uint64(entry.Amount()), entry.txAssets, entry.PkScript())

	// Serialize the header code followed by the compressed unspent
	// transaction output.
	serialized := make([]byte, size)
	offset := putVLQ(serialized, headerCode)
	offset += putCompressedTxOut(serialized[offset:], uint64(entry.Amount()), entry.txAssets,
		entry.PkScript())

	return serialized, nil
}

// deserializeUtxoEntry decodes a utxo entry from the passed serialized byte
// slice into a new UtxoEntry using a format that is suitable for long-term
// storage.  The format is described in detail above.
func deserializeUtxoEntry(serialized []byte) (*UtxoEntry, error) {
	return deserializeUtxoEntryScoped(nil, serialized)
}

func deserializeUtxoEntryScoped(dbTx database.Tx, serialized []byte) (*UtxoEntry, error) {
	return deserializeUtxoEntryForNative(dbTx, serialized, nil)
}

func deserializeUtxoEntryForNative(dbTx database.Tx, serialized []byte, m *devBTCNativeMContext) (*UtxoEntry, error) {
	// Deserialize the header code.
	code, offset, err := decodeStoredOutputHeader(serialized)
	if err != nil {
		return nil, err
	}
	if code == storedNativeMCode {
		privateScope := m.privateStorage(dbTx)
		var slot byte
		if privateScope {
			slot, err = m.nativeXAPStorageSlot(dbTx)
			if err != nil {
				return nil, err
			}
		}
		if isStoredNativeTRecord(serialized) {
			decodeT := decodeStoredNativeTOutput
			if !nativeXAPAllowsTStorage(dbTx, m) {
				if !dbDevMToTStorage(dbTx, serialized) {
					return nil, errDeserialize("native T UTXO requires its pinned storage profile")
				}
				decodeT = decodeStoredNativeT
			}
			out, height, err := decodeT(serialized)
			if err != nil {
				return nil, err
			}
			return &UtxoEntry{amount: out.Value, txAssets: out.Assets, pkScript: out.PkScript,
				blockHeight: height, packedFlags: tfNativeXAPTransparent}, nil
		}
		if !privateScope {
			return nil, errDeserialize("private native UTXO requires its verified slot profile")
		}
		out, height, n, err := decodeStoredNativePrivateForSlot(serialized, slot)
		if err != nil {
			return nil, err
		}
		if n != len(serialized) {
			return nil, errDeserialize("trailing bytes after native private UTXO")
		}
		return &UtxoEntry{sAssets: out.SAssets, pkScript: out.PkScript, blockHeight: height}, nil
	}
	if offset >= len(serialized) {
		return nil, errDeserialize("unexpected end of data after header")
	}

	// Decode the header code.
	//
	// Bit 0 indicates whether the containing transaction is a coinbase.
	// Bits 1-x encode height of containing transaction.
	isCoinBase := code&0x01 != 0
	blockHeight := int32(code >> 1)

	// Decode the compressed unspent transaction output.
	amount, txAssets, pkScript, n, err := decodeCompressedTxOut(serialized[offset:])
	if err != nil {
		return nil, errDeserialize(fmt.Sprintf("unable to decode "+
			"utxo: %v", err))
	}
	if offset+n != len(serialized) {
		return nil, errDeserialize("trailing bytes after compressed utxo")
	}

	entry := &UtxoEntry{
		amount:      int64(amount),
		txAssets:    txAssets,
		pkScript:    pkScript,
		blockHeight: blockHeight,
		packedFlags: 0,
	}
	if isCoinBase {
		entry.packedFlags |= tfCoinBase
	}

	return entry, nil
}

// dbFetchUtxoEntryByHash attempts to find and fetch a utxo for the given hash.
// It uses a cursor and seek to try and do this as efficiently as possible.
//
// When there are no entries for the provided hash, nil will be returned for the
// both the entry and the error.
func dbFetchUtxoEntryByHash(dbTx database.Tx, hash *chainhash.Hash) (*UtxoEntry, error) {
	// Attempt to find an entry by seeking for the hash along with a zero
	// index.  Due to the fact the keys are serialized as <hash><index>,
	// where the index uses an MSB encoding, if there are any entries for
	// the hash at all, one will be found.
	cursor := dbTx.Metadata().Bucket(utxoSetBucketName).Cursor()
	key := outpointKey(wire.OutPoint{Hash: *hash, Index: 0})
	ok := cursor.Seek(*key)
	recycleOutpointKey(key)
	if !ok {
		return nil, nil
	}

	// An entry was found, but it could just be an entry with the next
	// highest hash after the requested one, so make sure the hashes
	// actually match.
	cursorKey := cursor.Key()
	if len(cursorKey) < chainhash.HashSize {
		return nil, nil
	}
	if !bytes.Equal(hash[:], cursorKey[:chainhash.HashSize]) {
		return nil, nil
	}

	entry, err := deserializeUtxoEntryScoped(dbTx, cursor.Value())
	if err != nil {
		return nil, err
	}
	if entry.IsNativeXAPTransparent() {
		keyIndex, n, err := deserializeVLQChecked(cursorKey[chainhash.HashSize:])
		if err != nil || n != len(cursorKey)-chainhash.HashSize || keyIndex > math.MaxUint32 {
			return nil, errDeserialize("invalid native T UTXO key")
		}
		id := wire.OutPoint{Hash: *hash, Index: uint32(keyIndex)}
		if !validNativeOutputKey(id) {
			return nil, errDeserialize("invalid native T UTXO key")
		}
		if !dbDevBTCNativeTStorage(dbTx) {
			if err := dbCheckDevMToTUTXO(dbTx, id, cursor.Value()); err != nil {
				return nil, err
			}
		}
	}
	return entry, nil
}

// dbFetchUtxoEntry uses an existing database transaction to fetch the specified
// transaction output from the utxo set.
//
// When there is no entry for the provided output, nil will be returned for both
// the entry and the error.
func dbFetchUtxoEntry(dbTx database.Tx, utxoBucket database.Bucket,
	outpoint wire.OutPoint) (*UtxoEntry, error) {

	return dbFetchUtxoEntryForNative(dbTx, utxoBucket, outpoint, nil)
}

func dbFetchUtxoEntryForNative(dbTx database.Tx, utxoBucket database.Bucket,
	outpoint wire.OutPoint, m *devBTCNativeMContext) (*UtxoEntry, error) {

	// Fetch the unspent transaction output information for the passed
	// transaction output.  Return now when there is no entry.
	key := outpointKey(outpoint)
	serializedUtxo := utxoBucket.Get(*key)
	recycleOutpointKey(key)
	if serializedUtxo == nil {
		return nil, nil
	}

	// A non-nil zero-length entry means there is an entry in the database
	// for a spent transaction output which should never be the case.
	if len(serializedUtxo) == 0 {
		return nil, AssertError(fmt.Sprintf("database contains entry "+
			"for spent tx output %v", outpoint))
	}

	// Deserialize the utxo entry and return it.
	entry, err := deserializeUtxoEntryForNative(dbTx, serializedUtxo, m)
	if err == nil && entry.sAssets != nil && !validNativeOutputKey(outpoint) {
		err = errDeserialize("invalid native private UTXO key")
	}
	if err == nil && entry.IsNativeXAPTransparent() {
		if !validNativeOutputKey(outpoint) {
			err = errDeserialize("invalid native T UTXO key")
		} else {
			err = checkNativeTStorageOrigin(dbTx, m, outpoint, serializedUtxo)
		}
	}
	if err != nil {
		// Ensure any deserialization errors are returned as database
		// corruption errors.
		if isDeserializeErr(err) {
			return nil, database.Error{
				ErrorCode: database.ErrCorruption,
				Description: fmt.Sprintf("corrupt utxo entry "+
					"for %v: %v", outpoint, err),
			}
		}

		return nil, err
	}

	return entry, nil
}

// dbPutUtxoView uses an existing database transaction to update the utxo set
// in the database based on the provided utxo view contents and state.  In
// particular, only the entries that have been marked as modified are written
// to the database.
func dbPutUtxoView(dbTx database.Tx, view *UtxoViewpoint) error {
	return dbPutUtxoViewScoped(dbTx, view, nil)
}

func dbPutUtxoViewScoped(dbTx database.Tx, view *UtxoViewpoint, m *devBTCNativeMContext) error {
	// Return early if the view is nil.
	if view == nil {
		return nil
	}
	// Preserve the actual private-output profile on direct commits and
	// disconnects. In particular F has a verified manifest, not mStorage.
	utxoBucket := dbTx.Metadata().Bucket(utxoSetBucketName)
	for outpoint, entry := range view.entries {
		// No need to update the database if the entry was not modified.
		if entry == nil || !entry.isModified() {
			continue
		}

		// Remove the utxo entry if it is spent.
		if entry.IsSpent() {
			err := dbDeleteUtxoEntry(utxoBucket, outpoint)
			if err != nil {
				return err
			}
		} else {
			err := dbPutUtxoEntryForNative(dbTx, utxoBucket, outpoint, entry, m)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// dbDeleteUtxoEntry uses an existing database transaction to delete the utxo
// entry from the database.
func dbDeleteUtxoEntry(utxoBucket database.Bucket, outpoint wire.OutPoint) error {
	key := outpointKey(outpoint)
	err := utxoBucket.Delete(*key)
	recycleOutpointKey(key)
	return err
}

// dbPutUtxoEntry uses an existing database transaction to update the utxo entry
// in the database.
func dbPutUtxoEntry(utxoBucket database.Bucket, outpoint wire.OutPoint,
	entry *UtxoEntry) error {
	return dbPutUtxoEntryScoped(nil, utxoBucket, outpoint, entry)
}

func dbPutUtxoEntryScoped(dbTx database.Tx, utxoBucket database.Bucket, outpoint wire.OutPoint,
	entry *UtxoEntry) error {

	return dbPutUtxoEntryForNative(dbTx, utxoBucket, outpoint, entry, nil)
}

func dbPutUtxoEntryForNative(dbTx database.Tx, utxoBucket database.Bucket, outpoint wire.OutPoint,
	entry *UtxoEntry, m *devBTCNativeMContext) error {

	if entry == nil || entry.IsSpent() {
		return AssertError("trying to store nil or spent entry")
	}

	privateScope := m.privateStorage(dbTx)
	if entry.sAssets != nil && !validNativeOutputKey(outpoint) {
		return AssertError("invalid native private UTXO key")
	}
	if entry.IsNativeXAPTransparent() && !validNativeOutputKey(outpoint) {
		return AssertError("invalid native T UTXO key")
	}
	if entry.IsNativeXAPTransparent() && privateScope {
		if _, err := m.nativeXAPStorageSlot(dbTx); err != nil {
			return err
		}
	}

	// Serialize and store the utxo entry.
	var serialized []byte
	var err error
	if !privateScope && entry.IsNativeXAPTransparent() && !nativeXAPAllowsTStorage(dbTx, m) {
		serialized, err = serializeStoredNativeT(&wire.TxOut{Value: entry.amount, Assets: entry.txAssets,
			PkScript: entry.pkScript, SAssets: entry.sAssets}, entry.blockHeight, entry.IsCoinBase())
	} else {
		serialized, err = serializeUtxoEntryForNative(dbTx, entry, m)
	}
	if err == nil && entry.IsNativeXAPTransparent() {
		err = checkNativeTStorageOrigin(dbTx, m, outpoint, serialized)
	}
	if err != nil {
		return err
	}
	key := outpointKey(outpoint)
	err = utxoBucket.Put(*key, serialized)
	if err != nil {
		return err
	}

	// NOTE: The key is intentionally not recycled here since the
	// database interface contract prohibits modifications.  It will
	// be garbage collected normally when the database is done with
	// it.
	return nil
}

// -----------------------------------------------------------------------------
// The block index consists of two buckets with an entry for every block in the
// main chain.  One bucket is for the hash to height mapping and the other is
// for the height to hash mapping.
//
// The serialized format for values in the hash to height bucket is:
//   <height>
//
//   Field      Type     Size
//   height     uint32   4 bytes
//
// The serialized format for values in the height to hash bucket is:
//   <hash>
//
//   Field      Type             Size
//   hash       chainhash.Hash   chainhash.HashSize
// -----------------------------------------------------------------------------

// dbPutBlockIndex uses an existing database transaction to update or add the
// block index entries for the hash to height and height to hash mappings for
// the provided values.
func dbPutBlockIndex(dbTx database.Tx, hash *chainhash.Hash, height int32) error {
	// Serialize the height for use in the index entries.
	var serializedHeight [4]byte
	byteOrder.PutUint32(serializedHeight[:], uint32(height))

	// Add the block hash to height mapping to the index.
	meta := dbTx.Metadata()
	hashIndex := meta.Bucket(hashIndexBucketName)
	if err := hashIndex.Put(hash[:], serializedHeight[:]); err != nil {
		return err
	}

	// Add the block height to hash mapping to the index.
	heightIndex := meta.Bucket(heightIndexBucketName)
	return heightIndex.Put(serializedHeight[:], hash[:])
}

// dbRemoveBlockIndex uses an existing database transaction remove block index
// entries from the hash to height and height to hash mappings for the provided
// values.
func dbRemoveBlockIndex(dbTx database.Tx, hash *chainhash.Hash, height int32) error {
	// Remove the block hash to height mapping.
	meta := dbTx.Metadata()
	hashIndex := meta.Bucket(hashIndexBucketName)
	if err := hashIndex.Delete(hash[:]); err != nil {
		return err
	}

	// Remove the block height to hash mapping.
	var serializedHeight [4]byte
	byteOrder.PutUint32(serializedHeight[:], uint32(height))
	heightIndex := meta.Bucket(heightIndexBucketName)
	return heightIndex.Delete(serializedHeight[:])
}

// dbFetchHeightByHash uses an existing database transaction to retrieve the
// height for the provided hash from the index.
func dbFetchHeightByHash(dbTx database.Tx, hash *chainhash.Hash) (int32, error) {
	meta := dbTx.Metadata()
	hashIndex := meta.Bucket(hashIndexBucketName)
	serializedHeight := hashIndex.Get(hash[:])
	if serializedHeight == nil {
		str := fmt.Sprintf("block %s is not in the main chain", hash)
		return 0, errNotInMainChain(str)
	}

	return int32(byteOrder.Uint32(serializedHeight)), nil
}

// dbFetchHashByHeight uses an existing database transaction to retrieve the
// hash for the provided height from the index.
func dbFetchHashByHeight(dbTx database.Tx, height int32) (*chainhash.Hash, error) {
	var serializedHeight [4]byte
	byteOrder.PutUint32(serializedHeight[:], uint32(height))

	meta := dbTx.Metadata()
	heightIndex := meta.Bucket(heightIndexBucketName)
	hashBytes := heightIndex.Get(serializedHeight[:])
	if hashBytes == nil {
		str := fmt.Sprintf("no block at height %d exists", height)
		return nil, errNotInMainChain(str)
	}

	var hash chainhash.Hash
	copy(hash[:], hashBytes)
	return &hash, nil
}

// -----------------------------------------------------------------------------
// The best chain state consists of the best block hash and height, the total
// number of transactions up to and including those in the best block, and the
// accumulated work sum up to and including the best block.
//
// The serialized format is:
//
//   <block hash><block height><total txns><work sum length><work sum>
//
//   Field             Type             Size
//   block hash        chainhash.Hash   chainhash.HashSize
//   block height      uint32           4 bytes
//   total txns        uint64           8 bytes
//   work sum length   uint32           4 bytes
//   work sum          big.Int          work sum length
// -----------------------------------------------------------------------------

// bestChainState represents the data to be stored the database for the current
// best chain state.
type bestChainState struct {
	hash      chainhash.Hash
	height    uint32
	totalTxns uint64
	workSum   *big.Int
}

// serializeBestChainState returns the serialization of the passed block best
// chain state.  This is data to be stored in the chain state bucket.
func serializeBestChainState(state bestChainState) []byte {
	// Calculate the full size needed to serialize the chain state.
	workSumBytes := state.workSum.Bytes()
	workSumBytesLen := uint32(len(workSumBytes))
	serializedLen := chainhash.HashSize + 4 + 8 + 4 + workSumBytesLen

	// Serialize the chain state.
	serializedData := make([]byte, serializedLen)
	copy(serializedData[0:chainhash.HashSize], state.hash[:])
	offset := uint32(chainhash.HashSize)
	byteOrder.PutUint32(serializedData[offset:], state.height)
	offset += 4
	byteOrder.PutUint64(serializedData[offset:], state.totalTxns)
	offset += 8
	byteOrder.PutUint32(serializedData[offset:], workSumBytesLen)
	offset += 4
	copy(serializedData[offset:], workSumBytes)
	return serializedData
}

// deserializeBestChainState deserializes the passed serialized best chain
// state.  This is data stored in the chain state bucket and is updated after
// every block is connected or disconnected form the main chain.
// block.
func deserializeBestChainState(serializedData []byte) (bestChainState, error) {
	// Ensure the serialized data has enough bytes to properly deserialize
	// the hash, height, total transactions, and work sum length.
	if len(serializedData) < chainhash.HashSize+16 {
		return bestChainState{}, database.Error{
			ErrorCode:   database.ErrCorruption,
			Description: "corrupt best chain state",
		}
	}

	state := bestChainState{}
	copy(state.hash[:], serializedData[0:chainhash.HashSize])
	offset := uint32(chainhash.HashSize)
	state.height = byteOrder.Uint32(serializedData[offset : offset+4])
	offset += 4
	state.totalTxns = byteOrder.Uint64(serializedData[offset : offset+8])
	offset += 8
	workSumBytesLen := byteOrder.Uint32(serializedData[offset : offset+4])
	offset += 4

	// Ensure the serialized data has enough bytes to deserialize the work
	// sum.
	if uint32(len(serializedData[offset:])) < workSumBytesLen {
		return bestChainState{}, database.Error{
			ErrorCode:   database.ErrCorruption,
			Description: "corrupt best chain state",
		}
	}
	workSumBytes := serializedData[offset : offset+workSumBytesLen]
	state.workSum = new(big.Int).SetBytes(workSumBytes)

	return state, nil
}

// dbPutBestState uses an existing database transaction to update the best chain
// state with the given parameters.
func dbPutBestState(dbTx database.Tx, snapshot *BestState, workSum *big.Int) error {
	// Serialize the current best chain state.
	serializedData := serializeBestChainState(bestChainState{
		hash:      snapshot.Hash,
		height:    uint32(snapshot.Height),
		totalTxns: snapshot.TotalTxns,
		workSum:   workSum,
	})

	// Store the current best chain state into the database.
	return dbTx.Metadata().Put(chainStateKeyName, serializedData)
}

// dbPutUtxoStateConsistency uses an existing database transaction to
// update the utxo state consistency status with the given parameters.
func dbPutUtxoStateConsistency(dbTx database.Tx, hash *chainhash.Hash) error {
	// Store the utxo state consistency status into the database.
	return dbTx.Metadata().Put(utxoStateConsistencyKeyName, hash[:])
}

// dbFetchUtxoStateConsistency uses an existing database transaction to retrieve
// the utxo state consistency status from the database.  The code is 0 when
// nothing was found.
func dbFetchUtxoStateConsistency(dbTx database.Tx) []byte {
	// Fetch the serialized data from the database.
	statusBytes := dbTx.Metadata().Get(utxoStateConsistencyKeyName)
	if statusBytes != nil {
		result := make([]byte, len(statusBytes))
		copy(result, statusBytes)
		return result
	}

	return nil
}

// createChainState initializes both the database and the chain state to the
// genesis block.  This includes creating the necessary buckets and inserting
// the genesis block, so it must only be called on an uninitialized database.
func (b *BlockChain) createChainState() error {
	// Create a new node from the genesis block and set it as the best node.
	genesisBlock := btcutil.NewBlock(b.chainParams.GenesisBlock)
	genesisBlock.SetHeight(0)
	header := &genesisBlock.MsgBlock().Header
	node := newBlockNode(header, nil)
	node.status = statusDataStored | statusValid
	b.bestChain.SetTip(node)

	// Add the new node to the index which is used for faster lookups.
	b.index.addNode(node)

	// Initialize the state related to the best block.  Since it is the
	// genesis block, use its timestamp for the median time.
	numTxns := uint64(len(genesisBlock.MsgBlock().Transactions))
	blockSize := uint64(genesisBlock.MsgBlock().SerializeSize())
	blockWeight := uint64(GetBlockWeight(genesisBlock))
	b.stateSnapshot = newBestState(node, blockSize, blockWeight, numTxns,
		numTxns, time.Unix(node.timestamp, 0))

	// Create the initial the database chain state including creating the
	// necessary index buckets and inserting the genesis block.
	err := b.db.Update(func(dbTx database.Tx) error {
		meta := dbTx.Metadata()

		// Create the bucket that houses the block index data.
		_, err := meta.CreateBucket(blockIndexBucketName)
		if err != nil {
			return err
		}

		// Create the bucket that houses the chain block hash to height
		// index.
		_, err = meta.CreateBucket(hashIndexBucketName)
		if err != nil {
			return err
		}

		// Create the bucket that houses the chain block height to hash
		// index.
		_, err = meta.CreateBucket(heightIndexBucketName)
		if err != nil {
			return err
		}

		// Create the bucket that houses the spend journal data and
		// store its version.
		_, err = meta.CreateBucket(spendJournalBucketName)
		if err != nil {
			return err
		}
		err = dbPutVersion(dbTx, utxoSetVersionKeyName,
			latestUtxoSetBucketVersion)
		if err != nil {
			return err
		}

		// Create the bucket that houses the utxo set and store its
		// version.  Note that the genesis block coinbase transaction is
		// intentionally not inserted here since it is not spendable by
		// consensus rules.
		_, err = meta.CreateBucket(utxoSetBucketName)
		if err != nil {
			return err
		}
		// Create the bucket that houses the anchor tx info.
		_, err = meta.CreateBucket(anchorTxInfoBucketName)
		if err != nil {
			return err
		}
		err = dbPutVersion(dbTx, spendJournalVersionKeyName,
			latestSpendJournalBucketVersion)
		if err != nil {
			return err
		}

		// Save the genesis block to the block index database.
		err = dbStoreBlockNode(dbTx, node)
		if err != nil {
			return err
		}

		// Add the genesis block hash to height and height to hash
		// mappings to the index.
		err = dbPutBlockIndex(dbTx, &node.hash, node.height)
		if err != nil {
			return err
		}

		// Store the current best chain state into the database.
		err = dbPutBestState(dbTx, b.stateSnapshot, node.workSum)
		if err != nil {
			return err
		}

		// Both transparent and private Plan instances pin their scope
		// before genesis. Commit the marker with the empty UTXO set.
		// Reopening an existing chain still requires a valid marker.
		if bucket := meta.Bucket(devBTCNativeMReceiptBucket); bucket != nil &&
			b.plan.matchesScope(bucket.Get(devBTCNativeMScopeKey)) {
			if err := dbPutUtxoStateConsistency(dbTx, &node.hash); err != nil {
				return err
			}
		}

		// Store the genesis block into the database.
		return dbStoreBlock(dbTx, genesisBlock)
	})
	return err
}

// initChainState attempts to load and initialize the chain state from the
// database.  When the db does not yet contain any chain state, both it and the
// chain state are initialized to the genesis block.
func (b *BlockChain) initChainState() error {
	// Determine the state of the chain database. We may need to initialize
	// everything from scratch or upgrade certain buckets.
	var initialized, hasBlockIndex bool
	err := b.db.View(func(dbTx database.Tx) error {
		initialized = dbTx.Metadata().Get(chainStateKeyName) != nil
		hasBlockIndex = dbTx.Metadata().Bucket(blockIndexBucketName) != nil
		return nil
	})
	if err != nil {
		return err
	}

	if !initialized {
		// At this point the database has not already been initialized, so
		// initialize both it and the chain state to the genesis block.
		return b.createChainState()
	}

	if !hasBlockIndex {
		err := migrateBlockIndex(b.db)
		if err != nil {
			return nil
		}
	}

	// Attempt to load the chain state from the database.
	err = b.db.View(func(dbTx database.Tx) error {
		// Fetch the stored chain state from the database metadata.
		// When it doesn't exist, it means the database hasn't been
		// initialized for use with chain yet, so break out now to allow
		// that to happen under a writable database transaction.
		serializedData := dbTx.Metadata().Get(chainStateKeyName)
		log.Tracef("Serialized chain state: %x", serializedData)
		state, err := deserializeBestChainState(serializedData)
		if err != nil {
			return err
		}

		// Load all of the headers from the data for the known best
		// chain and construct the block index accordingly.  Since the
		// number of nodes are already known, perform a single alloc
		// for them versus a whole bunch of little ones to reduce
		// pressure on the GC.
		log.Infof("Loading block index...")

		blockIndexBucket := dbTx.Metadata().Bucket(blockIndexBucketName)

		var i int32
		var lastNode *blockNode
		cursor := blockIndexBucket.Cursor()
		for ok := cursor.First(); ok; ok = cursor.Next() {
			header, status, err := deserializeBlockRow(cursor.Value())
			if err != nil {
				return err
			}

			// Determine the parent block node. Since we iterate block headers
			// in order of height, if the blocks are mostly linear there is a
			// very good chance the previous header processed is the parent.
			var parent *blockNode
			if lastNode == nil {
				blockHash := header.BlockHash()
				if !blockHash.IsEqual(b.chainParams.GenesisHash) {
					return AssertError(fmt.Sprintf("initChainState: Expected "+
						"first entry in block index to be genesis block, "+
						"found %s", blockHash))
				}
			} else if header.PrevBlock == lastNode.hash {
				// Since we iterate block headers in order of height, if the
				// blocks are mostly linear there is a very good chance the
				// previous header processed is the parent.
				parent = lastNode
			} else {
				parent = b.index.LookupNode(&header.PrevBlock)
				if parent == nil {
					return AssertError(fmt.Sprintf("initChainState: Could "+
						"not find parent for block %s", header.BlockHash()))
				}
			}

			// Initialize the block node for the block, connect it,
			// and add it to the block index.
			node := new(blockNode)
			initBlockNode(node, header, parent)
			node.status = status
			b.index.addNode(node)

			//b.logBlockNode(node)

			lastNode = node
			i++
		}

		// Set the best chain view to the stored best state.
		tip := b.index.LookupNode(&state.hash)
		if tip == nil {
			return AssertError(fmt.Sprintf("initChainState: cannot find "+
				"chain tip %s in block index", state.hash))
		}
		b.bestChain.SetTip(tip)

		// Load the raw block bytes for the best block.
		blockBytes, err := dbTx.FetchBlock(&state.hash)
		if err != nil {
			return err
		}
		var block wire.MsgBlock
		err = block.DeserializeBytes(blockBytes)
		if err != nil {
			return err
		}

		// As a final consistency check, we'll run through all the
		// nodes which are ancestors of the current chain tip, and mark
		// them as valid if they aren't already marked as such.  This
		// is a safe assumption as all the block before the current tip
		// are valid by definition.
		for iterNode := tip; iterNode != nil; iterNode = iterNode.parent {
			// If this isn't already marked as valid in the index, then
			// we'll mark it as valid now to ensure consistency once
			// we're up and running.
			if !iterNode.status.KnownValid() {
				log.Infof("Block %v (height=%v) ancestor of "+
					"chain tip not marked as valid, "+
					"upgrading to valid for consistency",
					iterNode.hash, iterNode.height)

				b.index.SetStatusFlags(iterNode, statusValid)
			}
		}

		// Initialize the state related to the best block.
		blockSize := uint64(len(blockBytes))
		blockWeight := uint64(GetBlockWeight(btcutil.NewBlock(&block)))
		numTxns := uint64(len(block.Transactions))
		b.stateSnapshot = newBestState(tip, blockSize, blockWeight,
			numTxns, state.totalTxns, CalcPastMedianTime(tip))

		return nil
	})
	if err != nil {
		return err
	}

	// As we might have updated the index after it was loaded, we'll
	// attempt to flush the index to the DB. This will only result in a
	// write if the elements are dirty, so it'll usually be a noop.
	return b.index.flushToDB()
}

func (b *BlockChain) logBlockNode(node *blockNode) {
	blockHash := node.hash
	blockHeight := node.height
	blockTime := time.Unix(node.timestamp, 0).Format(time.DateTime)

	log.Debugf("block %d: Hash[%s],  Time[%s]", blockHeight, blockHash, blockTime)
}

// deserializeBlockRow parses a value in the block index bucket into a block
// header and block status bitfield.
func deserializeBlockRow(blockRow []byte) (*wire.BlockHeader, blockStatus, error) {
	buffer := bytes.NewReader(blockRow)

	var header wire.BlockHeader
	err := header.Deserialize(buffer)
	if err != nil {
		return nil, statusNone, err
	}

	statusByte, err := buffer.ReadByte()
	if err != nil {
		return nil, statusNone, err
	}

	return &header, blockStatus(statusByte), nil
}

// dbFetchHeaderByHash uses an existing database transaction to retrieve the
// block header for the provided hash.
func dbFetchHeaderByHash(dbTx database.Tx, hash *chainhash.Hash) (*wire.BlockHeader, error) {
	headerBytes, err := dbTx.FetchBlockHeader(hash)
	if err != nil {
		return nil, err
	}

	var header wire.BlockHeader
	err = header.Deserialize(bytes.NewReader(headerBytes))
	if err != nil {
		return nil, err
	}

	return &header, nil
}

// dbFetchHeaderByHeight uses an existing database transaction to retrieve the
// block header for the provided height.
func dbFetchHeaderByHeight(dbTx database.Tx, height int32) (*wire.BlockHeader, error) {
	hash, err := dbFetchHashByHeight(dbTx, height)
	if err != nil {
		return nil, err
	}

	return dbFetchHeaderByHash(dbTx, hash)
}

// dbFetchBlockByNode uses an existing database transaction to retrieve the
// raw block for the provided node, deserialize it, and return a btcutil.Block
// with the height set.
func dbFetchBlockByNode(dbTx database.Tx, node *blockNode) (*btcutil.Block, error) {
	// Load the raw block bytes from the database.
	blockBytes, err := dbTx.FetchBlock(&node.hash)
	if err != nil {
		return nil, err
	}

	// Create the encapsulated block and set the height appropriately.
	block, err := btcutil.NewBlockFromBytes(blockBytes)
	if err != nil {
		return nil, err
	}
	block.SetHeight(node.height)

	return block, nil
}

// dbStoreBlockNode stores the block header and validation status to the block
// index bucket. This overwrites the current entry if there exists one.
func dbStoreBlockNode(dbTx database.Tx, node *blockNode) error {
	// Serialize block data to be stored.
	w := bytes.NewBuffer(make([]byte, 0, blockHdrSize+1))
	header := node.Header()
	err := header.Serialize(w)
	if err != nil {
		return err
	}
	err = w.WriteByte(byte(node.status))
	if err != nil {
		return err
	}
	value := w.Bytes()

	// Write block header data to block index bucket.
	blockIndexBucket := dbTx.Metadata().Bucket(blockIndexBucketName)
	key := blockIndexKey(&node.hash, uint32(node.height))
	return blockIndexBucket.Put(key, value)
}

// dbStoreBlock stores the provided block in the database if it is not already
// there. The full block data is written to ffldb.
func dbStoreBlock(dbTx database.Tx, block *btcutil.Block) error {
	hasBlock, err := dbTx.HasBlock(block.Hash())
	if err != nil {
		return err
	}
	if hasBlock {
		return nil
	}
	return dbTx.StoreBlock(block)
}

// blockIndexKey generates the binary key for an entry in the block index
// bucket. The key is composed of the block height encoded as a big-endian
// 32-bit unsigned int followed by the 32 byte block hash.
func blockIndexKey(blockHash *chainhash.Hash, blockHeight uint32) []byte {
	indexKey := make([]byte, chainhash.HashSize+4)
	binary.BigEndian.PutUint32(indexKey[0:4], blockHeight)
	copy(indexKey[4:chainhash.HashSize+4], blockHash[:])
	return indexKey
}

// BlockByHeight returns the block at the given height in the main chain.
//
// This function is safe for concurrent access.
func (b *BlockChain) BlockByHeight(blockHeight int32) (*btcutil.Block, error) {
	// Lookup the block height in the best chain.
	node := b.bestChain.NodeByHeight(blockHeight)
	if node == nil {
		str := fmt.Sprintf("no block at height %d exists", blockHeight)
		return nil, errNotInMainChain(str)
	}

	// Load the block from the database and return it.
	var block *btcutil.Block
	err := b.db.View(func(dbTx database.Tx) error {
		var err error
		block, err = dbFetchBlockByNode(dbTx, node)
		return err
	})
	return block, err
}

// BlockByHash returns the block from the main chain with the given hash with
// the appropriate chain height set.
//
// This function is safe for concurrent access.
func (b *BlockChain) BlockByHash(hash *chainhash.Hash) (*btcutil.Block, error) {
	// Lookup the block hash in block index and ensure it is in the best
	// chain.
	node := b.index.LookupNode(hash)
	if node == nil || !b.bestChain.Contains(node) {
		str := fmt.Sprintf("block %s is not in the main chain", hash)
		return nil, errNotInMainChain(str)
	}

	// Load the block from the database and return it.
	var block *btcutil.Block
	err := b.db.View(func(dbTx database.Tx) error {
		var err error
		block, err = dbFetchBlockByNode(dbTx, node)
		return err
	})
	return block, err
}

// Anchor TX information

// -----------------------------------------------------------------------------
// Anchor TX information consists of the all anchor tx.
//
// The serialized format is:
//
//   <lenLockedUtxo><LockedUtxo><lenAnchorTxid><AnchorTxid><lenWitnessScript><WitnessScript><value>
//
//   Field             Type             Size
//   lenLockedUtxo     uint32			4 bytes
//   LockedUtxo        string
//   lenAnchorTxid     uint32			4 bytes
//   AnchorTxid        string
//   lenWitnessScript  uint32			4 bytes
//   WitnessScript     bytes
//   value             int64            8 bytes
// -----------------------------------------------------------------------------

// bestChainState represents the data to be stored the database for the current
// best chain state.
type AnchorTxInfo struct {
	LockedUtxo    string
	AnchorTxid    string
	WitnessScript []byte
	Value         int64
}

// serializeAnchorTxInfo returns the serialization of the passed Anchor Tx info.
// This is data to be stored in the anchor tx info bucket.
func serializeAnchorTxInfo(anchorTxInfo *AnchorTxInfo) []byte {
	lenLockedUtxo := len(anchorTxInfo.LockedUtxo)
	lenAnchorTxid := len(anchorTxInfo.AnchorTxid)
	lenWitnessScript := len(anchorTxInfo.WitnessScript)
	// Calculate the full size needed to serialize the AnchorTxInfo.
	serializedLen := 4 + lenLockedUtxo + 4 + lenAnchorTxid + 4 + lenWitnessScript + 8

	// Serialize the chain state.
	serializedData := make([]byte, serializedLen)
	pos := 0
	byteOrder.PutUint32(serializedData[pos:4], uint32(lenLockedUtxo))
	pos += 4
	copy(serializedData[pos:pos+lenLockedUtxo], []byte(anchorTxInfo.LockedUtxo))
	pos += lenLockedUtxo
	byteOrder.PutUint32(serializedData[pos:pos+4], uint32(lenAnchorTxid))
	pos += 4
	copy(serializedData[pos:pos+lenAnchorTxid], []byte(anchorTxInfo.AnchorTxid))
	pos += lenAnchorTxid
	byteOrder.PutUint32(serializedData[pos:pos+4], uint32(lenWitnessScript))
	pos += 4
	copy(serializedData[pos:pos+lenWitnessScript], anchorTxInfo.WitnessScript[:])
	pos += lenWitnessScript
	byteOrder.PutUint64(serializedData[pos:], uint64(anchorTxInfo.Value))
	return serializedData
}

// deserializeBestChainState deserializes the passed serialized best chain
// state.  This is data stored in the chain state bucket and is updated after
// every block is connected or disconnected form the main chain.
// block.
func deserializeAnchorTxInfo(serializedData []byte) (*AnchorTxInfo, error) {
	// Ensure the serialized data has enough bytes to properly deserialize
	serializedMinLen := 4 + 66 + 4 + 64 + 4 + 8 + 26 // pkScript min size is 26
	if len(serializedData) < serializedMinLen {
		return nil, database.Error{
			ErrorCode:   database.ErrCorruption,
			Description: "corrupt anchor tx info",
		}
	}

	anchorTxInfo := &AnchorTxInfo{}
	pos := 0
	lenLockedUtxo := byteOrder.Uint32(serializedData[pos : pos+4])
	pos += 4
	anchorTxInfo.LockedUtxo = string(serializedData[pos : pos+int(lenLockedUtxo)])
	pos += int(lenLockedUtxo)

	lenAnchorTxid := byteOrder.Uint32(serializedData[pos : pos+4])
	pos += 4
	anchorTxInfo.AnchorTxid = string(serializedData[pos : pos+int(lenAnchorTxid)])
	pos += int(lenAnchorTxid)
	// idBytes := make([]byte, 64)
	// copy(idBytes[:], serializedData[0:64])
	// anchorTxInfo.LockedTxid = string(idBytes)

	// copy(idBytes[:], serializedData[64:128])
	// anchorTxInfo.AnchorTxid = string(idBytes)

	lenWitnessScript := byteOrder.Uint32(serializedData[pos : pos+4])
	pos += 4
	anchorTxInfo.WitnessScript = make([]byte, lenWitnessScript)
	copy(anchorTxInfo.WitnessScript[:], serializedData[pos:pos+int(lenWitnessScript)])
	pos += int(lenWitnessScript)

	amount := byteOrder.Uint64(serializedData[pos : pos+8])
	anchorTxInfo.Value = int64(amount)
	return anchorTxInfo, nil
}

// dbPutBestState uses an existing database transaction to update the best chain
// state with the given parameters.
func dbPutAnchorTxInfo(dbTx database.Tx, anchorTxInfo *AnchorTxInfo) error {

	// Serialize the current best chain state.
	serializedData := serializeAnchorTxInfo(anchorTxInfo)

	// Store the current Anchor into the database.
	anchorTxInfoBucket := dbTx.Metadata().Bucket(anchorTxInfoBucketName)
	if anchorTxInfoBucket == nil {
		return fmt.Errorf("Bucket anchor tx info not found")
	}

	return anchorTxInfoBucket.Put([]byte(anchorTxInfo.LockedUtxo), serializedData)
}

func dbDeleteAnchorTxInfo(dbTx database.Tx, lockedUtxo string, anchorTxid string) error {
	anchorTxInfoBucket := dbTx.Metadata().Bucket(anchorTxInfoBucketName)
	if anchorTxInfoBucket == nil {
		return fmt.Errorf("Bucket anchor tx info not found")
	}

	value := anchorTxInfoBucket.Get([]byte(lockedUtxo))
	if value == nil {
		return nil
	}

	anchorTxInfo, err := deserializeAnchorTxInfo(value)
	if err != nil {
		return fmt.Errorf("Failed to deserialize anchor tx info: %v", err)
	}
	if anchorTxInfo.AnchorTxid != anchorTxid {
		return nil
	}

	return anchorTxInfoBucket.Delete([]byte(lockedUtxo))
}

// dbFetchAnchorTxInfoByLockedUtxo uses an existing database transaction to retrieve
// a single anchor tx info by LockedUtxo from the database.
func dbFetchAnchorTxInfo(dbTx database.Tx, lockedUtxo string) (*AnchorTxInfo, error) {
	anchorTxInfoBucket := dbTx.Metadata().Bucket(anchorTxInfoBucketName)
	if anchorTxInfoBucket == nil {
		return nil, fmt.Errorf("Bucket anchor tx info not found")
	}

	value := anchorTxInfoBucket.Get([]byte(lockedUtxo))
	if value == nil {
		return nil, nil // a missing key is not a database failure
	}

	anchorTxInfo, err := deserializeAnchorTxInfo(value)
	if err != nil {
		return nil, fmt.Errorf("Failed to deserialize anchor tx info: %v", err)
	}
	return anchorTxInfo, nil
}

// func dbPutAnchorTxInfo(dbTx database.Tx, anchorTxid string, lockedTxid string, pkScript []byte, amount int64) error {

// 	anchorTxInfo := &AnchorTxInfo{
// 		LockedTxid: lockedTxid,
// 		AnchorTxid: anchorTxid,
// 		PkScript:   pkScript,
// 		Amount:     amount,
// 	}
// 	// Serialize the current best chain state.
// 	serializedData := serializeAnchorTxInfo(anchorTxInfo)

// 	// Store the current best chain state into the database.
// 	return dbTx.Metadata().Put([]byte(anchorTxInfo.LockedTxid), serializedData)
// }

// dbFetchAnchorTxInfos uses an existing database transaction to retrieve
// all anchor tx infos from the database.
func dbFetchAnchorTxInfos(dbTx database.Tx) (*[]AnchorTxInfo, error) {
	// Fetch the serialized data from the database.
	// 获取指定的 Bucket
	anchorTxInfoBucket := dbTx.Metadata().Bucket(anchorTxInfoBucketName)
	if anchorTxInfoBucket == nil {
		return nil, fmt.Errorf("Bucket anchor tx info not found")
	}

	anchorTxInfos := make([]AnchorTxInfo, 0)
	// 遍历 Bucket 中的所有键值对
	anchorTxInfoBucket.ForEach(func(key, value []byte) error {
		anchorTxInfo, err := deserializeAnchorTxInfo(value)
		if err != nil {
			fmt.Printf("Error deserializing anchor tx info: %v", err)
			return err
		}
		anchorTxInfos = append(anchorTxInfos, *anchorTxInfo)
		return nil
	})

	return &anchorTxInfos, nil
}
