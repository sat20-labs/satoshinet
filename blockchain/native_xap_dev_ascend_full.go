//go:build darwin || linux

package blockchain

import (
	"bytes"
	"context"
	"encoding/hex"

	"github.com/btcsuite/btcd/btcutil"
	btchash "github.com/btcsuite/btcd/chaincfg/chainhash"
	btcscript "github.com/btcsuite/btcd/txscript"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

const (
	devASCENDFullURL        = "http://xap-dev-ascend.invalid/btc-ascend/full-source"
	devASCENDFullSlottedURL = "http://xap-dev-ascend.invalid/btc-ascend/full-source-slotted/v1"
)

type devASCENDFullOutput struct {
	Index      uint32 `json:"index"`
	SpendChain uint32 `json:"spend_chain"`
	Commitment []byte `json:"commitment"`
	Ephemeral  []byte `json:"ephemeral"`
	Ciphertext []byte `json:"ciphertext"`
	Tag        []byte `json:"tag"`
}

// Order matches the strict, private F-creation reply. The proved bonded
// inputs are source evidence, not a target-side proof or admission authority.
type devASCENDFullReply struct {
	devASCENDRequest
	Universe      string                     `json:"universe"`
	Height        uint64                     `json:"height"`
	BlockHash     string                     `json:"block_hash"`
	ParentHash    string                     `json:"parent_hash"`
	TxIndex       uint32                     `json:"tx_index"`
	CarrierIndex  uint32                     `json:"carrier_index"`
	RawBlock      []byte                     `json:"raw_block"`
	WitnessTxID   string                     `json:"witness_txid"`
	XAPTxID       string                     `json:"xap_txid"`
	Output        devASCENDFullOutput        `json:"output"`
	Change        *devASCENDOutput           `json:"change"`
	BitcoinFeeSat int64                      `json:"bitcoin_fee_sat"`
	XAPFee        string                     `json:"xap_fee"`
	InputMaturity []devASCENDPoint           `json:"input_maturity"`
	SourceSpends  []devASCENDSemiSourceSpend `json:"source_spends"`
	Fence         devASCENDFence             `json:"fence"`
}

type devASCENDFullSourceEvidence struct {
	reply     devASCENDFullReply
	hostID    btchash.Hash
	witnessID btchash.Hash
	spends    []wire.OutPoint // proved subset also matched against literal BTC vins
}

func (c *devASCENDClient) prepareFull(ctx context.Context, host btchash.Hash) (devASCENDFullSourceEvidence, error) {
	return c.prepareFullForManifest(ctx, host, nil)
}

func (c *devASCENDClient) prepareFullForManifest(ctx context.Context, host btchash.Hash,
	f *devBTCNativeFVerifiedManifest) (devASCENDFullSourceEvidence, error) {

	var zero devASCENDFullSourceEvidence
	endpoint := devASCENDFullURL
	if f != nil {
		if c == nil || c.request.Chain != devASCENDBTC || f.instance != c.request.Instance ||
			f.btcGenesis != c.request.Genesis || hex.EncodeToString(f.universe[:]) != c.universe {
			return zero, errDevASCENDUnavailable
		}
		// A verified manifest requires the paired source route. An error
		// or missing route must not retry against the legacy source.
		endpoint = devASCENDFullSlottedURL
	}
	var reply devASCENDFullReply
	query, err := c.fetchSource(ctx, host, endpoint, &reply)
	if err != nil || reply.devASCENDRequest != query || reply.Universe != c.universe || !reply.validProjection() {
		return zero, errDevASCENDUnavailable
	}
	// Verify the literal BTC block commitments and slot. The already pinned
	// private F source, not these commitments, vouches for the canonical cut,
	// full XAP creation proof, original authorization and source fees.
	tx, w, ok := checkDevASCENDOriginal(reply.RawBlock, reply.BlockHash, reply.ParentHash, reply.TxIndex, reply.CarrierIndex, host)
	if !ok || w.String() != reply.WitnessTxID || ctx.Err() != nil ||
		(reply.Change != nil && !matchesDevASCENDPhysicalOutput(tx, reply.CarrierIndex, reply.Change)) {
		return zero, errDevASCENDUnavailable
	}
	spends, ok := matchDevASCENDSemiSourceSpends(tx, chainhash.Hash(host), reply.SourceSpends)
	if !ok || ctx.Err() != nil {
		return zero, errDevASCENDUnavailable
	}
	return devASCENDFullSourceEvidence{reply: reply, hostID: host, witnessID: w, spends: spends}, nil
}

func (b *devASCENDFullReply) validProjection() bool {
	if b.Chain != devASCENDBTC || !devASCENDID(b.BlockHash) || !devASCENDID(b.ParentHash) || b.BlockHash == b.ParentHash ||
		!devASCENDID(b.WitnessTxID) || !devASCENDID(b.XAPTxID) || b.HostTxID == b.XAPTxID ||
		b.Height == 0 || b.Height > devASCENDMaxHeight || b.TxIndex == 0 || b.TxIndex >= 1<<16-1 || b.CarrierIndex >= 1<<18 ||
		b.BitcoinFeeSat < 0 || b.BitcoinFeeSat > btcutil.MaxSatoshi || !devASCENDPositiveUnits(b.XAPFee) ||
		b.InputMaturity == nil || !b.Fence.coversBTCASCEND(b.Instance, b.Height, b.BlockHash) {
		return false
	}
	for i, p := range b.InputMaturity {
		if p.Chain != devASCENDBTC || p.Height > b.Height || !devASCENDID(p.BlockHash) ||
			(p.Height == b.Height && p.BlockHash != b.BlockHash) || (i > 0 && b.InputMaturity[i-1].Height >= p.Height) {
			return false
		}
	}
	o := b.Output
	if o.Index > 1 || (b.Change == nil && o.Index != 0) || o.SpendChain != devASCENDSN || len(o.Commitment) != 32 ||
		([32]byte)(o.Commitment) == ([32]byte{}) || len(o.Ephemeral) != 32 || len(o.Tag) != 32 ||
		len(o.Ciphertext) == 0 || len(o.Ciphertext) > len(b.RawBlock) {
		return false
	}
	if change := b.Change; change != nil {
		if !change.Physical || change.SpendChain != devASCENDBTC || change.TxID != b.HostTxID ||
			!btcscript.IsPayToTaproot(change.Lock) || len(change.Assets) == 0 {
			return false
		}
		var lastTicker string
		for _, a := range change.Assets {
			if !devASCENDTicker(a.Ticker) || a.Ticker <= lastTicker || !devASCENDPositiveUnits(a.Amount) {
				return false
			}
			lastTicker = a.Ticker
		}
	}
	return true
}

// A detached preparation binds exactly one stock F anchor and its real
// output R:0 to the verified original. P:n is provenance, not a local
// prevout. Neither object signifies readiness, admission or spendability.
type devBTCFullASCENDPreparation struct {
	native   wire.OutPoint
	original nativeXAPOriginal
	output   *wire.TxOut
	source   devASCENDFullSourceEvidence
	raw      []byte
}

func (p devBTCFullASCENDPreparation) matchesCandidateSNFull(candidate *wire.MsgTx) bool {
	if p.native.Hash == (chainhash.Hash{}) || p.native.Index != 0 || !candidate.IsNativeXAP() {
		return false
	}
	var serialized bytes.Buffer
	return candidate.Serialize(&serialized) == nil && bytes.Equal(serialized.Bytes(), p.raw)
}

// prepareDevBTCFullInbound is an explicit read/preparation entry, outside
// chain, pool and database locks. The caller pins the F source instance in
// the client; no other route or legacy path may substitute for this one.
func prepareDevBTCFullInbound(ctx context.Context, client *devASCENDClient,
	target wire.NativeXAPContext, version int32, candidateBytes []byte, expectedR chainhash.Hash) (devBTCFullASCENDPreparation, error) {

	return prepareDevBTCFullInboundForManifest(ctx, client, target, version, candidateBytes, expectedR, nil)
}

// The manifest selects the paired source route and local FE projection.
// Both routes authenticate the original commitment and recovery under the
// same pinned BTC evidence contract.
func prepareDevBTCFullInboundForManifest(ctx context.Context, client *devASCENDClient,
	target wire.NativeXAPContext, version int32, candidateBytes []byte, expectedR chainhash.Hash,
	f *devBTCNativeFVerifiedManifest) (devBTCFullASCENDPreparation, error) {

	var zero devBTCFullASCENDPreparation
	if ctx == nil || ctx.Err() != nil || client == nil || client.request.Chain != devASCENDBTC ||
		target.ExecChain != ([2]byte{1, 2}) || hex.EncodeToString(target.Universe[:]) != client.universe || version <= 0 ||
		expectedR == (chainhash.Hash{}) || len(candidateBytes) == 0 || len(candidateBytes) > MaxBlockBaseSize {
		return zero, errDevASCENDUnavailable
	}
	raw := bytes.Clone(candidateBytes)
	anchor, frame, err := parseDevBTCNativeFBase(raw, target, version, f, MaxBlockBaseSize)
	if err != nil || frame.TxID() != expectedR || frame.WitnessID() != expectedR {
		return zero, errDevASCENDUnavailable
	}
	hint, err := sindexer.ParsePureXAPAscendScript(anchor.AscendScript)
	sourceChain := [2]byte{byte(client.request.Chain >> 8), byte(client.request.Chain)}
	if err != nil || len(hint) != 2+btchash.HashSize || !bytes.Equal(hint[:2], sourceChain[:]) {
		return zero, errDevASCENDUnavailable
	}
	host, err := btchash.NewHashFromStr(hex.EncodeToString(hint[2:]))
	if err != nil || *host == (btchash.Hash{}) {
		return zero, errDevASCENDUnavailable
	}
	source, err := client.prepareFullForManifest(ctx, *host, f)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	locator := [2 + btchash.HashSize]byte{sourceChain[0], sourceChain[1]}
	n, err := hex.Decode(locator[2:], []byte(source.hostID.String()))
	if err != nil || n != btchash.HashSize || !bytes.Equal(hint, locator[:]) {
		return zero, errDevASCENDUnavailable
	}
	ascend, err := sindexer.EncodePureXAPAscendScript(locator[:])
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	o := source.reply.Output
	// Rebuild from the originally proved F fields. Full-frame equality
	// binds the candidate to the original commitment and all recovery bytes.
	selected := wire.NativeXAPBTCFullOutput{
		Commitment: ([32]byte)(o.Commitment), Ephemeral: ([32]byte)(o.Ephemeral),
		Ciphertext: o.Ciphertext, Tag: ([32]byte)(o.Tag),
	}
	var exact *wire.NativeXAPFrame
	if f != nil {
		exact, err = wire.EncodeNativeXAPBTCFullLocalBase(target, version, f.spendChainSlot, ascend, selected, MaxBlockBaseSize)
	} else {
		exact, err = wire.EncodeNativeXAPBTCFullBase(target, version, ascend, selected, MaxBlockBaseSize)
	}
	if err != nil || !bytes.Equal(raw, exact.FullBytes()) || ctx.Err() != nil {
		return zero, errDevASCENDUnavailable
	}
	p, err := chainhash.NewHashFromStr(source.reply.XAPTxID)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	block, err := chainhash.NewHashFromStr(source.reply.BlockHash)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	return devBTCFullASCENDPreparation{
		native: wire.OutPoint{Hash: expectedR, Index: 0},
		original: nativeXAPOriginal{
			outpoint: wire.OutPoint{Hash: *p, Index: o.Index},
			birth:    wire.NativeXAPContext{Universe: target.Universe, ExecChain: sourceChain}, spendChain: target.ExecChain,
			hostTxID: chainhash.Hash(source.hostID), height: uint32(source.reply.Height), blockHash: *block,
		},
		output: anchor.Output, source: source, raw: raw,
	}, nil
}
