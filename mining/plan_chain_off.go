//go:build !xap_plan_chain

package mining

import (
	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
)

func planLocator(*wire.MsgTx) bool                     { return false }
func planWaiting(*blockchain.DevXAPCombinedRelay) bool { return false }

func (*BlkTmplGenerator) planView() *blockchain.UtxoViewpoint {
	return blockchain.NewUtxoViewpoint()
}

func (*BlkTmplGenerator) planOutput(chainhash.Hash, int32) (*wire.TxOut, error) { return nil, nil }
func (*BlkTmplGenerator) checkPlan(*wire.MsgBlock) error                        { return nil }
