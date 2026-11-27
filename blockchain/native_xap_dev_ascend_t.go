//go:build darwin || linux

package blockchain

import (
	"bytes"
	"context"
	"encoding/hex"
	"math"
	"math/big"

	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	btchash "github.com/btcsuite/btcd/chaincfg/chainhash"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

// devBTCNativeTASCENDPreparation binds one exact native T candidate to the
// checked source. The original P:n is lineage, not a local prevout. Nothing
// here approves a block, credits fees or supplies current spend authority.
type devBTCNativeTASCENDPreparation struct {
	native   wire.OutPoint // actual R:0
	original nativeXAPOriginal
	output   *wire.TxOut
	bonded   wire.OutPoint // sole verified original asset-bearing Bitcoin vin
	source   devASCENDSourceEvidence
}

// prepareDevBTCNativeTInbound uses the existing private transparent source
// route, outside state locks. The pinned provider checks original XAP history;
// the node-side reader binds that response to the literal BTC block and slot.
// Only the original's complete T projection can rebuild this FE frame.
func prepareDevBTCNativeTInbound(ctx context.Context, client *devASCENDClient,
	target wire.NativeXAPContext, version int32, candidateBytes []byte, expectedR chainhash.Hash) (devBTCNativeTASCENDPreparation, error) {

	var zero devBTCNativeTASCENDPreparation
	if ctx == nil || ctx.Err() != nil || client == nil || client.request.Chain != devASCENDBTC ||
		target.ExecChain != ([2]byte{1, 2}) || hex.EncodeToString(target.Universe[:]) != client.universe ||
		version <= 0 || expectedR == (chainhash.Hash{}) || len(candidateBytes) == 0 || len(candidateBytes) > MaxBlockBaseSize {
		return zero, errDevASCENDUnavailable
	}
	raw := bytes.Clone(candidateBytes)
	candidate, frame, err := wire.ParseNativeXAPBTCInboundTBase(raw, target, version, MaxBlockBaseSize)
	if err != nil || frame.TxID() != expectedR || frame.WitnessID() != expectedR {
		return zero, errDevASCENDUnavailable
	}
	lock := candidate.TxOut[0].PkScript
	if !txscript.IsPayToTaproot(lock) {
		return zero, errDevASCENDUnavailable
	}
	_, program, err := txscript.ExtractWitnessProgramInfo(lock)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	if _, err := schnorr.ParsePubKey(program); err != nil {
		return zero, errDevASCENDUnavailable
	}

	host, ok := sindexer.DevBTCXAPAscendHint(candidate)
	if !ok || host == (chainhash.Hash{}) {
		return zero, errDevASCENDUnavailable
	}
	source, err := client.prepare(ctx, btchash.Hash(host))
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	// A successful transparent source check has a nonempty, complete set
	// of actual bonded inputs. In this single-literal-vin subset only, its
	// sole native previous outpoint must therefore be that full set.
	prev := source.solePrevious
	if prev.Hash == (btchash.Hash{}) || prev.Hash == source.hostID || prev.Index == math.MaxUint32 {
		return zero, errDevASCENDUnavailable
	}

	reply := &source.reply
	if len(reply.Outputs) == 0 || len(reply.Outputs) > 2 {
		return zero, errDevASCENDUnavailable
	}
	var selected *devASCENDOutput
	for i := range reply.Outputs {
		out := &reply.Outputs[i]
		switch {
		case out.SpendChain == devASCENDBTC && out.Physical:
			// Optional BTC change was matched to the actual original vout.
		case out.SpendChain == devASCENDSN && !out.Physical && selected == nil &&
			out.TxID == reply.XAPTxID && out.Index == uint32(i):
			selected = out
		default:
			return zero, errDevASCENDUnavailable // no dropped foreign or extra SN leg
		}
	}
	if selected == nil {
		return zero, errDevASCENDUnavailable
	}

	deployments := make(map[string]devASCENDDeployment, len(reply.Deployments))
	for _, d := range reply.Deployments {
		deployments[d.Ticker] = d
	}
	basket := make(wire.TxAssets, len(selected.Assets))
	for i, a := range selected.Assets {
		d, found := deployments[a.Ticker]
		units, ok := new(big.Int).SetString(a.Amount, 10)
		if !found || !ok {
			return zero, errDevASCENDUnavailable
		}
		basket[i] = wire.AssetInfo{
			Name:   wire.AssetName{Protocol: "xap", Type: indexer.ASSET_TYPE_FT, Ticker: d.Ticker},
			Amount: indexer.Decimal{Precision: int(d.Precision), Value: units},
		}
	}
	sourceChain := [2]byte{0, devASCENDBTC}
	locator := [2 + btchash.HashSize]byte{sourceChain[0], sourceChain[1]}
	if n, err := hex.Decode(locator[2:], []byte(source.hostID.String())); err != nil || n != btchash.HashSize {
		return zero, errDevASCENDUnavailable
	}
	ascend, err := sindexer.EncodePureXAPAscendScript(locator[:])
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	// Value and every BindingSat are zero. The rebuilt frame owns the actual
	// signed script, coefficient and precision; none come from the candidate.
	exactTx, exact, err := wire.NewNativeXAPBTCInboundTBase(target, version, ascend, selected.Lock, basket, MaxBlockBaseSize)
	if err != nil || !bytes.Equal(raw, exact.FullBytes()) || ctx.Err() != nil {
		return zero, errDevASCENDUnavailable
	}
	p, err := chainhash.NewHashFromStr(reply.XAPTxID)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	block, err := chainhash.NewHashFromStr(reply.BlockHash)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	return devBTCNativeTASCENDPreparation{
		native: wire.OutPoint{Hash: expectedR, Index: 0},
		original: nativeXAPOriginal{
			outpoint:   wire.OutPoint{Hash: *p, Index: selected.Index},
			birth:      wire.NativeXAPContext{Universe: target.Universe, ExecChain: sourceChain},
			spendChain: target.ExecChain,
			hostTxID:   chainhash.Hash(source.hostID),
			height:     uint32(reply.Height),
			blockHash:  *block,
		},
		output: exactTx.TxOut[0],
		bonded: wire.OutPoint{Hash: chainhash.Hash(prev.Hash), Index: prev.Index},
		source: source,
	}, nil
}
