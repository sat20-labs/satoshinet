//go:build !rpctest || !xapnative || (!darwin && !linux)

package indexer

import (
	"github.com/sat20-labs/satoshinet/indexer/indexer/base"
	"github.com/sat20-labs/satoshinet/wire"
)

type devNativeBTCD3SatsProjectionState struct{}

func (p *IndexerMgr) syncBaseSatsBlock(compiling *base.BaseIndexer, block *wire.MsgBlock, height, tip int) error {
	return p.syncProjectedBlock(compiling, block, height, tip)
}

func (p *IndexerMgr) syncValidationBaseSatsBlock(compiling *base.BaseIndexer, block *wire.MsgBlock, height, tip int) error {
	return p.syncProjectedBlock(compiling, block, height, tip)
}
