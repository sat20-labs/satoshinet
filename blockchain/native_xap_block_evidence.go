package blockchain

import (
	"fmt"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
)

// VerifyNativeXAPTransparentBlock checks the original wire bytes of a pinned
// regtest block against its transaction and witness commitments. expected
// and params must come from a trusted source and provide the block position
// and PoS v2 schedule independently of the raw coinbase. This passive path
// does not accept a caller-modifiable decoded block as evidence.
//
// The result is a detached wire projection of those bytes, not authority over
// a subsequently edited transaction. This function does not verify chain
// selection, Bootstrap approval (not committed by the coinbase's zero witness
// leaf), transaction authorization, maturity, or XAP effects. No consensus or
// indexer path invokes this function.
func VerifyNativeXAPTransparentBlock(raw []byte, expected wire.NativeXAPBlockRef,
	expectedVersion int32, maxBytes int, params *chaincfg.Params) (*wire.NativeXAPBlock, error) {

	if params == nil || params.Net != wire.RegNet {
		return nil, fmt.Errorf("native XAP evidence requires the trusted regtest schedule")
	}
	posV2 := params.POSV2Active(expected.Height)
	block, err := wire.ParseNativeXAPTransparentBlock(raw, expected, expectedVersion, maxBytes)
	if err != nil {
		return nil, err
	}
	// The wire parser requires a nonempty transaction vector and returns
	// non-nil transactions and inputs parsed in original block order.
	coinbase := block.Transactions[0].Tx
	if coinbase.IsNativeXAP() || !IsCoinBaseTx(coinbase) {
		return nil, ruleError(ErrFirstTxNotCoinbase, "native XAP evidence requires a legacy coinbase at slot zero")
	}

	txTree := newRollingMerkleTreeStore(uint64(len(block.Transactions)))
	witnessTree := newRollingMerkleTreeStore(uint64(len(block.Transactions)))
	seen := make(map[chainhash.Hash]struct{}, len(block.Transactions))
	hasWitness := false
	for i, slot := range block.Transactions {
		if i != 0 && IsCoinBaseTx(slot.Tx) {
			return nil, ruleError(ErrMultipleCoinbases, fmt.Sprintf("block contains second coinbase at index %d", i))
		}
		if _, duplicate := seen[slot.TxID]; duplicate {
			return nil, ruleError(ErrDuplicateTx, fmt.Sprintf("block contains duplicate transaction %s", slot.TxID))
		}
		seen[slot.TxID] = struct{}{}
		txTree.add(slot.TxID)
		if i == 0 {
			witnessTree.add(chainhash.Hash{})
		} else {
			witnessTree.add(slot.WitnessID)
		}
		hasWitness = hasWitness || slot.Tx.HasWitness()
	}
	if root := txTree.finishMerkleRoot(); root != block.Header.MerkleRoot {
		str := fmt.Sprintf("native XAP evidence transaction merkle root is %s, header commits to %s",
			root, block.Header.MerkleRoot)
		return nil, ruleError(ErrBadMerkleRoot, str)
	}

	commitment, found := ExtractWitnessCommitment(btcutil.NewTx(coinbase))
	if !found {
		if posV2 {
			return nil, ruleError(ErrInvalidWitnessCommitment, "POS v2 requires a witness commitment")
		}
		if hasWitness {
			return nil, ruleError(ErrUnexpectedWitness, "block contains witness data, yet no witness commitment present")
		}
		return block, nil
	}
	items := 1
	if posV2 {
		items = 2 // final block, never inferred from the stack or treated as a proposal
	}
	if err := checkWitnessCommitment(commitment, coinbase.TxIn[0].Witness, items, witnessTree.finishMerkleRoot); err != nil {
		return nil, err
	}
	return block, nil
}
