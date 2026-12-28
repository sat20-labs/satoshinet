package blockchain

import (
	"time"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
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
}

func (b *BlockChain) SupportsNativeRelay(tx *wire.MsgTx) bool {
	return tx != nil && (!tx.IsNativeXAP() || b.plan.supportsItem(tx) || b.plan.pays(tx))
}

// PrepareDevXAPCombinedRelay resolves H:n outside pool and chain locks.
func (b *BlockChain) PrepareDevXAPCombinedRelay(tx *btcutil.Tx) (*DevXAPCombinedRelay, error) {
	if tx != nil && b.plan.supportsItem(tx.MsgTx()) {
		return b.prepareItemRelay(tx)
	}
	return nil, ErrDevXAPCombinedDisabled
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
	if !p.isItem() || !p.itemCurrent() {
		return chainhash.Hash{}, 0, ErrDevXAPCombinedUnavailable
	}
	best := p.chain.BestSnapshot()
	if best == nil || best.Hash != p.parentHash || best.Height != p.parentHeight {
		return chainhash.Hash{}, 0, ErrDevXAPCombinedUnavailable
	}
	return p.host, p.parentHeight, nil
}
