//go:build xap_plan_chain

package blockchain

import (
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/chainview"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// PlanUnspent checks a confirmed output against the live UTXO set, outside
// block processing. A missing entry can also be a pruned spend. The reader
// must establish inclusion independently and compare its own spend history.
func (b *BlockChain) PlanUnspent(tip chainview.Point, id wire.OutPoint, height uint64, reward bool, original *wire.TxOut) (bool, error) {
	if b.plan.XAPPlan == nil || height == 0 || height > tip.Height || original == nil {
		return false, chainview.ErrHistory
	}
	entry, best, err := b.FetchUtxoEntrySnapshot(id)
	if err != nil {
		return false, err
	}
	if best == nil || best.Hash != tip.Hash || uint64(best.Height) != tip.Height {
		return false, chainview.ErrNotReady
	}
	if entry == nil {
		return false, nil
	}
	if uint64(entry.BlockHeight()) != height || entry.IsCoinBase() != reward || entry.IsNativeXAPTransparent() != (!reward && len(original.Assets) > 0 && !xwire.OriginalOutput(original) && original.SAssets == nil && !xwire.TemplateFunding(original)) ||
		original.SAssets != nil && (reward || !b.PlanMProfile().LocalPrivate(original)) ||
		!equalNativeSpendOutput(nativeSpendEntryOutput(entry), original) {
		return false, chainview.ErrHistory
	}
	return true, nil
}
