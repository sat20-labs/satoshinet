//go:build xap_plan_chain

package indexer

import (
	"github.com/sat20-labs/satoshinet/indexer/indexer/base"
	"github.com/sat20-labs/satoshinet/wire"
)

type planProjection struct{ private base.PlanInputs }

// SetPlanInputs is installed once by the local Plan node before sync.
func (p *IndexerMgr) SetPlanInputs(read base.PlanInputs) {
	p.connectMutex.Lock()
	defer p.connectMutex.Unlock()
	p.projection.private = read
}

func (p *IndexerMgr) syncProjectedBlock(b *base.BaseIndexer, block *wire.MsgBlock, height, tip int) error {
	if p != nil && p.projection.private != nil {
		return b.SyncPlanBlock(block, height, tip, p.projection.private)
	}
	return b.SyncBlock(block, height, tip, false)
}
