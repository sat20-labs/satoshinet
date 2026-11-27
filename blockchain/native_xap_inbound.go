package blockchain

import (
	"bytes"
	"fmt"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

// checkNativeXAPTransparentInboundPair compares one already authenticated
// native-XAP T source output destined for SatoshiNet with its selected actual
// recipient TxOut. The caller supplies the entire original lock and basket
// and precision from accepted deployments, not from the candidate output.
// BindingSat is compared as asset metadata; neither it nor Value is derived
// here. This check does not select pairs, identify a registration, prove
// spendability, or create any output.
func checkNativeXAPTransparentInboundPair(originalLock []byte, originalAssets wire.TxAssets,
	precisions map[string]uint8, actual *wire.TxOut) error {

	if err := wire.CheckNativeXAPTransparentOutput(actual, precisions); err != nil {
		return fmt.Errorf("invalid transparent inbound XAP output: %w", err)
	}
	if !bytes.Equal(originalLock, actual.PkScript) || txscript.IsUnspendable(actual.PkScript) {
		return fmt.Errorf("transparent inbound XAP output does not preserve a usable original lock")
	}
	if !equalNativeXAPParentAssets(originalAssets, actual.Assets) {
		return fmt.Errorf("transparent inbound XAP output does not preserve the original asset basket")
	}
	return nil
}

// nativeXAPTransparentInboundSource is a caller-authenticated destination
// projection, not an RPC claim or evidence of AnchorTx admission. original's
// outpoint is the source logical P:n, not a source host carrier position.
// locator is the already authenticated opaque ASCEND source reference.
type nativeXAPTransparentInboundSource struct {
	original   nativeXAPOriginal
	locator    []byte
	lock       []byte
	assets     wire.TxAssets
	precisions map[string]uint8
}

// nativeXAPTransparentInboundBinding records lineage separately from the
// actual native spend key. It confers no admission, credit or spendability.
type nativeXAPTransparentInboundBinding struct {
	source wire.OutPoint
	native wire.OutPoint
}

// checkNativeXAPTransparentInboundAnchor checks a detached development
// subset: exactly one authenticated SatoshiNet-target output in the source
// and exactly one actual output in a stock AnchorTx. sources must be the
// complete destination projection, not a filtered subset that omits an
// unsupported or ambiguous output. The caller owns authentication, the
// candidate's branch, and all value, fee and admission checks.
func checkNativeXAPTransparentInboundAnchor(target wire.NativeXAPContext, sources []nativeXAPTransparentInboundSource,
	candidate *wire.MsgTx, expectedR chainhash.Hash) (nativeXAPTransparentInboundBinding, error) {

	var zero nativeXAPTransparentInboundBinding
	if target.Universe == ([32]byte{}) || target.ExecChain != ([2]byte{1, 2}) ||
		len(sources) != 1 || candidate == nil || candidate.IsNativeXAP() || len(candidate.TxOut) != 1 ||
		expectedR == (chainhash.Hash{}) {
		return zero, fmt.Errorf("unsupported transparent inbound XAP anchor shape")
	}
	src := sources[0]
	origin := src.original
	if origin.birth.Universe != target.Universe || origin.spendChain != target.ExecChain ||
		(origin.birth.ExecChain != ([2]byte{0, 2}) && origin.birth.ExecChain != ([2]byte{2, 2})) ||
		origin.hostTxID == (chainhash.Hash{}) || origin.outpoint.Hash == (chainhash.Hash{}) ||
		origin.height == 0 || origin.blockHash == (chainhash.Hash{}) {
		return zero, fmt.Errorf("missing or mismatched transparent inbound XAP source")
	}
	if err := sindexer.CheckAnchorTxEncoding(candidate); err != nil {
		return zero, fmt.Errorf("invalid transparent inbound XAP anchor transaction: %w", err)
	}
	locator, err := sindexer.ParsePureXAPAscendScript(candidate.TxIn[0].SignatureScript)
	if err != nil || !bytes.Equal(locator, src.locator) {
		return zero, fmt.Errorf("invalid or mismatched transparent inbound XAP source locator")
	}

	// The one output in this subset is at actual vout 0; the source
	// logical ordinal has no role in finding or naming this output.
	const vout uint32 = 0
	if err := checkNativeXAPTransparentInboundPair(src.lock, src.assets, src.precisions, candidate.TxOut[vout]); err != nil {
		return zero, err
	}
	// Equality alone also matches two nonzero bindings. Native XAP
	// assets crossing in transparently do not bind to sats.
	for _, asset := range candidate.TxOut[vout].Assets {
		if asset.BindingSat != 0 {
			return zero, fmt.Errorf("transparent inbound native XAP assets must have BindingSat=0")
		}
	}
	var base bytes.Buffer
	if err := candidate.SerializeNoWitness(&base); err != nil {
		return zero, fmt.Errorf("cannot serialize transparent inbound XAP anchor base: %w", err)
	}
	r := chainhash.DoubleHashH(base.Bytes())
	if r != expectedR {
		return zero, fmt.Errorf("transparent inbound XAP anchor TxID does not match candidate")
	}
	return nativeXAPTransparentInboundBinding{
		source: origin.outpoint,
		native: wire.OutPoint{Hash: r, Index: vout},
	}, nil
}
