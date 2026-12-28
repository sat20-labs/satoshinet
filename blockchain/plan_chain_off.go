//go:build !xap_plan_chain

package blockchain

import (
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/wire"
)

type planConfig struct{}

func (*BlockChain) pinPlanM() error      { return nil }
func planMSlot(database.Tx) (byte, bool) { return 0, false }

func (p planConfig) pin(*chaincfg.Params) (planConfig, error) { return p, nil }
func (planConfig) historical(*wire.MsgBlock, int32) error     { return nil }
func (planConfig) current(*wire.MsgBlock, int32) error        { return nil }
func (planConfig) ordinaryFee(*wire.MsgTx, int32, *UtxoViewpoint, *chaincfg.Params, int64, *int64) error {
	return nil
}

func (b *BlockChain) XAPEnabled() bool { return false }
