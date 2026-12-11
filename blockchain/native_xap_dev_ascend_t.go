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
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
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
	if len(reply.Outputs) == 0 {
		return zero, errDevASCENDUnavailable
	}
	deployments := make(map[string]devASCENDDeployment, len(reply.Deployments))
	for _, d := range reply.Deployments {
		deployments[d.Ticker] = d
	}
	var outputs []*wire.TxOut
	var first uint32
	var ethMarkers []*wire.TxOut
	for i := range reply.Outputs {
		out := &reply.Outputs[i]
		switch {
		case out.SpendChain == devASCENDBTC && out.Physical:
			continue
		case out.SpendChain == devASCENDETH && !out.Physical &&
			out.TxID == reply.XAPTxID && out.Index == uint32(i):
			script, err := xwire.EncodeXAPDescendD3Script(out.SpendChain, out.Lock)
			if err != nil {
				return zero, errDevASCENDUnavailable
			}
			ethMarkers = append(ethMarkers, wire.NewTxOut(0, nil, script))
			continue
		case out.SpendChain == devASCENDSN && !out.Physical &&
			out.TxID == reply.XAPTxID && out.Index == uint32(i):
			// Use the original order, without BTC physical outputs.
		default:
			return zero, errDevASCENDUnavailable // no dropped foreign or extra SN leg
		}
		_, program, err := txscript.ExtractWitnessProgramInfo(out.Lock)
		if err != nil || !txscript.IsPayToTaproot(out.Lock) {
			return zero, errDevASCENDUnavailable
		}
		if _, err := schnorr.ParsePubKey(program); err != nil {
			return zero, errDevASCENDUnavailable
		}
		if len(outputs) == 0 {
			first = out.Index
		}
		basket := make(wire.TxAssets, len(out.Assets))
		for j, a := range out.Assets {
			d, found := deployments[a.Ticker]
			units, ok := new(big.Int).SetString(a.Amount, 10)
			if !found || !ok {
				return zero, errDevASCENDUnavailable
			}
			basket[j] = wire.AssetInfo{
				Name:   wire.AssetName{Protocol: "xap", Type: indexer.ASSET_TYPE_FT, Ticker: d.Ticker},
				Amount: indexer.Decimal{Precision: int(d.Precision), Value: units},
			}
		}
		outputs = append(outputs, wire.NewTxOut(0, basket, out.Lock))
	}
	if len(outputs) == 0 {
		return zero, errDevASCENDUnavailable
	}
	outputs = append(outputs, ethMarkers...)
	// Rebuild P from the committed source carrier, not the provider's
	// projected virtual ID. The development provider still authenticates
	// historical deployment precision, maturity and input ownership.
	original, witness, ok := checkDevASCENDOriginal(reply.RawBlock, reply.BlockHash, reply.ParentHash,
		reply.TxIndex, reply.CarrierIndex, source.hostID)
	if !ok || witness != source.witnessID {
		return zero, errDevASCENDUnavailable
	}
	originCtx := envelope.Context{Universe: target.Universe, Chain: devASCENDBTC}
	mixed, err := txcore.ReadBTCMixedTransfer(original, reply.CarrierIndex, originCtx, source.hostID, MaxBlockBaseSize)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	if err := mixed.CheckMixedTAsset(); err != nil {
		return zero, rejectDevXAPCombined("Bitcoin mixed registration requires one transferred asset")
	}
	inputs := mixed.Inputs()
	if len(inputs) != 1 || inputs[0].Hash != prev.Hash || inputs[0].Index != prev.Index {
		return zero, errDevASCENDUnavailable
	}
	precisions := make(map[string]uint8, len(deployments))
	for ticker, deployment := range deployments {
		precisions[ticker] = deployment.Precision
	}
	base, sourceID, routes, err := mixed.ReconstructTransparentBase(precisions, MaxBlockBaseSize)
	if err != nil || sourceID.String() != reply.XAPTxID || len(routes) != len(reply.Outputs) {
		return zero, errDevASCENDUnavailable
	}
	sourceTx, err := xwire.ParseBase(base, MaxBlockBaseSize, false)
	if err != nil || len(sourceTx.TxOut) != len(routes) {
		return zero, errDevASCENDUnavailable
	}
	for i, route := range routes {
		projected, actual := reply.Outputs[i], sourceTx.TxOut[i]
		if route.Physical != projected.Physical || route.ID.Hash.String() != projected.TxID ||
			route.ID.Index != projected.Index || actual.SAssets != nil || len(actual.Assets) != len(projected.Assets) {
			return zero, errDevASCENDUnavailable
		}
		script := projected.Lock
		if !route.Physical {
			script, err = xwire.EncodeXAPDescendD3Script(projected.SpendChain, script)
			if err != nil || actual.Value != 0 {
				return zero, errDevASCENDUnavailable
			}
		}
		if !bytes.Equal(actual.PkScript, script) {
			return zero, errDevASCENDUnavailable
		}
		for j, a := range projected.Assets {
			d, found := deployments[a.Ticker]
			units, ok := new(big.Int).SetString(a.Amount, 10)
			got := actual.Assets[j]
			if !found || !ok || got.Name.Protocol != "xap" || got.Name.Type != indexer.ASSET_TYPE_FT ||
				got.Name.Ticker != a.Ticker || got.Amount.Precision != int(d.Precision) ||
				got.Amount.Value == nil || got.Amount.Value.Cmp(units) != 0 || got.BindingSat != 0 {
				return zero, errDevASCENDUnavailable
			}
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
	exactTx, exact, err := wire.NewNativeXAPInboundTBase(target, version, ascend, outputs, MaxBlockBaseSize)
	if err != nil || ctx.Err() != nil {
		return zero, errDevASCENDUnavailable
	}
	if !bytes.Equal(raw, exact.FullBytes()) {
		return zero, rejectDevXAPCombined("Bitcoin source does not authorize the native Anchor outputs")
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
			outpoint:   wire.OutPoint{Hash: *p, Index: first},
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
