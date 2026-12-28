//go:build !xap_plan_chain

package mempool

import "github.com/sat20-labs/satoshinet/chaincfg/chainhash"

import "github.com/sat20-labs/satoshinet/wire"

func planLocator(*wire.MsgTx) bool                                { return false }
func (*TxPool) pendingHost(tx *wire.MsgTx) (chainhash.Hash, bool) { return chainhash.Hash{}, false }
