package blockchain

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	assetcommon "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/indexapi"
	xwire "github.com/sat20-labs/xaplib/wire"
)

func readNativeWithdrawClaim(ctx context.Context, client *indexapi.Client, q indexapi.Query,
	w xwire.Withdraw) (indexapi.FeeClaim, error) {
	claim, err := client.FeeClaim(ctx, indexapi.FeeClaimRequest{Query: q, Chain: w.Chain, Height: w.Height})
	if err != nil {
		return indexapi.FeeClaim{}, err
	}
	if claim.Hash != indexapi.Hex(w.Hash) {
		return indexapi.FeeClaim{}, ruleError(ErrBadTxOutValue, "XAP withdrawal cutoff differs from the canonical source")
	}
	return claim, nil
}

func validateIndexedNativeWithdraw(raw []byte, tx *btcutil.Tx, ctx wire.NativeXAPContext, version int32,
	parent *blockNode, view *UtxoViewpoint, params *chaincfg.Params, accepted *nativeXAPParentSnapshot,
	slots map[byte]uint32, fixedGas *nativeXAPDeploymentRef, claim indexapi.FeeClaim, maxBytes int,
) (*nativeXAPPreparedInputs, int64, wire.TxAssets, error) {
	if fixedGas == nil || fixedGas.name != (wire.AssetName{Protocol: "xap", Type: assetcommon.ASSET_TYPE_FT, Ticker: "gas"}) {
		return nil, 0, nil, ruleError(ErrBadTxInput, "XAP withdrawal requires the actual registered GAS input")
	}
	current, err := accepted.lookupNativeXAPDeployment(ctx.Universe, fixedGas.name)
	if err != nil || current != *fixedGas {
		return nil, 0, nil, nativeXAPParentNotReady(parent, indexapi.ErrChanged)
	}
	inputs, err := prepareNativeXAPInputs(parent, view, ctx, tx.MsgTx().TxIn, accepted, params, slots)
	if err != nil {
		return nil, 0, nil, err
	}
	previous := make(map[wire.OutPoint]txscript.NativeXAPPrevout, len(inputs.ordered))
	for _, input := range inputs.ordered {
		p, err := nativeXAPSignaturePrevout(input.previous, input.deployments)
		if err != nil {
			return nil, 0, nil, err
		}
		previous[input.id] = p
	}
	owner, err := indexapi.ParseID(claim.Owner)
	if err != nil {
		return nil, 0, nil, err
	}
	payout, err := claim.Payout()
	if err != nil {
		return nil, 0, nil, err
	}
	gas := txscript.NativeXAPRegisteredAsset{
		Deployment: txscript.NativeXAPDeployment{Chain: fixedGas.hostChain, HostTxID: fixedGas.hostTxID.String()},
		Precision:  fixedGas.precision,
	}
	sats, fee, err := txscript.VerifyNativeXAPWithdraw(raw, ctx, version, *tx.Hash(), *tx.WitnessHash(),
		previous, &gas, uint64(parent.height)+1, maxBytes, owner, payout)
	if err != nil {
		var scriptErr txscript.Error
		if errors.As(err, &scriptErr) {
			return nil, 0, nil, ruleError(ErrScriptValidation, fmt.Sprintf("native XAP withdrawal: %v", err))
		}
		return nil, 0, nil, ruleError(ErrBadFees, fmt.Sprintf("native XAP withdrawal: %v", err))
	}
	fees := wire.TxAssets{{Name: fixedGas.name, Amount: assetcommon.Decimal{Precision: int(fixedGas.precision), Value: fee}}}
	return inputs, sats, fees, nil
}

// Cold reads authenticate the already committed block and typed spend journal.
// The signed historical payout comes from that commit, never a new pool claim.
func checkWithdrawJournal(block *btcutil.Block, rows []SpentTxOut, height uint64) error {
	offset := 0
	seen := make(map[uint32]bool)
	for i, slot := range block.Transactions() {
		tx := slot.MsgTx()
		if !transactionConsumesSpendJournal(tx, i == 0) {
			continue
		}
		n := len(tx.TxIn)
		if n > len(rows)-offset {
			return devBTCNativeMCorruption("incomplete native withdrawal journal")
		}
		if source, ok := txscript.NativeXAPWithdrawSource(tx); ok {
			if seen[source] || len(tx.TxOut) == 0 || tx.TxOut[0] == nil || len(tx.TxOut[0].Assets) != 1 || n == 0 {
				return devBTCNativeMCorruption("invalid committed native withdrawal")
			}
			seen[source] = true
			amount := tx.TxOut[0].Assets[0].Amount
			if amount.Precision < 0 || amount.Precision > 38 {
				return devBTCNativeMCorruption("invalid committed native withdrawal precision")
			}
			prev := nativeXAPJournalPrevouts(rows[offset : offset+n])
			owner := sha256.Sum256(prev[n-1].PkScript)
			if _, _, err := txscript.CheckNativeXAPWithdrawAmounts(tx, prev, uint8(amount.Precision), height, owner, amount.Value); err != nil {
				return devBTCNativeMCorruption("invalid committed native withdrawal fee or owner")
			}
		}
		offset += n
	}
	return nil
}
