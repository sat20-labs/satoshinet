package blockchain

import (
	"context"
	"time"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
)

// DevXAPCombinedRelay is an operation-local mempool preflight, deliberately
// not an admission receipt or a replacement for checking an actual block slot.
type DevXAPCombinedRelay struct {
	chain        *BlockChain
	parentHash   chainhash.Hash
	parentHeight int32
	host         chainhash.Hash
	txid, wtxid  chainhash.Hash
	validUntil   time.Time
}

// PrepareDevXAPCombinedRelay must be called with no chain, mempool, or DB lock
// held by the caller. It checks the same source as block preparation, then
// binds that observation to the exact held transaction and current parent.
func (b *BlockChain) PrepareDevXAPCombinedRelay(tx *btcutil.Tx) (*DevXAPCombinedRelay, error) {
	if b.devXAPCombined == nil {
		return nil, ErrDevXAPCombinedDisabled
	}
	if b.DevETHNativeTRegistrationEnabled() {
		return nil, ErrDevXAPCombinedUnavailable // exact paired h33 enters only as a controlled block
	}
	if b.DevBTCETHFullCombinedEnabled() {
		return nil, ErrDevXAPCombinedUnavailable // named F is not an ordinary template/relay mode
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
	if err := CheckTransactionSanity(tx); err != nil {
		return nil, err
	}
	b.chainLock.RLock()
	parent, durableErr := b.bestChain.Tip(), b.posDurabilityErr
	b.chainLock.RUnlock()
	if durableErr != nil {
		return nil, durableErr
	}
	if !b.chainParams.POSV2Active(parent.height + 1) {
		return nil, rejectDevXAPCombined("the development rule requires the active POS v2 schedule")
	}
	msg := tx.MsgTx()
	id, w := msg.TxHash(), msg.WitnessHash()
	slots := []devXAPCombinedCandidate{{tx: msg, receipt: devXAPCombinedReceipt{
		originHost: h, regID: id, regWitness: w,
	}}}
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
	if err := b.checkDevXAPCombinedHostUnique(parent, h); err != nil {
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
		!sindexer.IsDevBTCETHCombinedMetadata(tx.MsgTx()) ||
		tx.MsgTx().TxHash() != p.txid || *tx.Hash() != p.txid ||
		tx.MsgTx().WitnessHash() != p.wtxid || *tx.WitnessHash() != p.wtxid {
		return chainhash.Hash{}, 0, ErrDevXAPCombinedUnavailable
	}
	best := p.chain.BestSnapshot()
	if best.Hash != p.parentHash || best.Height != p.parentHeight {
		return chainhash.Hash{}, 0, ErrDevXAPCombinedUnavailable
	}
	return p.host, p.parentHeight, nil
}
