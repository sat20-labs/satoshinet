package mempool

import (
	"sync/atomic"
	"time"

	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	scommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/mining"
	"github.com/sat20-labs/satoshinet/wire"
)

func (mp *TxPool) isDevXAPCombinedCandidate(tx *btcutil.Tx) bool {
	// Classification must not depend on whether the development provider
	// is installed. Otherwise malformed registrations can fall through
	// to ordinary Anchor validation or the orphan path.
	if tx == nil {
		return false
	}
	_, eth := scommon.DevETHXAPAscendHint(tx.MsgTx())
	return eth || planLocator(tx.MsgTx()) || scommon.HasDevXAPCombinedHint(tx.MsgTx())
}

// checkOrAcceptDevXAPCombined uses the normal transaction pool and relay APIs,
// with the authenticated source P:n as its registration key.
// Source preparation is outside mp.mtx. The proof is used in this call only,
// never stored in the pool or inherited by the miner.
func (mp *TxPool) checkOrAcceptDevXAPCombined(tx *btcutil.Tx, add bool) (*MempoolAcceptResult, *TxDesc, error) {
	if mp.cfg.PrepareDevXAPCombined == nil || !planLocator(tx.MsgTx()) {
		return nil, nil, txRuleError(wire.RejectNonstandard, blockchain.ErrDevXAPCombinedDisabled.Error())
	}

	hash := tx.Hash()
	mp.mtx.RLock()
	exists := mp.haveTransaction(hash)
	mp.mtx.RUnlock()
	if exists {
		return nil, nil, txRuleError(wire.RejectDuplicate, "XAP registration already exists in the pool")
	}
	p, err := mp.cfg.PrepareDevXAPCombined(tx)
	if err != nil {
		if e, ok := err.(blockchain.RuleError); ok {
			return nil, nil, chainRuleError(e)
		}
		return nil, nil, err
	}

	mp.mtx.Lock()
	defer mp.mtx.Unlock()
	host, height, err := p.Check(tx)
	if err != nil {
		return nil, nil, err
	}
	if mp.haveTransaction(hash) || mp.devXAPByHost[host] != (chainhash.Hash{}) {
		return nil, nil, txRuleError(wire.RejectDuplicate, "source P:n already has a pending XAP registration")
	}
	result := &MempoolAcceptResult{TxSize: GetTxVirtualSize(tx), bestHeight: height}
	if !add {
		return result, nil, nil
	}

	// R has no ordinary inputs or fees. Its actual native outputs are
	// created only on canonical connection, outside the ordinary pool path.
	// Give each pool admission its own message identity. If a miner later
	// rejects this snapshot, it cannot remove a newer admission of the same R.
	ownedTx := btcutil.NewTx(tx.MsgTx().Copy())
	// Check initializes the base and witness hash caches; warm the witness
	// presence cache too before relay and mining share this immutable copy.
	if _, _, err := p.Check(ownedTx); err != nil {
		return nil, nil, err
	}
	ownedTx.HasWitness()
	txD := &TxDesc{TxDesc: mining.TxDesc{Tx: ownedTx, Added: time.Now(), Height: height}}
	mp.pool[*hash] = txD
	mp.devXAPByHost[host] = *hash
	atomic.StoreInt64(&mp.lastUpdated, time.Now().Unix())
	return result, txD, nil
}

// RemoveStaleDevXAPCombined removes only the pool occurrence a template
// observed, not a newer source-checked admission with the same transaction ID.
func (mp *TxPool) RemoveStaleDevXAPCombined(observed *wire.MsgTx) {
	if mp.cfg.PrepareDevXAPCombined == nil || !planLocator(observed) {
		return
	}
	id := observed.TxHash()
	mp.mtx.Lock()
	defer mp.mtx.Unlock()
	if desc := mp.pool[id]; desc != nil && desc.Tx.MsgTx() == observed {
		mp.removeTransaction(desc.Tx, false)
	}
}
