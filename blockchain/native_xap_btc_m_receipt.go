package blockchain

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"slices"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/wire"
)

var (
	devBTCNativeMReceiptBucket = []byte("devxapbtcnativem")
	devBTCNativeMScopeKey      = []byte("scope")
)

type devBTCNativeMOrigin struct {
	host, witness, block, parent chainhash.Hash
	point                        wire.OutPoint // original XAP P:n, not an SN entry
	height, slot, carrier        uint32
	spends                       []wire.OutPoint // exact/source-qualified ordered bonds
	cut                          devBTCNativeMSourceCut
	eth                          *devETHNativeTOrigin // nil for every BTC lane; no ETH witness ID
}

type devBTCNativeMSourceCut struct {
	epoch, tip chainhash.Hash
	height     uint32
}

func (o devBTCNativeMOrigin) valid() bool {
	var zero chainhash.Hash
	if o.host == zero || o.witness == zero || o.block == zero || o.parent == zero || o.parent == o.block ||
		o.point.Hash == zero || o.point.Hash == o.host || o.point.Index > 1 || o.height == 0 ||
		o.slot == 0 || o.slot >= 1<<16-1 || o.carrier >= 1<<18 ||
		o.cut.epoch == zero || o.cut.tip == zero || o.cut.height < o.height ||
		(o.cut.height == o.height && o.cut.tip != o.block) ||
		len(o.spends) == 0 || len(o.spends) > devBTCNativeMMaxSourceSpends {
		return false
	}
	seen := make(map[wire.OutPoint]struct{}, len(o.spends))
	for _, prev := range o.spends {
		if prev.Hash == zero || prev.Hash == o.host || prev.Index == math.MaxUint32 {
			return false
		}
		if _, duplicate := seen[prev]; duplicate {
			return false
		}
		seen[prev] = struct{}{}
	}
	return true
}

// Only the chain's canonical connect callback writes this receipt. H is the
// unique origin key; W never creates a second right after an origin reorg.
// R commits to the complete native output, so no duplicate output blob is kept.
type devBTCNativeMReceipt struct {
	origin            devBTCNativeMOrigin
	id, block, parent chainhash.Hash // registered R (and W=R), SN block and parent
	height            int32
	slot              uint32
	mode              wire.PrivacyMode
}

func (r devBTCNativeMReceipt) outpoint() wire.OutPoint { return wire.OutPoint{Hash: r.id, Index: 0} }

func (r devBTCNativeMReceipt) validOrigin() bool {
	if r.mode == devETHNativeTMode {
		return r.origin.validETH() && r.origin.eth.upstream.hash == r.parent &&
			r.height == devETHNativeStockNativeHeight && r.slot == 1
	}
	return r.origin.eth == nil && (r.mode != devBTCNativeTMode || len(r.origin.spends) == 1) && r.origin.valid()
}

func (r devBTCNativeMReceipt) matches(c devBTCNativeMCandidate, p *devXAPCombinedBlock) bool {
	return r.mode == c.mode && r.validOrigin() && r.origin.host == c.host && r.id == c.id &&
		r.block == p.hash && r.parent == p.parent && r.height == p.height && r.slot == c.slot
}

const (
	devBTCNativeMReceiptVersion = 2 // unpublished bonded-source metadata only
	devBTCNativeFReceiptVersion = 3 // same fields, distinct F creation-only profile
	devBTCNativeTReceiptVersion = 4 // same fields, exactly one literal bonded BTC input
	devBTCNativeFProfileTag     = 1 // F scope is tag + hash, not an M scope hash
	devBTCNativeMReceiptHead    = 1 + 9*chainhash.HashSize + 8*4
	devBTCNativeMPrevoutSize    = chainhash.HashSize + 4
	// Every literal BTC input has at least 36 outpoint + 1 script length
	// + 4 sequence bytes. This is a conservative physical-context bound,
	// not a new XAP proof topology or protocol cardinality rule.
	devBTCNativeMMaxSourceSpends = wire.MaxBlockPayload / 41
)

func (m *devBTCNativeMContext) dbScope() []byte {
	switch m.mode {
	case wire.PrivacyModeFull:
		return append([]byte{devBTCNativeFProfileTag}, m.scope[:]...)
	case devBTCNativeTMode, devETHNativeTMode:
		return append([]byte{devBTCNativeTProfileTag}, m.scope[:]...)
	default:
		return m.scope[:]
	}
}

// The constructor and each native commit pin the full scope value. Only
// typed UTXO codecs use this format selector; it cannot admit transactions.
func dbDevBTCNativeFStorage(dbTx database.Tx) bool {
	if dbTx == nil {
		return false
	}
	bucket := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
	if bucket == nil {
		return false
	}
	scope := bucket.Get(devBTCNativeMScopeKey)
	return len(scope) == 1+chainhash.HashSize && scope[0] == devBTCNativeFProfileTag &&
		([chainhash.HashSize]byte)(scope[1:]) != ([chainhash.HashSize]byte{})
}

func (m *devBTCNativeMContext) pinsDevBTCNativeRawScope() bool {
	return m != nil && (m.hasDevBTCNativeMStorage() || m.mode == wire.PrivacyModeFull || isDevNativeTArrival(m.mode))
}

func (m *devBTCNativeMContext) devBTCNativeRawScopeName() string {
	if m.hasDevBTCNativeMStorage() {
		return "native M explicit-slot profile"
	}
	if m != nil && m.mode == devETHNativeTMode {
		return "native ETH T pair"
	}
	if m != nil && m.mode == devBTCNativeTMode {
		return "native T"
	}
	return "native F"
}

func (m *devBTCNativeMContext) requireDevBTCNativeRawScope(dbTx database.Tx) error {
	if m.hasDevBTCNativeMStorage() {
		_, err := m.nativeMStorageForDB(dbTx)
		return err
	}
	bucket := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
	if !m.pinsDevBTCNativeRawScope() || bucket == nil || !bytes.Equal(bucket.Get(devBTCNativeMScopeKey), m.dbScope()) {
		return devBTCNativeMCorruption(m.devBTCNativeRawScopeName() + " approved data has no matching pinned profile")
	}
	return nil
}

// Called under chainLock after the final approval and scratch checks. Only
// genuinely new archival bytes can create the scoped profile, in the same DB
// write. A raw or indexed recovery can never repin an existing block.
func (b *BlockChain) dbStoreDevBTCNativeScopedBlock(dbTx database.Tx, parent *blockNode, block *btcutil.Block) error {
	m := b.devBTCNativeM
	if !m.pinsDevBTCNativeRawScope() || parent == nil || parent != b.bestChain.Tip() {
		return errDevBTCNativeMUnavailable
	}
	if _, err := m.nativeMStorageCodec(); err != nil {
		return err
	}
	meta := dbTx.Metadata()
	if meta.Bucket(devBTCNativeMReceiptBucket) != nil {
		if err := m.requireDevBTCNativeRawScope(dbTx); err != nil {
			return err
		}
		return dbStoreDevBTCNativeMBlock(dbTx, block)
	}
	have, err := dbTx.HasBlock(block.Hash())
	if err != nil {
		return err
	}
	profileName := m.devBTCNativeRawScopeName()
	if have {
		return devBTCNativeMCorruption("refusing to repin already stored " + profileName + " bytes")
	}
	consistent, err := chainhash.NewHash(dbFetchUtxoStateConsistency(dbTx))
	if err != nil {
		return devBTCNativeMCorruption("missing or malformed UTXO consistency point before " + profileName)
	}
	flush := b.index.LookupNode(consistent)
	if flush == nil || parent.Ancestor(flush.height) != flush {
		return devBTCNativeMCorruption("UTXO consistency point is not on the " + profileName + " parent branch")
	}
	bucket, err := meta.CreateBucket(devBTCNativeMReceiptBucket)
	if err != nil {
		return err
	}
	if err := bucket.Put(devBTCNativeMScopeKey, m.dbScope()); err != nil {
		return err
	}
	return dbTx.StoreBlock(block)
}

func devBTCNativeMReceiptKey(host chainhash.Hash) [2 + chainhash.HashSize]byte {
	key := [2 + chainhash.HashSize]byte{0, 2} // BTC/regtest
	copy(key[2:], host[:])
	return key
}

func devBTCNativeMSpendKey(universe [32]byte, prev wire.OutPoint) [1 + 32 + 2 + 1 + devBTCNativeMPrevoutSize]byte {
	// Different key prefix from H receipts and the scope key. This kind
	// specifically identifies a physically bonded XAP BTC prevout.
	var key [1 + 32 + 2 + 1 + devBTCNativeMPrevoutSize]byte
	key[0] = 1
	copy(key[1:33], universe[:])
	key[33], key[34], key[35] = 0, 2, 1 // BTC/regtest, physical bonded kind
	copy(key[36:], prev.Hash[:])
	binary.LittleEndian.PutUint32(key[36+chainhash.HashSize:], prev.Index)
	return key
}

func devBTCNativeReceiptVersion(mode wire.PrivacyMode) byte {
	switch mode {
	case wire.PrivacyModeSemi:
		return devBTCNativeMReceiptVersion
	case wire.PrivacyModeFull:
		return devBTCNativeFReceiptVersion
	case devBTCNativeTMode:
		return devBTCNativeTReceiptVersion
	case devETHNativeTMode:
		return devETHNativeTReceiptVersion
	default:
		return 0
	}
}

func (r devBTCNativeMReceipt) encode() []byte {
	if r.mode == devETHNativeTMode {
		return r.encodeETH()
	}
	raw := make([]byte, 1, devBTCNativeMReceiptHead+len(r.origin.spends)*devBTCNativeMPrevoutSize)
	raw[0] = devBTCNativeReceiptVersion(r.mode)
	for _, h := range [...]chainhash.Hash{r.origin.witness, r.origin.block, r.origin.parent, r.origin.point.Hash,
		r.id, r.block, r.parent, r.origin.cut.epoch, r.origin.cut.tip} {
		raw = append(raw, h[:]...)
	}
	for _, n := range [...]uint32{r.origin.height, r.origin.slot, r.origin.carrier, r.origin.point.Index,
		uint32(r.height), r.slot, r.origin.cut.height, uint32(len(r.origin.spends))} {
		raw = binary.LittleEndian.AppendUint32(raw, n)
	}
	for _, prev := range r.origin.spends {
		raw = append(raw, prev.Hash[:]...)
		raw = binary.LittleEndian.AppendUint32(raw, prev.Index)
	}
	return raw
}

func devBTCNativeMCorruption(why string) error {
	return database.Error{ErrorCode: database.ErrCorruption, Description: "BTC native M history: " + why}
}

func dbReadDevBTCNativeMReceipt(bucket database.Bucket, host chainhash.Hash, mode wire.PrivacyMode) (*devBTCNativeMReceipt, error) {
	if bucket == nil {
		return nil, nil
	}
	key := devNativeArrivalReceiptKey(host, mode)
	raw := bucket.Get(key[:])
	if raw == nil {
		return nil, nil
	}
	if mode == devETHNativeTMode {
		return decodeDevETHNativeTReceipt(raw, host)
	}
	version := devBTCNativeReceiptVersion(mode)
	if version == 0 || len(raw) < devBTCNativeMReceiptHead || raw[0] != version {
		return nil, devBTCNativeMCorruption("canonical receipt lacks the pinned bonded-source schema")
	}
	raw = raw[1:]
	r := devBTCNativeMReceipt{origin: devBTCNativeMOrigin{host: host}, mode: mode}
	for _, h := range [...]*chainhash.Hash{&r.origin.witness, &r.origin.block, &r.origin.parent, &r.origin.point.Hash,
		&r.id, &r.block, &r.parent, &r.origin.cut.epoch, &r.origin.cut.tip} {
		copy(h[:], raw[:chainhash.HashSize])
		raw = raw[chainhash.HashSize:]
	}
	r.origin.height = binary.LittleEndian.Uint32(raw)
	r.origin.slot = binary.LittleEndian.Uint32(raw[4:])
	r.origin.carrier = binary.LittleEndian.Uint32(raw[8:])
	r.origin.point.Index = binary.LittleEndian.Uint32(raw[12:])
	r.height = int32(binary.LittleEndian.Uint32(raw[16:]))
	r.slot = binary.LittleEndian.Uint32(raw[20:])
	r.origin.cut.height = binary.LittleEndian.Uint32(raw[24:])
	count := binary.LittleEndian.Uint32(raw[28:])
	raw = raw[32:]
	if count == 0 || count > devBTCNativeMMaxSourceSpends || (mode == devBTCNativeTMode && count != 1) ||
		len(raw) != int(count)*devBTCNativeMPrevoutSize {
		return nil, devBTCNativeMCorruption("truncated or noncanonical bonded-source manifest")
	}
	r.origin.spends = make([]wire.OutPoint, int(count))
	for i := range r.origin.spends {
		copy(r.origin.spends[i].Hash[:], raw[:chainhash.HashSize])
		r.origin.spends[i].Index = binary.LittleEndian.Uint32(raw[chainhash.HashSize:])
		raw = raw[devBTCNativeMPrevoutSize:]
	}
	var zero chainhash.Hash
	if !r.validOrigin() || r.id == zero || r.block == zero || r.parent == zero ||
		r.block == r.parent || r.height < 1 || r.slot == 0 {
		return nil, devBTCNativeMCorruption("invalid canonical receipt identity")
	}
	return &r, nil
}

// checkStartupDBScope is shared by the internal asset indexer startup fence
// and chain initialization. Both callers use a read-only DB snapshot.
func (s *devBTCNativeMStorage) checkStartupDBScope(dbTx database.Tx) error {
	meta := dbTx.Metadata()
	bucket := meta.Bucket(devBTCNativeMReceiptBucket)
	if bucket != nil && !bytes.Equal(bucket.Get(devBTCNativeMScopeKey), s.scope[:]) {
		return devBTCNativeMCorruption("native M explicit-slot development requires a separate database, not a legacy or different instance")
	}
	if meta.Get(chainStateKeyName) == nil {
		if bucket != nil {
			return devBTCNativeMCorruption("native M scope exists without its chain state")
		}
		return nil // a new database can initialize the configured genesis
	}
	// Check the actual retained genesis before any chainstate init,
	// replay or mutation. An old index is not migrated for this profile.
	index := meta.Bucket(heightIndexBucketName)
	if index == nil || meta.Bucket(blockIndexBucketName) == nil || !bytes.Equal(index.Get([]byte{0, 0, 0, 0}), s.snGenesis[:]) {
		return devBTCNativeMCorruption("native M explicit-slot database does not index its pinned genesis")
	}
	utxoVersion, journalVersion := meta.Get(utxoSetVersionKeyName), meta.Get(spendJournalVersionKeyName)
	if len(utxoVersion) != 4 || byteOrder.Uint32(utxoVersion) != latestUtxoSetBucketVersion ||
		len(journalVersion) != 4 || byteOrder.Uint32(journalVersion) != latestSpendJournalBucketVersion {
		return devBTCNativeMCorruption("native M explicit-slot development does not migrate an older database format")
	}
	raw, err := dbTx.FetchBlockHeader(&s.snGenesis)
	if err != nil {
		return err
	}
	var header wire.BlockHeader
	r := bytes.NewReader(raw)
	if err := header.Deserialize(r); err != nil || r.Len() != 0 || header.BlockHash() != s.snGenesis {
		return devBTCNativeMCorruption("native M explicit-slot database has a different genesis header")
	}
	return nil
}

func (b *BlockChain) checkDevBTCNativeMDBScope() error {
	return b.db.View(func(dbTx database.Tx) error {
		if m := b.devBTCNativeM; m.hasDevBTCNativeMStorage() {
			s, err := m.nativeMStorageCodec()
			if err != nil {
				return err
			}
			return s.checkStartupDBScope(dbTx)
		}
		bucket := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
		if bucket == nil {
			return nil
		}
		if b.devBTCNativeM == nil || !bytes.Equal(bucket.Get(devBTCNativeMScopeKey), b.devBTCNativeM.dbScope()) {
			return fmt.Errorf("native M database requires its pinned bonded-source profile; older receipts without a manifest cannot be activated")
		}
		return nil
	})
}

func (r devBTCNativeMReceipt) onParentBranch(parent *blockNode) bool {
	if parent == nil {
		return false
	}
	owner := parent.Ancestor(r.height)
	return owner != nil && owner.hash == r.block && owner.parent != nil && owner.parent.hash == r.parent
}

func (r devBTCNativeMReceipt) checkSpendOwnership(bucket database.Bucket, universe [32]byte) error {
	for _, prev := range r.origin.spends {
		key := devNativeArrivalSpendKey(universe, r.mode, prev)
		if !bytes.Equal(bucket.Get(key[:]), r.origin.host[:]) {
			return devBTCNativeMCorruption("missing or mismatched bonded-source owner")
		}
	}
	return nil
}

func checkDevBTCNativeMSpendUnowned(bucket database.Bucket, universe [32]byte, mode wire.PrivacyMode, parent *blockNode, prev wire.OutPoint) error {
	if bucket == nil {
		return nil
	}
	key := devNativeArrivalSpendKey(universe, mode, prev)
	value := bucket.Get(key[:])
	if value == nil {
		return nil
	}
	if len(value) != chainhash.HashSize {
		return devBTCNativeMCorruption("invalid bonded-source owner key")
	}
	var host chainhash.Hash
	copy(host[:], value)
	r, err := dbReadDevBTCNativeMReceipt(bucket, host, mode)
	if err != nil {
		return err
	}
	if r == nil || !slices.Contains(r.origin.spends, prev) || !r.onParentBranch(parent) {
		return devBTCNativeMCorruption("bonded-source owner is not the exact receipt on this parent branch")
	}
	if err := r.checkSpendOwnership(bucket, universe); err != nil {
		return err
	}
	// Foreign absence or mempool status is never authority to release
	// this claim. Only canonical SN undo removes the exact owner.
	if mode == devETHNativeTMode {
		return fmt.Errorf("%w: Ethereum virtual input already owned on this parent", errDevBTCNativeMUnavailable)
	}
	return fmt.Errorf("%w: Bitcoin bonded prevout already owned on this parent", errDevBTCNativeMUnavailable)
}

// The locked scratch check rejects before touching the live cache. The same
// absence is asserted again in the DB transaction that commits the output.
func (b *BlockChain) checkDevBTCNativeMUniqueness(parent *blockNode, p *devXAPCombinedBlock) error {
	if !p.hasNativeM() {
		return nil
	}
	return b.db.View(func(dbTx database.Tx) error {
		bucket := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
		m := b.devBTCNativeM
		universe := m.target.Universe
		if bucket != nil && !bytes.Equal(bucket.Get(devBTCNativeMScopeKey), m.dbScope()) {
			return devBTCNativeMCorruption("scope mismatch during native M preflight")
		}
		if m.mode == devETHNativeTMode && bucket == nil {
			return devBTCNativeMCorruption("missing sealed Ethereum T history")
		}
		if m.mode == devBTCNativeTMode && bucket == nil {
			// The same hash may have appeared while source preparation ran
			// unlocked. Never backfill its scope after that approval exists.
			have, err := dbTx.HasBlock(&p.hash)
			if err != nil {
				return err
			}
			if have {
				return m.requireDevBTCNativeRawScope(dbTx)
			}
		}
		utxos := dbTx.Metadata().Bucket(utxoSetBucketName)
		if utxos == nil {
			return devBTCNativeMCorruption("missing UTXO bucket")
		}
		seen := make(map[wire.OutPoint]struct{})
		for _, op := range p.nativeM {
			incoming := op.receipt
			r, err := dbReadDevBTCNativeMReceipt(bucket, incoming.origin.host, m.mode)
			if err != nil {
				return err
			}
			if r != nil {
				if !r.onParentBranch(parent) {
					return devBTCNativeMCorruption("existing receipt is not on the candidate parent branch")
				}
				if err := r.checkSpendOwnership(bucket, universe); err != nil {
					return err
				}
				// An otherwise valid registration can become eligible after a
				// rollback, so do not permanently cache block-hash rejection.
				return fmt.Errorf("%w: Bitcoin host already registered on this parent", errDevBTCNativeMUnavailable)
			}
			for _, prev := range incoming.origin.spends {
				if _, exists := seen[prev]; exists {
					return fmt.Errorf("%w: duplicate Bitcoin bonded prevout in candidate", errDevBTCNativeMUnavailable)
				}
				seen[prev] = struct{}{}
				if err := checkDevBTCNativeMSpendUnowned(bucket, universe, m.mode, parent, prev); err != nil {
					return err
				}
			}
			prev, err := dbFetchUtxoEntryForNative(dbTx, utxos, incoming.outpoint(), m)
			if err != nil {
				return err
			}
			if prev != nil {
				return devBTCNativeMCorruption("registration output already exists")
			}
		}
		return nil
	})
}

func (b *BlockChain) dbConnectDevBTCNativeM(dbTx database.Tx, block *btcutil.Block, p *devXAPCombinedBlock) error {
	if !p.hasNativeM() {
		return nil
	}
	m := b.devBTCNativeM
	var bucket database.Bucket
	if m.pinsDevBTCNativeRawScope() {
		if err := m.requireDevBTCNativeRawScope(dbTx); err != nil {
			return err
		}
		bucket = dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
	} else {
		var err error
		bucket, err = dbTx.Metadata().CreateBucketIfNotExists(devBTCNativeMReceiptBucket)
		if err != nil {
			return err
		}
		scope := m.dbScope()
		if pinned := bucket.Get(devBTCNativeMScopeKey); pinned == nil {
			if err := bucket.Put(devBTCNativeMScopeKey, scope); err != nil {
				return err
			}
		} else if !bytes.Equal(pinned, scope) {
			return devBTCNativeMCorruption("scope mismatch at canonical commit")
		}
	}
	universe := m.target.Universe
	utxos := dbTx.Metadata().Bucket(utxoSetBucketName)
	if utxos == nil {
		return devBTCNativeMCorruption("missing canonical UTXO bucket")
	}
	for i := range block.MsgBlock().Transactions {
		if op := p.nativeMAt(i); op != nil {
			r := op.receipt
			if devBTCNativeReceiptVersion(r.mode) == 0 || r.mode != m.mode {
				return devBTCNativeMCorruption("refusing mismatched native receipt mode")
			}
			if isDevNativeTArrival(r.mode) && !r.validOrigin() {
				return devBTCNativeMCorruption("invalid native T source receipt")
			}
			key := devNativeArrivalReceiptKey(r.origin.host, r.mode)
			if bucket.Get(key[:]) != nil {
				return devBTCNativeMCorruption("refusing canonical receipt overwrite")
			}
			prev, err := dbFetchUtxoEntryForNative(dbTx, utxos, r.outpoint(), m)
			if err != nil {
				return err
			}
			if prev != nil {
				return devBTCNativeMCorruption("refusing canonical registration output overwrite")
			}
			for _, prev := range r.origin.spends {
				reverse := devNativeArrivalSpendKey(universe, r.mode, prev)
				if bucket.Get(reverse[:]) != nil {
					return devBTCNativeMCorruption("refusing bonded-source owner overwrite")
				}
				if err := bucket.Put(reverse[:], r.origin.host[:]); err != nil {
					return err
				}
			}
			if err := bucket.Put(key[:], r.encode()); err != nil {
				return err
			}
		}
	}
	return nil
}

// dbCommittedDevBTCNativeM uses the exact stored bytes of a canonical block.
// A missing receipt, wrong branch or changed FE frame is corruption, never
// a reason to query BTC or replay it through the legacy anchor path.
func (b *BlockChain) dbCommittedDevBTCNativeM(dbTx database.Tx, node *blockNode, block *btcutil.Block,
	checkOutput bool) (*devXAPCombinedBlock, error) {

	return b.dbCommittedDevNativeAt(dbTx, node, block, checkOutput, nil)
}

// detachView is only supplied during the sequential, nonmutating detach
// preflight, before loading inputs for node. Newer disconnected blocks have
// already restored any spent R:0 to that owned view, but not to the tip DB.
func (b *BlockChain) dbCommittedDevNativeAt(dbTx database.Tx, node *blockNode, block *btcutil.Block,
	checkOutput bool, detachView *UtxoViewpoint) (*devXAPCombinedBlock, error) {

	if b.isDevETHNativeTLocalBlock(block) {
		if _, err := b.dbCheckDevETHNativeTLocalCommit(dbTx, node, block); err != nil {
			return nil, err
		}
		return nil, dbCheckDevETHNativeTLocalOutputs(dbTx, block, node == b.bestChain.Tip())
	}
	if hasDevMToTBlock(block.MsgBlock()) {
		return nil, b.dbCheckDevMToTCommit(dbTx, node, block, detachView, checkOutput)
	}
	if hasDevTD3Block(block.MsgBlock()) {
		return nil, b.dbCheckDevTD3Commit(dbTx, node, block)
	}
	if !hasNativeXAPBlockTxs(block.MsgBlock()) {
		return nil, nil
	}
	m := b.devBTCNativeM
	if m == nil || node.parent == nil || !b.bestChain.Contains(node) || node.height < m.firstHeight ||
		(m.hasDevBTCNativeMStorage() && node.height != m.firstHeight+1) ||
		!b.chainParams.POSV2Active(node.height) || block.Height() != node.height || *block.Hash() != node.hash ||
		block.MsgBlock().Header.PrevBlock != node.parent.hash || block.MsgBlock().BlockHash() != node.hash {
		return nil, devBTCNativeMCorruption("native block does not match its canonical index")
	}
	if detachView != nil && *detachView.BestHash() != node.hash {
		return nil, devBTCNativeMCorruption("native detach view is not at the canonical block")
	}
	bucket := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
	if bucket == nil || !bytes.Equal(bucket.Get(devBTCNativeMScopeKey), m.dbScope()) {
		return nil, devBTCNativeMCorruption("canonical native receipt scope is absent or mismatched")
	}
	slots, err := m.candidates(block)
	if err != nil || (m.hasDevBTCNativeMStorage() && len(slots) != 1) {
		return nil, devBTCNativeMCorruption("invalid slot in a stored native block")
	}
	// No expiry token: this plan can reconstruct already-canonical state,
	// but it cannot pass the live binding check.
	p := &devXAPCombinedBlock{parent: node.parent.hash, height: node.height, hash: node.hash,
		nativeM: make(map[uint32]*devBTCNativeMOperation, len(slots))}
	var utxos database.Bucket
	if checkOutput {
		utxos = dbTx.Metadata().Bucket(utxoSetBucketName)
		if utxos == nil {
			return nil, devBTCNativeMCorruption("missing canonical UTXO bucket")
		}
	}
	for _, slot := range slots {
		r, err := dbReadDevBTCNativeMReceipt(bucket, slot.host, m.mode)
		if err != nil {
			return nil, err
		}
		if r == nil || !r.matches(slot, p) {
			return nil, devBTCNativeMCorruption("missing or mismatched canonical receipt")
		}
		if r.mode == devETHNativeTMode {
			upstream, err := b.dbDevETHNativeTParent(dbTx, node.parent)
			if err != nil || r.origin.eth == nil || r.origin.eth.upstream != upstream ||
				CalcMerkleRoot(block.Transactions(), false) != block.MsgBlock().Header.MerkleRoot ||
				ValidatePOSWitnessCommitment(block, false) != nil {
				return nil, devBTCNativeMCorruption("canonical Ethereum T receipt does not match its retained parent or raw FE")
			}
		}
		if err := r.checkSpendOwnership(bucket, m.target.Universe); err != nil {
			return nil, err
		}
		if checkOutput {
			// R:0 must be present and identical at the cut being checked.
			// Actual disconnect checks the DB after its newer undo commits.
			var want []byte
			switch r.mode {
			case wire.PrivacyModeFull:
				want, err = serializeStoredNativeFForManifest(slot.output, node.height, false, m.fManifest)
			case devBTCNativeTMode, devETHNativeTMode:
				want, err = serializeStoredNativeT(slot.output, node.height, false)
			default:
				want, err = m.encodeStoredNativeMInDB(dbTx, slot.output, node.height, false)
			}
			if err != nil {
				return nil, devBTCNativeMCorruption("canonical R:0 is absent or mismatched")
			}
			if err := checkDevNativeDetachOut(dbTx, utxos, r, want, detachView, m); err != nil {
				return nil, err
			}
		}
		p.nativeM[slot.slot] = &devBTCNativeMOperation{receipt: *r, output: slot.output}
	}
	return p, nil
}

func checkDevNativeDetachOut(dbTx database.Tx, utxos database.Bucket, r *devBTCNativeMReceipt,
	want []byte, detachView *UtxoViewpoint, m *devBTCNativeMContext) error {

	id := r.outpoint()
	if detachView != nil && (r.mode == wire.PrivacyModeSemi || isDevNativeTArrival(r.mode)) {
		if restored, present := detachView.entries[id]; present {
			// Known nil, spent or wrong typed bytes are authoritative in
			// the detach view. Never resurrect them from the tip DB.
			if restored != nil && !restored.IsSpent() &&
				(r.mode == wire.PrivacyModeSemi && restored.sAssets != nil && !restored.IsNativeXAPTransparent() ||
					isDevNativeTArrival(r.mode) && restored.sAssets == nil && restored.IsNativeXAPTransparent()) {
				var got []byte
				var err error
				if r.mode == wire.PrivacyModeSemi && m.hasDevBTCNativeMStorage() {
					got, err = serializeUtxoEntryForNative(dbTx, restored, m)
				} else {
					got, err = serializeUtxoEntryScoped(dbTx, restored)
				}
				if err == nil && bytes.Equal(got, want) {
					return nil
				}
			}
			return devBTCNativeMCorruption("canonical M R:0 is absent or mismatched in the detach view")
		}
	}
	key := outpointKey(id)
	same := bytes.Equal(utxos.Get(*key), want)
	recycleOutpointKey(key)
	if !same {
		return devBTCNativeMCorruption("canonical R:0 is absent or mismatched")
	}
	return nil
}

func (b *BlockChain) dbDisconnectDevBTCNativeM(dbTx database.Tx, node *blockNode, block *btcutil.Block) error {
	if b.isDevETHNativeTLocalBlock(block) {
		return devBTCNativeMCorruption("native ETH T local spend requires its paired disconnect")
	}
	if hasDevTD3Block(block.MsgBlock()) {
		// The commit remains available to the validated journal reader
		// throughout this update. The caller deletes the marker at the end.
		return b.dbCheckDevTD3Commit(dbTx, node, block)
	}
	if hasDevMToTBlock(block.MsgBlock()) {
		if err := b.dbCheckDevMToTCommit(dbTx, node, block, nil, true); err != nil {
			return err
		}
		// Ordinary journal undo restores R:0; its actual registration and
		// source-spend ownership are not released by detaching the spend.
		return dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket).Delete(devMToTCommitKey)
	}
	p, err := b.dbCommittedDevBTCNativeM(dbTx, node, block, true)
	if err != nil || p == nil {
		return err
	}
	bucket := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
	universe := b.devBTCNativeM.target.Universe
	for i := range block.MsgBlock().Transactions {
		if op := p.nativeMAt(i); op != nil {
			r := op.receipt
			for _, prev := range r.origin.spends {
				reverse := devNativeArrivalSpendKey(universe, r.mode, prev)
				if err := bucket.Delete(reverse[:]); err != nil {
					return err
				}
			}
			key := devNativeArrivalReceiptKey(r.origin.host, r.mode)
			if err := bucket.Delete(key[:]); err != nil {
				return err
			}
		}
	}
	return nil
}
