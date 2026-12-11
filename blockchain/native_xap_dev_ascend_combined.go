//go:build darwin || linux

package blockchain

import (
	"bytes"
	"encoding/hex"

	btchash "github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

// matchDevBTCETHCombinedPair checks only the caller-selected actual ASCEND
// input and D3 output of a held stock candidate. source must be the unchanged
// result of devASCENDClient.prepare from the configured source: the full raw
// block/slot and both Bitcoin commitments were checked there. The caller keeps
// both objects frozen. This does not select special inputs, validate the rest
// of the candidate, or establish freshness, admission or fees.
func matchDevBTCETHCombinedPair(target wire.NativeXAPContext, candidate *wire.MsgTx, ascendVin, descendVout uint32,
	source devASCENDSourceEvidence) (nativeXAPOriginal, error) {

	var zero nativeXAPOriginal
	if candidate == nil || candidate.IsNativeXAP() || uint64(ascendVin) >= uint64(len(candidate.TxIn)) ||
		uint64(descendVout) >= uint64(len(candidate.TxOut)) {
		return zero, errDevASCENDUnavailable
	}
	in, out := candidate.TxIn[ascendVin], candidate.TxOut[descendVout]
	// Reuse only the selected input's stock Anchor outpoint/sequence shape
	// in this development subset, not the complete legacy transaction layout.
	if in == nil || out == nil || in.PreviousOutPoint.Hash != (chainhash.Hash{}) ||
		in.PreviousOutPoint.Index != wire.AnchorTxOutIndex || in.Sequence != wire.AnchorTxOutIndex {
		return zero, errDevASCENDUnavailable
	}
	locator, err := sindexer.ParsePureXAPAscendScript(in.SignatureScript)
	if err != nil || len(locator) != 2+btchash.HashSize {
		return zero, errDevASCENDUnavailable
	}

	reply := &source.reply
	if target.ExecChain != ([2]byte{byte(devASCENDSN >> 8), byte(devASCENDSN & 0xff)}) || target.Universe == ([32]byte{}) ||
		reply.Universe != hex.EncodeToString(target.Universe[:]) || reply.Chain != devASCENDBTC ||
		source.hostID == (btchash.Hash{}) || source.witnessID == (btchash.Hash{}) || len(reply.RawBlock) == 0 {
		return zero, errDevASCENDUnavailable
	}
	// Use the actual H computed from the verified raw source, not the
	// provided locator or reply's echoed request ID. The reference holds H
	// bytes in display order, not the wire OutPoint order.
	host := source.hostID.String()
	src := [2]byte{byte(reply.Chain >> 8), byte(reply.Chain)}
	want, err := hex.AppendDecode(src[:], []byte(host))
	if err != nil || !bytes.Equal(locator, want) || reply.HostTxID != host || len(reply.Outputs) > 2 || !reply.validProjection() {
		return zero, errDevASCENDUnavailable
	}

	// The source validated the complete vector. A verified M export uses
	// one shared ETH payment condition for P:0 and its companion GAS.
	var selected *devASCENDOutput
	for i := range reply.Outputs {
		o := &reply.Outputs[i]
		switch o.SpendChain {
		case devASCENDBTC: // the prepared source already matched the physical vout
		case devASCENDETH:
			if selected != nil {
				if reply.semiETH() {
					continue
				}
				return zero, errDevASCENDUnavailable
			}
			selected = o
		default:
			return zero, errDevASCENDUnavailable
		}
	}
	if selected == nil {
		return zero, errDevASCENDUnavailable
	}
	p, err := chainhash.NewHashFromStr(selected.TxID)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	birthHash, err := chainhash.NewHashFromStr(reply.BlockHash)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	original := nativeXAPOriginal{
		outpoint:   wire.OutPoint{Hash: *p, Index: selected.Index},
		birth:      wire.NativeXAPContext{Universe: target.Universe, ExecChain: src},
		spendChain: [2]byte{byte(selected.SpendChain >> 8), byte(selected.SpendChain)},
		hostTxID:   chainhash.Hash(source.hostID),
		height:     uint32(reply.Height),
		blockHash:  *birthHash,
	}
	if reply.fullETH() {
		if derived, ok := DevBTCETHFullStockMember(candidate); !ok || derived != original.hostTxID {
			return zero, errDevASCENDUnavailable
		}
	} else if err := checkNativeXAPTransparentBTCETHDescendPair(original, selected.Lock, out); err != nil {
		return zero, errDevASCENDUnavailable
	}
	return original, nil // original P:n, never the candidate's DESCENDING vout
}
