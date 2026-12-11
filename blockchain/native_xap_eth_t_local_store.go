package blockchain

import (
	"bytes"
	"encoding/hex"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	chainidentity "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/btcec/ecdsa"
	"github.com/sat20-labs/satoshinet/btcec/schnorr"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

const (
	devETHNativeTLocalHeight        = devETHNativeStockNativeHeight + 2
	devETHNativeTLocalFundingHeight = devBTCNativeStockPOSV2Height - 1
	devETHNativeTLocalLimit         = 32 << 10
	devETHNativeTLocalRowLen        = 1 + 9*chainhash.HashSize
)

// This isolated journal lane is separate from both the ETH arrival receipt
// buckets and the existing T D3 markers. Nothing here enrolls a writer.
var (
	devETHNativeTLocalBucket = []byte("dev-xap-eth-t-local-spend-v1")
	devETHNativeTLocalKey    = []byte("committed")
)

type devETHNativeTLocalRecord struct {
	scope, block, parent, host, registration, spend, witness, rawHash, undoHash chainhash.Hash
}

func (r devETHNativeTLocalRecord) encode() []byte {
	raw := make([]byte, 1, devETHNativeTLocalRowLen)
	raw[0] = 1
	for _, h := range [...]chainhash.Hash{r.scope, r.block, r.parent, r.host, r.registration,
		r.spend, r.witness, r.rawHash, r.undoHash} {
		raw = append(raw, h[:]...)
	}
	return raw
}

// The existing paired binders seal the two buckets together. This picks
// the local journal lane from that durable scope even if its h37 commit
// marker is damaged or missing; old standalone BTC T/D3 scopes stay separate.
func dbDevETHNativeTLocalScope(dbTx database.Tx) (chainhash.Hash, bool) {
	var scope chainhash.Hash
	c := dbTx.Metadata().Bucket(devXAPCombinedBucket)
	n := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
	if c == nil || n == nil {
		return scope, false
	}
	raw := n.Get(devBTCNativeMScopeKey)
	if len(raw) != 1+chainhash.HashSize || raw[0] != devBTCNativeTProfileTag {
		return scope, false
	}
	copy(scope[:], raw[1:])
	pair := chainhash.HashH(append([]byte("native-eth-t-pair-combined/v1:"), scope[:]...))
	return scope, scope != (chainhash.Hash{}) && bytes.Equal(c.Get(devXAPCombinedScope), pair[:])
}

func devETHNativeTLocalBlockSlot(block *btcutil.Block) bool {
	return block != nil && block.Height() == devETHNativeTLocalHeight && hasNativeXAPBlockTxs(block.MsgBlock())
}

func (b *BlockChain) isDevETHNativeTLocalBlock(block *btcutil.Block) bool {
	return b.DevETHNativeTRegistrationEnabled() && devETHNativeTLocalBlockSlot(block)
}

func dbReadDevETHNativeTLocalRecord(dbTx database.Tx) (*devETHNativeTLocalRecord, error) {
	bucket := dbTx.Metadata().Bucket(devETHNativeTLocalBucket)
	if bucket == nil {
		return nil, nil
	}
	cur := bucket.Cursor()
	if !cur.First() || !bytes.Equal(cur.Key(), devETHNativeTLocalKey) {
		return nil, devBTCNativeMCorruption("missing exact native ETH T local spend record")
	}
	raw := cur.Value()
	if len(raw) != devETHNativeTLocalRowLen || raw[0] != 1 {
		return nil, devBTCNativeMCorruption("malformed native ETH T local spend record")
	}
	r := new(devETHNativeTLocalRecord)
	for i, to := range [...]*chainhash.Hash{&r.scope, &r.block, &r.parent, &r.host, &r.registration,
		&r.spend, &r.witness, &r.rawHash, &r.undoHash} {
		copy(to[:], raw[1+i*chainhash.HashSize:1+(i+1)*chainhash.HashSize])
		if *to == (chainhash.Hash{}) {
			return nil, devBTCNativeMCorruption("empty digest or identity in native ETH T local spend record")
		}
	}
	if cur.Next() || r.block == r.parent || r.registration == r.spend || r.spend == r.witness {
		return nil, devBTCNativeMCorruption("ambiguous native ETH T local spend record")
	}
	return r, nil
}

func devETHNativeTLocalP2TR(script []byte) bool {
	if !txscript.IsPayToTaproot(script) {
		return false
	}
	_, err := schnorr.ParsePubKey(script[2:])
	return err == nil
}

func devETHNativeTLocalPlain(out *wire.TxOut) bool {
	if out == nil || out.Value <= 0 || len(out.Assets) != 0 || out.SAssets != nil ||
		!devETHNativeTLocalP2TR(out.PkScript) {
		return false
	}
	_, ok := addNativeXAPSatValue(0, out.Value)
	return ok
}

// This isolated fixture reuses ordinary transparent Full with a zero GAS
// debit. The node separately enforces the actual sats network fee. No D3
// output, extra fee, proof tail, or mint is admitted.
func devETHNativeTLocalShape(tx *wire.MsgTx) error {
	if tx == nil || !tx.IsNativeXAP() || tx.IsNativeXAPSemiSpend() || tx.Version != wire.TxVersion ||
		len(tx.TxIn) != 2 || len(tx.TxOut) != 2 || tx.TxIn[0] == nil || tx.TxIn[1] == nil {
		return wire.ErrInvalidNativeXAPFrame
	}
	r, funding := tx.TxIn[0].PreviousOutPoint, tx.TxIn[1].PreviousOutPoint
	if !validStoredNativeTKey(r) || funding.Hash == (chainhash.Hash{}) || funding.Hash == r.Hash ||
		funding.Index != 1 {
		return wire.ErrInvalidNativeXAPFrame
	}
	for _, in := range tx.TxIn {
		if len(in.SignatureScript) != 0 || len(in.Witness) != 1 {
			return wire.ErrInvalidNativeXAPFrame
		}
		sig := in.Witness[0]
		if len(sig) != schnorr.SignatureSize &&
			(len(sig) != schnorr.SignatureSize+1 || sig[schnorr.SignatureSize] != byte(txscript.SigHashAll)) {
			return wire.ErrInvalidNativeXAPFrame
		}
	}
	out := tx.TxOut[0]
	if out == nil || out.Value != 0 || out.SAssets != nil || len(out.Assets) != 2 ||
		!devETHNativeTLocalP2TR(out.PkScript) || !devETHNativeTLocalPlain(tx.TxOut[1]) {
		return wire.ErrInvalidNativeXAPFrame
	}
	if _, err := wire.EncodeNativeXAPBTCInboundTOutput(out, devETHNativeTLocalLimit); err != nil {
		return err
	}
	_, terms, _ := tx.NativeXAPFields()
	if !bytes.Equal(terms, []byte{0, 0, 0}) {
		return wire.ErrInvalidNativeXAPFrame
	}
	return nil
}

func devETHNativeTLocalMember(block *btcutil.Block) (*btcutil.Tx, error) {
	if block == nil || block.Height() != devETHNativeTLocalHeight {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	txs := block.MsgBlock().Transactions
	if len(txs) != 2 || txs[0] == nil || txs[0].IsNativeXAP() || !IsCoinBaseTx(txs[0]) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	if err := devETHNativeTLocalShape(txs[1]); err != nil {
		return nil, err
	}
	return block.Transactions()[1], nil
}

// The PoS witness commitment excludes the extra approval signature. Reuse
// the actual approval message/DER rules, not just the two block roots or the
// producer: h36's producer is not its approving stock Bootstrap.
func (b *BlockChain) checkDevETHNativeTLocalApproval(block *btcutil.Block, height int32) error {
	if !b.DevETHNativeTRegistrationEnabled() || block == nil || block.Height() != height {
		return errDevBTCNativeMUnavailable
	}
	txs := block.MsgBlock().Transactions
	if len(txs) == 0 || txs[0] == nil || len(txs[0].TxIn) != 1 || txs[0].TxIn[0] == nil ||
		!IsCoinBaseTx(txs[0]) || CalcMerkleRoot(block.Transactions(), false) != block.MsgBlock().Header.MerkleRoot {
		return devBTCNativeMCorruption("native ETH T local spend block has no exact coinbase or transaction root")
	}
	if err := ValidatePOSWitnessCommitment(block, false); err != nil {
		return err
	}
	w := txs[0].TxIn[0].Witness
	if len(w) != 2 || len(w[1]) == 0 || len(w[1]) > sindexer.MaxPOSApprovalSignatureSize {
		return devBTCNativeMCorruption("native ETH T local spend has no complete Bootstrap approval")
	}
	stock := chainidentity.GetBootstrapPubKey()
	key, err := hex.DecodeString(stock)
	if err != nil || len(key) != 33 || hex.EncodeToString(key) != stock {
		return errDevBTCNativeMUnavailable
	}
	pub, err := secp256k1.ParsePubKey(key)
	if err != nil {
		return errDevBTCNativeMUnavailable
	}
	sig, err := ecdsa.ParseDERSignature(w[1])
	if err != nil || !bytes.Equal(sig.Serialize(), w[1]) ||
		!sindexer.VerifyMessage(pub, sindexer.POSApprovalMessage(b.chainParams.Net, height, *block.Hash()), sig) {
		return devBTCNativeMCorruption("native ETH T local spend has an invalid Bootstrap approval")
	}
	return nil
}

func (b *BlockChain) dbDevETHNativeTLocalOrigin(dbTx database.Tx, parent *blockNode,
	host, registration chainhash.Hash) (*devBTCNativeMOperation, error) {

	if !b.DevETHNativeTRegistrationEnabled() || parent == nil || parent.parent == nil ||
		parent.height != devETHNativeTLocalHeight-1 || !b.bestChain.Contains(parent) ||
		host == (chainhash.Hash{}) || registration == (chainhash.Hash{}) {
		return nil, errDevBTCNativeMUnavailable
	}
	if err := b.checkDevETHNativeTPairSeal(dbTx, false); err != nil {
		return nil, err
	}
	birth := parent.parent
	if err := b.dbCheckDevETHNativeTSuccessor(dbTx, birth, parent); err != nil {
		return nil, err
	}
	child, err := dbFetchOwnedDevBTCNativeMBlock(dbTx, &parent.hash)
	if err != nil {
		return nil, err
	}
	child.SetHeight(parent.height)
	if *child.Hash() != parent.hash || child.MsgBlock().Header.PrevBlock != birth.hash {
		return nil, devBTCNativeMCorruption("native ETH T local spend parent bytes changed")
	}
	if err := b.checkDevETHNativeTLocalApproval(child, parent.height); err != nil {
		return nil, err
	}
	block, err := dbFetchOwnedDevBTCNativeMBlock(dbTx, &birth.hash)
	if err != nil {
		return nil, err
	}
	block.SetHeight(birth.height)
	if err := b.checkDevETHNativeTLocalApproval(block, birth.height); err != nil {
		return nil, err
	}
	plan, err := b.dbCommittedDevBTCNativeM(dbTx, birth, block, false)
	if err != nil {
		return nil, err
	}
	if plan == nil || len(plan.nativeM) != 1 {
		return nil, devBTCNativeMCorruption("native ETH T local spend lacks its archived registration")
	}
	op := plan.nativeMAt(1)
	if op == nil || len(op.outputs) != 1 || op.outputs[0] == nil || len(op.outputs[0].Assets) != 2 || op.receipt.id != registration ||
		op.receipt.origin.host != host || op.receipt.mode != devETHNativeTMode || !op.receipt.onParentBranch(parent) {
		return nil, errDevBTCNativeMUnavailable
	}
	return op, nil
}

func (b *BlockChain) checkDevETHNativeTLocalFunding(dbTx database.Tx, parent *blockNode,
	id wire.OutPoint, funding SpentTxOut) error {

	out := &wire.TxOut{Value: funding.Amount, PkScript: funding.PkScript, Assets: funding.Assets, SAssets: funding.SAssets}
	if parent == nil || parent.height != devETHNativeTLocalHeight-1 || funding.NativeT ||
		funding.Height != devETHNativeTLocalFundingHeight || funding.IsCoinBase || id.Index != 1 ||
		!devETHNativeTLocalPlain(out) {
		return devBTCNativeMCorruption("native ETH T local spend lacks actual ordinary h31 sats funding")
	}
	// The existing stock warm-up places its actual signed ordinary spend
	// at h31 slot 1. Its optional P2TR payout belongs to literal vout 1;
	// it is not a subsidy or a synthetic balance. Do not use today's UTXO
	// as a substitute for the original output when checking cold undo.
	owner := parent.Ancestor(funding.Height)
	if owner == nil || owner.parent == nil {
		return devBTCNativeMCorruption("native ETH T local funding is not in the parent ancestry")
	}
	block, err := dbFetchOwnedDevBTCNativeMBlock(dbTx, &owner.hash)
	if err != nil {
		return err
	}
	txs := block.MsgBlock().Transactions
	if *block.Hash() != owner.hash || block.MsgBlock().Header.PrevBlock != owner.parent.hash ||
		len(txs) != 2 || txs[0] == nil || txs[1] == nil || !IsCoinBaseTx(txs[0]) ||
		CalcMerkleRoot(block.Transactions(), false) != block.MsgBlock().Header.MerkleRoot {
		return devBTCNativeMCorruption("native ETH T local funding raw block is not its canonical block")
	}
	tx := txs[1]
	if tx.IsNativeXAP() || IsCoinBaseTx(tx) || tx.TxHash() != id.Hash || len(tx.TxOut) != 2 {
		return devBTCNativeMCorruption("native ETH T local funding does not match the actual signed h31 slot")
	}
	actual := tx.TxOut[1]
	if !devETHNativeTLocalPlain(actual) || actual.Value != funding.Amount ||
		!bytes.Equal(actual.PkScript, funding.PkScript) {
		return devBTCNativeMCorruption("native ETH T local funding differs from the original output")
	}
	return nil
}

// Preserve stock reverse vin serialization: ordinary funding first, then
// the existing v3 T row for vin 0. Only this exact lane may decode the pair.
func encodeDevETHNativeTLocalUndo(stxos []SpentTxOut) ([]byte, error) {
	if len(stxos) != 2 || !stxos[0].NativeT || stxos[0].Height != devETHNativeStockNativeHeight ||
		stxos[0].IsCoinBase || stxos[0].SAssets != nil || stxos[0].Amount != 0 ||
		len(stxos[0].Assets) != 2 || stxos[1].NativeT || stxos[1].IsCoinBase ||
		stxos[1].Height != devETHNativeTLocalFundingHeight ||
		!devETHNativeTLocalPlain(&wire.TxOut{Value: stxos[1].Amount, PkScript: stxos[1].PkScript,
			Assets: stxos[1].Assets, SAssets: stxos[1].SAssets}) {
		return nil, devBTCNativeMCorruption("native ETH T local spend undo is not its exact two inputs")
	}
	return serializeNativeTSpendJournal(stxos)
}

func decodeDevETHNativeTLocalUndo(raw []byte, member *wire.MsgTx) ([]SpentTxOut, error) {
	if len(raw) == 0 || len(raw) > devETHNativeTLocalLimit {
		return nil, devBTCNativeMCorruption("native ETH T local spend undo is absent or oversized")
	}
	stxos, err := deserializeNativeTSpendJournal(raw, []*wire.MsgTx{member})
	if err != nil {
		return nil, devBTCNativeMCorruption("native ETH T local spend cannot decode its complete undo")
	}
	exact, err := encodeDevETHNativeTLocalUndo(stxos)
	if err != nil || !bytes.Equal(exact, raw) {
		return nil, devBTCNativeMCorruption("native ETH T local spend undo is noncanonical")
	}
	return stxos, nil
}

// This is an archive-only read. The exact stored member, approved block and
// both literal previous outputs are required even if R is no longer unspent.
// A missing marker cannot be repaired or interpreted as a D3/legacy spend.
func (b *BlockChain) dbCheckDevETHNativeTLocalCommit(dbTx database.Tx, node *blockNode,
	block *btcutil.Block) ([]SpentTxOut, error) {

	if !b.DevETHNativeTRegistrationEnabled() || node == nil || node.parent == nil ||
		node.height != devETHNativeTLocalHeight || !b.bestChain.Contains(node) || block == nil ||
		*block.Hash() != node.hash || block.MsgBlock().Header.PrevBlock != node.parent.hash {
		return nil, errDevBTCNativeMUnavailable
	}
	m := b.devBTCNativeM
	r, err := dbReadDevETHNativeTLocalRecord(dbTx)
	if err != nil {
		return nil, err
	}
	if r == nil || r.scope != m.scope || r.block != node.hash || r.parent != node.parent.hash {
		return nil, devBTCNativeMCorruption("native ETH T local spend is missing its scoped commit")
	}
	indexed, err := dbFetchHashByHeight(dbTx, node.height)
	if err != nil {
		return nil, err
	}
	if indexed == nil || *indexed != r.block {
		return nil, devBTCNativeMCorruption("native ETH T local spend is not the actual canonical occurrence")
	}
	member, err := devETHNativeTLocalMember(block)
	if err != nil {
		return nil, err
	}
	ctx, _, _ := member.MsgTx().NativeXAPFields()
	if ctx != m.target || !r.matchesBlock(block, member) {
		return nil, devBTCNativeMCorruption("native ETH T local spend approved raw member differs from its commit")
	}
	if err := b.checkDevETHNativeTLocalApproval(block, node.height); err != nil {
		return nil, err
	}
	bucket := dbTx.Metadata().Bucket(spendJournalBucketName)
	if bucket == nil || !bytes.Equal(bucket.Get(spendJournalAssetsKey(&r.block)), []byte{1}) {
		return nil, devBTCNativeMCorruption("missing modern native ETH T local spend undo")
	}
	stxos, err := dbReadDevETHNativeTLocalUndo(dbTx, block, bucket.Get(r.block[:]), true)
	if err != nil {
		return nil, err
	}
	op, err := b.dbDevETHNativeTLocalOrigin(dbTx, node.parent, r.host, r.registration)
	if err != nil {
		return nil, err
	}
	got, a := serializeStoredNativeT(&wire.TxOut{Value: stxos[0].Amount, PkScript: stxos[0].PkScript, Assets: stxos[0].Assets},
		stxos[0].Height, false)
	want, c := serializeStoredNativeT(op.outputs[0], op.receipt.height, false)
	if a != nil || c != nil || !bytes.Equal(got, want) {
		return nil, devBTCNativeMCorruption("native ETH T local undo does not restore the actual R")
	}
	if err := b.checkDevETHNativeTLocalFunding(dbTx, node.parent, member.MsgTx().TxIn[1].PreviousOutPoint, stxos[1]); err != nil {
		return nil, err
	}
	fee, err := devMToTSatFee(member.MsgTx(), stxos[1].Amount)
	if err != nil {
		return nil, err
	}
	if err := b.checkDevETHNativeTLocalCoinbase(block, fee, nativeXAPJournalPrevouts(stxos)); err != nil {
		return nil, err
	}
	return stxos, nil
}

func (b *BlockChain) checkDevETHNativeTLocalCoinbase(block *btcutil.Block, fee int64, previous []*wire.TxOut) error {
	member, err := devETHNativeTLocalMember(block)
	if err != nil {
		return err
	}
	// Historical journal validation uses the containing height, never the
	// current tip's tariff. This lane admits only actual sats payment.
	if err := checkNativeXAPSatsNetworkFee(member.MsgTx(), previous, uint64(block.Height()), fee); err != nil {
		return err
	}
	reward, ok := addNativeXAPSatValue(CalcBlockSubsidy(block.Height(), b.chainParams), fee)
	if !ok || fee <= 0 {
		return ruleError(ErrBadCoinbaseValue, "native ETH T local spend coinbase reward is out of range")
	}
	coinbase := block.MsgBlock().Transactions[0]
	if err := checkCoinbaseFees(coinbase, reward, nil); err != nil {
		return err
	}
	var payout int64
	for _, out := range coinbase.TxOut {
		payout, ok = addNativeXAPSatValue(payout, out.Value)
		if !ok {
			return ruleError(ErrBadCoinbaseValue, "native ETH T local spend coinbase payout is out of range")
		}
	}
	if payout != reward {
		return ruleError(ErrBadCoinbaseValue, "native ETH T local spend must pay the exact subsidy and actual sats fee")
	}
	return nil
}

func (r devETHNativeTLocalRecord) matchesBlock(block *btcutil.Block, member *btcutil.Tx) bool {
	if *block.Hash() != r.block || block.MsgBlock().Header.PrevBlock != r.parent ||
		*member.Hash() != r.spend || *member.WitnessHash() != r.witness ||
		member.MsgTx().TxIn[0].PreviousOutPoint != (wire.OutPoint{Hash: r.registration}) {
		return false
	}
	literal, err := block.Bytes()
	return err == nil && chainhash.HashH(literal) == r.rawHash
}

// The common spend-journal reader uses this before its broad D3 classifier.
// It needs no live chain pointer: exact scoped marker and canonical indexed
// block must already exist. Detached/stored-only candidates get no decoder.
func dbReadDevETHNativeTLocalUndo(dbTx database.Tx, block *btcutil.Block, raw []byte, modern bool) ([]SpentTxOut, error) {
	scope, paired := dbDevETHNativeTLocalScope(dbTx)
	member, err := devETHNativeTLocalMember(block)
	if err != nil || !paired || !modern {
		return nil, devBTCNativeMCorruption("native ETH T local spend has no exact modern journal lane")
	}
	r, err := dbReadDevETHNativeTLocalRecord(dbTx)
	if err != nil {
		return nil, err
	}
	if r == nil || r.scope != scope || !r.matchesBlock(block, member) || r.undoHash != chainhash.HashH(raw) {
		return nil, devBTCNativeMCorruption("native ETH T local spend journal does not match its scoped commit")
	}
	hash, err := dbFetchHashByHeight(dbTx, devETHNativeTLocalHeight)
	if err != nil {
		return nil, err
	}
	if hash == nil || *hash != r.block {
		return nil, devBTCNativeMCorruption("native ETH T local spend journal has no canonical block")
	}
	return decodeDevETHNativeTLocalUndo(raw, member.MsgTx())
}

// At the canonical cut both consumed inputs must be absent. N:0 remains a
// flagged local output until a separately implemented spend is accepted.
// Plain N:1 may be spent by an ordinary later block; check it at h37 itself.
func dbCheckDevETHNativeTLocalOutputs(dbTx database.Tx, block *btcutil.Block, checkPlain bool) error {
	return dbCheckDevETHNativeTLocalOutputsAt(dbTx, block, checkPlain, nil)
}

func dbCheckDevETHNativeTLocalOutputsAt(dbTx database.Tx, block *btcutil.Block, checkPlain bool, detachView *UtxoViewpoint) error {
	member, err := devETHNativeTLocalMember(block)
	if err != nil {
		return err
	}
	if detachView != nil && *detachView.BestHash() != *block.Hash() {
		return devBTCNativeMCorruption("native ETH T local spend detach view differs from canonical block")
	}
	u := dbTx.Metadata().Bucket(utxoSetBucketName)
	if u == nil {
		return devBTCNativeMCorruption("missing native ETH T local spend outputs bucket")
	}
	for _, in := range member.MsgTx().TxIn {
		raw, err := nativeXAPRawUTXOAtCut(dbTx, u, in.PreviousOutPoint, detachView, nil)
		if err != nil {
			return err
		}
		if raw != nil {
			return devBTCNativeMCorruption("native ETH T local spend input was not consumed")
		}
	}
	id := wire.OutPoint{Hash: *member.Hash()}
	want, err := serializeStoredNativeT(member.MsgTx().TxOut[0], block.Height(), false)
	if err != nil {
		return err
	}
	got, err := nativeXAPRawUTXOAtCut(dbTx, u, id, detachView, nil)
	if err != nil || !bytes.Equal(got, want) {
		return devBTCNativeMCorruption("native ETH T local spend result N:0 is absent or mismatched")
	}
	if checkPlain || detachView != nil {
		id.Index = 1
		want, err := serializeUtxoEntry(NewUtxoEntry(member.MsgTx().TxOut[1], block.Height(), false))
		if err != nil {
			return err
		}
		got, err := nativeXAPRawUTXOAtCut(dbTx, u, id, detachView, nil)
		if err != nil || !bytes.Equal(got, want) {
			return devBTCNativeMCorruption("native ETH T local spend ordinary change N:1 is absent or mismatched")
		}
	}
	return nil
}

type devETHNativeTLocalCommit struct {
	record devETHNativeTLocalRecord
	view   *UtxoViewpoint
	undo   []byte
}

func (c *devETHNativeTLocalCommit) put(dbTx database.Tx, block *btcutil.Block) error {
	meta := dbTx.Metadata()
	scope, paired := dbDevETHNativeTLocalScope(dbTx)
	journal := meta.Bucket(spendJournalBucketName)
	if !paired || scope != c.record.scope || journal == nil || meta.Bucket(devETHNativeTLocalBucket) != nil ||
		c.record.undoHash != chainhash.HashH(c.undo) {
		return devBTCNativeMCorruption("native ETH T local spend scope or undo changed during commit")
	}
	bucket, err := meta.CreateBucket(devETHNativeTLocalBucket)
	if err != nil {
		return err
	}
	if err := bucket.Put(devETHNativeTLocalKey, c.record.encode()); err != nil {
		return err
	}
	if err := journal.Put(c.record.block[:], c.undo); err != nil {
		return err
	}
	if err := journal.Put(spendJournalAssetsKey(&c.record.block), []byte{1}); err != nil {
		return err
	}
	return dbCheckDevETHNativeTLocalOutputs(dbTx, block, true)
}
