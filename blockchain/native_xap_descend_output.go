package blockchain

import (
	"bytes"
	"fmt"
	xwire "github.com/sat20-labs/xaplib/wire"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

// nativeXAPTransparentBTCDescendOutput preserves the original native output
// index separately from the actual Bitcoin target selected by that output.
type nativeXAPTransparentBTCDescendOutput struct {
	vout   uint32
	target common.BTCDescendD3Target
}

// readNativeXAPBTCDescendTarget checks the target description after the
// caller has classified the canonical outer D3 script and selected BTC T/M.
// It neither queries Bitcoin nor establishes ownership or spendability.
func readNativeXAPBTCDescendTarget(script []byte, destination uint16) (common.BTCDescendD3Target, error) {
	kind, raw, err := common.ReadDataFromNullDataScript(script)
	if err != nil || kind != common.CONTENT_TYPE_DESCENDING {
		return common.BTCDescendD3Target{}, common.ErrInvalidDescendD3
	}
	target, err := common.ParseBTCDescendD3TM(raw)
	if err != nil || target.Destination != destination ||
		target.OutPoint.Hash == (chainhash.Hash{}) {
		return common.BTCDescendD3Target{}, common.ErrInvalidDescendD3
	}
	return target, nil
}

// preflightNativeXAPTransparentBTCDescendOutputs is only for the explicitly
// selected native T departure to Bitcoin using the target-OutPoint D3 form.
// The caller owns the parsed original transaction and the immutable inputs
// prepared for its exact parent with prepareNativeXAPTransparentInputs.
// This checks only the selected BTC output descriptions and registered
// precision. It neither chooses a D3 format nor establishes target existence,
// ownership, maturity, conservation, fees or acceptance. The named native T
// scratch calls it. Neither errors nor absence permit fallback to legacy
// DeAnchor.
func preflightNativeXAPTransparentBTCDescendOutputs(parent *blockNode, tx *wire.MsgTx,
	prepared *nativeXAPPreparedInputs) ([]nativeXAPTransparentBTCDescendOutput, error) {

	candidates, native, err := common.ClassifyNativeXAPDescends(tx, nil)
	if err != nil {
		return nil, err
	}
	if !native {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	var outputs []nativeXAPTransparentBTCDescendOutput
	for _, candidate := range candidates {
		if candidate.Descend.Destination>>8 != 0 {
			continue // only the BTC family, not another chain's lock grammar
		}
		if candidate.Mode != 0 {
			return nil, wire.ErrNativeXAPWireDisabled
		}
		out := tx.TxOut[candidate.Vout]
		target, err := readNativeXAPBTCDescendTarget(out.PkScript, candidate.Descend.Destination)
		if err != nil {
			return nil, fmt.Errorf("native XAP vout %d has an invalid Bitcoin target or payment script: %w",
				candidate.Vout, err)
		}
		outputs = append(outputs, nativeXAPTransparentBTCDescendOutput{vout: candidate.Vout, target: target})
	}
	if len(outputs) == 0 {
		return nil, nil
	}

	notReady := func(cause error) ([]nativeXAPTransparentBTCDescendOutput, error) {
		return nil, nativeXAPParentNotReady(parent, cause)
	}
	if parent == nil || parent.height < 0 || prepared == nil ||
		prepared.parentHash != parent.hash || prepared.parentHeight != parent.height ||
		len(prepared.ordered) != len(tx.TxIn) || len(prepared.byID) != len(tx.TxIn) {
		return notReady(fmt.Errorf("missing prepared parent inputs for native XAP BTC D3"))
	}
	var context bytes.Buffer
	if err := tx.WriteNativeXAPContext(&context); err != nil {
		return nil, err
	}
	if !bytes.Equal(context.Bytes(), append(prepared.context.Universe[:], prepared.context.ExecChain[:]...)) {
		return notReady(fmt.Errorf("native XAP BTC D3 context differs from the prepared parent inputs"))
	}
	registered := make(map[wire.AssetName]nativeXAPDeploymentRef)
	precisions := make(map[string]uint8)
	for i, in := range prepared.ordered {
		index, ok := prepared.byID[in.id]
		if !ok || index != i || tx.TxIn[i] == nil || tx.TxIn[i].PreviousOutPoint != in.id ||
			in.previous == nil || len(in.previous.Assets) != len(in.deployments) {
			return notReady(fmt.Errorf("native XAP BTC D3 input %d does not match the prepared snapshot", i))
		}
		for j, d := range in.deployments {
			if d.name != in.previous.Assets[j].Name || d.hostTxID == (chainhash.Hash{}) {
				return notReady(fmt.Errorf("native XAP BTC D3 input %d has inconsistent deployment evidence", i))
			}
			if previous, ok := registered[d.name]; ok && previous != d {
				return notReady(fmt.Errorf("native XAP BTC D3 asset %s has conflicting deployment evidence", d.name.String()))
			}
			registered[d.name] = d
			precisions[xwire.XAPCode(d.name)] = d.precision
		}
	}
	for _, checked := range outputs {
		out := tx.TxOut[checked.vout]
		for i := range out.Assets {
			name := out.Assets[i].Name
			if _, ok := registered[name]; !ok {
				return notReady(fmt.Errorf("native XAP BTC D3 asset %s lacks prepared deployment evidence", name.String()))
			}
		}
		if err := wire.CheckNativeXAPTransparentOutput(out, precisions); err != nil {
			return nil, fmt.Errorf("native XAP BTC D3 vout %d does not match its registered assets: %w", checked.vout, err)
		}
	}
	return outputs, nil
}
