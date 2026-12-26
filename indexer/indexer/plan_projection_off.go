//go:build !xap_plan_chain

package indexer

import (
	"github.com/sat20-labs/satoshinet/indexer/indexer/base"
	"github.com/sat20-labs/satoshinet/wire"
)

type planProjection struct{}

func (*IndexerMgr) syncProjectedBlock(b *base.BaseIndexer, block *wire.MsgBlock, height, tip int) error {
	return b.SyncBlock(block, height, tip, false)
}
