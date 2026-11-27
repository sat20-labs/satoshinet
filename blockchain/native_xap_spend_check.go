package blockchain

import (
	"errors"
	"fmt"

	assetcommon "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

// checkNativeXAPTransparentSpendAtParent rechecks an ordinary T transfer
// in one exact native transaction slot, including actual network fees.
// The caller owns the original block bytes, pinned block identity and schedule,
// and immutable parent views for this read. It cannot supply a prebuilt
// signature prevout map in place of the actual parent lookup.
//
// A successful result returns the actual sats and authenticated GAS debits
// separately, for the existing coinbase fee accounting. fixedGas must be
// established from the instance policy independently of this transaction;
// its deployment is rechecked at the candidate parent. Finality, earlier
// candidate block spends and state application still belong to the caller.
// This helper does not enable admission or handle issuance/registration.
func checkNativeXAPTransparentSpendAtParent(raw []byte, expected wire.NativeXAPBlockRef, expectedVersion int32, maxBytes int,
	params *chaincfg.Params, txIndex uint32, parent *blockNode, utxos *UtxoViewpoint,
	accepted nativeXAPParentReader, fixedGas *nativeXAPDeploymentRef) (int64, wire.TxAssets, error) {
	if params == nil || parent == nil || parent.height < 0 || expected.ParentHash != parent.hash ||
		int64(expected.Height) != int64(parent.height)+1 || utxos == nil || *utxos.BestHash() != parent.hash {
		return 0, nil, nativeXAPParentNotReady(parent, fmt.Errorf("native XAP block is not pinned to the supplied parent view"))
	}
	block, err := VerifyNativeXAPTransparentBlock(raw, expected, expectedVersion, maxBytes, params)
	if err != nil {
		return 0, nil, err
	}
	if txIndex == 0 || uint64(txIndex) >= uint64(len(block.Transactions)) {
		return 0, nil, ruleError(ErrBadTxInput, "invalid native XAP transaction slot")
	}
	slot := block.Transactions[txIndex]
	start, size := slot.Loc.TxStart, slot.Loc.TxLen
	if !slot.Tx.IsNativeXAP() || slot.TxID == (chainhash.Hash{}) || slot.WitnessID == (chainhash.Hash{}) ||
		start < 0 || start > len(raw) || size <= 0 || size > len(raw)-start {
		return 0, nil, wire.ErrInvalidNativeXAPFrame
	}
	prepared, err := prepareNativeXAPTransparentInputs(parent, utxos, expected.Context, slot.Tx.TxIn, accepted, params)
	if err != nil {
		return 0, nil, err
	}
	if prepared == nil || len(prepared.ordered) != len(slot.Tx.TxIn) || len(prepared.byID) != len(slot.Tx.TxIn) {
		return 0, nil, nativeXAPParentNotReady(parent, fmt.Errorf("incomplete native XAP prepared inputs"))
	}
	previous := make(map[wire.OutPoint]txscript.NativeXAPPrevout, len(prepared.ordered))
	for i, p := range prepared.ordered {
		in := slot.Tx.TxIn[i]
		index, found := prepared.byID[p.id]
		if in == nil || p.id != in.PreviousOutPoint || !found || index != i || p.previous == nil ||
			len(p.deployments) != len(p.previous.Assets) {
			return 0, nil, nativeXAPParentNotReady(parent, fmt.Errorf("native XAP input %d has inconsistent prepared facts", i))
		}
		out := txscript.NativeXAPPrevout{Output: p.previous}
		if len(p.deployments) != 0 {
			out.Assets = make(map[wire.AssetName]txscript.NativeXAPRegisteredAsset, len(p.deployments))
		}
		for j, d := range p.deployments {
			if d.name != p.previous.Assets[j].Name {
				return 0, nil, nativeXAPParentNotReady(parent, fmt.Errorf("native XAP input %d deployment order does not match the original basket", i))
			}
			out.Assets[d.name] = txscript.NativeXAPRegisteredAsset{
				Deployment: txscript.NativeXAPDeployment{Chain: d.hostChain, HostTxID: d.hostTxID.String()},
				Precision:  d.precision,
			}
		}
		previous[p.id] = out
	}
	if err := txscript.CheckNativeXAPTransparentKeyPathSignatures(raw[start:start+size], expected.Context,
		expectedVersion, slot.TxID, slot.WitnessID, previous, size); err != nil {
		var scriptErr txscript.Error
		if errors.As(err, &scriptErr) {
			return 0, nil, ruleError(ErrScriptValidation, fmt.Sprintf("native XAP slot %d: %v", txIndex, err))
		}
		return 0, nil, fmt.Errorf("recheck native XAP slot %d with prepared parent facts: %w", txIndex, err)
	}
	baskets, err := projectNativeXAPTransparentBaskets(parent, expected.Context, slot.Tx, prepared, accepted)
	if err != nil {
		return 0, nil, err
	}
	if fixedGas != nil {
		if accepted == nil {
			return 0, nil, nativeXAPParentNotReady(parent, fmt.Errorf("missing authenticated GAS registry"))
		}
		current, err := accepted.lookupNativeXAPDeployment(expected.Context.Universe, fixedGas.name)
		if err != nil {
			return 0, nil, nativeXAPParentNotReady(parent, err)
		}
		if current != *fixedGas || !isNativeXAPParentSnapshot(parent, accepted) {
			return 0, nil, nativeXAPParentNotReady(parent, fmt.Errorf("GAS deployment differs from the candidate parent"))
		}
	}
	sats, gas, err := checkNativeXAPTransparentNetworkFee(slot.Tx, prepared, baskets, fixedGas, uint64(expected.Height))
	if err != nil {
		return 0, nil, err
	}
	if gas.Sign() == 0 {
		return sats, nil, nil
	}
	return sats, wire.TxAssets{{Name: fixedGas.name, Amount: assetcommon.Decimal{Precision: int(fixedGas.precision), Value: gas}}}, nil
}
