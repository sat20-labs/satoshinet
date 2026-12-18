//go:build xap_plan_chain

package mempool

import (
	common "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

func planLocator(tx *wire.MsgTx) bool {
	_, ok := common.PlanLocator(tx)
	return ok
}

// The locked pool cannot look up a source. Find the entry installed for
// this exact R by the unlocked P:n preflight, never by H alone.
func (mp *TxPool) pendingHost(tx *wire.MsgTx) (devXAPPoolKey, bool) {
	if !planLocator(tx) {
		return devPoolHost(tx)
	}
	id := tx.TxHash()
	for key, pending := range mp.devXAPByHost {
		if key.family == planItemFamily && pending == id {
			return key, true
		}
	}
	return devXAPPoolKey{}, false
}
