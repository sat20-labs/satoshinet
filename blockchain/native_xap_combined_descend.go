package blockchain

import (
	"bytes"
	"encoding/binary"
	"fmt"

	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

// checkNativeXAPTransparentBTCETHDescendPair compares one already selected
// combined registration output with the sole authenticated transparent
// Ethereum route of an original Bitcoin XAP transfer. The caller supplies the
// complete original payment condition, already validated for that Ethereum
// domain, and the actual selected TxOut of its held SatoshiNet candidate.
// The matching D3 bytes do not authorize or replace the original route.
// This check neither selects a candidate or its output index nor establishes
// admission, registration maturity, or any value or fee rule.
func checkNativeXAPTransparentBTCETHDescendPair(original nativeXAPOriginal, originalLock []byte, actual *wire.TxOut) error {
	const bitcoinFamily, ethereumFamily = 0, 2
	if original.birth.ExecChain[0] != bitcoinFamily || original.spendChain[0] != ethereumFamily ||
		original.birth.ExecChain[1] != original.spendChain[1] || len(originalLock) == 0 {
		return fmt.Errorf("missing or mismatched transparent Bitcoin-to-Ethereum source route")
	}
	if actual == nil || len(actual.Assets) != 0 || actual.SAssets != nil {
		return fmt.Errorf("combined XAP DESCEND must be an asset-free output: %w", sindexer.ErrInvalidDescendD3)
	}
	descend, err := sindexer.ParseDescendD3Script(actual.PkScript)
	if err != nil {
		return err
	}
	if descend.Kind != sindexer.DescendD3XAP || descend.Destination != binary.BigEndian.Uint16(original.spendChain[:]) ||
		!bytes.Equal(descend.PayScript, originalLock) {
		return fmt.Errorf("combined XAP DESCEND does not match the original Ethereum domain and payment condition: %w", sindexer.ErrInvalidDescendD3)
	}
	return nil
}
