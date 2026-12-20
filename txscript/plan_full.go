//go:build xap_plan_chain

package txscript

import (
	"bytes"
	"crypto/sha256"
	"maps"
	"math/big"
	"slices"
	"strings"

	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// Pin the complete set of admitted widths. A transaction never supplies a key.
type PlanFull struct {
	Conversions []txcore.NativeFKeys
	Baskets     txcore.NativeFBaskets
	Moves       []*txcore.DevNativeFToFParameters
	pin         [32]byte
}

func (f *PlanFull) KeysFor(n int) (txcore.NativeFKeys, error) {
	if f == nil || n < 1 || n > len(f.Conversions) {
		return txcore.NativeFKeys{}, txcore.ErrProfile
	}
	return f.Conversions[n-1], nil
}

func (f PlanFull) Pin() [32]byte { return f.pin }

func (p PlanM) WithFull(f PlanFull) (*PlanM, error) {
	if !xwire.NativeFEnabled || p.verifier == nil || len(f.Moves) == 0 || len(f.Conversions) == 0 {
		return nil, txcore.ErrProfile
	}
	h := sha256.New()
	h.Write([]byte("xap/regtest/native-f/5"))
	f.Conversions = slices.Clone(f.Conversions)
	for i, keys := range f.Conversions {
		if !f.Baskets.CanSweep(i + 1) {
			return nil, txcore.ErrProfile
		}
		pins, err := keys.Fingerprints(i+1, p.verifier.Budget())
		if err != nil {
			return nil, err
		}
		for _, fp := range pins {
			h.Write(fp[:])
		}
	}
	pins, err := f.Baskets.Fingerprints(p.verifier.Budget())
	if err != nil {
		return nil, err
	}
	for _, fp := range pins {
		h.Write(fp[:])
	}
	f.Moves = slices.Clone(f.Moves)
	slices.SortFunc(f.Moves, func(a, b *txcore.DevNativeFToFParameters) int { return strings.Compare(a.Relation(), b.Relation()) })
	for i, k := range f.Moves {
		fp := k.Fingerprint()
		if k.Budget() != p.verifier.Budget() || k.Relation() == "" || fp == ([32]byte{}) || i > 0 && k.Relation() == f.Moves[i-1].Relation() {
			return nil, txcore.ErrProfile
		}
		h.Write(fp[:])
	}
	copy(f.pin[:], h.Sum(nil))
	p.full = &f
	return &p, nil
}

func (p *PlanM) Full() *PlanFull {
	if p == nil || p.full == nil {
		return nil
	}
	f := *p.full
	f.Conversions = slices.Clone(f.Conversions)
	f.Moves = slices.Clone(f.Moves)
	return &f
}

func (f *PlanFull) MoveKey(input, payment, change int, exit bool) *txcore.DevNativeFToFParameters {
	if f == nil || !exit && !f.Baskets.CanSweep(payment) || change > 0 && !f.Baskets.CanSweep(change) {
		return nil
	}
	name := txcore.NativeFLayout(input, payment, change, exit)
	for _, k := range f.Moves {
		if k.Relation() == name {
			return k
		}
	}
	return nil
}

// LocalPrivate identifies private UTXOs in the active native profile.
// Output acceptance, birth and spending are checked independently.
func (p *PlanM) LocalPrivate(out *wire.TxOut) bool {
	if p == nil || out == nil || out.SAssets == nil || out.SAssets.SpendChain != uint32(p.slot) {
		return false
	}
	switch out.SAssets.Mode {
	case wire.PrivacyModeSemi:
		return true
	case wire.PrivacyModeFull:
		return p.full != nil && (!out.IsFAnchor() || p.UsesBaskets())
	}
	return false
}

// NativeFullD3 is one outbound receipt with optional local change.
// CheckFull authenticates the T/C/M signature or F tag, the signed
// target slot, opening size and zero-fee proof against the actual input.
func NativeFullD3(tx *wire.MsgTx) bool {
	if tx != nil && tx.IsNativeXAPSemiSpend() && tx.IsJointFullExit() {
		return true
	}
	if !xwire.NativeFEnabled || tx == nil || !tx.IsNativeXAPFullMove() || len(tx.TxIn) != 1 || len(tx.TxOut) < 1 || len(tx.TxOut) > 2 || tx.TxOut[0] == nil {
		return false
	}
	if len(tx.TxOut) == 2 && !xwire.HasFChange(tx.TxOut) {
		if _, err := wire.ExtractNativeXAPFullLock(tx.TxOut[1].PkScript); err != nil {
			return false
		}
	}
	_, _, err := xwire.ParseFullD3Script(tx.TxOut[0].PkScript)
	return err == nil
}

// PlanLocalF is a shape check only. Admission also requires the
// enrolled proof, the accepted physical input and the actual tariff.
func PlanLocalF(tx *wire.MsgTx) bool {
	if tx != nil && tx.IsNativeXAPSemiSpend() && tx.IsJointFullExit() {
		return true
	}
	if tx != nil && tx.IsNativeXAPFConversion() && nativePrivateExit(tx) {
		return true
	}
	if tx != nil && tx.IsNativeXAPSemiSpend() && tx.IsNativeFAllocation() {
		return true
	}
	if tx != nil && tx.IsNativeFullMerge() {
		if tx.LockTime != 0 || tx.IsNativeXAPSemiSpend() {
			return false
		}
		for _, out := range tx.TxOut {
			if out.SAssets == nil || out.SAssets.Mode == wire.PrivacyModeSemi {
				continue // The wire checks local scripts. The proof authenticates each payment.
			}
			if _, err := wire.ExtractNativeXAPFullLock(out.PkScript); err != nil || out.Value != 0 || len(out.Assets) != 0 {
				return false
			}
		}
		return true
	}
	if !xwire.NativeFEnabled || tx == nil || len(tx.TxIn) == 0 || len(tx.TxIn) > 2 || tx.TxIn[0] == nil || len(tx.TxOut) < 1 || len(tx.TxOut) > 3 || tx.TxOut[0] == nil || tx.LockTime != 0 {
		return false
	}
	if tx.IsNativeXAPSemiSpend() && tx.IsNativeFundedCreation() && xwire.HasPaidFChange(tx.TxOut) {
		return true
	}
	if len(tx.TxOut) == 3 && !tx.IsNativeFullMerge() {
		vin, ok := tx.NativeXAPFTagVin()
		kind := NativeFConversionKind(tx)
		return ok && vin == 0 && (kind == txcore.NativeFSplit || kind.IsFPayment()) && tx.TxIn[1] != nil
	}
	if tx.IsNativeXAPFConversion() {

		if len(tx.TxIn) == 2 {
			vin, ok := tx.NativeXAPFTagVin()
			if !ok || vin != 0 || tx.TxIn[1] == nil || tx.TxOut[0].SAssets.IsProofAnchor() {
				return false
			}
			if len(tx.TxOut) == 1 {
				switch NativeFConversionKind(tx) {
				case txcore.SatoshiNetLocalFToT, txcore.SatoshiNetLocalFTToMT, txcore.NativeFToC:
					return true
				}
				return false
			}
			if len(tx.TxOut) == 2 && NativeFConversionKind(tx).IsFPayment() {
				return true
			}
			if len(tx.TxOut) != 2 || tx.TxOut[1] == nil || tx.TxOut[1].SAssets != nil || len(tx.TxOut[1].Assets) != 1 {
				return false
			}
			switch NativeFConversionKind(tx) {
			case txcore.LocalFundedF2, txcore.LocalFundedF1, txcore.SatoshiNetLocalFToT, txcore.SatoshiNetLocalFTToMT, txcore.NativeFToC:
				return true
			}
			return false
		}
		if len(tx.TxOut) == 2 {
			return NativeFConversionKind(tx).IsFPayment()
		}
		if len(tx.TxOut) != 1 {
			return false
		}
		out := tx.TxOut[0]
		k := NativeFConversionKind(tx)
		return k == txcore.SatoshiNetLocalFToT || k == txcore.SatoshiNetLocalFToM && !out.SAssets.IsNativeC() ||
			k == txcore.NativeFToC && out.SAssets.NativeTicker() == "gas"
	}
	if tx.IsNativeXAPSemiSpend() {
		return nativeFundedCreate(tx)
	}
	if !tx.IsNativeXAPFullMove() {
		return false
	}
	if xwire.HasFChange(tx.TxOut) {
		_, err := wire.ExtractNativeXAPFullLock(tx.TxOut[0].PkScript)
		return err == nil || NativeFullD3(tx)
	}
	for _, out := range tx.TxOut {
		if out == nil || out.Value != 0 || len(out.Assets) != 0 || out.SAssets == nil || out.SAssets.Mode != wire.PrivacyModeFull {
			return false
		}
		if _, err := wire.ExtractNativeXAPFullLock(out.PkScript); err != nil && !NativeFullD3(tx) {
			return false
		}
	}
	return true
}
func (p *PlanM) LocalF(tx *wire.MsgTx) bool { return p != nil && p.full != nil && PlanLocalF(tx) }

// FullReceipt is derived from an authenticated member, without any
// service-supplied coordinates, owner key or opening.
func (p *PlanM) FullReceipt(tx *wire.MsgTx, index uint32) (txcore.DevNativeFToFRecoveryFields, *txcore.NativeFSource, error) {
	var z txcore.DevNativeFToFRecoveryFields
	if index == 1 && p != nil && p.full != nil && NativeCChange(tx) && tx.TxOut[1].IsFCExitReturn() {
		ctx, _, _ := tx.NativeXAPFields()
		if ctx.Universe != p.bitcoin.Universe || tx.TxOut[1].SAssets.SpendChain != uint32(p.slot) {
			return z, nil, txcore.ErrProfile
		}
		lock, err := wire.ExtractNativeXAPFullLock(tx.TxOut[1].PkScript)
		if err != nil {
			return z, nil, err
		}
		op := tx.TxIn[0].PreviousOutPoint
		prior := envelope.OutPoint{Hash: envelope.TxID(op.Hash), Index: op.Index}
		rho := txcore.NativeFCRho(envelope.Context{Universe: ctx.Universe, Chain: planNativeChain}, prior)
		id := envelope.OutPoint{Hash: envelope.TxID(tx.TxHash()), Index: index}
		return z, &txcore.NativeFSource{ID: id, Commitment: lock, Rho: rho, Entries: len(tx.TxOut[1].SAssets.Recovery) / 32}, nil
	}
	if !p.LocalF(tx) && !(len(tx.TxIn) > 1 && NativeCChange(tx)) || uint64(index) >= uint64(len(tx.TxOut)) || tx.TxOut[index].SAssets == nil || tx.TxOut[index].SAssets.Mode != wire.PrivacyModeFull {
		return z, nil, txcore.ErrProfile
	}
	ctx := envelope.Context{Universe: p.bitcoin.Universe, Chain: planNativeChain}
	var base bytes.Buffer
	if err := tx.SerializeNoWitness(&base); err != nil {
		return z, nil, err
	}
	id := envelope.OutPoint{Hash: envelope.TxID(tx.TxHash()), Index: index}
	limit := p.verifier.Budget().Bytes
	if tx.IsJointFullExit() || len(tx.TxIn) > 1 && NativeCChange(tx) {
		t, e := txcore.JointExitBody(ctx, base.Bytes(), p.slots, limit)
		if e != nil {
			return z, nil, e
		}
		origin, e := t.FOrigin(index, limit)
		if e != nil {
			return z, nil, e
		}
		o := t.Outputs[index]
		z.Output.SpendChain = o.SpendChain
		z.Output.Commitment = o.Commitment
		z.Index = index
		return z, &txcore.NativeFSource{ID: id, Commitment: o.Commitment, Rho: origin.Rho, Entries: origin.Entries}, nil
	}
	if tx.IsNativeFullMerge() || tx.IsNativeFAllocation() || nativePrivateExit(tx) {
		project := txcore.NativeMergeBody
		if nativePrivateExit(tx) {
			project = txcore.NativeFExitBody
		}
		t, err := project(ctx, base.Bytes(), p.slots, limit)
		if err != nil {
			return z, nil, err
		}
		origin, err := t.FOrigin(index, limit)
		if err != nil {
			return z, nil, err
		}
		return z, &txcore.NativeFSource{ID: id, Commitment: t.Outputs[index].Commitment, Rho: origin.Rho, Entries: origin.Entries}, nil
	}
	if tx.IsNativeXAPSemiSpend() && !(tx.IsNativeFundedCreation() && xwire.HasPaidFChange(tx.TxOut)) {
		lock, e := wire.ExtractNativeXAPFullLock(tx.TxOut[index].PkScript)
		if e != nil {
			return z, nil, e
		}
		rho, n, e := txcore.NativeFundedFCoords(ctx, base.Bytes(), p.slots, index, limit)
		if e != nil || n < 1 || !p.full.Baskets.CanSweep(n) ||
			!tx.IsNativeFundedCreation() && len(tx.TxIn) == 2 && len(tx.TxOut) == 2 && !NativeFConversionKind(tx).IsFPayment() && txcore.FundedFKind(n) != NativeFConversionKind(tx) {
			return z, nil, txcore.ErrProfile
		}
		return z, &txcore.NativeFSource{ID: id, Commitment: lock, Rho: rho, Entries: n}, nil
	}
	fields, err := txcore.NativeFReceipt(txcore.FullNativePrevious{ID: id, Birth: ctx, HostTxID: id.Hash.String(), Base: base.Bytes(), Slots: p.slots}, limit)
	foreign := index == 0 && NativeFullD3(tx)
	if err != nil || (fields.Output.SpendChain != ctx.Chain) != foreign {
		return z, nil, txcore.ErrProfile
	}
	rho, n, err := txcore.NativeFullMoveOpeningCoordinates(ctx, fields, limit)
	if err != nil || n < 1 || foreign && n != 1 {
		return z, nil, txcore.ErrProfile
	}
	return fields, &txcore.NativeFSource{ID: id, Commitment: fields.Output.Commitment, Rho: rho, Entries: n}, nil
}

func (p *PlanM) checkFParent(id wire.OutPoint, prior NativeXAPPrevout) error {
	out, e := prior.ProofF()
	if e != nil || out.Value != 0 || len(out.Assets) != 0 || out.SAssets == nil || out.SAssets.Mode != wire.PrivacyModeFull || out.SAssets.SpendChain != uint32(p.slot) ||
		prior.Full.ID != (envelope.OutPoint{Hash: envelope.TxID(id.Hash), Index: id.Index}) || prior.Output.IsFAnchor() && !p.UsesBaskets() {
		return txcore.ErrProfile
	}
	lock, e := wire.ExtractNativeXAPFullLock(out.PkScript)
	if e != nil || lock != prior.Full.Commitment {
		return txcore.ErrProfile
	}
	return nil
}

// The tag-bearing F prefix comes first. T/C/M principals follow in
// signature order, then a possible dedicated T GAS input and plain sats.
// Return the actual fee vin, or -1 when GAS comes from principal.
func mergeParts(tx *wire.MsgTx, prev map[wire.OutPoint]NativeXAPPrevout) (int, int, error) {
	if !PlanLocalF(tx) || !tx.IsNativeFullMerge() || len(prev) != len(tx.TxIn) {
		return 0, -1, txcore.ErrProfile
	}
	n := 0
	for n < len(tx.TxIn) && prev[tx.TxIn[n].PreviousOutPoint].Full != nil {
		n++
	}
	if n == 0 {
		return 0, -1, txcore.ErrProfile
	}
	end := n
	for i := n; i < len(tx.TxIn); i++ {
		r := prev[tx.TxIn[i].PreviousOutPoint]
		if r.Full != nil || r.Output == nil {
			return 0, -1, txcore.ErrProfile
		}
		if PlanSat(r.Output) && len(r.Assets) == 0 {
			continue
		}
		if i != end {
			return 0, -1, txcore.ErrProfile
		}
		end++
	}
	last := len(tx.TxOut)
	if back := tx.TxOut[last-1]; PlanSat(back) {
		if end == len(tx.TxIn) || !bytes.Equal(back.PkScript, prev[tx.TxIn[len(tx.TxIn)-1].PreviousOutPoint].Output.PkScript) {
			return 0, -1, txcore.ErrProfile
		}
		last--
	}
	if last == 0 {
		return 0, -1, txcore.ErrProfile
	}
	fee, err := NativePrivateFee(tx)
	if err != nil {
		return 0, -1, err
	}
	var back *wire.TxOut
	if last > 1 {
		back = tx.TxOut[last-1]
	}
	gas := -1
	if end > n && MergeCharge(prev[tx.TxIn[end-1].PreviousOutPoint].Output, fee, back) {
		gas = end - 1
	}
	// Only a proven refund may come after an F receipt.
	if tx.TxOut[last-1].SAssets == nil {
		for _, o := range tx.TxOut[:last-1] {
			if o.SAssets != nil && o.SAssets.Mode == wire.PrivacyModeFull {
				if gas < 0 || ExactFCharge(prev[tx.TxIn[gas].PreviousOutPoint].Output, fee) {
					return 0, -1, txcore.ErrProfile
				}
			}
		}
	}
	return n, gas, nil
}

// MergeCharge selects the same proof in the SDK and the node. A final
// T GAS input is separate only if it pays the exact fee or returns the
// entire excess to its own lock. The verifier checks the funded leg.
func MergeCharge(out *wire.TxOut, fee *big.Int, back *wire.TxOut) bool {
	name := wire.AssetName{Protocol: "xap", Type: "f", Ticker: "gas"}
	if out == nil || out.Value != 0 || out.SAssets != nil || len(out.Assets) != 1 ||
		!IsPayToTaproot(out.PkScript) || fee == nil || fee.Sign() <= 0 {
		return false
	}
	a := out.Assets[0]
	if a.Name != name || a.BindingSat != 0 || a.Amount.Value == nil {
		return false
	}
	left := new(big.Int).Sub(a.Amount.Value, fee)
	if left.Sign() <= 0 {
		return left.Sign() == 0
	}
	if back == nil || back.Value != 0 || back.SAssets != nil || len(back.Assets) != 1 || !bytes.Equal(back.PkScript, out.PkScript) {
		return false
	}
	b := back.Assets[0]
	return b.Name == name && b.BindingSat == 0 && b.Amount.Precision == a.Amount.Precision &&
		b.Amount.Value != nil && left.Cmp(b.Amount.Value) == 0
}

// Both the signer and verifier expand an accepted F registration
// only for the digest. The UTXO and its physical coordinates stay intact.
func mergeTaproot(tx *wire.MsgTx, ctx wire.NativeXAPContext, prev map[wire.OutPoint]NativeXAPPrevout,
	slot byte, limit int) (*nativeXAPTaprootIngredients, error) {
	count, _, err := mergeParts(tx, prev)
	if err != nil || count == len(tx.TxIn) {
		return nil, txcore.ErrProfile
	}
	snapshot := maps.Clone(prev)
	for _, in := range tx.TxIn[:count] {
		id := in.PreviousOutPoint
		prior := snapshot[id]
		out, err := prior.ProofF()
		if err != nil {
			return nil, err
		}
		prior.Output = out
		snapshot[id] = prior
	}
	return prepareNativeTaproot(tx, wire.TxVersion, ctx, snapshot, limit, &slot, true, true)
}

// SignNativeMergeInput authorizes one ordinary input of a mixed F
// payment. Only F commitments bypass P2TR verification.
func SignNativeMergeInput(base []byte, ctx wire.NativeXAPContext, id chainhash.Hash, prev map[wire.OutPoint]NativeXAPPrevout, key *btcec.PrivateKey, tags, proof []byte, slot byte, limit, vin int) ([]byte, error) {
	tx, frame, err := wire.ParseNativeXAPSpendBase(base, ctx, wire.TxVersion, limit)
	if err != nil || frame.TxID() != id || vin <= 0 || vin >= len(tx.TxIn) || len(tags) == 0 || len(tags)%32 != 0 || len(proof) != 128 {
		return nil, txcore.ErrProfile
	}
	tx.TxIn[0].Witness = wire.TxWitness{tags, proof}
	n, _, err := mergeParts(tx, prev)
	if err != nil || vin < n || len(tags)/32 > n {
		return nil, txcore.ErrProfile
	}
	parts, err := mergeTaproot(tx, ctx, prev, slot, limit)
	if err != nil {
		return nil, err
	}
	return signNativeXAPTaprootInput(parts, vin, SigHashDefault, key, nil)
}

// SignNativeMergeBase signs all public inputs belonging to the fee wallet.
func SignNativeMergeBase(base []byte, ctx wire.NativeXAPContext, id chainhash.Hash, prev map[wire.OutPoint]NativeXAPPrevout,
	key *btcec.PrivateKey, tags, proof []byte, slot byte, limit int) (*wire.NativeXAPFrame, error) {
	tx, frame, err := wire.ParseNativeXAPSpendBase(base, ctx, wire.TxVersion, limit)
	if err != nil || frame.TxID() != id || len(tags) == 0 || len(tags)%32 != 0 || len(tags)/32 >= len(tx.TxIn) || len(proof) != 128 {
		return nil, txcore.ErrProfile
	}
	// Attach the proof before classifying T, C or M payments.
	tx.TxIn[0].Witness = wire.TxWitness{tags, proof}
	parts, err := mergeTaproot(tx, ctx, prev, slot, limit)
	if err != nil {
		return nil, err
	}
	count, _, err := mergeParts(tx, prev)
	if err != nil || len(tags)/32 > count {
		return nil, txcore.ErrProfile
	}
	for i := count; i < len(tx.TxIn); i++ {
		sig, err := signNativeXAPTaprootInput(parts, i, SigHashDefault, key, nil)
		if err != nil {
			return nil, err
		}
		tx.TxIn[i].Witness = wire.TxWitness{sig}
	}
	return wire.EncodeNativeXAPSpendFull(tx, ctx, wire.TxVersion, limit)
}

func (p *PlanM) checkNativeMerge(v txcore.View, tx *wire.MsgTx, raw []byte, prev map[wire.OutPoint]NativeXAPPrevout) (*big.Int, int64, []txcore.DevVerifiedNativeFOutput, error) {
	ctx := wire.NativeXAPContext{Universe: p.bitcoin.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.Regtest}}
	b := p.verifier.Budget()
	decoded, frame, err := wire.ParseNativeXAPSpendFull(raw, ctx, wire.TxVersion, b.Bytes)
	if err != nil || !decoded.IsNativeFullMerge() || frame.TxID() != tx.TxHash() || frame.WitnessID() != tx.WitnessHash() || !bytes.Equal(raw, frame.FullBytes()) {
		return nil, 0, nil, txcore.ErrProfile
	}
	count, feeIndex, err := mergeParts(decoded, prev)
	if err != nil {
		return nil, 0, nil, err
	}
	src := make([]txcore.NativeFSource, count)
	parents := make([]*wire.TxOut, len(decoded.TxIn))
	for i, input := range decoded.TxIn[:count] {
		id := input.PreviousOutPoint
		prior := prev[id]
		if i > 0 && len(input.Witness) != 0 || id.Hash == frame.TxID() || p.checkFParent(id, prior) != nil {
			return nil, 0, nil, txcore.ErrProfile
		}
		src[i], parents[i] = *prior.Full, prior.Output
	}
	var gas *txcore.FullNativePublicInput
	var ordinary []txcore.SemiPrevious
	// Only F receipts need this projection. Keep their physical indices.
	n := 0
	for i, out := range decoded.TxOut {
		if out.SAssets != nil && out.SAssets.Mode == wire.PrivacyModeFull {
			n = i + 1
		}
	}
	if len(decoded.TxIn) > count {
		parts, err := mergeTaproot(decoded, ctx, prev, p.slot, b.Bytes)
		if err != nil {
			return nil, 0, nil, err
		}
		for i := count; i < len(decoded.TxIn); i++ {
			id := decoded.TxIn[i].PreviousOutPoint
			row := prev[id]
			if id.Hash == frame.TxID() {
				return nil, 0, nil, txcore.ErrProfile
			}
			if err := verifyNativeXAPTaprootInput(parts, i); err != nil {
				return nil, 0, nil, err
			}
			parents[i] = row.Output
			if i == feeIndex {
				if row.Assets[row.Output.Assets[0].Name] != p.gas {
					return nil, 0, nil, txcore.ErrProfile
				}
				t, err := nativeTransparentProofInput(v.Context, id, row)
				if err != nil {
					return nil, 0, nil, err
				}
				gas = &t
			} else if !PlanSat(row.Output) {
				pay, e := p.Previous(v, id, row)
				if e != nil {
					return nil, 0, nil, e
				}
				ordinary = append(ordinary, pay)
			}
		}
	}
	cost, sats, err := p.LocalFee(decoded, parents, v.Height)
	if err != nil {
		return nil, 0, nil, txcore.ErrProfile
	}
	stack := decoded.TxIn[0].Witness
	fee, receipt, err := p.full.Baskets.VerifyNativeMerge(v, src, gas, sats, frame.BaseBytes(), p.slots, b, stack[0], stack[1], ordinary...)
	if err != nil {
		return nil, 0, nil, err
	}
	if fee == nil || fee.Cmp(cost) != 0 || len(receipt) != n {
		return nil, 0, nil, txcore.ErrProfile
	}
	return fee, sats, receipt, nil
}

// ProofF keeps the physical UTXO intact. Reconstruct the commitment
// lock and receiver fields only inside the existing F proof and digest.
func (x NativeXAPPrevout) ProofF() (*wire.TxOut, error) {
	if x.Output == nil || x.Full == nil {
		return nil, txcore.ErrProfile
	}
	if !x.Output.IsFAnchor() {
		if x.ExpandedF != nil {
			return nil, txcore.ErrProfile
		}
		return x.Output, nil
	}
	out := x.ExpandedF
	if x.Full.Entries != 1 || x.Full.ID.Index != 0 || x.MChain == 0 || out == nil || out.SAssets == nil || out.SAssets.SpendChain != x.Output.SAssets.SpendChain {
		return nil, txcore.ErrProfile
	}
	lock, err := wire.ExtractNativeXAPFullLock(out.PkScript)
	if err != nil || x.Full.Commitment != lock {
		return nil, txcore.ErrProfile
	}
	if _, err = wire.EncodeNativeXAPFullLocalOutput(out, byte(x.Output.SAssets.SpendChain), wire.MaxBlockPayload); err != nil {
		return nil, err
	}
	return out, nil
}

// FullExit maps the sole signed native D3 to its target P:0. The
// host transaction itself identifies the virtual output on either chain.
func (p *PlanM) FullExit(tx *wire.MsgTx) (account.BasketCoin, error) {
	var z account.BasketCoin
	if !p.UsesBaskets() || !NativeFullD3(tx) {
		return z, txcore.ErrProfile
	}
	fields, src, err := p.FullReceipt(tx, 0)
	// CheckFull selects the enrolled key from the actual predecessor
	// and both output widths. The external receipt has one entry.
	if err != nil || src.Entries != 1 || p.full == nil {
		return z, txcore.ErrProfile
	}
	out := txcore.TieredTransferOutput{Tier: txcore.TierFullyHidden, SpendChain: fields.Output.SpendChain, Commitment: src.Commitment}
	prev := txcore.SemiPrevious{ID: src.ID, Context: envelope.Context{Chain: planNativeChain, Universe: p.bitcoin.Universe}, Output: out, Full: &txcore.AccountFOrigin{Rho: src.Rho, Entries: 1}}
	return account.BasketCoin{Previous: prev, Origin: src.ID.Hash.String()}, nil
}

// FundedCreation resolves T+T, C+T or M+T in actual input order. The
// final input is always a single, independently authorized GAS output.
func (p *PlanM) FundedCreation(v txcore.View, order [2]wire.OutPoint, prev map[wire.OutPoint]NativeXAPPrevout, principalBack *wire.TxOut, exact bool) (txcore.NativeFCreateInputs, *txcore.FullNativeCreationProof, error) {
	var z txcore.NativeFCreateInputs
	if p == nil || p.full == nil || len(prev) != 2 || order[0] == order[1] || exact && principalBack != nil {
		return z, nil, txcore.ErrProfile
	}
	first, gas := prev[order[0]], prev[order[1]]
	if first.Output == nil || gas.Output == nil || len(gas.Output.Assets) != 1 || gas.Output.Assets[0].Name.Ticker != "gas" || gas.Assets[gas.Output.Assets[0].Name] != p.gas {
		return z, nil, txcore.ErrProfile
	}
	fee, e := NativeTToFPrevious(v.Context, order[1], gas)
	if e != nil {
		return z, nil, e
	}
	if first.Output.SAssets != nil {
		if principalBack != nil {
			return z, nil, txcore.ErrProfile
		}
		m, e := p.Previous(v, order[0], first)
		if e != nil {
			return z, nil, e
		}
		keys, e := p.full.KeysFor(m.Output.EntryCount)
		if e != nil {
			return z, nil, e
		}
		key := keys.FundedFromM
		if exact {
			key = keys.ExactFromM
		}
		if first.Output.SAssets.IsNativeC() && m.Output.EntryCount != 1 {
			return z, nil, txcore.ErrProfile
		}
		if first.Output.SAssets.IsCAnchor() {
			if !p.UsesBaskets() || m.ProofTier() != txcore.TierAmountHidden {
				return z, nil, txcore.ErrProfile
			}
			key = keys.FromCredit
			if exact {
				key = keys.ExactCredit
			}
		}
		return txcore.NativeFCreateInputs{Semi: &m, Public: []txcore.FullNativePublicInput{fee}}, key, nil
	}
	t, e := NativeTToFPrevious(v.Context, order[0], first)
	if e != nil {
		return z, nil, e
	}
	keys, e := p.full.KeysFor(len(t.Output.PublicAssets))
	if e != nil {
		return z, nil, e
	}
	in := txcore.NativeFCreateInputs{Public: []txcore.FullNativePublicInput{t, fee}}
	key := keys.FundedFromT
	if exact {
		key = keys.ExactFromT
	}
	if principalBack != nil {
		net, err := t.FPaymentFunding(principalBack, new(big.Int))
		if err != nil {
			return z, nil, err
		}
		in.Payment = &net.Output.PublicAssets[0]
		if len(t.Output.PublicAssets) > 1 {
			if keys.FundedTPart == nil {
				return z, nil, txcore.ErrProfile
			}
			key = keys.FundedTPart
		}
	}
	return in, key, nil
}

// PaidFPlan is derived independently by the signer and verifier from
// the same ordered source, its return, and the actual T fee UTXO.
type PaidFPlan struct {
	Key    *txcore.FullNativeCreationProof
	Source txcore.NativeFCreateInputs
	Fee    *big.Int
	Refund *wire.TxOut
}

func (p *PlanM) PaidSelection(v txcore.View, order [2]wire.OutPoint, prev map[wire.OutPoint]NativeXAPPrevout) (*PaidFPlan, error) {
	if p == nil || p.full == nil || len(prev) != 2 || order[0] == order[1] {
		return nil, txcore.ErrProfile
	}
	src, payer := prev[order[0]], prev[order[1]]
	if src.Output == nil || src.Full != nil || payer.Output == nil || len(payer.Output.Assets) != 1 || payer.Assets[payer.Output.Assets[0].Name] != p.gas {
		return nil, txcore.ErrProfile
	}
	gas, err := NativeTToFPrevious(v.Context, order[1], payer)
	if err != nil {
		return nil, err
	}
	tier := txcore.TierTransparent
	var id envelope.OutPoint
	var plan PaidFPlan
	if src.Output.SAssets == nil {
		t, err := nativeTransparentProofInput(v.Context, order[0], src)
		if err != nil {
			return nil, err
		}
		keys, err := p.full.KeysFor(1)
		if err != nil {
			return nil, err
		}
		id, plan.Key, plan.Source.Public = t.ID, keys.SelectT, []txcore.FullNativePublicInput{t}
	} else {
		m, err := p.Previous(v, order[0], src)
		if err != nil {
			return nil, err
		}
		keys, err := p.full.KeysFor(m.Output.EntryCount)
		if err != nil {
			return nil, err
		}
		tier, id, plan.Key, plan.Source.Semi = m.Output.FeeTier(), m.ID, keys.SelectM, &m
		if src.Output.SAssets.IsCAnchor() {
			if !p.UsesBaskets() || m.ProofTier() != txcore.TierAmountHidden {
				return nil, txcore.ErrProfile
			}
			plan.Key = keys.SelectCredit
		}
	}
	plan.Key, plan.Fee, plan.Refund, err = plan.Key.PaidFSelection(v, id, tier, gas)
	if err != nil {
		return nil, err
	}
	return &plan, nil
}

func (p *PlanM) checkPaidSelection(v txcore.View, tx *wire.MsgTx, raw []byte, prev map[wire.OutPoint]NativeXAPPrevout, ctx wire.NativeXAPContext) (*big.Int, []txcore.DevVerifiedNativeFOutput, error) {
	limit := p.verifier.Budget().Bytes
	order := [2]wire.OutPoint{tx.TxIn[0].PreviousOutPoint, tx.TxIn[1].PreviousOutPoint}
	if order[1].Hash == tx.TxHash() {
		return nil, nil, txcore.ErrProfile
	}
	if err := CheckNativeSemiSignatures(raw, ctx, wire.TxVersion, tx.TxHash(), tx.WitnessHash(), prev, limit, p.slot); err != nil {
		return nil, nil, err
	}
	plan, err := p.PaidSelection(v, order, prev)
	if err != nil {
		return nil, nil, err
	}
	parents := []*wire.TxOut{prev[order[0]].Output, prev[order[1]].Output}
	fee, sats, err := p.LocalFee(tx, parents, v.Height)
	if err != nil || sats != 0 || fee.Cmp(plan.Fee) != 0 || (plan.Source.Semi != nil) != (tx.TxOut[1].SAssets != nil) {
		return nil, nil, txcore.ErrProfile
	}
	frame, err := wire.ParseNativeXAPSemiSpendFull(raw, ctx, wire.TxVersion, limit)
	if err != nil {
		return nil, nil, err
	}
	var row *txcore.DevVerifiedNativeFOutput
	var paid *big.Int
	if plan.Source.Semi != nil {
		paid, row, err = plan.Key.VerifyNativeMToF(v, *plan.Source.Semi, frame.BaseBytes(), p.slots, frame.ProofBytes())
	} else {
		paid, row, err = plan.Key.VerifyNativeTToF(v, plan.Source.Public[0], frame.BaseBytes(), p.slots, frame.ProofBytes())
	}
	if err != nil {
		return nil, nil, err
	}
	if row == nil || paid.Cmp(fee) != 0 {
		return nil, nil, txcore.ErrProfile
	}
	return fee, []txcore.DevVerifiedNativeFOutput{*row}, nil
}

func (p *PlanM) CheckFull(v txcore.View, tx *wire.MsgTx, raw []byte, prev map[wire.OutPoint]NativeXAPPrevout) (*big.Int, []txcore.DevVerifiedNativeFOutput, error) {
	fee, _, receipts, err := p.CheckFullPaid(v, tx, raw, prev)
	return fee, receipts, err
}

// CheckFullPaid returns both verified miner amounts from the same snapshot.
func (p *PlanM) CheckFullPaid(v txcore.View, tx *wire.MsgTx, raw []byte, prev map[wire.OutPoint]NativeXAPPrevout) (*big.Int, int64, []txcore.DevVerifiedNativeFOutput, error) {
	if !p.LocalF(tx) || len(prev) != len(tx.TxIn) || v.Context.Chain != planNativeChain || v.Context.Universe != p.bitcoin.Universe || v.Height == 0 {
		return nil, 0, nil, txcore.ErrProfile
	}
	if tx.IsJointFullExit() {
		ctx, _, _ := tx.NativeXAPFields()
		frame, e := wire.ParseNativeXAPSemiSpendFull(raw, ctx, wire.TxVersion, p.verifier.Budget().Bytes)
		if e != nil {
			return nil, 0, nil, e
		}
		inputs := make([]txcore.SemiPrevious, len(tx.TxIn))
		for i, in := range tx.TxIn {
			op := in.PreviousOutPoint
			inputs[i], e = p.CExitPrior(v, op, prev[op])
			if e != nil || op.Hash == tx.TxHash() {
				return nil, 0, nil, txcore.ErrProfile
			}
		}
		_, rows, e := p.checkJointExit(v, tx, raw, prev, frame, inputs)
		if e != nil || len(rows) == 0 {
			return nil, 0, nil, txcore.ErrProfile
		}
		return new(big.Int), 0, rows, nil
	}
	if tx.IsNativeFullMerge() {
		return p.checkNativeMerge(v, tx, raw, prev)
	}
	if tx.IsNativeXAPSemiSpend() && tx.IsNativeFAllocation() && !exactFCreation(tx, prev) {
		return p.checkFAllocation(v, tx, raw, prev)
	}
	fee, receipts, err := p.checkFullAsset(v, tx, raw, prev)
	return fee, 0, receipts, err
}

// exactFCreation keeps the existing fully funded T/C/M -> F relation
// when the second input is exactly the entire GAS charge. Every other
// two-input single-receipt allocation proves both sources as principal.
func exactFCreation(tx *wire.MsgTx, prev map[wire.OutPoint]NativeXAPPrevout) bool {
	if tx == nil || len(tx.TxOut) != 1 || !tx.IsNativeFundedCreation() {
		return false
	}
	_, data, _ := tx.NativeXAPFields()
	fee, err := txcore.DecodeNativeSemiFee(data)
	return err == nil && ExactFCharge(prev[tx.TxIn[1].PreviousOutPoint].Output, fee)
}

// ExactFCharge only selects the proof. The funded verifier still
// authenticates the deployment, amount, signatures and tariff.
func ExactFCharge(p *wire.TxOut, fee *big.Int) bool {
	return p != nil && p.SAssets == nil && len(p.Assets) == 1 && p.Assets[0].Name.Ticker == "gas" && p.Assets[0].Amount.Value != nil && fee != nil && fee.Sign() > 0 && fee.Cmp(p.Assets[0].Amount.Value) == 0
}

func (p *PlanM) checkFAllocation(v txcore.View, tx *wire.MsgTx, raw []byte, prev map[wire.OutPoint]NativeXAPPrevout) (*big.Int, int64, []txcore.DevVerifiedNativeFOutput, error) {
	ctx := wire.NativeXAPContext{Universe: p.bitcoin.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.Regtest}}
	b := p.verifier.Budget()
	full, err := wire.ParseNativeXAPSemiSpendFull(raw, ctx, wire.TxVersion, b.Bytes)
	if err != nil || full.TxID() != tx.TxHash() || full.WitnessID() != tx.WitnessHash() || !bytes.Equal(raw, full.FullBytes()) {
		return nil, 0, nil, txcore.ErrProfile
	}
	if err := CheckNativeSemiSignatures(raw, ctx, wire.TxVersion, full.TxID(), full.WitnessID(), prev, b.Bytes, p.slot); err != nil {
		return nil, 0, nil, err
	}
	parents := make([]*wire.TxOut, len(tx.TxIn))
	var in []txcore.SemiPrevious
	for i, vin := range tx.TxIn {
		id := vin.PreviousOutPoint
		r := prev[id]
		if r.Full != nil || r.Output == nil || id.Hash == full.TxID() {
			return nil, 0, nil, txcore.ErrProfile
		}
		parents[i] = r.Output
		if PlanSat(r.Output) && len(r.Assets) == 0 {
			continue
		}
		if i != len(in) {
			return nil, 0, nil, txcore.ErrProfile
		}
		prior, e := p.Previous(v, id, r)
		if e != nil {
			return nil, 0, nil, e
		}
		in = append(in, prior)
	}
	fee, sats, err := p.LocalFee(tx, parents, v.Height)
	if err != nil {
		return nil, 0, nil, err
	}
	paid, receipts, err := p.full.Baskets.VerifyCreation(v, in, sats, full.BaseBytes(), p.slots, b, full.ProofBytes())
	if err != nil {
		return nil, 0, nil, err
	}
	if paid == nil || paid.Cmp(fee) != 0 || len(receipts) == 0 {
		return nil, 0, nil, txcore.ErrProfile
	}
	return fee, sats, receipts, nil
}

func (p *PlanM) checkFullAsset(v txcore.View, tx *wire.MsgTx, raw []byte, prev map[wire.OutPoint]NativeXAPPrevout) (*big.Int, []txcore.DevVerifiedNativeFOutput, error) {
	id := tx.TxIn[0].PreviousOutPoint
	x := prev[id]
	if x.Output == nil || x.Output.Value != 0 || id.Hash == tx.TxHash() {
		return nil, nil, txcore.ErrProfile
	}
	fromF := x.Output.SAssets != nil && x.Output.SAssets.Mode == wire.PrivacyModeFull
	signedChange := len(tx.TxIn) == 1 && tx.IsNativeXAPFullMove() && xwire.HasFChange(tx.TxOut)
	if signedChange && (fromF || (x.Output.SAssets != nil) != xwire.HasFSChange(tx.TxOut)) {
		return nil, nil, txcore.ErrProfile
	}
	create := nativeFundedCreate(tx)
	if x.Output.SAssets.IsNativeC() && !create && !signedChange && (len(tx.TxIn) != 1 || len(tx.TxOut) != 1) {
		return nil, nil, txcore.ErrProfile
	}
	if len(tx.TxIn) == 2 && (tx.IsNativeXAPFConversion() != fromF) || len(tx.TxIn) == 1 && !fromF && len(tx.TxOut) != 1 && !signedChange {
		return nil, nil, txcore.ErrProfile
	}
	ctx := wire.NativeXAPContext{Universe: p.bitcoin.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.Regtest}}
	if create && xwire.HasPaidFChange(tx.TxOut) {
		return p.checkPaidSelection(v, tx, raw, prev, ctx)
	}
	if nativePrivateExit(tx) {
		if !fromF || !tx.IsNativeXAPFConversion() {
			return nil, nil, txcore.ErrProfile
		}
		if _, e := p.ExitChain(tx); e != nil {
			return nil, nil, e
		}
		b := p.verifier.Budget()
		signed, e := wire.ParseNativeXAPSemiSpendFull(raw, ctx, wire.TxVersion, b.Bytes)
		if e != nil || signed.TxID() != tx.TxHash() || signed.WitnessID() != tx.WitnessHash() || !bytes.Equal(signed.FullBytes(), raw) {
			return nil, nil, txcore.ErrProfile
		}
		sources := make([]txcore.NativeFSource, len(tx.TxIn))
		for i, in := range tx.TxIn {
			op := in.PreviousOutPoint
			row := prev[op]
			if op.Hash == tx.TxHash() || row.Full == nil || p.checkFParent(op, row) != nil {
				return nil, nil, txcore.ErrProfile
			}
			sources[i] = *row.Full
		}
		w := signed.InputWitnesses()
		if len(w) != len(sources) || len(w) == 0 || len(w[0]) != 1 {
			return nil, nil, txcore.ErrProfile
		}
		rows, e := p.full.Baskets.VerifyNativeFExit(v, sources, signed.BaseBytes(), p.slots, b, w[0][0], signed.ProofBytes())
		if e != nil {
			return nil, nil, e
		}
		return new(big.Int), rows, nil
	}
	if x.Output.IsFAnchor() {
		if !p.UsesBaskets() {
			return nil, nil, txcore.ErrProfile
		}
		expanded, e := x.ProofF()
		if e != nil {
			return nil, nil, e
		}
		x.Output = expanded
		prev = maps.Clone(prev)
		prev[id] = x
	}
	physical := []*wire.TxOut{x.Output}
	funded := len(tx.TxIn) == 2
	kind := nativeFSpendKind(tx, prev)
	exact := funded && (len(tx.TxOut) == 1 || fromF && len(tx.TxOut) == 2 && kind.IsFPayment())
	last := tx.TxOut[len(tx.TxOut)-1]
	if funded {
		second := prev[tx.TxIn[1].PreviousOutPoint].Output
		if second == nil || second.SAssets != nil || second.Value != 0 || len(second.Assets) != 1 || second.Assets[0].Name.Ticker != "gas" || prev[tx.TxIn[1].PreviousOutPoint].Assets[second.Assets[0].Name] != p.gas || !exact && (len(last.Assets) != 1 || last.Assets[0].Name != second.Assets[0].Name) {
			return nil, nil, txcore.ErrProfile
		}
		physical = append(physical, second)
	}
	exit := NativeFullD3(tx)
	fee := new(big.Int)
	var err error
	if exit {
		if !p.UsesBaskets() || fromF && x.Full == nil || !fromF && len(tx.TxOut) != 1 && !signedChange {
			return nil, nil, txcore.ErrProfile
		}
	} else {
		var sats int64
		fee, sats, err = p.LocalFee(tx, physical, v.Height)
		if err != nil || sats != 0 {
			return nil, nil, txcore.ErrProfile
		}
	}
	limit := p.verifier.Budget().Bytes
	var principalBack *wire.TxOut
	if exact {
		if before := physical[1].Assets[0].Amount.Value; before == nil || before.Cmp(fee) != 0 {
			return nil, nil, txcore.ErrProfile
		}
	} else if funded {
		before := physical[1].Assets[0].Amount.Value
		after := last.Assets[0].Amount.Value
		if before == nil || after == nil || after.Sign() <= 0 {
			return nil, nil, txcore.ErrProfile
		}
		// Both cases have F and T GAS outputs. The exact second input
		// cannot fund a refund. Its full value is the fee, so authenticate
		// this return against the first input and prove the net payment.
		if create && x.Output.SAssets == nil && before.Cmp(fee) == 0 {
			principalBack = last
		} else if !bytes.Equal(physical[1].PkScript, last.PkScript) || new(big.Int).Sub(before, after).Cmp(fee) != 0 {
			return nil, nil, txcore.ErrProfile
		}
	}
	var debit *big.Int
	var created *txcore.DevVerifiedNativeFOutput
	var result []txcore.DevVerifiedNativeFOutput
	switch {
	case create:
		if e := CheckNativeSemiSignatures(raw, ctx, wire.TxVersion, tx.TxHash(), tx.WitnessHash(), prev, limit, p.slot); e != nil {
			return nil, nil, e
		}
		in, verifier, e := p.FundedCreation(v, [2]wire.OutPoint{id, tx.TxIn[1].PreviousOutPoint}, prev, principalBack, exact)
		if e != nil {
			return nil, nil, e
		}
		frame, e := wire.ParseNativeXAPSemiSpendFull(raw, ctx, wire.TxVersion, limit)
		if e != nil {
			return nil, nil, e
		}
		debit, created, err = verifier.VerifyFundedCreation(v, in, frame.BaseBytes(), p.slots, frame.ProofBytes())
	case x.Output.SAssets == nil:
		width := len(x.Output.Assets)
		if exit || signedChange {
			width = 1
		}
		keys, e := p.full.KeysFor(width)
		if e != nil {
			return nil, nil, e
		}
		key := keys.FromT
		if exit || signedChange {
			key = keys.SelectT
		}
		debit, created, err = VerifyNativeTToF(raw, ctx, tx.TxHash(), tx.WitnessHash(), v, x, p.slots, key, limit)
	case x.Output.SAssets.Mode == wire.PrivacyModeSemi:
		prior, e := p.Previous(v, id, x)
		if e != nil {
			return nil, nil, e
		}
		keys, e := p.full.KeysFor(prior.Output.EntryCount)
		if e != nil {
			return nil, nil, e
		}
		creation := keys.FromM
		if exit || signedChange {
			if prior.Output.EntryCount > 1 && !xwire.HasFSChange(tx.TxOut) {
				return nil, nil, txcore.ErrProfile
			}
			creation = keys.SelectM
		}
		if x.Output.SAssets.IsCAnchor() {
			if !p.UsesBaskets() || prior.ProofTier() != txcore.TierAmountHidden {
				return nil, nil, txcore.ErrProfile
			}
			creation = keys.SweepCredit
			if exit || signedChange {
				creation = keys.SelectCredit
			}
		}
		debit, created, err = VerifyNativeMToF(raw, ctx, tx.TxHash(), tx.WitnessHash(), v, x, prior.Context, prior.Num, p.slots, creation, limit)
	case x.Output.SAssets.Mode == wire.PrivacyModeFull:
		src := x.Full
		lock, e := wire.ExtractNativeXAPFullLock(x.Output.PkScript)
		if e != nil || src == nil || src.Commitment != lock || src.Entries < 1 || src.ID.Hash != envelope.TxID(id.Hash) || src.ID.Index != id.Index || x.Output.SAssets.SpendChain != uint32(p.slot) {
			return nil, nil, txcore.ErrProfile
		}
		if tx.IsNativeXAPFConversion() {
			keys, e := p.full.KeysFor(src.Entries)
			if e != nil {
				return nil, nil, e
			}
			k := keys.ToT
			switch kind {
			case txcore.LocalFundedF1, txcore.LocalFundedF2:
				k = keys.Funded
			case txcore.NativeFSplit:
				pay, back, _ := fundedSplitWidths(tx)
				k = keys.Split(pay, back)
			case txcore.NativeFPayT, txcore.NativeFPayM, txcore.NativeFPayC:
				pay, back, _ := fundedSplitWidths(tx)
				if exact {
					k = keys.ExactPayment(kind, pay, back)
				} else {
					k = keys.Payment(kind, pay, back, funded)
				}
			case txcore.SatoshiNetLocalFToM:
				k = keys.ToM
			case txcore.SatoshiNetLocalFTToMT:
				k = keys.FundedM
				if exact {
					k = keys.ExactM
				}
			case txcore.NativeFToC:
				k = keys.SweepC
				if exact {
					k = keys.ExactC
				} else if funded {
					k = keys.ToC
				}
			case txcore.SatoshiNetLocalFToT:
				if exact {
					k = keys.ExactT
				} else if funded {
					k = keys.FundedT
				}
			}
			debit, result, err = checkFConversion(raw, tx, ctx, prev, src.Rho, src.Entries, p.slots, v, k)
		} else {
			decoded, frame, e := wire.ParseNativeXAPSpendFull(raw, ctx, wire.TxVersion, limit)
			if e != nil || frame.TxID() != tx.TxHash() || frame.WitnessID() != tx.WitnessHash() || !bytes.Equal(raw, frame.FullBytes()) || !p.LocalF(decoded) {
				return nil, nil, txcore.ErrProfile
			}
			stack := decoded.TxIn[0].Witness
			if len(stack) != 2 || len(stack[0]) != 32 || len(stack[1]) != 128 {
				return nil, nil, txcore.ErrProfile
			}
			digest, e := CalcDevNativeXAPFullMoveSignatureHash(frame.BaseBytes(), ctx, id, p.slot, x.Output, 0, SigHashDefault, limit)
			if e != nil || len(digest) != 32 {
				return nil, nil, txcore.ErrProfile
			}
			outs, e := txcore.NativeFOutputs(v.Context, p.slots, decoded.TxOut)
			if e != nil || len(outs) != len(tx.TxOut) {
				return nil, nil, txcore.ErrProfile
			}
			var width [2]int
			for i, out := range outs {
				if (out.SpendChain != v.Context.Chain) != (exit && i == 0) || !v.Enabled[out.SpendChain] {
					return nil, nil, txcore.ErrProfile
				}
				_, cipher, _, e := xwire.UnpackNativeXAPFullRecovery(out.Recovery, limit)
				if e != nil {
					return nil, nil, e
				}
				var ok bool
				width[i], ok = xwire.NativeXAPFRecoveryEntries(len(cipher))
				if !ok {
					return nil, nil, txcore.ErrProfile
				}
			}
			_, data, _ := decoded.NativeXAPFields()
			if exit && width[0] != 1 {
				return nil, nil, txcore.ErrProfile
			}
			key := p.full.MoveKey(src.Entries, width[0], width[1], exit)
			if key == nil {
				return nil, nil, txcore.ErrProfile
			}
			debit, result, err = key.VerifyResolvedMove(v.Context, v.Height, src.ID, lock, src.Rho, txcore.NativeDeployment{HostChain: p.bitcoin.Chain, HostTxID: p.gas.Deployment.HostTxID}, p.gas.Precision, outs, data, [32]byte(digest), txcore.DevNativeFToFWitness{AuthTag: [32]byte(stack[0]), Proof: [128]byte(stack[1])})
		}
	default:
		return nil, nil, txcore.ErrProfile
	}
	if err != nil {
		return nil, nil, err
	}
	if created != nil {
		result = []txcore.DevVerifiedNativeFOutput{*created}
	}
	expected := 0
	if tx.IsNativeXAPSemiSpend() && tx.TxOut[0].SAssets != nil && tx.TxOut[0].SAssets.Mode == wire.PrivacyModeFull {
		for _, out := range tx.TxOut {
			if out.SAssets != nil && out.SAssets.Mode == wire.PrivacyModeFull {
				expected++
			}
		}
	} else if signedChange {
		expected = 1
	} else if tx.IsNativeXAPFullMove() {
		expected = len(tx.TxOut)
	}
	if debit == nil || debit.Cmp(fee) != 0 || len(result) != expected {
		return nil, nil, txcore.ErrProfile
	}
	return debit, result, nil
}

func (p *PlanM) checkJointExit(v txcore.View, tx *wire.MsgTx, raw []byte, prev map[wire.OutPoint]NativeXAPPrevout, frame *wire.NativeXAPSemiSpendFull, inputs []txcore.SemiPrevious) (*txcore.NativeCSource, []txcore.DevVerifiedNativeFOutput, error) {
	if p.full == nil || !p.UsesBaskets() || len(inputs) < 2 || len(inputs) != len(prev) || frame.TxID() != tx.TxHash() || frame.WitnessID() != tx.WitnessHash() || !bytes.Equal(frame.FullBytes(), raw) {
		return nil, nil, txcore.ErrProfile
	}
	ctx, _, _ := tx.NativeXAPFields()
	if ctx.Universe != v.Context.Universe || ctx.ExecChain != [2]byte{envelope.SatoshiNet, envelope.Regtest} {
		return nil, nil, txcore.ErrProfile
	}
	b := p.verifier.Budget()
	var tag []byte
	if inputs[0].Full != nil {
		vin, ok := tx.NativeXAPFTagVin()
		if !ok || vin != 0 {
			return nil, nil, txcore.ErrProfile
		}
		tag = tx.TxIn[0].Witness[0]
		for _, in := range tx.TxIn[1:] {
			if len(in.Witness) != 0 {
				return nil, nil, txcore.ErrProfile
			}
		}
	} else if e := CheckNativeSemiSignatures(raw, ctx, wire.TxVersion, frame.TxID(), frame.WitnessID(), prev, b.Bytes, p.slot); e != nil {
		return nil, nil, e
	}
	return p.full.Baskets.VerifyJointExit(v, inputs, frame.BaseBytes(), p.slots, b, tag, frame.ProofBytes())
}
