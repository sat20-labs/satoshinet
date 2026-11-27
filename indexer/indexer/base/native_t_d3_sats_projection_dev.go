//go:build rpctest && xapnative && (darwin || linux)

package base

import (
	"fmt"

	"github.com/sat20-labs/satoshinet/wire"
)

// SyncDevNativeBTCD3SatsBlock is the Node's development-only internal legacy
// projection. Check the supplied original block once, before conversion,
// prefetch or writes. A failed match has no ordinary D3 projection.
func (b *BaseIndexer) SyncDevNativeBTCD3SatsBlock(block *wire.MsgBlock, height, tip int,
	match func(*wire.MsgBlock, int) bool) error {
	if b.chaincfgParam == nil || b.chaincfgParam.Net != wire.RegNet || b.chaincfgParam.POSV2Height != 32 ||
		height != 35 || match == nil || !match(block, height) {
		return fmt.Errorf("committed native BTC D3 sats projection does not match block %d", height)
	}
	return b.syncWireBlockSatsProjection(block, height, tip, false, true)
}
