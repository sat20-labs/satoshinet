//go:build xap_plan_chain

package txscript

import (
	"bytes"
	"maps"
	"math/big"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

const planNativeChain = envelope.PlanNative

// PlanM is assembled once from the local instance, never from a payment.
// Slots and verification parameters are shared by the reader and signer.
type PlanM struct {
	credit   txcore.CVerifier
	full     *PlanFull
	remote   [32]byte
	basket   bool
	slots    map[byte]uint32
	slot     byte
	verifier *txcore.SemiVerifiers
	bitcoin  envelope.Context
	tickers  asset.TickerRule
	gas      NativeXAPRegisteredAsset
}

func NewPlanM(r account.Rules, slots map[byte]uint32, verifier *txcore.SemiVerifiers) (*PlanM, error) {
	u, err := envelope.NetworkUniverse(envelope.PlanNetwork)
	slot, e := xwire.ResolveChainSlot(slots, planNativeChain)
	hash, h := chainhash.NewHashFromStr(r.GasTxID)
	if err != nil || e != nil || h != nil || hash.String() != r.GasTxID || *hash == (chainhash.Hash{}) ||
		r.GasPrecision > 18 || r.Bitcoin != (envelope.Context{Universe: u, Chain: envelope.PlanBTC}) ||
		r.TickerRule.Validate() != nil || len(verifier.Pins()) == 0 {
		return nil, txcore.ErrProfile
	}
	if _, err := xwire.ResolveChainSlot(slots, r.Bitcoin.Chain); err != nil {
		return nil, err
	}
	for _, chain := range slots {
		if byte(chain) != envelope.PlanNetwork {
			return nil, txcore.ErrProfile
		}
	}
	return &PlanM{slots: maps.Clone(slots), slot: slot, verifier: verifier, bitcoin: r.Bitcoin, tickers: r.TickerRule,
		gas: NativeXAPRegisteredAsset{Precision: r.GasPrecision, Deployment: NativeXAPDeployment{
			Chain: [2]byte{envelope.Bitcoin, envelope.PlanNetwork}, HostTxID: r.GasTxID}}}, nil
}

func (p *PlanM) CVerifier() txcore.CVerifier      { return p.credit }
func (p *PlanM) Slots() map[byte]uint32           { return maps.Clone(p.slots) }
func (p *PlanM) UsesBaskets() bool                { return p != nil && p.basket }
func (p *PlanM) Slot() byte                       { return p.slot }
func (p *PlanM) Verifiers() *txcore.SemiVerifiers { return p.verifier }
func (p *PlanM) Gas() NativeXAPRegisteredAsset    { return p.gas }
func (p *PlanM) Tickers() asset.TickerRule        { return p.tickers }
func (p *PlanM) Matches(r account.Rules) bool {
	return p != nil && p.bitcoin == r.Bitcoin && p.tickers == r.TickerRule && p.gas.Precision == r.GasPrecision &&
		p.gas.Deployment.HostTxID == r.GasTxID && r.NativeM == (p.remote != [32]byte{}) && (!r.NativeM || p.Slot() == r.NativeSlot && p.basket == (r.BasketKey != "") && (!p.basket || p.verifier.AccountKey() == r.BasketKey))
}

func PlanLocalM(tx *wire.MsgTx) bool {
	if tx == nil || !tx.IsNativeXAPSemiSpend() || len(tx.TxIn) == 0 || len(tx.TxOut) == 0 ||
		tx.IsNativeXAPFConversion() || NativeSemiD3(tx) {
		return false
	}
	assets := false
	call := xwire.MarketCall(tx.TxOut)
	for i, out := range tx.TxOut {
		if call != 0 && (i == 0 || i >= call) {
			assets = true
			continue
		}
		if PlanSat(out) {
			continue
		}
		assets = true
		if out == nil || out.Value != 0 || !IsPayToTaproot(out.PkScript) ||
			(out.SAssets != nil) == (len(out.Assets) > 0) || out.SAssets != nil && (out.SAssets.Mode != wire.PrivacyModeSemi || out.SAssets.IsProofAnchor()) {
			return false
		}
	}
	return assets
}

// Resolve public names from accepted deployment facts only. Hidden transfers
// carry their commitments forward without requesting an inventory of names.
func (p *PlanM) View(height uint64, facts map[wire.AssetName]NativeXAPRegisteredAsset) (txcore.View, error) {
	var z txcore.View
	if p == nil || p.verifier == nil || height == 0 {
		return z, txcore.ErrUnavailable
	}
	hash, err := chainhash.NewHashFromStr(p.gas.Deployment.HostTxID)
	if err != nil {
		return z, err
	}
	// Local pricing only reads precision. Identity uses the BTC host id,
	// never an old bonded-output reference.
	gas := txcore.Asset{Key: [32]byte(*hash), Mode: asset.Transparent, Precision: p.gas.Precision}
	v := txcore.View{Context: envelope.Context{Universe: p.bitcoin.Universe, Chain: planNativeChain}, Height: height,
		GasReady: true, Policy: txcore.FeePolicy{Gas: gas}, Enabled: map[uint32]bool{planNativeChain: true},
		// The shared view distinguishes an absent index from an empty one.
		// Native spends take their authenticated inputs from SemiPrevious
		// and their identities from NativeDeployments, never from sUTXOs.
		SUTXOs: make(map[envelope.OutPoint]txcore.Record), Spent: make(map[envelope.OutPoint]struct{}),
		Assets: make(map[asset.Ref]txcore.Asset), TickerRule: p.tickers,
		NativeAssets:      map[string]txcore.Asset{"gas": gas},
		NativeDeployments: map[string]txcore.NativeDeployment{"gas": {HostChain: p.bitcoin.Chain, HostTxID: p.gas.Deployment.HostTxID}}}
	if p.remote != ([32]byte{}) {
		for _, chain := range p.slots {
			v.Enabled[chain] = true
		}
	}
	for name, f := range facts {
		id, e := chainhash.NewHashFromStr(f.Deployment.HostTxID)
		if xwire.XAPCode(name) == "" || asset.ValidateTicker(xwire.XAPCode(name)) != nil ||
			!xwire.IssuerChain(f.Deployment.Chain, p.gas.Deployment.Chain[1]) || f.Precision > 18 || e != nil || id.String() != f.Deployment.HostTxID || *id == (chainhash.Hash{}) {
			return z, txcore.ErrUnavailable
		}
		if xwire.XAPCode(name) == "gas" {
			if f != p.gas {
				return z, txcore.ErrUnavailable
			}
			continue
		}
		if f.Deployment.HostTxID == p.gas.Deployment.HostTxID {
			return z, txcore.ErrUnavailable
		}
		v.NativeAssets[xwire.XAPCode(name)] = txcore.Asset{Precision: f.Precision}
		v.NativeDeployments[xwire.XAPCode(name)] = txcore.NativeDeployment{HostChain: uint32(f.Deployment.Chain[0])<<8 | uint32(f.Deployment.Chain[1]), HostTxID: f.Deployment.HostTxID}
	}
	return v, nil
}

// Previous uses the physical local birth coordinates even when a
// transparent input originally arrived by registration.
func (p *PlanM) Previous(v txcore.View, op wire.OutPoint, row NativeXAPPrevout) (txcore.SemiPrevious, error) {
	var z txcore.SemiPrevious
	out := row.Output
	if out == nil || out.Value != 0 || !IsPayToTaproot(out.PkScript) || len(out.Assets) != len(row.Assets) {
		return z, txcore.ErrProfile
	}
	id := envelope.OutPoint{Hash: envelope.TxID(op.Hash), Index: op.Index}
	if out.SAssets != nil {
		if len(out.Assets) != 0 || out.SAssets.Mode != wire.PrivacyModeSemi {
			return z, txcore.ErrProfile
		}
		birth, num := v.Context, op.Index
		if row.MChain != 0 {
			if !p.basket || op.Index != 0 || row.MChain == v.Context.Chain || !v.Enabled[row.MChain] {
				return z, txcore.ErrProfile
			}
			birth.Chain, num = row.MChain, row.MIndex
		}
		if out.SAssets.IsProofAnchor() {
			return row.Credit.Previous(id, birth, num, p.slot, out)
		}
		return txcore.NativeSemiPrevious(id, birth, num, v.Context.Chain, p.slots, out, p.verifier.Budget().Bytes)
	}
	if len(out.Assets) == 0 {
		return z, txcore.ErrProfile
	}
	result := txcore.SemiPrevious{ID: id, Context: v.Context, Num: op.Index, Output: txcore.TieredTransferOutput{
		Tier: txcore.TierTransparent, SpendChain: v.Context.Chain, PublicCondition: out.PkScript}}
	for _, a := range out.Assets {
		f, ok := row.Assets[a.Name]
		if !ok || a.BindingSat != 0 || a.Amount.Value == nil || a.Amount.Value.Sign() <= 0 || a.Amount.Precision != int(f.Precision) ||
			v.NativeDeployments[xwire.XAPCode(a.Name)].HostTxID != f.Deployment.HostTxID || v.NativeAssets[xwire.XAPCode(a.Name)].Precision != f.Precision {
			return z, txcore.ErrProfile
		}
		result.Output.PublicAssets = append(result.Output.PublicAssets, txcore.TieredPublicAsset{Ticker: xwire.XAPCode(a.Name), Precision: f.Precision, Amount: a.Amount.Value})
	}
	return result, nil
}

// Check verifies one exact original for Indexer replay and SDK preflight.
// The returned GAS and sat amounts are the two parts of one fee.
// The node independently projects its own authenticated parent UTXOs.
func (p *PlanM) Check(v txcore.View, tx *wire.MsgTx, raw []byte, prev map[wire.OutPoint]NativeXAPPrevout) (*txcore.NativeMToTStatement, *big.Int, int64, error) {
	if p == nil || !PlanLocalM(tx) && !NativeSemiD3(tx) || len(prev) != len(tx.TxIn) {
		return nil, nil, 0, txcore.ErrProfile
	}
	ctx := wire.NativeXAPContext{Universe: p.bitcoin.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.PlanNetwork}}
	budget := p.verifier.Budget()
	full, err := wire.ParseNativeXAPSemiSpendFull(raw, ctx, wire.TxVersion, budget.Bytes)
	if err != nil || full.TxID() != tx.TxHash() || full.WitnessID() != tx.WitnessHash() || !bytes.Equal(raw, full.FullBytes()) {
		return nil, nil, 0, wire.ErrInvalidNativeXAPFrame
	}
	previous := make([]*txcore.SemiPrevious, len(tx.TxIn))
	physical := make([]*wire.TxOut, len(tx.TxIn))
	local := PlanLocalM(tx)
	for i, in := range tx.TxIn {
		op := in.PreviousOutPoint
		parent := prev[op]
		physical[i] = parent.Output
		if local && PlanSat(parent.Output) && len(parent.Assets) == 0 {
			continue
		}
		row, err := p.Previous(v, op, parent)
		if err != nil {
			return nil, nil, 0, err
		}
		previous[i] = &row
	}
	if err := CheckNativeSemiSignatures(raw, ctx, wire.TxVersion, full.TxID(), full.WitnessID(), prev, budget.Bytes, p.slot); err != nil {
		return nil, nil, 0, err
	}
	statement, err := txcore.PrepareNativeSemiStatement(v, previous, full.BaseBytes(), p.slots, budget)
	if err != nil {
		return nil, nil, 0, err
	}
	if err := p.verifier.CheckNativeMToTProof(statement, full.ProofBytes()); err != nil {
		return nil, nil, 0, err
	}
	if statement.IsExit() {
		if _, err := p.ExitChain(tx); err != nil {
			return nil, nil, 0, err
		}
		return statement, new(big.Int), 0, nil
	}
	fee, sats, err := p.LocalFee(tx, physical, v.Height)
	if err != nil {
		return nil, nil, 0, err
	}
	return statement, fee, sats, nil
}

// LocalFee counts every real input and output. The proof binds the GAS
// debit to this exact Base. Only authenticated parents supply sat value.
func (p *PlanM) LocalFee(tx *wire.MsgTx, prev []*wire.TxOut, height uint64) (*big.Int, int64, error) {
	if p == nil || !PlanLocalM(tx) && !p.LocalF(tx) || len(prev) != len(tx.TxIn) {
		return nil, 0, txcore.ErrProfile
	}
	var sats int64
	for _, o := range prev {
		if o == nil || o.Value != 0 && !PlanSat(o) || o.Value > btcutil.MaxSatoshi-sats {
			return nil, 0, txcore.ErrProfile
		}
		sats += o.Value
	}
	for _, o := range tx.TxOut {
		if o.Value > sats {
			return nil, 0, txcore.ErrProfile
		}
		sats -= o.Value
	}
	fee, err := NativePrivateFee(tx)
	if err != nil {
		return nil, 0, err
	}
	tariff, err := NativeXAPNetworkTariff(tx, prev, height)
	if err != nil {
		return nil, 0, err
	}
	need, err := tariff.Quote(0, 0, new(big.Int))
	if err != nil {
		return nil, 0, err
	}
	if err := amount.CheckNetworkFee(need, sats, fee, p.Gas().Precision); err != nil {
		return nil, 0, err
	}
	return fee, sats, nil
}
