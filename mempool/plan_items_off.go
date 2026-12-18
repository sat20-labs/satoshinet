//go:build !xap_plan_chain

package mempool

import "github.com/sat20-labs/satoshinet/wire"

func planLocator(*wire.MsgTx) bool                               { return false }
func (*TxPool) pendingHost(tx *wire.MsgTx) (devXAPPoolKey, bool) { return devPoolHost(tx) }
