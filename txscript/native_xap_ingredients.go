package txscript

import (
	"bytes"
	"crypto/sha256"
	"fmt"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// NativeXAPDeployment is an asset's accepted deployment identity,
// not the ID of the native transaction being spent or a virtual XAP ID.
// This is a source fact, not a new wire field or its preimage encoding.
type NativeXAPDeployment struct {
	Chain    [2]byte // XAP family, network
	HostTxID string  // canonical host display hash from the accepted registry
}

// The registry's display hash is reversed from its native raw hash bytes.
// This parser rejects truncated/padded/noncanonical representations before
// using the same Hash[:] convention as a normal wire.OutPoint.
func (d NativeXAPDeployment) rawHostHash(network byte) (chainhash.Hash, error) {
	_, chainErr := xwire.DecodeChainTag(d.Chain)
	if chainErr != nil || d.Chain[1] != network || len(d.HostTxID) != chainhash.MaxHashStringSize {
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
// alone. An authenticated deployment identity is required for every XAP asset entry.
type NativeXAPPrevout struct {
	// Only for a registered basket. The proof uses the signed source
	// ordinal, while the key path still spends the physical R:0.
	MChain, MIndex uint32
	Credit         txcore.NativeCInput
	Full           *txcore.NativeFSource // resolved from the accepted birth
	// Only for a compact R:0, rebuilt from the authenticated external H:n.
	ExpandedF *wire.TxOut
	Output    *wire.TxOut
	Assets    map[wire.AssetName]NativeXAPRegisteredAsset
}

// ProofF keeps the physical UTXO intact. Reconstruct the commitment
// lock and receiver fields only inside the existing F proof and digest.
func (x NativeXAPPrevout) ProofF() (*wire.TxOut, error) {
	if x.Output == nil || x.Full == nil {
		return nil, txcore.ErrProfile
	}
	if !x.Output.IsFAnchor() {
		if x.ExpandedF != nil {
			return nil, txcore.ErrProfile
		}
		return x.Output, nil
	}
	out := x.ExpandedF
	if x.Full.Entries != 1 || x.Full.ID.Index != 0 || x.MChain == 0 || out == nil || out.SAssets == nil || out.SAssets.SpendChain != x.Output.SAssets.SpendChain {
		return nil, txcore.ErrProfile
	}
	lock, err := wire.ExtractNativeXAPFullLock(out.PkScript)
	if err != nil || x.Full.Commitment != lock {
		return nil, txcore.ErrProfile
	}
	if _, err = wire.EncodeNativeXAPFullLocalOutput(out, byte(x.Output.SAssets.SpendChain), wire.MaxBlockPayload); err != nil {
		return nil, err
	}
	return out, nil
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
// commits to each original asset and its authenticated deployment.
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
	return prepareNativeXAPTaprootIngredientsWithSemi(tx, expectedVersion, expected, previous, maxBytes, nil)
}

// A nonnil slot authorizes only the M predecessor encoding in this signature
// projection. It does not authorize its spend: callers must independently
// verify the private proof, maturity and actual parent. F never uses P2TR
// as its asset-owner authorization.
func prepareNativeXAPTaprootIngredientsWithSemi(tx *wire.MsgTx, expectedVersion int32, expected wire.NativeXAPContext,
	previous map[wire.OutPoint]NativeXAPPrevout, maxBytes int, semiSlot *byte) (*nativeXAPTaprootIngredients, error) {
	return prepareNativeTaproot(tx, expectedVersion, expected, previous, maxBytes, semiSlot, false, false)
}

func prepareNativeTaproot(tx *wire.MsgTx, expectedVersion int32, expected wire.NativeXAPContext,
	previous map[wire.OutPoint]NativeXAPPrevout, maxBytes int, semiSlot *byte, createF, convertF bool) (*nativeXAPTaprootIngredients, error) {
	if tx == nil || !tx.IsNativeXAP() || tx.Version != expectedVersion || maxBytes <= 0 {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	prevouts := make(map[wire.OutPoint]*wire.TxOut, len(previous))
	for id, entry := range previous {
		prevouts[id] = entry.Output
	}
	if err := checkNativeXAPPrevouts(tx, expected, prevouts, semiSlot, maxBytes, convertF); err != nil {
		return nil, err
	}
	// A semi-private signature can commit M outputs. The separate M proof
	// verifier establishes their authorization and conservation.
	assetBearing := false
	for _, out := range tx.TxOut {
		if out == nil {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
		if s := out.SAssets; s != nil && !(semiSlot != nil && s.Mode == wire.PrivacyModeSemi || createF && s.Mode == wire.PrivacyModeFull) {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
		assetBearing = assetBearing || out.SAssets != nil || len(out.Assets) != 0
	}
	if !assetBearing && !xwire.NativeCEnabled {
		return nil, wire.ErrInvalidNativeXAPFrame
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
	for i, in := range tx.TxIn {
		p := previous[in.PreviousOutPoint]
		if convertF && p.Output.SAssets != nil && p.Output.SAssets.Mode == wire.PrivacyModeFull {
			inputs[i] = nativeXAPTaprootInput{prevout: in.PreviousOutPoint, pkScript: bytes.Clone(p.Output.PkScript), value: p.Output.Value}
			prevouts[in.PreviousOutPoint] = &wire.TxOut{PkScript: inputs[i].pkScript}
			continue
		}
		original := xwire.OriginalOutput(p.Output)
		if !IsPayToTaproot(p.Output.PkScript) || !original && len(p.Assets) != len(p.Output.Assets) || original && (len(p.Assets) != 0 || semiSlot != nil) {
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
				if original {
					if xwire.OriginalCode(a.Name) == "" {
						return nil, wire.ErrInvalidNativeXAPFrame
					}
					// Commit the actual enUTXO name, binding and quantity.
					// Its source has no XAP deployment.
					input.assets[j] = nativeXAPTaprootAsset{asset: *a.Clone()}
					continue
				}
				r, ok := p.Assets[a.Name]
				h, err := r.Deployment.rawHostHash(expected.ExecChain[1])
				if !ok || err != nil || a.BindingSat != 0 {
					return nil, fmt.Errorf("native XAP input %d lacks an exact deployment for %s", i, xwire.XAPCode(a.Name))
				}
				if old, found := byName[a.Name]; found && old != r {
					return nil, fmt.Errorf("native XAP input %d has a conflicting asset registration", i)
				}
				if name, found := byDeployment[r.Deployment]; found && name != a.Name {
					return nil, fmt.Errorf("native XAP input %d has an aliased deployment", i)
				}
				byName[a.Name], byDeployment[r.Deployment] = r, a.Name
				precisions[xwire.XAPCode(a.Name)] = r.Precision
				input.assets[j] = nativeXAPTaprootAsset{asset: *a.Clone(), deploymentChain: r.Deployment.Chain, deploymentHash: h}
			}
			if original {
				if _, err := xwire.FreeSats(p.Output); err != nil {
					return nil, err
				}
			} else if err := wire.CheckNativeXAPTransparentOutput(p.Output, precisions); err != nil {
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
// Each original asset is followed by its fixed-width deployment chain tag and raw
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
