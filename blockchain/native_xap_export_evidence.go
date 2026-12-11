package blockchain

import (
	"fmt"

	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

// NativeXAPTransparentExportEvidence is a detached projection of one physical
// D3 TxOut from the original block. Destination is the two-byte family/network
// tag as encoded in D3, and PayScript is its entire unchanged payment condition.
// The evidence is not a claim that this output can be spent.
type NativeXAPTransparentExportEvidence struct {
	OutPoint    wire.OutPoint
	BirthHeight int32
	BirthHash   chainhash.Hash
	Destination uint16
	PayScript   []byte
	Assets      wire.TxAssets
}

// VerifyNativeXAPTransparentExport replays both block commitments from raw
// bytes against the caller's pinned block reference and independently supplied
// regtest schedule. It then matches the requested native Base ID (the actual
// host TxID) at the exact transaction slot and decodes D3 at the real vout.
// It accepts neither a decoded DTO nor a transaction's locally computed ID in
// place of those original bytes. Chain selection, Bootstrap approval, source
// authorization, asset definitions, target lock eligibility and maturity are
// separate checks. No node or indexer path invokes this function.
func VerifyNativeXAPTransparentExport(raw []byte, expected wire.NativeXAPBlockRef,
	expectedVersion int32, maxBytes int, params *chaincfg.Params, txIndex uint32,
	outPoint wire.OutPoint) (NativeXAPTransparentExportEvidence, error) {

	var zero NativeXAPTransparentExportEvidence
	if txIndex == 0 || outPoint.Hash == (chainhash.Hash{}) {
		return zero, fmt.Errorf("invalid native XAP export position or transaction ID")
	}
	block, err := VerifyNativeXAPTransparentBlock(raw, expected, expectedVersion, maxBytes, params)
	if err != nil {
		return zero, err
	}
	if uint64(txIndex) >= uint64(len(block.Transactions)) {
		return zero, fmt.Errorf("native XAP export transaction index %d is outside the original block", txIndex)
	}
	slot := block.Transactions[txIndex]
	if slot.TxID != outPoint.Hash || !slot.Tx.IsNativeXAP() || uint64(outPoint.Index) >= uint64(len(slot.Tx.TxOut)) {
		return zero, fmt.Errorf("native XAP export %s does not match the original transaction slot and vout", outPoint)
	}
	candidates, _, err := common.ClassifyNativeXAPDescends(slot.Tx, nil)
	if err != nil {
		return zero, err
	}
	for _, candidate := range candidates {
		if candidate.Vout != outPoint.Index {
			continue
		}
		output := slot.Tx.TxOut[candidate.Vout]
		if candidate.Mode != 0 || output.SAssets != nil || len(output.Assets) == 0 {
			return zero, fmt.Errorf("native XAP export %s is not a transparent asset output", outPoint)
		}
		for _, a := range output.Assets {
			if a.Amount.Validate() != nil || a.Amount.Value.Sign() <= 0 {
				return zero, fmt.Errorf("native XAP export %s has a nonpositive or invalid asset amount", outPoint)
			}
		}
		return NativeXAPTransparentExportEvidence{
			OutPoint:    wire.OutPoint{Hash: slot.TxID, Index: candidate.Vout},
			BirthHeight: block.Reference.Height,
			BirthHash:   block.Reference.Hash,
			Destination: candidate.Descend.Destination,
			PayScript:   candidate.Descend.PayScript,
			Assets:      output.Assets.Clone(),
		}, nil
	}
	return zero, fmt.Errorf("native XAP export %s has no D3 output at the original vout", outPoint)
}
