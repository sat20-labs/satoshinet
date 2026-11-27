//go:build rpctest && xapnative && (darwin || linux)

package blockchain

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

const devTD3QuoteTag = "xap/dev/btc-native-t-d3-presign/v1\x00"

// This is the quote-only alternative on the existing private D3 POST. The
// field order matches the indexer's canonical JSON; Full is never sent.
type devTD3QuoteRequest struct {
	Version        uint8             `json:"version"`
	Nonce          string            `json:"nonce"`
	Instance       string            `json:"instance"`
	Universe       string            `json:"universe"`
	BTCGenesis     string            `json:"btc_genesis"`
	SNGenesis      string            `json:"sn_genesis"`
	HostTxID       string            `json:"host_txid"`
	Parent         devMToTProofPoint `json:"parent"`
	RegistrationID string            `json:"registration_txid"`
	QuoteOutput    devTD3QuoteOutput `json:"quote_output"`
}

type devTD3QuoteOutput struct {
	PkScript []byte           `json:"pk_script"`
	Assets   []devASCENDAsset `json:"assets"`
}

type devTD3QuoteReply struct {
	Version          uint8                 `json:"version"`
	RequestSHA       string                `json:"request_sha256"`
	Parent           devMToTProofPoint     `json:"parent"`
	Origin           devMToTOrigin         `json:"origin"`
	Registration     devMToTRegistration   `json:"registration"`
	Fence            devASCENDFence        `json:"fence"`
	Gas              devASCENDDeployment   `json:"gas"`
	Fee              string                `json:"fee"`
	FeeMatchesOutput bool                  `json:"fee_matches_output"`
	Deployments      []devASCENDDeployment `json:"deployments"`
}

func (r *devTD3QuoteReply) requestDigest() string { return r.RequestSHA }

// DevNativeTBTCOrdinaryQuote returns only Fee for a provisional output. A
// nonnil Signing is the exact independently checked local signing intent.
type DevNativeTBTCOrdinaryQuote struct {
	Fee     uint64
	Signing *DevNativeTBTCOrdinarySigning
}

// DevNativeTBTCOrdinarySigning owns the exact Base, output and authenticated
// predecessor; it contains no key or signature. It is not a lease. The
// caller must keep these bytes unchanged and still check the parent before
// using them with SignDevNativeTBTCOrdinary.
type DevNativeTBTCOrdinarySigning struct {
	Base         *wire.NativeXAPFrame
	Context      wire.NativeXAPContext
	Registration wire.OutPoint
	Previous     txscript.NativeXAPPrevout
	Output       *wire.TxOut
	ParentHeight int32
	ParentHash   chainhash.Hash
}

// PrepareDevNativeTBTCOrdinaryQuote joins the locally unspent registration
// and exact D3 output to the private indexer's authenticated fee policy.
// No lock covers the source request. Both reads pin the same durable
// parent, owned R:0 and FE. The corrected output needs a fresh exact reply;
// this does not sign, reserve the input, or admit a spend.
func (b *BlockChain) PrepareDevNativeTBTCOrdinaryQuote(ctx context.Context, parentHeight int32, parentHash chainhash.Hash,
	registration wire.OutPoint, out *wire.TxOut) (DevNativeTBTCOrdinaryQuote, error) {
	var zero DevNativeTBTCOrdinaryQuote
	m, err := b.devNativeTBTCDescendProfile(ctx, parentHeight, parentHash)
	if err != nil {
		return zero, err
	}
	if !b.DevBTCNativeTRegistrationEnabled() || m.tD3Route() != devTD3BTCRoute || parentHeight != devTD3Height-1 {
		return zero, errDevBTCNativeMUnavailable
	}
	work, cancel := context.WithTimeout(ctx, devXAPCombinedPreparationTimeout)
	defer cancel()
	before, err := b.readDevNativeTBTCDescendSnapshot(work, parentHeight, parentHash, registration)
	if err != nil {
		return zero, err
	}
	if before.birthHeight != devTD3Height-2 || before.birthSlot != 1 || before.birthChild != parentHash ||
		len(before.previous.Assets) == 0 || devTD3GasOnlyBasket(before.previous.Assets) {
		return zero, errDevBTCNativeMUnavailable
	}
	// The local typed writer needs nonempty opaque TxData. This byte only
	// detaches/checks the intended output; it is not sent, quoted, or signed.
	_, frozen, err := prepareDevNativeTBTCOrdinaryDraft(m.target, registration, out, []byte{0}, devMToTFullLimit)
	if err != nil {
		return zero, err
	}
	target, err := readNativeXAPBTCDescendTarget(frozen.PkScript, uint16(devTD3BTCRoute))
	if err != nil || target.OutPoint.Index == ^uint32(0) {
		return zero, wire.ErrInvalidNativeXAPFrame
	}
	source, ok := m.source.(*devNativeTBridgeSource)
	if !ok || source == nil {
		return zero, errDevBTCNativeMUnavailable
	}
	client := source.get()
	if client == nil || client.request.Instance != m.instance || client.request.Genesis != m.btcGenesis ||
		client.universe != hex.EncodeToString(m.target.Universe[:]) {
		return zero, errDevBTCNativeMUnavailable
	}
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil || nonce == ([32]byte{}) {
		return zero, errDevBTCNativeMUnavailable
	}
	q := devTD3QuoteRequest{
		Version: devMToTProofVersion, Nonce: hex.EncodeToString(nonce[:]), Instance: m.instance, Universe: client.universe,
		BTCGenesis: m.btcGenesis, SNGenesis: b.chainParams.GenesisHash.String(), HostTxID: before.originHost.String(),
		Parent: devMToTProofPoint{Height: uint64(parentHeight), Hash: parentHash.String()}, RegistrationID: registration.Hash.String(),
		QuoteOutput: devTD3QuoteOutput{PkScript: frozen.PkScript, Assets: make([]devASCENDAsset, len(frozen.Assets))},
	}
	for i, a := range frozen.Assets {
		q.QuoteOutput.Assets[i] = devASCENDAsset{Ticker: a.Name.Ticker, Amount: a.Amount.ToFormatString()}
	}
	var r devTD3QuoteReply
	if err := client.readDevTD3Transcript(work, devTD3SourceURL, devTD3QuoteTag, q, &r); err != nil {
		return zero, err
	}
	if !r.matches(q, before) || len(r.Deployments) == 0 {
		return zero, errDevBTCNativeMUnavailable
	}
	terms, err := projectDevTD3HeldTerms(m.target, before, r.Origin.Current, r.Gas, r.Deployments, r.Fee, devTD3BTCRoute)
	if err != nil {
		return zero, err
	}
	result := DevNativeTBTCOrdinaryQuote{Fee: terms.fee.Uint64()}
	if r.FeeMatchesOutput {
		// Leave room under the existing Full limit for the frame length,
		// one witness item and its length, and the longest DEFAULT/ALL sig.
		const keyPathFullOverhead = 1 + 1 + 1 + 65
		base, exact, err := prepareDevNativeTBTCOrdinaryBase(m.target, registration, frozen, result.Fee, devMToTFullLimit-keyPathFullOverhead)
		if err != nil {
			return zero, err
		}
		previous := txscript.NativeXAPPrevout{Output: before.previous, Assets: make(map[wire.AssetName]txscript.NativeXAPRegisteredAsset, len(terms.deployments))}
		for _, d := range terms.deployments {
			previous.Assets[d.name] = txscript.NativeXAPRegisteredAsset{
				Deployment: txscript.NativeXAPDeployment{Chain: d.hostChain, HostTxID: d.hostTxID.String()}, Precision: d.precision,
			}
		}
		if err := checkDevNativeTBTCOrdinaryBalance(m.target, registration, previous, exact, result.Fee); err != nil {
			return zero, err
		}
		result.Signing = &DevNativeTBTCOrdinarySigning{Base: base, Context: m.target, Registration: registration,
			Previous: previous, Output: exact, ParentHeight: parentHeight, ParentHash: parentHash}
	}
	after, err := b.readDevNativeTBTCDescendSnapshot(work, parentHeight, parentHash, registration)
	if err != nil {
		return zero, err
	}
	if !sameDevTD3QuoteCut(before, after) || b.devBTCNativeM != m || source.get() != client || work.Err() != nil {
		return zero, errDevBTCNativeMUnavailable
	}
	return result, nil
}

func (r *devTD3QuoteReply) matches(q devTD3QuoteRequest, p *devNativeTBTCDescendParent) bool {
	if p == nil || r.Version != devMToTProofVersion || r.Parent != q.Parent {
		return false
	}
	wantOrigin := devMToTOccurrence{Height: uint64(p.originHeight), Hash: p.originBlock.String(), Parent: p.originParent.String(),
		TxIndex: p.originSlot, CarrierIndex: p.originCarrier}
	o := r.Origin
	if o.HostTxID != q.HostTxID || o.HostTxID != p.originHost.String() || o.WitnessID != p.originWitness.String() ||
		o.XAPTxID != p.original.Hash.String() || o.XAPVout != p.original.Index ||
		o.Admission != wantOrigin || o.Current != wantOrigin || !wantOrigin.valid() ||
		o.Depth.Height != wantOrigin.Height+6 || o.Depth.Height > devASCENDMaxHeight ||
		o.Depth.Hash == wantOrigin.Hash || !devASCENDID(o.Depth.Hash) ||
		o.SpendsSHA != devMToTSpendsSHA([]DevBTCNativeMRegistrationSpend{{TxID: p.bonded.Hash.String(), Vout: p.bonded.Index}}) {
		return false
	}
	wantRegistration := devMToTRegistration{TxID: p.registration.Hash.String(), Height: uint64(p.birthHeight),
		Hash: p.birthHash.String(), Parent: p.birthParent.String(), TxIndex: p.birthSlot, ChildHash: p.birthChild.String()}
	if r.Registration != wantRegistration || r.Registration.TxID != q.RegistrationID ||
		r.Registration.Height+1 != q.Parent.Height || r.Registration.ChildHash != q.Parent.Hash ||
		!r.Fence.coversBTCASCEND(q.Instance, wantOrigin.Height, wantOrigin.Hash) || !devTD3BTCMature(r.Fence, o) {
		return false
	}
	chains := r.Fence.Chains
	return len(chains) == 2 && chains[0].Chain == devASCENDBTC && chains[1].Chain == devASCENDSN &&
		chains[1].Live.Height == int64(q.Parent.Height) && chains[1].Live.Hash == q.Parent.Hash
}

func sameDevTD3QuoteCut(before, after *devNativeTBTCDescendParent) bool {
	if before == nil || after == nil || before.previous == nil || after.previous == nil || before.birthFE == nil || after.birthFE == nil {
		return false
	}
	// Each snapshot already checked its live output's canonical bytes
	// against its FE. Compare the FE and every detached receipt field.
	p, q := *before, *after
	p.previous, p.birthFE, q.previous, q.birthFE = nil, nil, nil, nil
	return p == q && bytes.Equal(before.birthFE.BaseBytes(), after.birthFE.BaseBytes())
}
