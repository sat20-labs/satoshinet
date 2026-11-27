package txscript

import (
	"bytes"
	"crypto/sha256"
	"fmt"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
)

// NativeXAPDeployment is an asset's accepted Bitcoin deployment identity,
// not the ID of the native transaction being spent or a virtual XAP ID.
// This is a source fact, not a new wire field or its preimage encoding.
type NativeXAPDeployment struct {
	Chain    [2]byte // XAP family, network
	HostTxID string  // canonical Bitcoin display hash from the accepted registry
}

// The registry's display hash is reversed from its native raw hash bytes.
// This parser rejects truncated/padded/noncanonical representations before
// using the same Hash[:] convention as a normal wire.OutPoint.
func (d NativeXAPDeployment) rawHostHash(chain [2]byte) (chainhash.Hash, error) {
	if d.Chain != chain || len(d.HostTxID) != chainhash.MaxHashStringSize {
		return chainhash.Hash{}, wire.ErrInvalidNativeXAPFrame
	}
	h, err := chainhash.NewHashFromStr(d.HostTxID)
	if err != nil || h == nil || *h == (chainhash.Hash{}) || h.String() != d.HostTxID {
		return chainhash.Hash{}, wire.ErrInvalidNativeXAPFrame
	}
	return *h, nil
}

type NativeXAPRegisteredAsset struct {
	Deployment NativeXAPDeployment
	Precision  uint8
}

// NativeXAPPrevout joins the actual spendable output to the registry facts
// from its accepted source. The caller authenticates both in the same view;
// neither can be filled from the wallet's requested transaction or ticker
// alone. Bitcoin deployment IDs are required for all XAP asset entries.
type NativeXAPPrevout struct {
	Output *wire.TxOut
	Assets map[wire.AssetName]NativeXAPRegisteredAsset
}

type nativeXAPTaprootAsset struct {
	asset           wire.AssetInfo
	deploymentChain [2]byte
	deploymentHash  chainhash.Hash
}

type nativeXAPTaprootInput struct {
	prevout   wire.OutPoint
	pkScript  []byte
	signature []byte // detached original TxIn key-path witness; nil only in a draft
	value     int64
	assets    []nativeXAPTaprootAsset
}

// A detached, transaction-local projection for review. This deliberately
// cannot be supplied as legacy TxSigHashes by callers. The amount midstate
// commits to each original asset and its authenticated Bitcoin deployment.
// Context and framed TxData remain separate until the common TapSighash
// writer. None of this is a cache entry or a witness authorization.
type nativeXAPTaprootIngredients struct {
	version   int32
	lockTime  uint32
	prevouts  chainhash.Hash
	sequences chainhash.Hash
	pkScripts chainhash.Hash
	outputs   chainhash.Hash
	amounts   chainhash.Hash
	inputs    []nativeXAPTaprootInput
	context   []byte
	txData    []byte
}

// prepareNativeXAPTaprootIngredients prepares the common per-transaction
// components for the first proof-free, physical P2TR profile only. Pass the
// independently pinned version/context and do not mutate the transaction or
// accepted prevouts during the projection. Keep only the original draft or
// single-signature slots; verifyNativeXAPTaprootInputs requires all signatures.
// maxBytes bounds the combined canonical output vector, Context and TxData;
// the caller authenticates the full transaction and its wire budget first.
func prepareNativeXAPTaprootIngredients(tx *wire.MsgTx, expectedVersion int32, expected wire.NativeXAPContext,
	previous map[wire.OutPoint]NativeXAPPrevout, maxBytes int) (*nativeXAPTaprootIngredients, error) {
	if !tx.IsNativeXAP() || tx.Version != expectedVersion || maxBytes <= 0 {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	prevouts := make(map[wire.OutPoint]*wire.TxOut, len(previous))
	for id, entry := range previous {
		prevouts[id] = entry.Output
	}
	if err := CheckNativeXAPPrevouts(tx, expected, prevouts); err != nil {
		return nil, err
	}
	var context, data bytes.Buffer
	if err := tx.WriteNativeXAPContext(&context); err != nil {
		return nil, err
	}
	if err := tx.WriteNativeXAPTxData(&data, maxBytes-context.Len()); err != nil {
		return nil, err
	}
	outputsHash := sha256.New()
	if err := tx.WriteNativeXAPOutputs(outputsHash, maxBytes-context.Len()-data.Len()); err != nil {
		return nil, err
	}

	inputs := make([]nativeXAPTaprootInput, len(tx.TxIn))
	byName := make(map[wire.AssetName]NativeXAPRegisteredAsset)
	byDeployment := make(map[NativeXAPDeployment]wire.AssetName)
	btcChain := [2]byte{0, expected.ExecChain[1]} // Bitcoin family in the same network
	for i, in := range tx.TxIn {
		p := previous[in.PreviousOutPoint]
		if !IsPayToTaproot(p.Output.PkScript) || len(p.Assets) != len(p.Output.Assets) {
			return nil, fmt.Errorf("native XAP input %d lacks a supported registered P2TR prevout", i)
		}
		rawSig, err := nativeXAPKeyPathSignature(in.Witness)
		if err != nil {
			return nil, fmt.Errorf("native XAP input %d: %w", i, err)
		}
		input := nativeXAPTaprootInput{prevout: in.PreviousOutPoint, pkScript: bytes.Clone(p.Output.PkScript),
			signature: bytes.Clone(rawSig), value: p.Output.Value}
		if len(p.Output.Assets) != 0 {
			precisions := make(map[string]uint8, len(p.Output.Assets))
			input.assets = make([]nativeXAPTaprootAsset, len(p.Output.Assets))
			for j, a := range p.Output.Assets {
				r, ok := p.Assets[a.Name]
				h, err := r.Deployment.rawHostHash(btcChain)
				if !ok || err != nil || a.BindingSat != 0 {
					return nil, fmt.Errorf("native XAP input %d lacks an exact Bitcoin deployment for %s", i, a.Name.Ticker)
				}
				if old, found := byName[a.Name]; found && old != r {
					return nil, fmt.Errorf("native XAP input %d has a conflicting asset registration", i)
				}
				if name, found := byDeployment[r.Deployment]; found && name != a.Name {
					return nil, fmt.Errorf("native XAP input %d has an aliased deployment", i)
				}
				byName[a.Name], byDeployment[r.Deployment] = r, a.Name
				precisions[a.Name.Ticker] = r.Precision
				input.assets[j] = nativeXAPTaprootAsset{asset: *a.Clone(), deploymentChain: r.Deployment.Chain, deploymentHash: h}
			}
			if err := wire.CheckNativeXAPTransparentOutput(p.Output, precisions); err != nil {
				return nil, err
			}
		}
		inputs[i] = input
		// The stock script midstate must read the same detached bytes
		// that the native per-input verifier will use as its payment lock.
		prevouts[in.PreviousOutPoint] = &wire.TxOut{PkScript: input.pkScript}
	}
	parts := &nativeXAPTaprootIngredients{version: tx.Version, lockTime: tx.LockTime, prevouts: calcHashPrevOuts(tx),
		sequences: calcHashSequence(tx), pkScripts: calcHashInputScripts(tx, NewMultiPrevOutFetcher(prevouts)),
		amounts: hashNativeXAPInputAmounts(inputs), inputs: inputs, context: context.Bytes(), txData: data.Bytes()}
	copy(parts.outputs[:], outputsHash.Sum(nil))
	return parts, nil
}

// The native amount midstate reuses the original amount and TxAssets fields.
// Each original asset is followed by its fixed-width BTC chain tag and raw
// H, in the actual ordered basket. Nothing is added for a sats-only prevout.
func hashNativeXAPInputAmounts(inputs []nativeXAPTaprootInput) chainhash.Hash {
	var raw bytes.Buffer
	for _, in := range inputs {
		writeTaprootInputAmount(&raw, in.value, len(in.assets))
		for _, a := range in.assets {
			writeTaprootInputAsset(&raw, a.asset)
			raw.Write(a.deploymentChain[:])
			raw.Write(a.deploymentHash[:])
		}
	}
	return chainhash.HashH(raw.Bytes())
}
