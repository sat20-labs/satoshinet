package blockchain

import (
	"bytes"
	xwire "github.com/sat20-labs/xaplib/wire"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	scommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

const devTD3Height = devBTCNativeStockPOSV2Height + 3

// This namespace is disjoint from BTC host and bonded-prevout keys in the
// same pinned T receipt bucket. The key is the actual native N:0 (vout 0 is
// implicit in this first fixture). It contains no destination entitlement.
const devTD3KeyPrefix = "native-t-btc/d3/h35/v1/"
const devTETHD3KeyPrefix = "native-t-eth/d3/h35/v1/"

type devTD3Route uint16

const (
	devTD3BTCRoute devTD3Route = 2
	devTD3ETHRoute devTD3Route = 514
)

func (r devTD3Route) prefix() string {
	switch r {
	case devTD3BTCRoute:
		return devTD3KeyPrefix
	case devTD3ETHRoute:
		return devTETHD3KeyPrefix
	}
	return ""
}

func (m *devBTCNativeMContext) tD3Route() devTD3Route {
	if m == nil || m.mode != devBTCNativeTMode {
		return 0
	}
	if m.ethGenesis != "" {
		return devTD3ETHRoute
	}
	return devTD3BTCRoute
}

type devTD3Record struct {
	scope, block, parent, host, registration, spend, witness chainhash.Hash
	rawHash, undoHash                                        chainhash.Hash
}

func devTD3Key(n chainhash.Hash, route devTD3Route) []byte {
	return append([]byte(route.prefix()), n[:]...)
}

func (r devTD3Record) bytes() []byte {
	var raw []byte
	for _, h := range [...]chainhash.Hash{r.scope, r.block, r.parent, r.host, r.registration,
		r.spend, r.witness, r.rawHash, r.undoHash} {
		raw = append(raw, h[:]...)
	}
	return raw
}

func dbHasDevTD3Record(dbTx database.Tx) bool {
	bucket := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
	return dbHasDevTD3Lane(bucket, devTD3BTCRoute) || dbHasDevTD3Lane(bucket, devTD3ETHRoute)
}

func dbHasDevTD3Lane(bucket database.Bucket, route devTD3Route) bool {
	if bucket == nil {
		return false
	}
	c := bucket.Cursor()
	prefix := []byte(route.prefix())
	return c.Seek(prefix) && bytes.HasPrefix(c.Key(), prefix)
}

func dbReadDevTD3Record(dbTx database.Tx, n chainhash.Hash, route devTD3Route) (*devTD3Record, error) {
	var other devTD3Route
	switch route {
	case devTD3BTCRoute:
		other = devTD3ETHRoute
	case devTD3ETHRoute:
		other = devTD3BTCRoute
	default:
		return nil, devBTCNativeMCorruption("unknown native T D3 commit scope")
	}
	bucket := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
	if bucket == nil {
		return nil, nil
	}
	if dbHasDevTD3Lane(bucket, other) {
		return nil, devBTCNativeMCorruption("native T D3 commit belongs to another route")
	}
	key := devTD3Key(n, route)
	raw := bucket.Get(key)
	if raw == nil {
		return nil, nil
	}
	prefix := []byte(route.prefix())
	c := bucket.Cursor()
	if !c.Seek(prefix) || !bytes.Equal(c.Key(), key) || c.Next() && bytes.HasPrefix(c.Key(), prefix) {
		return nil, devBTCNativeMCorruption("native T D3 commit is not the unique scoped record")
	}
	var r devTD3Record
	fields := [...]*chainhash.Hash{&r.scope, &r.block, &r.parent, &r.host, &r.registration,
		&r.spend, &r.witness, &r.rawHash, &r.undoHash}
	if len(raw) != len(fields)*chainhash.HashSize {
		return nil, devBTCNativeMCorruption("invalid native T D3 commit size")
	}
	for i, p := range fields {
		*p = chainhash.Hash(raw[i*chainhash.HashSize : (i+1)*chainhash.HashSize])
		if *p == (chainhash.Hash{}) {
			return nil, devBTCNativeMCorruption("empty native T D3 commit field")
		}
	}
	scope := append([]byte{devBTCNativeTProfileTag}, r.scope[:]...)
	if !bytes.Equal(bucket.Get(devBTCNativeMScopeKey), scope) || r.spend != n ||
		r.block == r.parent || r.registration == r.spend || r.spend == r.witness {
		return nil, devBTCNativeMCorruption("native T D3 scope or identities differ")
	}
	return &r, nil
}

func (m *devBTCNativeMContext) hasDevTD3Block(block *btcutil.Block) bool {
	if block == nil || m.indexedETHInbound() || m == nil && block.Height() != devTD3Height {
		return false
	}
	for _, tx := range block.MsgBlock().Transactions {
		if tx.IsNativeXAP() && !tx.IsNativeXAPSemiSpend() && !tx.IsNativeXAPFullMove() && !IsAnchorTx(tx) && scommon.HasXAPDescendD3Hint(tx) {
			return true
		}
	}
	return false
}

// Literal subset for the isolated fixture, not a wider D3 parser. The node
// still authenticates the local predecessor, scope, key-path witness, Gas
// identity and quote. The BTC target's existence/spentness is not read here.
func devTD3Member(block *btcutil.Block) (*btcutil.Tx, error) {
	txs := block.Transactions()
	if block.Height() != devTD3Height || len(txs) != 2 || !IsCoinBase(txs[0]) ||
		txs[0].MsgTx().IsNativeXAP() || IsCoinBase(txs[1]) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	if err := checkDevTD3Shape(txs[1].MsgTx()); err != nil {
		return nil, err
	}
	return txs[1], nil
}

func checkDevTD3Shape(tx *wire.MsgTx) error {
	_, err := devTD3RouteOf(tx)
	return err
}

// devTD3RouteOf is the existing closed admission, archive and rollback
// boundary. All three still require the exact Gas-only fixture basket.
func devTD3RouteOf(tx *wire.MsgTx) (devTD3Route, error) {
	if tx == nil || len(tx.TxOut) != 1 || tx.TxOut[0] == nil || !devTD3GasOnlyBasket(tx.TxOut[0].Assets) {
		return 0, wire.ErrInvalidNativeXAPFrame
	}
	return readDevTD3RouteShape(tx)
}

func devTD3GasOnlyBasket(assets wire.TxAssets) bool {
	return len(assets) == 1 && xwire.XAPCode(assets[0].Name) == "gas" && assets[0].BindingSat == 0
}

// readDevTD3RouteShape shares the literal input, output and target checks.
// BTC's development template can check an ordinary basket here without
// changing the set admitted by devTD3RouteOf.
func readDevTD3RouteShape(tx *wire.MsgTx) (devTD3Route, error) {
	if tx == nil || !tx.IsNativeXAP() || tx.IsNativeXAPSemiSpend() || IsAnchorTx(tx) || tx.Version != wire.TxVersion ||
		len(tx.TxIn) != 1 || tx.TxIn[0] == nil || !validStoredNativeTKey(tx.TxIn[0].PreviousOutPoint) ||
		len(tx.TxOut) != 1 || tx.TxOut[0] == nil {
		return 0, wire.ErrInvalidNativeXAPFrame
	}
	ctx, _, _ := tx.NativeXAPFields()
	out := tx.TxOut[0]
	if ctx.ExecChain != ([2]byte{1, 2}) || out.Value != 0 || out.SAssets != nil || len(out.Assets) == 0 ||
		!txscript.IsUnspendable(out.PkScript) {
		return 0, wire.ErrInvalidNativeXAPFrame
	}
	exports, _, err := scommon.ClassifyNativeXAPDescends(tx, nil)
	if err != nil || len(exports) != 1 || exports[0].Vout != 0 || exports[0].Mode != 0 {
		return 0, wire.ErrInvalidNativeXAPFrame
	}
	d := exports[0].Descend
	switch devTD3Route(d.Destination) {
	case devTD3BTCRoute:
		if _, err := readNativeXAPBTCDescendTarget(out.PkScript, d.Destination); err != nil {
			return 0, wire.ErrInvalidNativeXAPFrame
		}
		return devTD3BTCRoute, nil
	case devTD3ETHRoute:
		pay := d.PayScript
		if devTD3GasOnlyBasket(out.Assets) && len(pay) == 21 && pay[0] == 0x01 && [20]byte(pay[1:]) != ([20]byte{}) {
			return devTD3ETHRoute, nil // no BTC outpoint, only the exact EOA lock
		}
	}
	return 0, wire.ErrInvalidNativeXAPFrame
}

const devASCENDChainBTCForTD3 = 2 // Bitcoin / RegNet

func (r *devTD3Record) matchesBlock(block *btcutil.Block, member *btcutil.Tx) bool {
	raw, err := block.Bytes()
	return err == nil && r.block == *block.Hash() && r.parent == block.MsgBlock().Header.PrevBlock &&
		r.spend == *member.Hash() && r.witness == *member.WitnessHash() && r.rawHash == chainhash.HashH(raw) &&
		member.MsgTx().TxIn[0].PreviousOutPoint == (wire.OutPoint{Hash: r.registration})
}

// dbDevTD3Origin verifies the canonical h33 R and its actual direct h34
// successor. This is an archive check, never a live existence claim for R.
func (b *BlockChain) dbDevTD3Origin(dbTx database.Tx, parent *blockNode,
	host, id chainhash.Hash) (*devBTCNativeMOperation, error) {
	m := b.devBTCNativeM
	if m == nil || m.mode != devBTCNativeTMode || m.firstHeight != devBTCNativeStockPOSV2Height ||
		m.version != wire.TxVersion || parent == nil || parent.height != devTD3Height-1 || parent.parent == nil {
		return nil, errDevBTCNativeMUnavailable
	}
	if err := m.requireDevBTCNativeRawScope(dbTx); err != nil {
		return nil, err
	}
	bucket := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
	r, err := dbReadDevBTCNativeMReceipt(bucket, host, m.mode)
	if err != nil {
		return nil, err
	}
	owner := parent.parent
	if r == nil || r.mode != m.mode || r.id != id || r.slot != 1 || r.height != owner.height ||
		r.block != owner.hash || !r.onParentBranch(parent) || len(r.origin.spends) != 1 {
		return nil, errDevBTCNativeMUnavailable
	}
	child, err := dbFetchOwnedDevBTCNativeMBlock(dbTx, &parent.hash)
	if err != nil || child.MsgBlock().Header.PrevBlock != owner.hash || *child.Hash() != parent.hash {
		return nil, devBTCNativeMCorruption("native T D3 R successor differs from the actual archive")
	}
	archived, err := dbFetchOwnedDevBTCNativeMBlock(dbTx, &owner.hash)
	if err != nil {
		return nil, err
	}
	archived.SetHeight(owner.height)
	if len(archived.Transactions()) != 2 || !IsAnchorTx(archived.MsgBlock().Transactions[1]) {
		return nil, devBTCNativeMCorruption("native T D3 origin does not have the exact archived FE slot")
	}
	plan, err := b.dbCommittedDevBTCNativeM(dbTx, owner, archived, false)
	if err != nil {
		return nil, err
	}
	op := plan.nativeMAt(int(r.slot))
	if op == nil || len(op.outputs) != 1 || op.outputs[0] == nil || op.receipt.id != r.id || op.receipt.origin.host != host {
		return nil, devBTCNativeMCorruption("native T D3 origin does not match its R")
	}
	return op, nil
}

func encodeDevTD3Undo(stxo SpentTxOut) ([]byte, error) {
	if !stxo.NativeT || stxo.SAssets != nil || stxo.Height != devTD3Height-2 || stxo.IsCoinBase || stxo.Amount != 0 {
		return nil, devBTCNativeMCorruption("native T D3 requires its exact typed R:0 undo")
	}
	return serializeNativeTSpendJournal([]SpentTxOut{stxo})
}

// Decode the exact singleton modern journal only under the matching T
// commit. Any other input uses the existing codec and can never yield NativeT.
func dbReadDevTD3Undo(dbTx database.Tx, block *btcutil.Block, raw []byte, modern bool) ([]SpentTxOut, error) {
	member, err := devTD3Member(block)
	if err != nil || !modern || !dbDevBTCNativeTStorage(dbTx) {
		return nil, devBTCNativeMCorruption("native T D3 has no exact modern journal lane")
	}
	route, err := devTD3RouteOf(member.MsgTx())
	if err != nil {
		return nil, err
	}
	r, err := dbReadDevTD3Record(dbTx, *member.Hash(), route)
	if err != nil {
		return nil, err
	}
	if r == nil || !r.matchesBlock(block, member) || r.undoHash != chainhash.HashH(raw) {
		return nil, devBTCNativeMCorruption("native T D3 journal and commit differ")
	}
	rows, err := deserializeNativeTSpendJournal(raw, []*wire.MsgTx{member.MsgTx()})
	if err != nil || len(rows) != 1 {
		return nil, devBTCNativeMCorruption("native T D3 journal lost its flagged R birth")
	}
	if _, err := encodeDevTD3Undo(rows[0]); err != nil {
		return nil, err
	}
	return rows, nil
}

type devTD3Commit struct {
	record devTD3Record
	view   *UtxoViewpoint
	undo   []byte
	route  devTD3Route
}

func (c *devTD3Commit) put(dbTx database.Tx) error {
	bucket := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
	scope := append([]byte{devBTCNativeTProfileTag}, c.record.scope[:]...)
	if c.route.prefix() == "" || bucket == nil || !bytes.Equal(bucket.Get(devBTCNativeMScopeKey), scope) || dbHasDevTD3Record(dbTx) ||
		c.record.undoHash != chainhash.HashH(c.undo) {
		return devBTCNativeMCorruption("native T D3 commit scope or undo changed")
	}
	if err := bucket.Put(devTD3Key(c.record.spend, c.route), c.record.bytes()); err != nil {
		return err
	}
	journal := dbTx.Metadata().Bucket(spendJournalBucketName)
	if journal == nil {
		return devBTCNativeMCorruption("missing native T D3 journal bucket")
	}
	if err := journal.Put(c.record.block[:], c.undo); err != nil {
		return err
	}
	return journal.Put(spendJournalAssetsKey(&c.record.block), []byte{1})
}

func (b *BlockChain) dbCheckDevTD3Commit(dbTx database.Tx, node *blockNode, block *btcutil.Block) error {
	_, err := b.dbCheckedDevTD3Record(dbTx, node, block)
	return err
}

// dbCheckedDevTD3Record keeps the existing commit check as the only restart
// authority. The record is returned only after every existing check succeeds.
func (b *BlockChain) dbCheckedDevTD3Record(dbTx database.Tx, node *blockNode, block *btcutil.Block) (*devTD3Record, error) {
	return b.dbCheckedDevTD3RecordAt(dbTx, node, block, nil)
}

func (b *BlockChain) dbCheckedDevTD3RecordAt(dbTx database.Tx, node *blockNode, block *btcutil.Block,
	detachView *UtxoViewpoint) (*devTD3Record, error) {
	if node == nil || node.parent == nil || node.height != devTD3Height || !b.bestChain.Contains(node) ||
		*block.Hash() != node.hash || block.MsgBlock().Header.PrevBlock != node.parent.hash {
		return nil, devBTCNativeMCorruption("native T D3 block is not its canonical occurrence")
	}
	indexed, err := dbFetchHashByHeight(dbTx, node.height)
	if err != nil || indexed == nil || *indexed != node.hash {
		return nil, devBTCNativeMCorruption("native T D3 canonical height does not match its block")
	}
	member, err := devTD3Member(block)
	if err != nil {
		return nil, err
	}
	route, err := devTD3RouteOf(member.MsgTx())
	if err != nil || route != b.devBTCNativeM.tD3Route() {
		return nil, devBTCNativeMCorruption("canonical native T D3 block belongs to another route")
	}
	r, err := dbReadDevTD3Record(dbTx, *member.Hash(), route)
	if err != nil {
		return nil, err
	}
	m := b.devBTCNativeM
	ctx, _, _ := member.MsgTx().NativeXAPFields()
	if r == nil || m == nil || r.scope != m.scope || r.parent != node.parent.hash || ctx != m.target || !r.matchesBlock(block, member) {
		return nil, devBTCNativeMCorruption("canonical native T D3 block lacks its exact commit")
	}
	op, err := b.dbDevTD3Origin(dbTx, node.parent, r.host, r.registration)
	if err != nil {
		return nil, err
	}
	stxos, err := dbFetchSpendJournalEntry(dbTx, block)
	if err != nil {
		return nil, err
	}
	if len(stxos) != 1 {
		return nil, devBTCNativeMCorruption("canonical native T D3 undo lacks its exact R")
	}
	got, a := encodeDevTD3Undo(stxos[0])
	want, c := serializeStoredNativeT(op.outputs[0], op.receipt.height, false)
	if a != nil || c != nil || !bytes.Equal(got, want) {
		return nil, devBTCNativeMCorruption("canonical native T D3 typed undo differs from R:0")
	}
	utxos := dbTx.Metadata().Bucket(utxoSetBucketName)
	if utxos == nil {
		return nil, devBTCNativeMCorruption("missing native T D3 UTXO bucket")
	}
	if detachView != nil && *detachView.BestHash() != node.hash {
		return nil, devBTCNativeMCorruption("native T D3 detach view is not at the spend")
	}
	for _, id := range [2]wire.OutPoint{op.receipt.outpoint(), {Hash: r.spend}} {
		raw, err := nativeXAPRawUTXOAtCut(dbTx, utxos, id, detachView, m)
		if err != nil {
			return nil, err
		}
		if raw != nil {
			return nil, devBTCNativeMCorruption("native T D3 R was not debited or export has a local UTXO")
		}
	}
	return r, nil
}

func dbDeleteDevTD3Record(dbTx database.Tx, member *btcutil.Tx) error {
	route, err := devTD3RouteOf(member.MsgTx())
	if err != nil {
		return err
	}
	r, err := dbReadDevTD3Record(dbTx, *member.Hash(), route)
	if err != nil {
		return err
	}
	if r == nil {
		return devBTCNativeMCorruption("cannot remove a missing native T D3 commit")
	}
	return dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket).Delete(devTD3Key(r.spend, route))
}
