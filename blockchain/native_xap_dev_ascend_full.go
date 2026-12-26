//go:build darwin || linux

package blockchain

import (
	"bytes"
	"context"
	"encoding/hex"

	"github.com/btcsuite/btcd/btcutil"
	btchash "github.com/btcsuite/btcd/chaincfg/chainhash"
	btcscript "github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

const devASCENDFullSlottedURL = "http://xap-dev-ascend.invalid/btc-ascend/full-source-slotted/v1"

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
	Base          []byte                     `json:"base"`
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

func (c *devASCENDClient) prepareFullForManifest(ctx context.Context, host btchash.Hash,
	f *devBTCNativeFVerifiedManifest) (devASCENDFullSourceEvidence, error) {

	var zero devASCENDFullSourceEvidence
	if f == nil || c == nil || c.request.Chain != devASCENDBTC || f.instance != c.request.Instance ||
		f.btcGenesis != c.request.Genesis || hex.EncodeToString(f.universe[:]) != c.universe {
		return zero, errDevASCENDUnavailable
	}
	var reply devASCENDFullReply
	query, err := c.fetchSource(ctx, host, devASCENDFullSlottedURL, &reply)
	if err != nil || reply.devASCENDRequest != query || reply.Universe != c.universe || !reply.validProjection() {
		return zero, errDevASCENDUnavailable
	}
	// Verify the literal BTC block commitments and slot. The already pinned
	// private F source, not these commitments, vouches for the canonical cut,
	// full XAP creation proof, original authorization and source fees.
	tx, w, ok := checkDevASCENDOriginal(reply.RawBlock, reply.BlockHash, reply.ParentHash, reply.TxIndex, reply.CarrierIndex, host)
	if !ok || w.String() != reply.WitnessTxID || ctx.Err() != nil ||
		!matchesDevASCENDFullBase(tx, &reply, f) {
		return zero, errDevASCENDUnavailable
	}
	spends, ok := matchDevASCENDSemiSourceSpends(tx, chainhash.Hash(host), reply.SourceSpends)
	if !ok || ctx.Err() != nil {
		return zero, errDevASCENDUnavailable
	}
	// Every proved source spend must match the complete XAP input vector,
	// not merely an arbitrary subset of the physical Bitcoin inputs.
	base, err := xwire.ParseBase(reply.Base, devBTCNativeManifestMaxActionBytes, false)
	if err != nil || len(base.TxIn) != len(spends) {
		return zero, errDevASCENDUnavailable
	}
	remaining := make(map[wire.OutPoint]struct{}, len(spends))
	for _, id := range spends {
		remaining[id] = struct{}{}
	}
	for _, in := range base.TxIn {
		id := wire.OutPoint{Hash: chainhash.Hash(in.PreviousOutPoint.Hash), Index: in.PreviousOutPoint.Index}
		if _, ok := remaining[id]; !ok {
			return zero, errDevASCENDUnavailable
		}
		delete(remaining, id)
	}
	return devASCENDFullSourceEvidence{reply: reply, hostID: host, witnessID: w, spends: spends}, nil
}

// Rebuild the source Base from the literal BTC carrier and payouts, binding
// the F receiver, original P and the enrolled target ChainSlot. Precisions
// still come from the held source registry (the Base carries those claims).
// This is an independent byte/identity check, not independent verification
// of the registry, canonical ancestry or Groth16 proof.
func matchesDevASCENDFullBase(host *btcwire.MsgTx, reply *devASCENDFullReply, f *devBTCNativeFVerifiedManifest) bool {
	if host == nil || reply == nil || f == nil {
		return false
	}
	const limit = devBTCNativeManifestMaxActionBytes
	ctx := envelope.Context{Universe: f.universe, Chain: devASCENDBTC}
	base, err := xwire.ParseBase(reply.Base, limit, false)
	if err != nil || base.Context != ctx || len(base.TxOut) == 0 || len(base.TxOut) > 2 ||
		uint64(reply.Output.Index) >= uint64(len(base.TxOut)) {
		return false
	}
	precisions := make(map[string]uint8)
	for _, out := range base.TxOut {
		for _, a := range out.Assets {
			if a.Amount.Precision < 0 || a.Amount.Precision > 38 {
				return false
			}
			p := uint8(a.Amount.Precision)
			if old, ok := precisions[xwire.XAPCode(a.Name)]; ok && old != p {
				return false
			}
			precisions[xwire.XAPCode(a.Name)] = p
		}
	}
	mixed, err := txcore.ReadBTCFullCreation(host, reply.CarrierIndex, ctx, host.TxHash(),
		map[byte]uint32{f.spendChainSlot: devASCENDSN}, precisions, limit)
	if err != nil || mixed.TxID().String() != reply.XAPTxID || !bytes.Equal(mixed.Base(), reply.Base) {
		return false
	}
	fee, _, err := amount.ReadU128(base.TxData)
	if err != nil || fee == nil || fee.String() != reply.XAPFee {
		return false
	}
	routes := mixed.Outputs()
	if len(routes) != len(base.TxOut) {
		return false
	}
	var changeSeen bool
	for i, out := range base.TxOut {
		route := routes[i]
		if uint32(i) == reply.Output.Index {
			o := reply.Output
			if route.Physical || route.ID.Index != o.Index || o.SpendChain != devASCENDSN ||
				out.SAssets == nil || out.SAssets.Mode != xwire.PrivacyModeFull ||
				out.SAssets.SpendChain != uint32(f.spendChainSlot) {
				return false
			}
			commitment, err := xwire.ExtractNativeXAPFullLock(out.PkScript)
			if err != nil || !bytes.Equal(commitment[:], o.Commitment) {
				return false
			}
			ephemeral, ciphertext, tag, err := xwire.UnpackNativeXAPFullRecovery(out.SAssets.Recovery, limit)
			if err != nil || !bytes.Equal(ephemeral[:], o.Ephemeral) ||
				!bytes.Equal(ciphertext, o.Ciphertext) || !bytes.Equal(tag[:], o.Tag) {
				return false
			}
			continue
		}
		change := reply.Change
		if changeSeen || change == nil || !route.Physical || change.TxID != route.ID.Hash.String() ||
			change.Index != route.ID.Index || !bytes.Equal(change.Lock, route.PkScript) ||
			out.SAssets != nil {
			return false
		}
		desc := txcore.TransparentOutputDescriptor(base, i)
		if len(desc.PublicAssets) != len(change.Assets) {
			return false
		}
		for j, a := range desc.PublicAssets {
			if a.Ticker != change.Assets[j].Ticker || a.Amount == nil || a.Amount.String() != change.Assets[j].Amount {
				return false
			}
		}
		changeSeen = true
	}
	return changeSeen == (reply.Change != nil)
}

func (b *devASCENDFullReply) validProjection() bool {
	if b.Chain != devASCENDBTC || !devASCENDID(b.BlockHash) || !devASCENDID(b.ParentHash) || b.BlockHash == b.ParentHash ||
		!devASCENDID(b.WitnessTxID) || !devASCENDID(b.XAPTxID) || b.HostTxID == b.XAPTxID ||
		b.Height == 0 || b.Height > devASCENDMaxHeight || b.TxIndex == 0 || b.TxIndex >= 1<<16-1 || b.CarrierIndex >= 1<<18 ||
		b.BitcoinFeeSat < 0 || b.BitcoinFeeSat > btcutil.MaxSatoshi || !devASCENDPositiveUnits(b.XAPFee) ||
		len(b.Base) == 0 || len(b.Base) > devBTCNativeManifestMaxActionBytes ||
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

// Reconstruct the candidate using only the verified manifest slot and source.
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
	exact, err := wire.EncodeNativeXAPBTCFullLocalBase(target, version, f.spendChainSlot, ascend, selected, MaxBlockBaseSize)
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
