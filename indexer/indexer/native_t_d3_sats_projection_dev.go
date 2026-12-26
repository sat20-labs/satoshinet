//go:build rpctest && xapnative && (darwin || linux)

package indexer

import (
	"sync/atomic"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/indexer/indexer/base"
	"github.com/sat20-labs/satoshinet/wire"
)

// This holds the Node's pure matcher, not a second version of its record or
// an asset-index flag. The pointer is also used for the shadow fast path.
type devNativeBTCD3SatsProjectionState struct {
	current atomic.Pointer[devNativeBTCD3SatsProjection]
}
type devNativeBTCD3SatsProjection struct {
	block chainhash.Hash
	match func(*wire.MsgBlock, int) bool
}

// PublishDevNativeBTCD3SatsProjection is the in-process durable chain handoff.
// The Node owns the canonical record and the matcher must not use any chain,
// database or RPC operations. A distinct B needs an explicit detach first.
func (p *IndexerMgr) PublishDevNativeBTCD3SatsProjection(block chainhash.Hash, match func(*wire.MsgBlock, int) bool) {
	if p == nil || block == (chainhash.Hash{}) || match == nil {
		return
	}
	p.connectMutex.Lock()
	defer p.connectMutex.Unlock()
	if previous := p.devNativeBTCD3Sats.current.Load(); previous != nil && previous.block != block {
		p.devNativeBTCD3Sats.current.Store(nil)
		return
	}
	p.devNativeBTCD3Sats.current.Store(&devNativeBTCD3SatsProjection{block: block, match: match})
}

// RevokeDevNativeBTCD3SatsProjection is a writer barrier before the true
// detach. No old matching replay remains in flight when it returns.
func (p *IndexerMgr) RevokeDevNativeBTCD3SatsProjection(block chainhash.Hash) {
	if p == nil {
		return
	}
	if previous := p.devNativeBTCD3Sats.current.Load(); previous == nil || previous.block != block {
		return
	}
	p.connectMutex.Lock()
	defer p.connectMutex.Unlock()
	if previous := p.devNativeBTCD3Sats.current.Load(); previous != nil && previous.block == block {
		p.devNativeBTCD3Sats.current.Store(nil)
	}
}

// Live sync and RPC catch-up already hold connectMutex. A matched parent
// replay holds it for reading. Ordinary replays have no projection authority.
func (p *IndexerMgr) syncBaseSatsBlock(compiling *base.BaseIndexer, block *wire.MsgBlock, height, tip int) error {
	if current := p.devNativeBTCD3Sats.current.Load(); current != nil && block != nil && current.block == block.BlockHash() {
		return compiling.SyncDevNativeBTCD3SatsBlock(block, height, tip, current.match)
	}
	return p.syncProjectedBlock(compiling, block, height, tip)
}

func (p *IndexerMgr) syncValidationBaseSatsBlock(compiling *base.BaseIndexer, block *wire.MsgBlock, height, tip int) error {
	if p == nil || block == nil {
		return p.syncProjectedBlock(compiling, block, height, tip)
	}
	current := p.devNativeBTCD3Sats.current.Load()
	if current == nil || current.block != block.BlockHash() {
		return p.syncProjectedBlock(compiling, block, height, tip)
	}
	p.connectMutex.RLock()
	defer p.connectMutex.RUnlock()
	return p.syncBaseSatsBlock(compiling, block, height, tip)
}
