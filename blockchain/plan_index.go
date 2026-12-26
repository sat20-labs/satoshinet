//go:build xap_plan_chain

package blockchain

import (
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/chainview"
)

// PlanPrivateInputs identifies only the spent rows deliberately absent from
// the transparent address index. A missing public input remains an error.
// Connection can already hold chainLock. Read just the committed undo data
// for this block hash, using the same typed decoder as disconnect.
func (b *BlockChain) PlanPrivateInputs(msg *wire.MsgBlock, height int) (map[wire.OutPoint]bool, error) {
	if b.plan.XAPPlan == nil || !b.plan.active(int32(height)) || msg == nil || len(msg.Transactions) < 2 {
		return nil, chainview.ErrHistory
	}
	block := btcutil.NewBlock(msg)
	block.SetHeight(int32(height))
	var rows []SpentTxOut
	err := b.db.View(func(dbTx database.Tx) error {
		var err error
		rows, err = dbFetchSpendJournalEntryScoped(dbTx, block, b.devBTCNativeM)
		return err
	})
	if err != nil {
		return nil, err
	}
	hidden := make(map[wire.OutPoint]bool)
	for _, tx := range msg.Transactions[1:] {
		if !transactionConsumesSpendJournal(tx, false) {
			continue
		}
		if len(rows) < len(tx.TxIn) {
			return nil, chainview.ErrHistory
		}
		for n, in := range tx.TxIn {
			if rows[n].SAssets != nil {
				if !tx.IsNativeXAP() || hidden[in.PreviousOutPoint] {
					return nil, chainview.ErrHistory
				}
				hidden[in.PreviousOutPoint] = true
			}
		}
		rows = rows[len(tx.TxIn):]
	}
	if len(rows) != 0 {
		return nil, chainview.ErrHistory
	}
	return hidden, nil
}
