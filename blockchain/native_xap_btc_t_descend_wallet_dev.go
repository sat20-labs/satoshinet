//go:build xapnative

package blockchain

import (
	"encoding/binary"
	xwire "github.com/sat20-labs/xaplib/wire"
	"math/big"

	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

// NewDevNativeTBTCOrdinaryBase builds the exact unsigned draft for the
// selected R:0 and one native BTC D3 output carrying an ordinary asset.
// The caller independently authenticates the registration and fee. This
// does not quote fees, query Bitcoin, or enable admission.
func NewDevNativeTBTCOrdinaryBase(expected wire.NativeXAPContext, registration wire.OutPoint,
	out *wire.TxOut, verifiedFee uint64, maxBytes int) (*wire.NativeXAPFrame, error) {
	base, _, err := prepareDevNativeTBTCOrdinaryBase(expected, registration, out, verifiedFee, maxBytes)
	return base, err
}

func prepareDevNativeTBTCOrdinaryBase(expected wire.NativeXAPContext, registration wire.OutPoint,
	out *wire.TxOut, verifiedFee uint64, maxBytes int) (*wire.NativeXAPFrame, *wire.TxOut, error) {
	if verifiedFee != 0 {
		return nil, nil, wire.ErrInvalidNativeXAPFrame
	}
	// Native DeAnchor is free: canonical zero Fee, ExtraFee and recovery.
	// The typed Base builder does not interpret D3.
	data := append(binary.AppendUvarint(nil, verifiedFee), 0, 0)
	return prepareDevNativeTBTCOrdinaryDraft(expected, registration, out, data, maxBytes)
}

func prepareDevNativeTBTCOrdinaryDraft(expected wire.NativeXAPContext, registration wire.OutPoint,
	out *wire.TxOut, data []byte, maxBytes int) (*wire.NativeXAPFrame, *wire.TxOut, error) {
	if !validStoredNativeTKey(registration) || out == nil || out.Value != 0 || out.SAssets != nil {
		return nil, nil, wire.ErrInvalidNativeXAPFrame
	}
	base, err := wire.NewDevNativeXAPSpendBase(expected, wire.TxVersion,
		[]*wire.TxIn{wire.NewTxIn(&registration, nil, nil)}, []*wire.TxOut{out}, data, 0, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	tx, _, err := wire.ParseNativeXAPTransparentBase(base.BaseBytes(), expected, wire.TxVersion, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	route, err := readDevTD3RouteShape(tx)
	if err != nil || route != devTD3BTCRoute {
		return nil, nil, wire.ErrInvalidNativeXAPFrame
	}
	for _, asset := range tx.TxOut[0].Assets {
		if xwire.XAPCode(asset.Name) != "gas" {
			return base, tx.TxOut[0], nil
		}
	}
	return nil, nil, wire.ErrInvalidNativeXAPFrame
}

// SignDevNativeTBTCOrdinary checks the independently selected D3 output and
// fee against the exact bytes to sign and the actual R:0. The caller must
// authenticate the whole prevout (including every deployment and the fixed
// Gas definition) in the same view and independently verify the fee. Keep
// previous and out immutable during the call. This does not qualify a BTC
// destination or admit the resulting transaction.
func SignDevNativeTBTCOrdinary(base []byte, expected wire.NativeXAPContext, registration wire.OutPoint,
	previous txscript.NativeXAPPrevout, out *wire.TxOut, verifiedFee uint64, hashType txscript.SigHashType,
	key *btcec.PrivateKey, maxBytes int) ([]byte, error) {
	intent, checkedOut, err := prepareDevNativeTBTCOrdinaryBase(expected, registration, out, verifiedFee, maxBytes)
	if err != nil {
		return nil, err
	}
	if err := checkDevNativeTBTCOrdinaryBalance(expected, registration, previous, checkedOut, verifiedFee); err != nil {
		return nil, err
	}
	return txscript.SignDevNativeTExactBaseInput(base, intent, expected, registration, previous, hashType, key, maxBytes)
}

func checkDevNativeTBTCOrdinaryBalance(expected wire.NativeXAPContext, registration wire.OutPoint,
	previous txscript.NativeXAPPrevout, out *wire.TxOut, verifiedFee uint64) error {
	prior := previous.Output
	if prior == nil || prior.Value != 0 || prior.SAssets != nil || len(prior.Assets) == 0 || len(prior.Assets) != len(previous.Assets) {
		return wire.ErrInvalidNativeXAPFrame
	}
	refs := make(map[wire.AssetName]nativeXAPDeploymentRef, len(prior.Assets))
	precisions := make(map[string]uint8, len(prior.Assets))
	for _, asset := range prior.Assets {
		r, ok := previous.Assets[asset.Name]
		if !ok || !validNativeXAPDeploymentChain(r.Deployment.Chain, expected.ExecChain[1]) {
			return wire.ErrInvalidNativeXAPFrame
		}
		hash, err := chainhash.NewHashFromStr(r.Deployment.HostTxID)
		if err != nil || *hash == (chainhash.Hash{}) || hash.String() != r.Deployment.HostTxID {
			return wire.ErrInvalidNativeXAPFrame
		}
		ref := nativeXAPDeploymentRef{name: asset.Name, precision: r.Precision, hostChain: r.Deployment.Chain, hostTxID: *hash}
		refs[asset.Name], precisions[xwire.XAPCode(asset.Name)] = ref, ref.precision
	}
	project := func(o *wire.TxOut) ([]nativeXAPTransparentBasketEntry, error) {
		if err := wire.CheckNativeXAPTransparentOutput(o, precisions); err != nil {
			return nil, err
		}
		entries := make([]nativeXAPTransparentBasketEntry, len(o.Assets))
		for i, asset := range o.Assets {
			ref, ok := refs[asset.Name]
			if !ok || asset.BindingSat != 0 {
				return nil, wire.ErrInvalidNativeXAPFrame
			}
			entries[i] = nativeXAPTransparentBasketEntry{deployment: ref, amount: new(big.Int).Set(asset.Amount.Value)}
		}
		return entries, nil
	}
	inputs, err := project(prior)
	if err != nil {
		return err
	}
	outputs, err := project(out)
	if err != nil {
		return err
	}
	if verifiedFee != 0 {
		return wire.ErrInvalidNativeXAPFrame
	}
	return checkNativeXAPTransparentConservation(nativeXAPTransparentBaskets{
		inputs:  []nativeXAPTransparentInputBasket{{previous: registration, entries: inputs}},
		outputs: [][]nativeXAPTransparentBasketEntry{outputs},
	}, expected.ExecChain[1])
}
