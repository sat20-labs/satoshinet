package blockchain

import (
	"math/big"

	"github.com/sat20-labs/indexer/common"

	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

// Project the already authenticated parent vectors for the shared transfer
// arithmetic, without creating a second authorization path.
func nativeXAPTransferFeeFacts(tx *wire.MsgTx, previous []*wire.TxOut,
	baskets nativeXAPTransparentBaskets, fixedGas *nativeXAPDeploymentRef, height uint64) (int64, *big.Int, error) {
	facts := make(map[wire.OutPoint]txscript.NativeXAPPrevout, len(previous))
	registered := make(map[wire.AssetName]nativeXAPDeploymentRef)
	for i, b := range baskets.inputs {
		ds := make([]nativeXAPDeploymentRef, len(b.entries))
		for j, entry := range b.entries {
			ds[j] = entry.deployment
			if prior, exists := registered[entry.deployment.name]; exists && prior != entry.deployment {
				return 0, nil, wire.ErrInvalidNativeXAPFrame
			}
			registered[entry.deployment.name] = entry.deployment
		}
		p, err := nativeXAPSignaturePrevout(previous[i], ds)
		if err != nil {
			return 0, nil, err
		}
		facts[b.previous] = p
	}
	// The source projection separately authenticated every output
	// deployment. Do not reinterpret an output's registry metadata as the
	// input's deployment merely because the name happens to match.
	for _, out := range baskets.outputs {
		for _, entry := range out {
			if prior, exists := registered[entry.deployment.name]; !exists || prior != entry.deployment {
				return 0, nil, wire.ErrInvalidNativeXAPFrame
			}
		}
	}
	var gas *txscript.NativeXAPRegisteredAsset
	if fixedGas != nil {
		if fixedGas.name.Protocol != "xap" || fixedGas.name.Type != common.ASSET_TYPE_FT || fixedGas.name.Ticker != "gas" {
			return 0, nil, wire.ErrInvalidNativeXAPFrame
		}
		gas = &txscript.NativeXAPRegisteredAsset{
			Deployment: txscript.NativeXAPDeployment{Chain: fixedGas.hostChain, HostTxID: fixedGas.hostTxID.String()},
			Precision: fixedGas.precision,
		}
	}
	return txscript.CheckNativeXAPTransparentTransferBalance(tx, facts, gas, height)
}
