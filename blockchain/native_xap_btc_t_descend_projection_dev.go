//go:build rpctest && xapnative && (darwin || linux)

package blockchain

import (
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// publishDevNativeBTCD3SatsProjection is called only after the live durable
// commit or the successful restart check. Take the existing record by value;
// the matcher never reads the chain, runs admission or acquires its locks.
func (b *BlockChain) publishDevNativeBTCD3SatsProjection(block *btcutil.Block, record devTD3Record) {
	if b.assetIndexerMgr == nil || b.assetIndexReadiness != b.assetIndexerMgr || !b.DevBTCNativeTD3ArchiveEnabled() {
		return
	}
	m, params, stock := b.devBTCNativeM, b.chainParams, &chaincfg.RegressionNetParams
	if params == nil || params.Net != wire.RegNet || params.Name != stock.Name ||
		params.GenesisHash == nil || stock.GenesisHash == nil || *params.GenesisHash != *stock.GenesisHash ||
		params.GenesisBlock == nil || params.GenesisBlock.BlockHash() != *stock.GenesisHash ||
		params.POSV2Height != devBTCNativeStockPOSV2Height || m.firstHeight != devBTCNativeStockPOSV2Height ||
		m.version != wire.TxVersion || record.scope == (chainhash.Hash{}) || record.scope != m.scope {
		return
	}
	context := m.target
	member := ordinaryDevNativeBTCD3SatsMember(block, context)
	if member == nil || !record.matchesBlock(block, member) {
		return
	}
	b.assetIndexerMgr.PublishDevNativeBTCD3SatsProjection(record.block, func(raw *wire.MsgBlock, height int) bool {
		if raw == nil || height != int(devTD3Height) {
			return false
		}
		candidate := btcutil.NewBlock(raw)
		candidate.SetHeight(devTD3Height)
		member := ordinaryDevNativeBTCD3SatsMember(candidate, context)
		return member != nil && record.matchesBlock(candidate, member)
	})
}

func (b *BlockChain) revokeDevNativeBTCD3SatsProjection(block chainhash.Hash) {
	if b.assetIndexerMgr != nil && b.DevBTCNativeTD3ArchiveEnabled() {
		b.assetIndexerMgr.RevokeDevNativeBTCD3SatsProjection(block)
	}
}

// This selects only the named ordinary BTC fixture shape for the internal
// legacy sats view. Its script and basket are parsed by the existing Node
// helpers; neither settlement nor an XAP asset or fee is projected here.
func ordinaryDevNativeBTCD3SatsMember(block *btcutil.Block, context wire.NativeXAPContext) *btcutil.Tx {
	if block == nil || block.Height() != devTD3Height || len(block.MsgBlock().Transactions) != 2 {
		return nil
	}
	raw := block.MsgBlock().Transactions
	coinbase, tx := raw[0], raw[1]
	if coinbase == nil || coinbase.IsNativeXAP() || len(coinbase.TxIn) != 1 || coinbase.TxIn[0] == nil ||
		!IsCoinBaseTx(coinbase) || tx == nil || len(tx.TxIn) != 1 || tx.TxIn[0] == nil ||
		len(tx.TxOut) != 1 || tx.TxOut[0] == nil {
		return nil
	}
	ordinary := false
	for _, asset := range tx.TxOut[0].Assets {
		if xwire.XAPCode(asset.Name) != "gas" {
			ordinary = true
			break
		}
	}
	if !ordinary {
		return nil // Existing single-Gas projections are deliberately untouched.
	}
	actual, _, ok := tx.NativeXAPFields()
	if !ok || actual != context || CheckRPCTestBTCTD3Shape(tx) != nil {
		return nil
	}
	target, err := readNativeXAPBTCDescendTarget(tx.TxOut[0].PkScript, uint16(devTD3BTCRoute))
	if err != nil || target.OutPoint.Index == ^uint32(0) {
		return nil
	}
	for _, out := range coinbase.TxOut {
		if out == nil {
			return nil // Do not try to serialize a partial in-memory block.
		}
	}
	return block.Transactions()[1]
}
