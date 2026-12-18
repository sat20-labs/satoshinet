package blockchain

import (
	"context"
	"errors"
	"time"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

// DevXAPCombinedRelay is an operation-local mempool preflight, deliberately
// not an admission receipt or a replacement for checking an actual block slot.
type DevXAPCombinedRelay struct {
	planRelay
	chain        *BlockChain
	parentHash   chainhash.Hash
	parentHeight int32
	host         chainhash.Hash
	txid, wtxid  chainhash.Hash
	validUntil   time.Time
	nativeMode   wire.PrivacyMode
	stockETH     bool
}

// PrivateBTCAnchorEnabled reports whether the node enrolled a pinned BTC
// source for a private registration. This does not enable ordinary spending.
func (b *BlockChain) PrivateBTCAnchorEnabled() bool {
	if b == nil || b.devBTCNativeM == nil {
		return false
	}
	m := b.devBTCNativeM
	return m.mode == wire.PrivacyModeSemi || m.mode == wire.PrivacyModeFull
}

func (b *BlockChain) SupportsNativeRelay(tx *wire.MsgTx) bool {
	if tx == nil {
		return false
	}
	if !tx.IsNativeXAP() || b.IndexedNativeSpendEnabled() || b.plan.supportsItem(tx) {
		return true
	}
	_, btc := sindexer.DevBTCXAPAscendHint(tx)
	return btc && IsAnchorTx(tx) && b.PrivateBTCAnchorEnabled()
}

// PrepareDevXAPCombinedRelay must be called with no chain, mempool, or DB lock
// held by the caller. It checks the same source as block preparation, then
// binds that observation to the exact held transaction and current parent.
func (b *BlockChain) PrepareDevXAPCombinedRelay(tx *btcutil.Tx) (*DevXAPCombinedRelay, error) {
	if tx != nil {
		if b.plan.supportsItem(tx.MsgTx()) {
			return b.prepareItemRelay(tx)
		}
		if h, ok := sindexer.DevETHBTCCombinedHost(tx.MsgTx()); ok {
			return b.prepareIndexedAnchorRelay(tx, h)
		}
		if _, ok := sindexer.DevETHXAPAscendHint(tx.MsgTx()); ok {
			return b.prepareTAnchorRelay(tx)
		}
		if _, ok := sindexer.DevBTCXAPAscendHint(tx.MsgTx()); ok && tx.MsgTx().IsNativeXAP() {
			if b.PrivateBTCAnchorEnabled() {
				return b.preparePrivateBTCAnchor(tx)
			}
			return b.prepareTAnchorRelay(tx)
		}
	}
	if b.devXAPCombined == nil {
		return nil, ErrDevXAPCombinedDisabled
	}
	if b.DevETHNativeTRegistrationEnabled() {
		return nil, ErrDevXAPCombinedUnavailable // exact paired h33 enters only as a controlled block
	}
	if tx == nil {
		return nil, rejectDevXAPCombined("missing transaction")
	}
	h, found := sindexer.DevBTCXAPAscendHint(tx.MsgTx())
	if !found {
		return nil, ErrDevXAPCombinedUnavailable // unknown/unreadable origin protocol
	}
	if !sindexer.IsDevBTCETHCombinedMetadata(tx.MsgTx()) {
		return nil, rejectDevXAPCombined("expected a pure stock ASCEND and one zero-value ETH D3")
	}
	full := b.DevBTCETHFullCombinedEnabled()
	if full {
		if candidate, ok := DevBTCETHFullStockMember(tx.MsgTx()); !ok || candidate != h {
			return nil, rejectDevXAPCombined("invalid BTC to ETH F metadata")
		}
	}
	if err := CheckTransactionSanity(tx); err != nil {
		return nil, err
	}
	b.chainLock.RLock()
	parent, durableErr := b.bestChain.Tip(), b.posDurabilityErr
	b.chainLock.RUnlock()
	if durableErr != nil {
		return nil, durableErr
	}
	if parent == nil || parent.height >= 1<<31-2 || !b.chainParams.POSV2Active(parent.height+1) {
		return nil, rejectDevXAPCombined("the development rule requires the active POS v2 schedule")
	}
	msg := tx.MsgTx()
	id, w := msg.TxHash(), msg.WitnessHash()
	slots := []devXAPCombinedCandidate{{tx: msg, parent: parent.hash, receipt: devXAPCombinedReceipt{
		originHost: h, regID: id, regWitness: w, regHeight: parent.height + 1,
	}}}
	if full {
		slots[0].receipt.full = &devBTCETHFullCert{registrationParent: parent.hash}
	}
	ctx, cancel := context.WithTimeout(context.Background(), devXAPCombinedPreparationTimeout)
	defer cancel()
	if err := b.devXAPCombined.source(ctx, slots); err != nil {
		return nil, err
	}
	until, _ := ctx.Deadline()

	b.chainLock.RLock()
	defer b.chainLock.RUnlock()
	if b.posDurabilityErr != nil {
		return nil, b.posDurabilityErr
	}
	if b.bestChain.Tip() != parent || ctx.Err() != nil || slots[0].receipt.originHost != h {
		return nil, ErrDevXAPCombinedUnavailable
	}
	if full {
		if err := b.db.View(func(dbTx database.Tx) error {
			if err := b.dbDevBTCETHFullParent(dbTx, parent); err != nil {
				return err
			}
			return b.devBTCETHFullUnused(dbTx, slots[0].receipt)
		}); err != nil {
			return nil, err
		}
	} else if err := b.checkDevXAPCombinedHostUnique(parent, h); err != nil {
		return nil, err
	}
	return &DevXAPCombinedRelay{chain: b, parentHash: parent.hash, parentHeight: parent.height,
		host: h, txid: id, wtxid: w, validUntil: until}, nil
}

// Check matches the preflight without source, chain lock, or database I/O.
// The same host must be rechecked at the candidate's actual template slot,
// and then again at block admission. Like other mempool results this can
// become obsolete once a new tip connects.
func (p *DevXAPCombinedRelay) Check(tx *btcutil.Tx) (chainhash.Hash, int32, error) {
	if p == nil || p.chain == nil || tx == nil || !time.Now().Before(p.validUntil) ||
		tx.MsgTx().TxHash() != p.txid || *tx.Hash() != p.txid ||
		tx.MsgTx().WitnessHash() != p.wtxid || *tx.WitnessHash() != p.wtxid {
		return chainhash.Hash{}, 0, ErrDevXAPCombinedUnavailable
	}
	if p.isItem() {
		if !p.itemCurrent() {
			return chainhash.Hash{}, 0, ErrDevXAPCombinedUnavailable
		}
	} else if p.stockETH {
		if h, found := sindexer.DevETHBTCCombinedHost(tx.MsgTx()); !found || h != p.host {
			return chainhash.Hash{}, 0, ErrDevXAPCombinedUnavailable
		}
	} else if p.nativeMode != 0 {
		h, found := sindexer.DevBTCXAPAscendHint(tx.MsgTx())
		if p.nativeMode == devETHNativeTMode {
			h, found = sindexer.DevETHXAPAscendHint(tx.MsgTx())
		}
		if !found || h != p.host || !tx.MsgTx().IsNativeXAP() {
			return chainhash.Hash{}, 0, ErrDevXAPCombinedUnavailable
		}
	} else if !sindexer.IsDevBTCETHCombinedMetadata(tx.MsgTx()) {
		return chainhash.Hash{}, 0, ErrDevXAPCombinedUnavailable
	}
	best := p.chain.BestSnapshot()
	if best == nil || best.Hash != p.parentHash || best.Height != p.parentHeight {
		return chainhash.Hash{}, 0, ErrDevXAPCombinedUnavailable
	}
	return p.host, p.parentHeight, nil
}

func (b *BlockChain) prepareTAnchorRelay(tx *btcutil.Tx) (*DevXAPCombinedRelay, error) {
	return b.prepareIndexedAnchorRelay(tx, chainhash.Hash{})
}

func (b *BlockChain) preparePrivateBTCAnchor(tx *btcutil.Tx) (*DevXAPCombinedRelay, error) {
	m := b.devBTCNativeM
	candidate, err := m.candidate(tx.MsgTx(), 1)
	if err != nil || *tx.Hash() != candidate.id || *tx.WitnessHash() != candidate.id {
		return nil, rejectDevXAPCombined("invalid native private BTC Anchor")
	}
	best := b.BestSnapshot()
	if best == nil || best.Height >= 1<<31-1 || !m.btcAnchorHeight(best.Height+1) ||
		!b.chainParams.POSV2Active(best.Height+1) {
		return nil, ErrDevXAPCombinedUnavailable
	}
	b.chainLock.RLock()
	parent, err := b.nativeXAPLiveParentLocked(best.Height, best.Hash)
	b.chainLock.RUnlock()
	if err != nil {
		return nil, ErrDevXAPCombinedUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), devXAPCombinedPreparationTimeout)
	defer cancel()
	origins, _, err := m.prepareBTCAnchors(ctx, []devBTCNativeMCandidate{candidate})
	if err != nil || ctx.Err() != nil || len(origins) != 1 {
		return nil, ErrDevXAPCombinedUnavailable
	}
	receipt := devBTCNativeMReceipt{origin: origins[0], id: candidate.id, parent: parent.hash,
		height: parent.height + 1, slot: candidate.slot, mode: candidate.mode}
	plan := &devXAPCombinedBlock{parent: receipt.parent, height: receipt.height,
		nativeM: map[uint32]*devBTCNativeMOperation{candidate.slot: {receipt: receipt, outputs: candidate.outputs}}}
	if !receipt.matches(candidate, plan) {
		return nil, ErrDevXAPCombinedUnavailable
	}
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()
	if current, err := b.nativeXAPLiveParentLocked(best.Height, best.Hash); err != nil || current != parent || ctx.Err() != nil {
		return nil, ErrDevXAPCombinedUnavailable
	}
	if err := b.db.View(func(dbTx database.Tx) error {
		return checkNativeXAPDurableParent(dbTx, parent)
	}); err != nil {
		return nil, err
	}
	if err := b.checkDevBTCNativeMUniqueness(parent, plan); err != nil {
		if errors.Is(err, errDevBTCNativeMUnavailable) {
			return nil, rejectDevXAPCombined("source is already registered or conflicts on this parent")
		}
		return nil, err
	}
	until, _ := ctx.Deadline()
	return &DevXAPCombinedRelay{chain: b, parentHash: parent.hash, parentHeight: parent.height,
		host: candidate.host, txid: candidate.id, wtxid: candidate.id, validUntil: until, nativeMode: candidate.mode}, nil
}

func (b *BlockChain) prepareIndexedAnchorRelay(tx *btcutil.Tx, ethHost chainhash.Hash) (*DevXAPCombinedRelay, error) {
	m := b.devBTCNativeM
	stockETH := ethHost != (chainhash.Hash{})
	if !m.indexedETHInbound() || stockETH && !b.indexedETHBTCEnabled() {
		return nil, ErrDevXAPCombinedDisabled
	}
	// Relay has no block slot. The template/consensus caller validates
	// the same candidate again at the actual inclusion slot.
	var candidate devBTCNativeMCandidate
	var err error
	if stockETH {
		if err := CheckTransactionSanity(tx); err != nil {
			return nil, err
		}
	} else {
		candidate, err = m.candidate(tx.MsgTx(), 1)
		if err != nil || *tx.Hash() != candidate.id || *tx.WitnessHash() != candidate.id {
			return nil, rejectDevXAPCombined("invalid native T Anchor")
		}
	}
	best := b.BestSnapshot()
	if best == nil || best.Height == 1<<31-1 || best.Height+1 < m.firstHeight ||
		!b.chainParams.POSV2Active(best.Height+1) {
		return nil, ErrDevXAPCombinedUnavailable
	}
	b.chainLock.RLock()
	parent, err := b.nativeXAPLiveParentLocked(best.Height, best.Hash)
	b.chainLock.RUnlock()
	if err != nil {
		return nil, err
	}

	work, cancel := context.WithTimeout(context.Background(), devXAPCombinedPreparationTimeout)
	defer cancel()
	status, err := m.indexClient.Status(work)
	if err != nil {
		return nil, ErrDevXAPCombinedUnavailable
	}
	var origin devBTCNativeMOrigin
	if stockETH {
		_, err = b.indexedETHBTC(work, parent, status, ethHost)
	} else {
		origin, err = b.indexedTAnchor(work, parent, status, candidate)
	}
	if err != nil {
		if IsDevXAPCombinedValidationError(err) {
			return nil, err
		}
		return nil, ErrDevXAPCombinedUnavailable
	}
	current, err := m.indexClient.Status(work)
	if err != nil || !current.Ready || !current.LiveView.Equal(status.LiveView) || work.Err() != nil {
		return nil, ErrDevXAPCombinedUnavailable
	}
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()
	if p, err := b.nativeXAPLiveParentLocked(best.Height, best.Hash); err != nil || p != parent {
		return nil, ErrDevXAPCombinedUnavailable
	}
	if err := b.db.View(func(dbTx database.Tx) error {
		if err := checkNativeXAPDurableParent(dbTx, parent); err != nil {
			return err
		}
		if stockETH {
			return checkETHStockUnique(dbTx, parent, ethHost)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	until, _ := work.Deadline()
	if stockETH {
		return &DevXAPCombinedRelay{chain: b, parentHash: parent.hash, parentHeight: parent.height,
			host: ethHost, txid: *tx.Hash(), wtxid: *tx.WitnessHash(), validUntil: until, stockETH: true}, nil
	}
	plan := &devXAPCombinedBlock{nativeM: map[uint32]*devBTCNativeMOperation{
		candidate.slot: {receipt: devBTCNativeMReceipt{origin: origin, id: candidate.id, mode: candidate.receiptMode(origin)}, outputs: candidate.outputs},
	}}
	if err := b.checkDevBTCNativeMUniqueness(parent, plan); err != nil {
		if errors.Is(err, errDevBTCNativeMUnavailable) {
			return nil, rejectDevXAPCombined("source is already registered or conflicts on this parent")
		}
		return nil, err
	}
	return &DevXAPCombinedRelay{chain: b, parentHash: parent.hash, parentHeight: parent.height,
		host: candidate.host, txid: candidate.id, wtxid: candidate.id, validUntil: until, nativeMode: candidate.mode}, nil
}
