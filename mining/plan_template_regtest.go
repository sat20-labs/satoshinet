//go:build xap_plan_chain && xap_account_regtest

package mining

import (
	"errors"

	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

// NewPlanTestGenerator uses a disposable regtest miner in place of the
// STP plugin. Selection and all block checks use the normal generator.
func NewPlanTestGenerator(chain *blockchain.BlockChain, pool TxSource,
	sign func([]byte) ([]byte, error), build ...ContractResultBuilder) (*BlkTmplGenerator, error) {
	if chain == nil || chain.ChainParams().Net != wire.RegNet || pool == nil || sign == nil || len(build) > 1 {
		return nil, errors.New("missing regtest chain, pool or miner")
	}
	policy := &Policy{BlockMaxWeight: blockchain.MaxBlockWeight}
	if len(build) == 1 {
		policy.ContractResultBuilder = build[0]
	}
	g := NewBlkTmplGenerator(policy,
		chain.ChainParams(), pool, chain, blockchain.NewMedianTime(),
		txscript.NewSigCache(64), txscript.NewHashCache(64))
	g.coinbaseSigner = sign
	return g, nil
}
