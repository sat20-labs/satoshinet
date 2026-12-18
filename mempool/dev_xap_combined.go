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

type devXAPPoolKey struct {
	family byte
	host   chainhash.Hash
}

const planItemFamily = 0xff

func devPoolHost(tx *wire.MsgTx) (devXAPPoolKey, bool) {
	if host, ok := scommon.DevETHXAPAscendHint(tx); ok {
		return devXAPPoolKey{family: byte(scommon.DevXAPETHChain >> 8), host: host}, true
	}
	if host, ok := scommon.DevETHBTCCombinedHost(tx); ok {
		return devXAPPoolKey{family: byte(scommon.DevXAPETHChain >> 8), host: host}, true
	}
	if !tx.IsNativeXAP() && !scommon.IsDevBTCETHCombinedMetadata(tx) {
		return devXAPPoolKey{}, false
	}
	host, ok := scommon.DevBTCXAPAscendHint(tx)
	return devXAPPoolKey{host: host}, ok
}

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
// with the authenticated origin chain and host as its registration key.
// Source preparation is outside mp.mtx. The proof is used in this call only,
// never stored in the pool or inherited by the miner.
func (mp *TxPool) checkOrAcceptDevXAPCombined(tx *btcutil.Tx, add bool) (*MempoolAcceptResult, *TxDesc, error) {
	if mp.cfg.ChainParams.Net != wire.RegNet || mp.cfg.PrepareDevXAPCombined == nil {
		return nil, nil, txRuleError(wire.RejectNonstandard, blockchain.ErrDevXAPCombinedDisabled.Error())
	}

	hash := tx.Hash()
	mp.mtx.RLock()
	exists := mp.haveTransaction(hash)
	mp.mtx.RUnlock()
	if exists {
		return nil, nil, txRuleError(wire.RejectDuplicate, "development XAP combined transaction already exists in the pool")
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
	key, ok := devPoolHost(tx.MsgTx())
	if planLocator(tx.MsgTx()) {
		key, ok = devXAPPoolKey{family: planItemFamily, host: host}, true
	}
	if !ok || key.host != host {
		return nil, nil, blockchain.ErrDevXAPCombinedUnavailable
	}
	if mp.haveTransaction(hash) || mp.devXAPByHost[key] != (chainhash.Hash{}) {
		if key.family == planItemFamily {
			return nil, nil, txRuleError(wire.RejectDuplicate, "source P:n already has a pending XAP registration")
		}
		return nil, nil, txRuleError(wire.RejectDuplicate, "host already has a pending XAP registration")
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
	mp.devXAPByHost[key] = *hash
	atomic.StoreInt64(&mp.lastUpdated, time.Now().Unix())
	return result, txD, nil
}

// RemoveStaleDevXAPCombined removes only the pool occurrence a template
// observed, not a newer source-checked admission with the same transaction ID.
func (mp *TxPool) RemoveStaleDevXAPCombined(observed *wire.MsgTx) {
	if _, ok := devPoolHost(observed); mp.cfg.PrepareDevXAPCombined == nil || !ok && !planLocator(observed) {
		return
	}
	id := observed.TxHash()
	mp.mtx.Lock()
	defer mp.mtx.Unlock()
	if desc := mp.pool[id]; desc != nil && desc.Tx.MsgTx() == observed {
		mp.removeTransaction(desc.Tx, false)
	}
}
