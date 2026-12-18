//go:build xap_plan_chain

package blockchain

import (
	"errors"
	"slices"
	"testing"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/chainview"
)

// Exercise the existing regression-chain approval, storage and ACK path.
// Only the external host frontiers are controlled by this fixture.
func TestPlanChainPOSAcceptance(t *testing.T) {
	t.Run("commitment", func(t *testing.T) { checkPlanApproval(t, false) })
	t.Run("ordinary_fees", func(t *testing.T) { checkPlanApproval(t, true) })
}

func checkPlanApproval(t *testing.T, funded bool) {
	t.Helper()
	fixture, ready, key, pub, proposal, closeChain := setupPOSChain(t)
	defer closeChain()
	base := chainview.Point{Hash: fixture.BestSnapshot().Hash}
	chains := []chainview.Activation{{Chain: 2, Start: 1}, {Chain: 514, Start: 1}}
	view := chainview.View{Parent: base}
	for i, a := range chains {
		pt := chainview.Point{Height: []uint64{121, 2000}[i], Hash: [32]byte{byte(i + 1)}}
		view.Hosts = append(view.Hosts, chainview.Frontier{Chain: a.Chain, Observed: pt, Indexed: pt, Applied: pt, Complete: true})
	}
	cfg := Config{DB: fixture.db, ChainParams: fixture.ChainParams(), TimeSource: NewMedianTime(), AssetIndexReadiness: ready}
	cfg.XAPPlan = &PlanSource{Chains: chains, Current: func() (chainview.View, error) { return view, nil }}
	chain, err := New(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	output, err := chain.PlanOutput(proposal.Header.PrevBlock, 1)
	if err != nil || output == nil {
		t.Fatalf("candidate output: %v", err)
	}
	assemble := func(outputs ...*wire.TxOut) *wire.MsgBlock {
		block := proposal.Copy()
		for _, out := range outputs {
			block.Transactions[0].AddTxOut(out)
		}
		block.Header.MerkleRoot = CalcMerkleRoot(btcutil.NewBlock(block).Transactions(), false)
		return block
	}
	candidate := assemble(output)
	signed := 0
	signer := func(data []byte) ([]byte, error) { signed++; return signPOS(key)(data) }
	if funded {
		// The regression subsidy is zero. Use the existing POS fixture's
		// initial UTXOs, independent of the proposal and the spend journal.
		inputs := []wire.OutPoint{{Hash: chainhash.Hash{42}}, {Hash: chainhash.Hash{43}}}
		err := chain.db.Update(func(tx database.Tx) error {
			for _, id := range inputs {
				if err := dbPutUtxoEntry(tx.Metadata().Bucket(utxoSetBucketName), id,
					&UtxoEntry{amount: 100, pkScript: []byte{txscript.OP_TRUE}, blockHeight: 0}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		makeBlock := func(reward int64, fees ...int64) *wire.MsgBlock {
			b := candidate.Copy()
			b.Transactions[0].TxOut[0].Value = reward
			for i, fee := range fees {
				spend := wire.NewMsgTx(2)
				spend.AddTxIn(wire.NewTxIn(&inputs[i], nil, nil))
				spend.AddTxOut(wire.NewTxOut(100-fee, nil, b.Transactions[0].TxOut[0].PkScript))
				b.Transactions = append(b.Transactions, spend)
			}
			updatePOSCommitments(b)
			return b
		}
		refuse := func(b *wire.MsgBlock, code ErrorCode) {
			t.Helper()
			var rule RuleError
			if err := chain.CheckConnectBlockTemplate(btcutil.NewBlock(b)); !errors.As(err, &rule) || rule.ErrorCode != code {
				t.Fatalf("ordinary template expected %v, got %v", code, err)
			}
			got, err := chain.ApprovePOSBlock(b, pub, signer)
			if !errors.As(err, &rule) || rule.ErrorCode != code || got != nil || signed != 0 || chain.BestSnapshot().Height != 0 {
				t.Fatalf("invalid ordinary proposal: %v signatures=%d", err, signed)
			}
		}
		refuse(makeBlock(14, 14), ErrBadFees)
		refuse(makeBlock(31, 14, 17), ErrBadFees)
		refuse(makeBlock(31, 15, 17), ErrBadCoinbaseValue)
		refuse(makeBlock(33, 15, 17), ErrBadCoinbaseValue)
		candidate = makeBlock(32, 15, 17)
	}
	reject := func(block *wire.MsgBlock, want error) {
		t.Helper()
		got, err := chain.ApprovePOSBlock(block, pub, signer)
		if got != nil || !errors.Is(err, want) || signed != 0 || chain.BestSnapshot().Height != 0 {
			t.Fatalf("approval changed before verification: %v signatures=%d", err, signed)
		}
	}
	reject(assemble(), chainview.ErrHistory)
	reject(assemble(output, output), chainview.ErrHistory)
	noncanonical := *output
	noncanonical.PkScript = slices.Clone(output.PkScript)
	noncanonical.PkScript[1]++
	noncanonical.PkScript[6] |= 0x80
	noncanonical.PkScript = slices.Insert(noncanonical.PkScript, 7, byte(0))
	reject(assemble(&noncanonical), chainview.ErrHistory)
	view.Hosts[1].Applied.Height--
	reject(candidate, chainview.ErrNotReady)
	view.Hosts[1].Applied = view.Hosts[1].Observed
	stored, err := chain.ApprovePOSBlock(candidate, pub, signer)
	if err != nil || stored == nil || signed != 1 || chain.BestSnapshot().Height != 1 ||
		len(stored.MsgBlock().Transactions[0].TxIn[0].Witness) != 2 {
		t.Fatalf("approval: %v signatures=%d", err, signed)
	}
	// The durable historical block and its ACK are independent of today's
	// host availability and must never request a second approval.
	view.Hosts[0].Complete = false
	ack, err := chain.ApprovePOSBlock(candidate, pub, signer)
	if err != nil || ack == nil || *ack.Hash() != *stored.Hash() || signed != 1 {
		t.Fatalf("stored reply: %v", err)
	}
	raw, err := chain.BlockByHeight(1)
	if err != nil {
		t.Fatal(err)
	}
	if funded {
		if ok, err := chain.PlanOrdinary(raw); err != nil || !ok {
			t.Fatalf("ordinary journal and miner settlement: %v", err)
		}
		journal, err := chain.FetchSpendJournal(raw)
		if err != nil || len(journal) != 2 || journal[0].Amount != 100 || journal[1].Amount != 100 ||
			raw.MsgBlock().Transactions[0].TxOut[0].Value != 32 {
			t.Fatalf("ordinary previous values or reward changed: %v", err)
		}
		t.Log("14 refused even with another tip, 15 + 17 paid and 32 stored, 31 and 33 refused before signing")
	}
	tips, err := chainview.ReadCommitment(chains, 1, raw.MsgBlock().Transactions[0].TxOut)
	if err != nil || !slices.Equal(tips, []chainview.Observation{{Chain: 2, Height: 121}, {Chain: 514, Height: 2000}}) {
		t.Fatalf("stored observations: %v %v", tips, err)
	}
}
