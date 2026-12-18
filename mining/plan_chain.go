//go:build xap_plan_chain

package mining

import (
	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	common "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

func planLocator(tx *wire.MsgTx) bool {
	_, ok := common.PlanLocator(tx)
	return ok
}

func planWaiting(p *blockchain.DevXAPCombinedRelay) bool { return !p.PlanMature() }

func (g *BlkTmplGenerator) planView() *blockchain.UtxoViewpoint {
	return g.chain.PlanTemplateView()
}

func (g *BlkTmplGenerator) planOutput(parent chainhash.Hash, height int32) (*wire.TxOut, error) {
	return g.chain.PlanOutput(parent, height)
}

func (g *BlkTmplGenerator) checkPlan(block *wire.MsgBlock) error {
	return g.chain.CheckPlanCandidate(block)
}
