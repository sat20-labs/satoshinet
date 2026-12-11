//go:build darwin || linux

package blockchain

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"math/big"

	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil"
	btchash "github.com/btcsuite/btcd/chaincfg/chainhash"
	btcscript "github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

const devASCENDSemiURL = "http://xap-dev-ascend.invalid/btc-ascend/semi-source"

type devASCENDSemiOutput struct {
	Index             uint32 `json:"index"`
	SpendChain        uint32 `json:"spend_chain"`
	PaymentCommitment []byte `json:"payment_commitment"`
	EntryCount        int    `json:"entry_count"`
	EncryptionKey     []byte `json:"encryption_key"`
	Commitment        []byte `json:"commitment"`
	Group             uint32 `json:"group"`
	Ephemeral         []byte `json:"ephemeral"`
	Ciphertext        []byte `json:"ciphertext"`
	Tag               []byte `json:"tag"`
}

type devASCENDSemiSourceSpend struct {
	TxID string  `json:"txid"`
	Vout *uint32 `json:"vout"`
}

// This reply is private to the opt-in authenticated source endpoint. That
// endpoint must prove the original M action, BTC authorization, and fees
// at the original XAP ledger cut before publishing it. Order is canonical.
type devASCENDSemiReply struct {
	devASCENDRequest
	Universe             string                     `json:"universe"`
	Height               uint64                     `json:"height"`
	BlockHash            string                     `json:"block_hash"`
	ParentHash           string                     `json:"parent_hash"`
	TxIndex              uint32                     `json:"tx_index"`
	CarrierIndex         uint32                     `json:"carrier_index"`
	RawBlock             []byte                     `json:"raw_block"`
	WitnessTxID          string                     `json:"witness_txid"`
	Precisions           map[string]uint8           `json:"precisions"`
	Output               devASCENDSemiOutput        `json:"output"`
	Change               *devASCENDOutput           `json:"change"`
	BitcoinFeeSat        int64                      `json:"bitcoin_fee_sat"`
	XAPFee               string                     `json:"xap_fee"`
	InputMaturityPending bool                       `json:"input_maturity_pending"`
	InputMaturity        []devASCENDPoint           `json:"input_maturity"`
	SourceSpends         []devASCENDSemiSourceSpend `json:"source_spends"`
	Fence                devASCENDFence             `json:"fence"`
}

type devASCENDSemiSourceEvidence struct {
	reply     devASCENDSemiReply
	hostID    btchash.Hash
	witnessID btchash.Hash
	hostTx    *btcwire.MsgTx
	spends    []wire.OutPoint // exact, independently matched against original BTC inputs
}

func (c *devASCENDClient) prepareSemi(ctx context.Context, host btchash.Hash) (devASCENDSemiSourceEvidence, error) {
	var zero devASCENDSemiSourceEvidence
	var reply devASCENDSemiReply
	query, err := c.fetchSource(ctx, host, devASCENDSemiURL, &reply)
	if err != nil || reply.devASCENDRequest != query || reply.Universe != c.universe || !reply.validProjection() {
		return zero, errDevASCENDUnavailable
	}
	tx, w, ok := checkDevASCENDOriginal(reply.RawBlock, reply.BlockHash, reply.ParentHash, reply.TxIndex, reply.CarrierIndex, host)
	if !ok || w.String() != reply.WitnessTxID || ctx.Err() != nil ||
		(reply.Change != nil && !matchesDevASCENDPhysicalOutput(tx, reply.CarrierIndex, reply.Change)) {
		return zero, errDevASCENDUnavailable
	}
	spends, ok := matchDevASCENDSemiSourceSpends(tx, chainhash.Hash(host), reply.SourceSpends)
	if !ok || ctx.Err() != nil {
		return zero, errDevASCENDUnavailable
	}
	return devASCENDSemiSourceEvidence{reply: reply, hostID: host, witnessID: w, hostTx: tx, spends: spends}, nil
}

// The proved source selects the complete bonded subset. Check every claimed
// outpoint locally against the actual raw H in its original vin order,
// independently of the DTO. Ordinary funding vins need not be declared.
func matchDevASCENDSemiSourceSpends(tx *btcwire.MsgTx, host chainhash.Hash,
	claimed []devASCENDSemiSourceSpend) ([]wire.OutPoint, bool) {

	if len(claimed) == 0 || len(claimed) > devBTCNativeMMaxSourceSpends || len(claimed) > len(tx.TxIn) {
		return nil, false
	}
	spends := make([]wire.OutPoint, len(claimed))
	seen := make(map[wire.OutPoint]struct{}, len(claimed))
	for i, spend := range claimed {
		if !devASCENDID(spend.TxID) || spend.Vout == nil || *spend.Vout == math.MaxUint32 {
			return nil, false
		}
		h, err := chainhash.NewHashFromStr(spend.TxID)
		if err != nil || *h == host {
			return nil, false
		}
		outpoint := wire.OutPoint{Hash: *h, Index: *spend.Vout}
		if _, duplicate := seen[outpoint]; duplicate {
			return nil, false
		}
		seen[outpoint] = struct{}{}
		spends[i] = outpoint
	}
	next := 0
	for _, in := range tx.TxIn {
		if in == nil {
			return nil, false
		}
		actual := wire.OutPoint{Hash: chainhash.Hash(in.PreviousOutPoint.Hash), Index: in.PreviousOutPoint.Index}
		if next < len(spends) && actual == spends[next] {
			next++
		}
	}
	return spends, next == len(spends)
}

func devASCENDPositiveUnits(text string) bool {
	if len(text) == 0 || len(text) > 39 || text[0] < '1' || text[0] > '9' {
		return false
	}
	n, ok := new(big.Int).SetString(text, 10)
	return ok && n.BitLen() <= 128 && n.String() == text
}

func (b *devASCENDSemiReply) validProjection() bool {
	if b.Chain != devASCENDBTC || !devASCENDID(b.BlockHash) || !devASCENDID(b.ParentHash) ||
		!devASCENDID(b.WitnessTxID) || b.Precisions == nil ||
		b.Height == 0 || b.Height > devASCENDMaxHeight || b.TxIndex == 0 ||
		b.TxIndex >= 1<<16-1 || b.CarrierIndex >= 1<<18 ||
		b.BitcoinFeeSat < 0 || b.BitcoinFeeSat > btcutil.MaxSatoshi || !devASCENDPositiveUnits(b.XAPFee) ||
		b.InputMaturityPending || b.InputMaturity == nil || len(b.SourceSpends) == 0 ||
		len(b.SourceSpends) > devBTCNativeMMaxSourceSpends ||
		!b.Fence.coversBTCASCEND(b.Instance, b.Height, b.BlockHash) {
		return false
	}
	for i, point := range b.InputMaturity {
		if point.Chain != devASCENDBTC || point.Height > b.Height || !devASCENDID(point.BlockHash) ||
			(point.Height == b.Height && point.BlockHash != b.BlockHash) ||
			(i != 0 && b.InputMaturity[i-1].Height >= point.Height) {
			return false
		}
	}
	o := b.Output
	if o.Index >= envelope.MaxTxOutputs || o.SpendChain != devASCENDSN ||
		o.Group >= envelope.MaxTxOutputs || o.EntryCount <= 0 || len(o.PaymentCommitment) != sha256.Size ||
		len(o.EncryptionKey) != 32 || len(o.Commitment) != 32 || len(o.Ephemeral) != 32 ||
		len(o.Tag) != 32 || len(o.Ciphertext) == 0 || len(o.Ciphertext) > wire.MaxBlockPayload {
		return false
	}
	if change := b.Change; change != nil {
		if !change.Physical || change.SpendChain != devASCENDBTC || change.TxID != b.HostTxID ||
			!btcscript.IsPayToTaproot(change.Lock) || len(change.Assets) == 0 {
			return false
		}
		if len(b.Precisions) != len(change.Assets) {
			return false
		}
		var lastTicker string
		for _, a := range change.Assets {
			precision, found := b.Precisions[a.Ticker]
			if !found || precision > 38 {
				return false
			}
			if !devASCENDTicker(a.Ticker) || a.Ticker <= lastTicker || !devASCENDPositiveUnits(a.Amount) {
				return false
			}
			lastTicker = a.Ticker
		}
	} else if len(b.Precisions) != 0 {
		return false
	}
	return true
}

// A preparation binds a frozen candidate to the original BTC slot and
// verified source projection. It confers no chain admission, fee credit
// or spendability. The original P:n is lineage, not a native outpoint.
type devBTCSemiASCENDPreparation struct {
	native   wire.OutPoint
	original nativeXAPOriginal
	source   devASCENDSemiSourceEvidence
	target   wire.NativeXAPContext
	version  int32
	encode   devBTCSemiFrameEncoder
}

// matchesCandidateSNFull rechecks the same canonical full 00 FE candidate
// identity after it leaves the preparation call. It is not a source fence.
func (p devBTCSemiASCENDPreparation) matchesCandidateSNFull(candidate *wire.MsgTx) bool {
	if p.native.Hash == (chainhash.Hash{}) || p.native.Index != 0 || p.encode == nil {
		return false
	}
	frame, err := p.encode(candidate, p.target, p.version, wire.MaxBlockPayload)
	return err == nil && frame.TxID() == p.native.Hash && frame.WitnessID() == p.native.Hash
}

// Prepare the exact candidate with the codec selected by the verified instance.
func prepareDevBTCSemiInboundWithCodec(ctx context.Context, client *devASCENDClient,
	target wire.NativeXAPContext, version int32, candidateBytes []byte, expectedR chainhash.Hash,
	codec devBTCSemiFrameCodec) (devBTCSemiASCENDPreparation, error) {

	var zero devBTCSemiASCENDPreparation
	if ctx == nil || ctx.Err() != nil || client == nil || client.request.Chain != devASCENDBTC ||
		target.ExecChain != ([2]byte{1, 2}) || hex.EncodeToString(target.Universe[:]) != client.universe ||
		!codec.valid() ||
		expectedR == (chainhash.Hash{}) || len(candidateBytes) == 0 || len(candidateBytes) > wire.MaxBlockPayload {
		return zero, errDevASCENDUnavailable
	}
	raw := bytes.Clone(candidateBytes)
	candidate, frame, err := codec.parse(raw, target, version, wire.MaxBlockPayload)
	if err != nil || frame.TxID() != expectedR || frame.WitnessID() != expectedR {
		return zero, errDevASCENDUnavailable
	}
	pkScript := candidate.TxOut[0].PkScript
	if !txscript.IsPayToTaproot(pkScript) {
		return zero, errDevASCENDUnavailable
	}
	_, program, err := txscript.ExtractWitnessProgramInfo(pkScript)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	if _, err := schnorr.ParsePubKey(program); err != nil {
		return zero, errDevASCENDUnavailable
	}
	hint, err := sindexer.ParsePureXAPAscendScript(candidate.TxIn[0].SignatureScript)
	sourceChain := [2]byte{byte(client.request.Chain >> 8), byte(client.request.Chain)}
	if err != nil || len(hint) != len(sourceChain)+btchash.HashSize || !bytes.Equal(hint[:len(sourceChain)], sourceChain[:]) {
		return zero, errDevASCENDUnavailable
	}
	host, err := btchash.NewHashFromStr(hex.EncodeToString(hint[len(sourceChain):]))
	if err != nil || *host == (btchash.Hash{}) {
		return zero, errDevASCENDUnavailable
	}
	source, err := client.prepareSemi(ctx, *host)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	locator := [2 + btchash.HashSize]byte{sourceChain[0], sourceChain[1]}
	n, err := hex.Decode(locator[len(sourceChain):], []byte(source.hostID.String()))
	if err != nil || n != btchash.HashSize || !bytes.Equal(hint, locator[:]) {
		return zero, errDevASCENDUnavailable
	}
	actualScript, err := sindexer.EncodePureXAPAscendScript(locator[:])
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	selected := source.reply.Output
	if selected.Index >= 2 || source.reply.Change == nil && selected.Index != 0 || selected.Group != 0 {
		return zero, errDevASCENDUnavailable
	}
	if sha256.Sum256(pkScript) != ([sha256.Size]byte)(selected.PaymentCommitment) {
		return zero, errDevASCENDUnavailable
	}
	// Rebuild rather than trusting claimed validity or extracting private
	// fields from the candidate. The full-byte compare binds the exact
	// commitment, encryption key and receiver recovery from the BTC original.
	_, exact, err := codec.rebuild(target, version, actualScript, pkScript,
		wire.NativeXAPBTCInboundMOutput{
			EntryCount: uint64(selected.EntryCount), EncryptionKey: ([32]byte)(selected.EncryptionKey),
			Commitment: ([32]byte)(selected.Commitment), Ephemeral: ([32]byte)(selected.Ephemeral),
			Ciphertext: selected.Ciphertext, Tag: ([32]byte)(selected.Tag),
		}, wire.MaxBlockPayload)
	if err != nil || !bytes.Equal(raw, exact.FullBytes()) || ctx.Err() != nil {
		return zero, errDevASCENDUnavailable
	}

	// P is derived from the original witnessed host and the actual
	// candidate script, not a compact source projection. The registry
	// precisions remain scoped to the existing isolated source proof.
	mixed, err := txcore.ReadBTCMixedTransfer(source.hostTx, source.reply.CarrierIndex,
		envelope.Context{Universe: target.Universe, Chain: devASCENDBTC}, source.hostID, wire.MaxBlockPayload)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	// The authenticated source endpoint identifies the bonded input
	// set, but all of its members must occur in the literal carrier.
	inputs := mixed.Inputs()
	if len(inputs) != len(source.spends) {
		return zero, errDevASCENDUnavailable
	}
	bonded := make(map[wire.OutPoint]struct{}, len(source.spends))
	for _, in := range source.spends {
		bonded[in] = struct{}{}
	}
	for _, in := range inputs {
		id := wire.OutPoint{Hash: chainhash.Hash(in.Hash), Index: in.Index}
		if _, ok := bonded[id]; !ok {
			return zero, errDevASCENDUnavailable
		}
		delete(bonded, id)
	}
	base, originalID, err := mixed.ReconstructSemiBase(pkScript, map[byte]uint32{codec.slot: devASCENDSN},
		source.reply.Precisions, wire.MaxBlockPayload)
	if err != nil || originalID == (envelope.TxID{}) {
		return zero, errDevASCENDUnavailable
	}
	// Bind the actual receiving output (including recovery and slot) to
	// the original carrier, not merely to the endpoint's projected fields.
	originalTx, err := xwire.ParseBase(base, wire.MaxBlockPayload, false)
	if err != nil || uint64(selected.Index) >= uint64(len(originalTx.TxOut)) {
		return zero, errDevASCENDUnavailable
	}
	// The hosted Base carries the commitment; the actual native output
	// must reveal its preimage. Compare all other output fields unchanged.
	originalOut := *originalTx.TxOut[selected.Index]
	payment := sha256.Sum256(candidate.TxOut[0].PkScript)
	if !bytes.Equal(originalOut.PkScript, payment[:]) {
		return zero, errDevASCENDUnavailable
	}
	originalOut.PkScript = candidate.TxOut[0].PkScript
	if !equalNativeSpendOutput(&originalOut, candidate.TxOut[0]) {
		return zero, errDevASCENDUnavailable
	}
	p := chainhash.Hash(originalID)
	block, err := chainhash.NewHashFromStr(source.reply.BlockHash)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	return devBTCSemiASCENDPreparation{
		native: wire.OutPoint{Hash: expectedR, Index: 0},
		original: nativeXAPOriginal{
			outpoint:   wire.OutPoint{Hash: p, Index: selected.Index},
			birth:      wire.NativeXAPContext{Universe: target.Universe, ExecChain: sourceChain},
			spendChain: target.ExecChain,
			hostTxID:   chainhash.Hash(source.hostID),
			height:     uint32(source.reply.Height),
			blockHash:  *block,
		},
		source:  source,
		target:  target,
		version: version,
		encode:  codec.encode,
	}, nil
}

func prepareDevBTCMixedMAnchor(ctx context.Context, c *devASCENDClient, target wire.NativeXAPContext,
	version int32, slot devBTCNativeMCandidate) (devBTCSemiASCENDPreparation, error) {
	var zero devBTCSemiASCENDPreparation
	localSlot, err := xwire.ResolveChainSlot(slot.btcMSlots, devASCENDSN)
	if err != nil || c == nil || slot.mode != wire.PrivacyModeSemi {
		return zero, errDevASCENDUnavailable
	}
	tx, frame, err := wire.ParseNativeInboundMBase(slot.raw, target, version, localSlot, wire.MaxBlockPayload)
	if err != nil || frame.TxID() != slot.id || frame.WitnessID() != slot.id {
		return zero, errDevASCENDUnavailable
	}
	h, ok := sindexer.DevBTCXAPAscendHint(tx)
	if !ok || h != slot.host {
		return zero, errDevASCENDUnavailable
	}
	loc, err := hex.AppendDecode([]byte{0, byte(envelope.Regtest)}, []byte(h.String()))
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	ascend, err := sindexer.EncodePureXAPAscendScript(loc)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	canonical, err := wire.NewNativeBTCMixedMBase(target, version, ascend, localSlot, tx.TxOut, wire.MaxBlockPayload)
	if err != nil || !bytes.Equal(canonical.BaseBytes(), slot.raw) {
		return zero, errDevASCENDUnavailable
	}
	source, err := c.prepareSemi(ctx, btchash.Hash(h))
	if err != nil {
		return zero, err
	}
	xctx := envelope.Context{Universe: target.Universe, Chain: devASCENDBTC}
	mixed, err := txcore.ReadBTCMixedTransfer(source.hostTx, source.reply.CarrierIndex, xctx, source.hostID, wire.MaxBlockPayload)
	if err != nil || !mixed.IsSemiMixedExport() || len(mixed.Inputs()) != len(source.spends) {
		return zero, errDevASCENDUnavailable
	}
	for i, input := range mixed.Inputs() {
		if input.Hash != btchash.Hash(source.spends[i].Hash) || input.Index != source.spends[i].Index {
			return zero, errDevASCENDUnavailable
		}
	}
	_, p, err := mixed.ReconstructSemiBase(nil, slot.btcMSlots, source.reply.Precisions, wire.MaxBlockPayload)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	original, err := envelope.Decode(mixed.ProofCarrier(), wire.MaxBlockPayload)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	body, err := txcore.DecodeTieredTransfer(original.Data, wire.MaxBlockPayload)
	if err != nil {
		return zero, errDevASCENDUnavailable
	}
	receipts, err := txcore.CheckBTCAnchorOutputs(body, tx.TxOut, localSlot, wire.MaxBlockPayload)
	if err != nil || len(receipts) == 0 || receipts[0].Ordinal != source.reply.Output.Index {
		return zero, errDevASCENDUnavailable
	}
	block, err := chainhash.NewHashFromStr(source.reply.BlockHash)
	if err != nil || ctx.Err() != nil {
		return zero, errDevASCENDUnavailable
	}
	return devBTCSemiASCENDPreparation{native: wire.OutPoint{Hash: slot.id}, source: source,
		original: nativeXAPOriginal{outpoint: wire.OutPoint{Hash: chainhash.Hash(p), Index: source.reply.Output.Index},
			birth: wire.NativeXAPContext{Universe: target.Universe, ExecChain: [2]byte{0, 2}}, spendChain: target.ExecChain,
			hostTxID: chainhash.Hash(source.hostID), height: uint32(source.reply.Height), blockHash: *block}}, nil
}
