//go:build !rpctest || !xapnative || (!darwin && !linux)

package blockchain

import (
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
)

func (*BlockChain) publishDevNativeBTCD3SatsProjection(*btcutil.Block, devTD3Record) {}
func (*BlockChain) revokeDevNativeBTCD3SatsProjection(chainhash.Hash)                {}
