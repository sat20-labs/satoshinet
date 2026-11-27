//go:build darwin || linux

package blockchain

import (
	"context"
	"slices"
	"sync"

	btchash "github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
)

// Use the existing private development source. It verifies the complete
// Bitcoin/XAP transaction and canonical included cut, including predecessor
// maturity. The original output need NOT already be mature before registering R.
func openDevXAPCombinedSource(cfg DevXAPCombinedRegistrationConfig) (devXAPCombinedSource, error) {
	if cfg.BTCETHFull != nil {
		return openDevBTCETHFullCombinedSource(cfg)
	}
	if !validDevASCENDIdentity(cfg.Socket, cfg.Instance, cfg.BitcoinGenesis, cfg.Universe) {
		return nil, ErrDevXAPCombinedUnavailable
	}
	// Bind the permission-checked inode at first successful use, not at
	// chain startup. Cold receipt reads/undo need no live Bitcoin source.
	var (
		mu     sync.Mutex
		client *devASCENDClient
	)
	return func(ctx context.Context, slots []devXAPCombinedCandidate) error {
		mu.Lock()
		if client == nil {
			client, _ = newDevASCENDClient(cfg.Socket, cfg.Instance, cfg.BitcoinGenesis, cfg.Universe)
		}
		c := client
		mu.Unlock()
		if c == nil {
			return ErrDevXAPCombinedUnavailable
		}
		target := wire.NativeXAPContext{Universe: cfg.Universe, ExecChain: [2]byte{1, 2}}
		var fence devASCENDFence
		for i := range slots {
			slot := &slots[i]
			source, err := c.prepare(ctx, btchash.Hash(slot.receipt.originHost))
			if err != nil {
				// The current source returns 503 for absent, invalid or
				// unavailable history. It is never an invalidity verdict.
				return ErrDevXAPCombinedUnavailable
			}
			if i == 0 {
				fence = source.reply.Fence
			} else if fence.Instance != source.reply.Fence.Instance ||
				fence.ReplayEpoch != source.reply.Fence.ReplayEpoch ||
				!slices.Equal(fence.Chains, source.reply.Fence.Chains) {
				return ErrDevXAPCombinedUnavailable
			}
			// The private source verifies only this BTC-prefix projection
			// (no inherited non-BTC maturity reference). An unexpected
			// cross-chain dependency must not be treated as evidence for
			// this SatoshiNet parent. Other fence rows do not authorize R.
			for _, dependency := range source.reply.Dependencies {
				if dependency.Chain != devASCENDBTC {
					return ErrDevXAPCombinedUnavailable
				}
			}
			// Authentication has selected XAP, not STP. All source outputs
			// in this development slice carry solely the registered BTC Gas.
			for _, out := range source.reply.Outputs {
				if len(out.Assets) != 1 || out.Assets[0].Ticker != "gas" {
					return rejectDevXAPCombined("only transparent BTC Gas is supported")
				}
			}
			original, err := matchDevBTCETHCombinedPair(target, slot.tx, 0, 0, source)
			if err != nil {
				return rejectDevXAPCombined("D3 does not match the original transparent BTC-to-ETH XAP route")
			}
			selected := &source.reply.Outputs[original.outpoint.Index]
			slot.receipt.originHost = original.hostTxID
			slot.receipt.originWitness = chainhash.Hash(source.witnessID)
			slot.receipt.originBlock = original.blockHash
			slot.receipt.originHeight = original.height
			slot.receipt.originIndex = source.reply.TxIndex
			slot.receipt.xap = original.outpoint
			copy(slot.receipt.payScript[:], selected.Lock)
		}
		return nil
	}, nil
}
