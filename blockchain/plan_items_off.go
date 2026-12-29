//go:build !xap_plan_chain

package blockchain

import (
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/wire"
)

type planItems struct{}
type planRelay struct{}

func planReward(*wire.MsgTx, wire.TxAssets, int64) bool { return true }

func (planConfig) supportsItem(*wire.MsgTx) bool { return false }
func (planConfig) pays(*wire.MsgTx) bool         { return false }
func (*BlockChain) planSpendRelay(*btcutil.Tx) (func(*UtxoViewpoint, int32) error, error) {
	return nil, ErrDevXAPCombinedDisabled
}
func (*BlockChain) prepareItemRelay(*btcutil.Tx) (*DevXAPCombinedRelay, error) {
	return nil, ErrDevXAPCombinedDisabled
}
func (planRelay) isItem() bool      { return false }
func (planRelay) itemCurrent() bool { return false }

func (*devXAPCombinedBlock) hasItems() bool                                         { return false }
func (*devXAPCombinedBlock) itemAt(int) bool                                        { return false }
func (*devXAPCombinedBlock) checkItem(int, *btcutil.Tx) error                       { return ErrDevXAPCombinedDisabled }
func (planConfig) hasPlanMember(*wire.MsgBlock) bool                                { return false }
func (planConfig) itemProposal(*wire.MsgBlock) bool                                 { return false }
func (planConfig) matchesScope([]byte) bool                                         { return false }
func (*BlockChain) prepareItems(*wire.MsgBlock, bool) (*devXAPCombinedBlock, error) { return nil, nil }
func (*BlockChain) checkUnusedItems(*devXAPCombinedBlock) error                     { return ErrDevXAPCombinedDisabled }
func (*BlockChain) checkItems(*blockNode, *btcutil.Block, *devXAPCombinedBlock) error {
	return ErrDevXAPCombinedDisabled
}
func (*BlockChain) commitItems(database.Tx, *btcutil.Block, *devXAPCombinedBlock) error {
	return ErrDevXAPCombinedDisabled
}

func (*devXAPCombinedBlock) payout(wire.OutPoint) *wire.TxOut                 { return nil }
func (*devXAPCombinedBlock) installPayouts(*wire.MsgTx, *UtxoViewpoint) error { return nil }
func (planConfig) marketBirth(*wire.MsgTx, wire.OutPoint, *UtxoEntry, wire.NativeXAPContext) bool {
	return false
}

func marketParent(*wire.MsgTx) bool                                                    { return false }
func marketSigops(view *UtxoViewpoint, _ map[*btcutil.Tx]bool, _ int32) *UtxoViewpoint { return view }

func IsPlanAnchor(tx *wire.MsgTx) bool { return false }

func disconnectName(database.Tx, *wire.MsgTx) (bool, error) { return false, nil }
