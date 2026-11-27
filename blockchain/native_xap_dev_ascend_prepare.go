//go:build darwin || linux

package blockchain

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math/big"

	btchash "github.com/btcsuite/btcd/chaincfg/chainhash"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

type devBTCASCENDPreparation struct {
	binding nativeXAPTransparentInboundBinding
	source  devASCENDSourceEvidence
	// Hash of the full stock SatoshiNet candidate, not the source Bitcoin W.
	candidateSNFullHash chainhash.Hash

	// A header identity and one selected physical slot, not a full-block seal.
	candidateSNParentHash chainhash.Hash
	candidateSNBlockHash  chainhash.Hash
	candidateSNTxIndex    uint32 // zero means not bound; never the coinbase slot
}

// matchesCandidateSNFull compares a fresh full serialization of the actual
// working object, including any witness. The caller must keep it unchanged
// during this read. A match does not recheck source readiness or admission.
func (p devBTCASCENDPreparation) matchesCandidateSNFull(candidate *wire.MsgTx) bool {
	if p.binding.native.Hash == (chainhash.Hash{}) || candidate == nil ||
		len(candidate.TxIn) != 1 || candidate.TxIn[0] == nil ||
		len(candidate.TxOut) != 1 || candidate.TxOut[0] == nil {
		return false
	}
	first := sha256.New()
	if err := candidate.Serialize(first); err != nil {
		return false
	}
	return chainhash.HashH(first.Sum(nil)) == p.candidateSNFullHash
}

// bindCandidateSNBlockSlot records this preparation's position in the caller's
// frozen stock block. expectedParent comes from the caller's separate parent
// selection; this checks only the header link, not the parent's validity.
// The full transaction must match the original preparation before binding.
func (p devBTCASCENDPreparation) bindCandidateSNBlockSlot(block *wire.MsgBlock, expectedParent chainhash.Hash,
	txIndex uint32) (devBTCASCENDPreparation, bool) {

	if p.candidateSNTxIndex != 0 || block == nil || expectedParent == (chainhash.Hash{}) ||
		block.Header.PrevBlock != expectedParent || txIndex == 0 || uint64(txIndex) >= uint64(len(block.Transactions)) ||
		!p.matchesCandidateSNFull(block.Transactions[txIndex]) {
		return devBTCASCENDPreparation{}, false
	}
	p.candidateSNParentHash = expectedParent
	p.candidateSNBlockHash = block.BlockHash()
	p.candidateSNTxIndex = txIndex
	return p, true
}

// matchesCandidateSNBlockSlot freshly serializes the selected transaction in
// the frozen block and checks its slot and header identities. Other
// transactions are not compared. This is not chain validation or a check of
// the block's height, parent validity, or source freshness.
func (p devBTCASCENDPreparation) matchesCandidateSNBlockSlot(block *wire.MsgBlock) bool {
	i := p.candidateSNTxIndex
	return block != nil && i != 0 && uint64(i) < uint64(len(block.Transactions)) &&
		block.Header.PrevBlock == p.candidateSNParentHash && block.BlockHash() == p.candidateSNBlockHash &&
		p.matchesCandidateSNFull(block.Transactions[i])
}

// samePreparedBTCASCENDSourceInBlock reports only a positive same-source
// conflict between two independently prepared slots in the same frozen block.
// expectedParent comes from the caller's separate parent selection. False
// proves neither absence on that branch nor either candidate's admission.
func samePreparedBTCASCENDSourceInBlock(block *wire.MsgBlock, expectedParent chainhash.Hash,
	earlier, later devBTCASCENDPreparation) bool {

	if block == nil || expectedParent == (chainhash.Hash{}) || block.Header.PrevBlock != expectedParent ||
		earlier.candidateSNTxIndex >= later.candidateSNTxIndex {
		return false
	}
	a, b := earlier.source, later.source
	// Preparation matched the reply's chain to the pinned request and
	// computed hostID from the actual Bitcoin original, not the locator.
	if a.reply.Chain != devASCENDBTC || b.reply.Chain != a.reply.Chain ||
		a.reply.Genesis != b.reply.Genesis || a.reply.Universe != b.reply.Universe ||
		a.hostID == (btchash.Hash{}) || a.hostID != b.hostID {
		return false
	}
	return earlier.matchesCandidateSNBlockSlot(block) && later.matchesCandidateSNBlockSlot(block)
}

// prepareDevBTCTransparentInbound compares an owned stock candidate against
// the strict source reply obtained by the explicitly injected local client.
// It treats the candidate's source reference only as a lookup hint for this
// pure, single-output T development subset. This is not a protocol dispatcher
// or an admission hook. Call outside state locks.
func prepareDevBTCTransparentInbound(ctx context.Context, client *devASCENDClient,
	target wire.NativeXAPContext, candidateBytes []byte, expectedR chainhash.Hash) (devBTCASCENDPreparation, error) {

	var zero devBTCASCENDPreparation
	if ctx == nil || ctx.Err() != nil || client == nil || client.request.Chain != devASCENDBTC ||
		target.ExecChain != ([2]byte{1, 2}) || hex.EncodeToString(target.Universe[:]) != client.universe ||
		expectedR == (chainhash.Hash{}) || len(candidateBytes) == 0 || len(candidateBytes) > wire.MaxBlockPayload {
		return zero, errDevASCENDUnavailable
	}
	original := bytes.Clone(candidateBytes)
	reader := bytes.NewReader(original)
	var candidate wire.MsgTx
	if err := candidate.Deserialize(reader); err != nil || reader.Len() != 0 || candidate.IsNativeXAP() {
		return zero, errDevASCENDUnavailable
	}
	var canonical bytes.Buffer
	if err := candidate.Serialize(&canonical); err != nil || !bytes.Equal(canonical.Bytes(), original) {
		return zero, errDevASCENDUnavailable
	}

	if err := sindexer.CheckAnchorTxEncoding(&candidate); err != nil {
		return zero, errDevASCENDUnavailable
	}
	hint, err := sindexer.ParsePureXAPAscendScript(candidate.TxIn[0].SignatureScript)
	chain := [2]byte{byte(client.request.Chain >> 8), byte(client.request.Chain)}
	if err != nil || len(hint) != len(chain)+btchash.HashSize || !bytes.Equal(hint[:len(chain)], chain[:]) {
		return zero, errDevASCENDUnavailable
	}
	// This development locator uses the bytes of display-hex H, not the
	// internal Bitcoin hash order used in an OutPoint.
	requestedH, err := btchash.NewHashFromStr(hex.EncodeToString(hint[len(chain):]))
	if err != nil || *requestedH == (btchash.Hash{}) {
		return zero, errDevASCENDUnavailable
	}
	if len(candidate.TxOut) != 1 {
		return zero, errDevASCENDUnavailable
	}
	// Reject a wrong stock R before the indexer reconstructs source history.
	canonical.Reset()
	if err := candidate.SerializeNoWitness(&canonical); err != nil ||
		chainhash.DoubleHashH(canonical.Bytes()) != expectedR {
		return zero, errDevASCENDUnavailable
	}

	evidence, err := client.prepare(ctx, *requestedH)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}

	// Rebuild from the configured chain and the transaction hash computed
	// from the checked BTC block, not from the hint or the reply's echo.
	locator := [2 + btchash.HashSize]byte{chain[0], chain[1]}
	n, err := hex.Decode(locator[len(chain):], []byte(evidence.hostID.String()))
	if err != nil || n != btchash.HashSize || !bytes.Equal(hint, locator[:]) {
		return zero, errDevASCENDUnavailable
	}
	reply := &evidence.reply
	var selected *devASCENDOutput
	for i := range reply.Outputs {
		out := &reply.Outputs[i]
		switch out.SpendChain {
		case devASCENDBTC:
			if !out.Physical {
				return zero, errDevASCENDUnavailable
			}
		case devASCENDSN:
			if selected != nil || out.Physical || out.TxID != reply.XAPTxID || out.Index != uint32(i) {
				return zero, errDevASCENDUnavailable
			}
			selected = out
		default:
			// A combined transfer belongs to a different preparation
			// path; never drop its other foreign legs to obtain a match.
			return zero, errDevASCENDUnavailable
		}
	}
	if selected == nil {
		return zero, errDevASCENDUnavailable
	}

	deployments := make(map[string]devASCENDDeployment, len(reply.Deployments))
	for _, deployment := range reply.Deployments {
		deployments[deployment.Ticker] = deployment
	}
	basket := make(wire.TxAssets, len(selected.Assets))
	precisions := make(map[string]uint8, len(basket))
	for i, asset := range selected.Assets {
		deployment, found := deployments[asset.Ticker]
		units, valid := new(big.Int).SetString(asset.Amount, 10)
		if !found || !valid {
			return zero, errDevASCENDUnavailable
		}
		precisions[deployment.Ticker] = deployment.Precision
		basket[i] = wire.AssetInfo{
			Name:       wire.AssetName{Protocol: "xap", Type: indexer.ASSET_TYPE_FT, Ticker: deployment.Ticker},
			Amount:     indexer.Decimal{Precision: int(deployment.Precision), Value: units},
			BindingSat: 0,
		}
	}

	p, err := chainhash.NewHashFromStr(selected.TxID)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	birthHash, err := chainhash.NewHashFromStr(reply.BlockHash)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	projection := nativeXAPTransparentInboundSource{
		original: nativeXAPOriginal{
			outpoint:   wire.OutPoint{Hash: *p, Index: selected.Index},
			birth:      wire.NativeXAPContext{Universe: target.Universe, ExecChain: chain},
			spendChain: target.ExecChain,
			hostTxID:   chainhash.Hash(evidence.hostID),
			height:     uint32(reply.Height),
			blockHash:  *birthHash,
		},
		locator:    locator[:],
		lock:       bytes.Clone(selected.Lock),
		assets:     basket,
		precisions: precisions,
	}
	binding, err := checkNativeXAPTransparentInboundAnchor(target, []nativeXAPTransparentInboundSource{projection}, &candidate, expectedR)
	if err != nil || ctx.Err() != nil {
		return zero, errDevASCENDUnavailable
	}
	return devBTCASCENDPreparation{binding: binding, source: evidence,
		candidateSNFullHash: chainhash.DoubleHashH(original)}, nil
}
