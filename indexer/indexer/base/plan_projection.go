//go:build xap_plan_chain

package base

import (
	"fmt"

	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/contract"
	"github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
)

type PlanInputs func(*wire.MsgBlock, int) (map[wire.OutPoint]bool, error)

// SyncPlanBlock projects an accepted block, preserving every physical ordinal
// for the contract and history indexers. Only ordinary spendable funds belong
// in the transparent UTXO table. The node owns the private predecessor facts.
func (b *BaseIndexer) SyncPlanBlock(block *wire.MsgBlock, height, tip int, read PlanInputs) error {
	if block == nil || b.chaincfgParam.Net != chaincfg.XAPParams().Net || read == nil {
		return wire.ErrInvalidNativeXAPFrame
	}
	bk := ConvertBlock(block, height, b.chaincfgParam)
	if bk == nil {
		return wire.ErrInvalidNativeXAPFrame
	}
	var hidden map[wire.OutPoint]bool
	var projection map[*common.Transaction]*projectedRows
	for i, tx := range bk.Transactions {
		msg := tx.MsgTx
		if i == 0 || msg == nil {
			continue
		}
		_, anchor := common.PlanLocator(msg)
		result := contract.MarketResult(msg)
		if !anchor && !msg.IsNativeXAP() && !result {
			continue
		}
		if anchor && (len(msg.TxOut) != 1 || len(msg.TxIn[0].Witness) != 0) {
			return wire.ErrInvalidNativeXAPFrame
		}
		if msg.IsNativeXAP() {
			ctx, _, _ := msg.NativeXAPFields()
			if ctx.ExecChain != [2]byte{envelope.SatoshiNet, envelope.PlanNetwork} {
				return wire.ErrInvalidNativeXAPFrame
			}
		}
		if hidden == nil && !anchor && (msg.IsNativeXAPSemiSpend() || msg.IsNativeXAPFullMove()) {
			var err error
			hidden, err = read(block, height)
			if err != nil {
				return err
			}
			if hidden == nil {
				return wire.ErrInvalidNativeXAPFrame
			}
		}
		if projection == nil {
			projection = make(map[*common.Transaction]*projectedRows)
		}
		rows := &projectedRows{inputs: make([]bool, len(tx.Inputs)), outputs: make([]bool, len(tx.Outputs))}
		projection[tx] = rows
		for n, in := range msg.TxIn {
			rows.inputs[n] = !anchor && !hidden[in.PreviousOutPoint]
		}
		for n, out := range msg.TxOut {
			if out.SAssets != nil || txscript.IsUnspendable(out.PkScript) {
				continue
			}
			if result {
				_, route, err := wire.MarketRecipient(out.PkScript)
				if err != nil {
					return err
				}
				if len(route) > 0 {
					continue
				}
			}
			rows.outputs[n] = true
		}
	}
	if code := b.syncBlockSatsProjection(bk, tip, false, false, projection); code != 0 {
		return fmt.Errorf("sync plan block %d failed, %d", height, code)
	}
	return nil
}
