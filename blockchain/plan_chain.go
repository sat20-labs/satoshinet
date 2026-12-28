//go:build xap_plan_chain

package blockchain

import (
	"context"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
	xwire "github.com/sat20-labs/xaplib/wire"
	"slices"
)

// PlanSource is pinned when the configured account node opens. Current must
// be a nonblocking snapshot, never an RPC or a call back into the node.
type PlanSource struct {
	// ConfigID pins the local provisioning facts for a T-only ledger.
	ConfigID [32]byte
	Chains   []chainview.Activation
	Current  func() (chainview.View, error)
	// Export reads source evidence only during unlocked preparation.
	Export func(context.Context, uint32, string) (indexapi.ExportSource, error)
	// Origin checks the published BTC source and native parent without I/O.
	// It cannot supply an observation for signing or creating a block.
	Origin func() (chainview.Point, indexapi.Frontier, error)
	// ETHOrigin identifies the raw branch for verified historical exports.
	// Current remains mandatory for pool admission and block production.
	ETHOrigin func() (chainview.Point, indexapi.Frontier, error)
	// FeeCut reads the source cutoff and prior settlement at the exact
	// candidate parent, only during unlocked preparation.
	PoolOwner [32]byte
	FeeCut    func(context.Context, indexapi.Frontier, indexapi.ExternalCut) (indexapi.CutFacts, error)
	// HistoricalFeeCut is restricted to received blocks. Bind both
	// external branches so a change to either invalidates preparation.
	HistoricalFeeCut func(context.Context, indexapi.Frontier, indexapi.Frontier, indexapi.ExternalCut) (indexapi.CutFacts, error)
	// The M profile and its public deployment lookup are present together.
	M          *txscript.PlanM
	Registered func(chainview.Point, indexapi.Frontier, wire.AssetName) (txscript.NativeXAPRegisteredAsset, error)
	// Previous returns a detached T or M output from the same verified prefix.
	// No wallet or pending transaction is a source of deployment facts.
	Backing  func(chainview.Point, indexapi.Frontier, wire.AssetName) (xwire.Backing, error)
	Previous func(chainview.Point, indexapi.Frontier, wire.OutPoint) (txscript.NativeXAPPrevout, indexapi.PlanReceipt, error)
}

type planConfig struct{ XAPPlan *PlanSource }

func (p planConfig) pin(params *chaincfg.Params) (planConfig, error) {
	if p.XAPPlan == nil {
		return planConfig{}, nil
	}
	source := *p.XAPPlan
	if params == nil || params.Net != chaincfg.XAPParams().Net || params.GenesisHash == nil || *params.GenesisHash != *chaincfg.XAPParams().GenesisHash ||
		source.Current == nil || (source.Export == nil) != (source.Origin == nil) || source.Previous != nil && source.Export == nil ||
		source.ETHOrigin != nil && source.Export == nil ||
		(source.FeeCut != nil) != (source.PoolOwner != ([32]byte{})) ||
		(source.FeeCut != nil) != (source.HistoricalFeeCut != nil) ||
		source.FeeCut != nil && (source.Previous == nil || source.ETHOrigin == nil) {
		return planConfig{}, chainview.ErrHistory
	}
	if source.Export != nil && source.M == nil && source.ConfigID == ([32]byte{}) {
		return planConfig{}, chainview.ErrHistory
	}
	if (source.M == nil) != (source.Registered == nil) || source.M != nil && (source.Previous == nil || len(source.M.Verifiers().Pins()) == 0) {
		return planConfig{}, chainview.ErrHistory
	}
	if source.M != nil {
		profile := *source.M
		source.M = &profile
	}
	source.Chains = slices.Clone(source.Chains)
	if _, err := chainview.Commitment(source.Chains, 0, nil); err != nil {
		return planConfig{}, err
	}
	return planConfig{XAPPlan: &source}, nil
}

// Historical validation reads only committed observations. It remains
// possible during indexing, recovery and temporary loss of a live host.
func (p planConfig) historical(block *wire.MsgBlock, height int32) error {
	if p.XAPPlan == nil {
		return nil
	}
	if height < 1 || block == nil || len(block.Transactions) == 0 || block.Transactions[0] == nil {
		return chainview.ErrHistory
	}
	_, err := chainview.ReadCommitment(p.XAPPlan.Chains, uint64(height), block.Transactions[0].TxOut)
	return err
}

func (p planConfig) active(height int32) bool {
	if p.XAPPlan == nil || height < 1 {
		return false
	}
	for _, a := range p.XAPPlan.Chains {
		if a.Start <= uint64(height) {
			return true
		}
	}
	return false
}

func (p planConfig) tips(parent chainhash.Hash, height int32) ([]chainview.Observation, error) {
	if height < 1 {
		return nil, chainview.ErrHistory
	}
	if !p.active(height) {
		return nil, nil
	}
	v, err := p.XAPPlan.Current()
	if err != nil {
		return nil, err
	}
	return v.Ready(p.XAPPlan.Chains, chainview.Point{Height: uint64(height - 1), Hash: parent})
}

func (p planConfig) current(block *wire.MsgBlock, height int32) error {
	if p.XAPPlan == nil {
		return nil
	}
	if block == nil || len(block.Transactions) == 0 || block.Transactions[0] == nil || height < 1 {
		return chainview.ErrHistory
	}
	got, err := chainview.ReadCommitment(p.XAPPlan.Chains, uint64(height), block.Transactions[0].TxOut)
	if err != nil {
		return err
	}
	want, err := p.tips(block.Header.PrevBlock, height)
	if err != nil {
		return err
	}
	if !slices.Equal(got, want) {
		return chainview.ErrNotReady
	}
	return nil
}

func (b *BlockChain) PlanOutput(parent chainhash.Hash, height int32) (*wire.TxOut, error) {
	if b.plan.XAPPlan == nil {
		return nil, nil
	}
	tips, err := b.plan.tips(parent, height)
	if err != nil {
		return nil, err
	}
	return chainview.Commitment(b.plan.XAPPlan.Chains, uint64(height), tips)
}

func (b *BlockChain) CheckPlanCandidate(block *wire.MsgBlock) error {
	if b.plan.XAPPlan == nil {
		return nil
	}
	best := b.BestSnapshot()
	if block == nil || block.Header.PrevBlock != best.Hash {
		return chainview.ErrNotReady
	}
	if err := b.plan.current(block, best.Height+1); err != nil {
		return err
	}
	if _, err := b.prepareItems(block, false); err != nil {
		return err
	}
	return b.plan.current(block, best.Height+1)
}

func (b *BlockChain) XAPEnabled() bool { return b != nil && b.plan.XAPPlan != nil }
