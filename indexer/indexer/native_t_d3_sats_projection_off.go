//go:build !rpctest || !xapnative || (!darwin && !linux)

package indexer

import (
	"github.com/sat20-labs/satoshinet/indexer/indexer/base"
	"github.com/sat20-labs/satoshinet/wire"
)

type devNativeBTCD3SatsProjectionState struct{}

func (*IndexerMgr) syncBaseSatsBlock(compiling *base.BaseIndexer, block *wire.MsgBlock, height, tip int) error {
	return compiling.SyncBlock(block, height, tip, false)
}

func (*IndexerMgr) syncValidationBaseSatsBlock(compiling *base.BaseIndexer, block *wire.MsgBlock, height, tip int) error {
	return compiling.SyncBlock(block, height, tip, false)
}
