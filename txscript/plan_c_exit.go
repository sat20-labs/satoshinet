//go:build xap_plan_chain

package txscript

import (
	"bytes"

	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// The same D3 grammar is used for local T/C/M/F sources and compact
// registrations. No name or opening can be supplied by a parent query
// in place of the output on the signed transaction.
func NativeCD3(tx *wire.MsgTx) bool {
	return NativeSemiD3(tx) && (tx.IsJointCExit() || len(tx.TxOut) == 1 || NativeTPrivateChange(tx) || NativeCChange(tx)) && tx.TxOut[0].SAssets.NativeTicker() != ""
}

func (p *PlanM) CDestination(tx *wire.MsgTx) (uint32, string, error) {
	if !p.UsesBaskets() || !NativeCD3(tx) || len(tx.TxIn) == 0 || tx.LockTime != 0 {
		return 0, "", txcore.ErrProfile
	}
	for _, in := range tx.TxIn {
		if in == nil || in.Sequence != wire.MaxTxInSequenceNum {
			return 0, "", txcore.ErrProfile
		}
	}
	ctx, data, ok := tx.NativeXAPFields()
	s := tx.TxOut[0].SAssets
	if !ok || ctx.Universe != p.bitcoin.Universe || ctx.ExecChain != [2]byte{envelope.SatoshiNet, envelope.PlanNetwork} ||
		len(data) <= 3 || !bytes.Equal(data[:3], []byte{0, 0, 0}) || len(s.Recovery) != 64 || len(s.Disclosure) < 33 {
		return 0, "", txcore.ErrProfile
	}
	birth := envelope.Context{Chain: planNativeChain, Universe: ctx.Universe}
	dest, owner, err := txcore.CExitTarget(birth, p.remote, tx.TxOut[0].PkScript, [32]byte(s.Disclosure[1:33]), data[3:])
	if err != nil {
		return 0, "", err
	}
	slot, err := xwire.ResolveChainSlot(p.slots, dest)
	if err != nil || s.SpendChain != uint32(slot) {
		return 0, "", txcore.ErrProfile
	}
	return dest, owner, nil
}

// CExitPrior projects an ordered local or D3 input, including the F
// lock reconstructed from a compact registration.
func (p *PlanM) CExitPrior(v txcore.View, op wire.OutPoint, row NativeXAPPrevout) (txcore.SemiPrevious, error) {
	if row.Full == nil {
		return p.Previous(v, op, row)
	}
	src := row.Full
	if p == nil || p.full == nil || src.Entries < 1 || p.checkFParent(op, row) != nil {
		return txcore.SemiPrevious{}, txcore.ErrProfile
	}
	return txcore.SemiPrevious{ID: src.ID, Context: v.Context, Num: op.Index,
		Output: txcore.TieredTransferOutput{Tier: txcore.TierFullyHidden, SpendChain: planNativeChain, Commitment: src.Commitment},
		Full:   &txcore.AccountFOrigin{Rho: src.Rho, Entries: src.Entries}}, nil
}

// Reuse the native F conversion digest. No input key-path signature or
// public sender is added to an F spend.
func (p *PlanM) CExitDigest(base []byte, row NativeXAPPrevout) ([32]byte, error) {
	var z [32]byte
	if p.Full() == nil || row.Full == nil || row.Full.Entries < 1 {
		return z, txcore.ErrProfile
	}
	ctx := wire.NativeXAPContext{Universe: p.bitcoin.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.PlanNetwork}}
	limit := p.verifier.Budget().Bytes
	tx, _, err := wire.ParseNativeXAPSpendBase(base, ctx, wire.TxVersion, limit)
	if err != nil || len(tx.TxIn) != 1 || (len(tx.TxOut) != 1 && !(len(tx.TxOut) == 2 && tx.TxOut[1].IsFCExitReturn())) || tx.TxOut[0].SAssets.NativeTicker() == "" {
		return z, txcore.ErrProfile
	}
	if len(tx.TxOut) == 2 {
		// A valid F return must also be spendable under this instance's
		// pinned layouts. Both the prover and the node derive this width.
		width := len(tx.TxOut[1].SAssets.Recovery) / xwire.NativeXAPFWordBytes
		if !p.full.Baskets.CanSweep(width) {
			return z, txcore.ErrProfile
		}
	}
	row.Output, err = row.ProofF()
	if err != nil {
		return z, err
	}
	prev := map[wire.OutPoint]NativeXAPPrevout{tx.TxIn[0].PreviousOutPoint: row}
	parts, err := prepareNativeTaproot(tx, wire.TxVersion, ctx, prev, limit, &p.slot, len(tx.TxOut) == 2, true)
	if err != nil {
		return z, err
	}
	in, err := nativeFConvertInputs(tx, ctx, prev, parts, 0, *row.Full)
	return in.Digest, err
}

// The existing public C relation handles a single public lock and one
// optional T refund. Any other input set uses the whole basket relation.
func JointCredit(tx *wire.MsgTx, prev map[wire.OutPoint]NativeXAPPrevout) bool {
	if !tx.IsJointCExit() {
		return false
	}
	if len(tx.TxOut) > 2 || len(tx.TxOut) == 2 && tx.TxOut[1].SAssets != nil {
		return true
	}
	var lock []byte
	for _, in := range tx.TxIn {
		o := prev[in.PreviousOutPoint].Output
		if o == nil || o.SAssets != nil || lock != nil && !bytes.Equal(lock, o.PkScript) {
			return true
		}
		lock = o.PkScript
	}
	return false
}

// CheckCExit is shared by the node, replay and wallet. The authenticated
// UTXO provides its real lock, commitment and original birth coordinates.
func (p *PlanM) CheckCExit(v txcore.View, tx *wire.MsgTx, raw []byte, prev map[wire.OutPoint]NativeXAPPrevout) (*txcore.NativeCSource, *account.CEffect, error) {
	dest, owner, err := p.CDestination(tx)
	if err != nil || len(prev) != len(tx.TxIn) || v.Context.Universe != p.bitcoin.Universe || v.Context.Chain != planNativeChain {
		return nil, nil, txcore.ErrProfile
	}
	ctx, _, _ := tx.NativeXAPFields()
	limit := p.verifier.Budget().Bytes
	frame, err := wire.ParseNativeXAPSemiSpendFull(raw, ctx, wire.TxVersion, limit)
	if err != nil || frame.TxID() != tx.TxHash() || frame.WitnessID() != tx.WitnessHash() || !bytes.Equal(raw, frame.FullBytes()) {
		return nil, nil, wire.ErrInvalidNativeXAPFrame
	}
	op := tx.TxIn[0].PreviousOutPoint
	inputs := make([]txcore.SemiPrevious, len(tx.TxIn))
	for i, in := range tx.TxIn {
		id := in.PreviousOutPoint
		inputs[i], err = p.CExitPrior(v, id, prev[id])
		if err != nil || id.Hash == tx.TxHash() {
			return nil, nil, txcore.ErrProfile
		}
	}
	prior := inputs[0]
	if len(inputs) == 1 && (prior.Full != nil) != tx.IsNativeXAPFConversion() {
		return nil, nil, txcore.ErrProfile
	}
	out := tx.TxOut[0]
	s := out.SAssets
	name := s.NativeTicker()
	var back *wire.TxOut
	if len(tx.TxOut) == 2 {
		back = tx.TxOut[1]
	}
	if JointCredit(tx, prev) {
		src, _, e := p.checkJointExit(v, tx, raw, prev, frame, inputs)
		if e != nil || src == nil || src.Ticker != name {
			return nil, nil, txcore.ErrProfile
		}
		c := account.CTransfer{ToC: true, To: owner, Destination: dest, Recipient: src.Statement.Recipient, Receipt: src.Receipt}
		c.Public = src.PublicDebit
		return src, &account.CEffect{Transfer: c, DeployID: v.NativeDeployments[name].HostTxID, Credit: src.Receipt.Delta}, nil
	}
	st, err := txcore.CExitInputs(v, inputs, p.remote, out.PkScript, [32]byte(s.Disclosure[1:33]), name, back)
	if err != nil {
		return nil, nil, err
	}
	if prior.Full != nil {
		digest, err := p.CExitDigest(frame.BaseBytes(), prev[op])
		if err != nil {
			return nil, nil, err
		}
		tag := [32]byte(tx.TxIn[0].Witness[0])
		st, err = st.WithFExitAuth(digest, tag)
		if err != nil {
			return nil, nil, err
		}
	} else if err := CheckNativeSemiSignatures(raw, ctx, wire.TxVersion, frame.TxID(), frame.WitnessID(), prev, limit, p.slot); err != nil {
		return nil, nil, err
	}
	r := txcore.CReceipt{Delta: s.Commitment, Ephemeral: [32]byte(s.Recovery[:32]),
		Cipher: [32]byte(s.Recovery[32:]), Proof: frame.ProofBytes()}
	if st.Semi != nil && prior.Full != nil {
		if !NativeCChange(tx) || !back.IsFCExitReturn() || back.SAssets.SpendChain != uint32(p.slot) {
			return nil, nil, txcore.ErrProfile
		}
		lock, err := wire.ExtractNativeXAPFullLock(back.PkScript)
		if err != nil {
			return nil, nil, err
		}
		r.Semi, err = txcore.ReadCMReturn(lock, back.SAssets.Recovery)
	} else if st.Semi != nil {
		original := prev[op].Output
		if !NativeCChange(tx) || original == nil || original.SAssets == nil || !bytes.Equal(back.PkScript, original.PkScript) ||
			back.SAssets.SpendChain != uint32(p.slot) || back.SAssets.NativeTicker() != prior.Output.NativeTicker ||
			[32]byte(back.SAssets.Disclosure[1:33]) != st.Semi.View {
			return nil, nil, txcore.ErrProfile
		}
		r.Semi, err = txcore.ReadCMReturn(back.SAssets.Commitment, back.SAssets.Recovery)
	}
	if err != nil {
		return nil, nil, err
	}
	source, err := p.credit.VerifyCExit(v, name, st, r)
	if err != nil {
		return nil, nil, err
	}
	// The target needs only the checked increment. The source remains
	// a native spend, never an external C account debit.
	c := account.CTransfer{ToC: true, To: owner, Destination: dest, Recipient: st.Recipient, Public: st.Public, Receipt: r}
	c.Receipt.Semi = nil // local change is not a second foreign credit
	e := &account.CEffect{Transfer: c, DeployID: v.NativeDeployments[name].HostTxID, Credit: r.Delta}
	return source, e, nil
}
