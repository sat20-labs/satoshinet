package blockchain

import (
	"bytes"
	"fmt"
	"github.com/sat20-labs/xaplib/envelope"
	xwire "github.com/sat20-labs/xaplib/wire"
	"slices"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/wire"
)

// nativeXAPParentSnapshot owns only already authenticated asset facts at a
// single immutable chain parent. It is a local reader for validation, not an
// RPC assertion, cache of proof verdicts, reservation or admission token.
// The acquiring caller must first authenticate source maturity, registry
// membership and original output bytes, then re-pin the parent before commit.
type nativeXAPParentSnapshot struct {
	height      int32
	hash        chainhash.Hash
	context     wire.NativeXAPContext
	previous    map[wire.OutPoint]nativeXAPAcceptedPrevious
	deployments map[wire.AssetName]nativeXAPDeploymentRef
}

func newNativeXAPParentSnapshot(parent *blockNode, context wire.NativeXAPContext,
	records []nativeXAPAcceptedPrevious, deployments []nativeXAPDeploymentRef) (*nativeXAPParentSnapshot, error) {
	return newNativeXAPParentSnapshotWithSlots(parent, context, records, deployments, nil)
}

func newNativeXAPParentSnapshotWithSlots(parent *blockNode, context wire.NativeXAPContext,
	records []nativeXAPAcceptedPrevious, deployments []nativeXAPDeploymentRef,
	slots map[byte]uint32) (*nativeXAPParentSnapshot, error) {

	fail := func(msg string) (*nativeXAPParentSnapshot, error) {
		return nil, nativeXAPParentNotReady(parent, fmt.Errorf("%s", msg))
	}
	if parent == nil || parent.height < 0 || parent.hash == (chainhash.Hash{}) ||
		context.Universe == ([32]byte{}) || context.ExecChain != ([2]byte{envelope.SatoshiNet, envelope.PlanNetwork}) {
		return fail("invalid native XAP snapshot context")
	}
	s := &nativeXAPParentSnapshot{height: parent.height, hash: parent.hash, context: context,
		previous:    make(map[wire.OutPoint]nativeXAPAcceptedPrevious, len(records)),
		deployments: make(map[wire.AssetName]nativeXAPDeploymentRef, len(deployments))}
	byID := make(map[nativeXAPDeploymentID]wire.AssetName, len(deployments))
	for _, d := range deployments {
		if d.hostTxID == (chainhash.Hash{}) || d.precision > 38 ||
			!validNativeXAPDeploymentChain(d.hostChain, context.ExecChain[1]) {
			return fail("invalid native XAP snapshot deployment")
		}
		if _, duplicate := s.deployments[d.name]; duplicate {
			return fail("duplicate asset name in native XAP snapshot")
		}
		if _, duplicate := byID[d.id()]; duplicate {
			return fail("duplicate deployment identity in native XAP snapshot")
		}
		byID[d.id()], s.deployments[d.name] = d.name, d
	}
	for _, r := range records {
		o := r.original
		if !validNativeOutputKey(o.outpoint) || o.birth != context ||
			o.spendChain != context.ExecChain || o.hostTxID != o.outpoint.Hash ||
			o.height == 0 || o.height > uint32(parent.height) ||
			!nativeXAPParentContains(parent, int32(o.height), o.blockHash) ||
			!validNativeSpendLocalOutput(context, slots, o.outpoint, &r.output, r.output.SAssets == nil, false) {
			return fail("invalid native XAP snapshot output birth")
		}
		if _, duplicate := s.previous[o.outpoint]; duplicate {
			return fail("duplicate native XAP snapshot predecessor")
		}
		if r.output.SAssets == nil {
			if err := checkNativeXAPParentDeployments(context.Universe, &r, s); err != nil {
				return nil, nativeXAPParentNotReady(parent, err)
			}
		} else if len(r.deployments) != 0 {
			return fail("private predecessor must not carry a claimed public basket")
		}
		r.output = *cloneNativeXAPPrevious(&r.output)
		r.deployments = slices.Clone(r.deployments)
		s.previous[o.outpoint] = r
	}
	return s, nil
}

// nativeXAPParentSnapshotFromView derives the physical birth of each native
// predecessor from the actual parent branch, not from the spending transaction
// or a caller's proposed birth coordinates. Registry entries and registration
// evidence must have been authenticated independently before this call.
// A committed native local output needs no second foreign registration;
// an Anchor still requires the exact authenticated registration record.
// The caller holds chainLock and owns the parent UTXO view.
func (b *BlockChain) nativeXAPParentSnapshotFromView(dbTx database.Tx, parent *blockNode,
	context wire.NativeXAPContext, view *UtxoViewpoint, inputs []*wire.TxIn,
	registrations []nativeXAPAcceptedPrevious, deployments []nativeXAPDeploymentRef,
	slots map[byte]uint32) (*nativeXAPParentSnapshot, error) {

	fail := func(msg string) (*nativeXAPParentSnapshot, error) {
		return nil, nativeXAPParentNotReady(parent, fmt.Errorf("%s", msg))
	}
	if b == nil || dbTx == nil || parent == nil || view == nil ||
		*view.BestHash() != parent.hash || len(inputs) == 0 {
		return fail("invalid native XAP archived parent view")
	}
	registry := make(map[wire.AssetName]nativeXAPDeploymentRef, len(deployments))
	for _, d := range deployments {
		if _, duplicate := registry[d.name]; duplicate {
			return fail("duplicate authenticated deployment")
		}
		registry[d.name] = d
	}
	arrivals := make(map[wire.OutPoint]nativeXAPAcceptedPrevious, len(registrations))
	for _, r := range registrations {
		if _, duplicate := arrivals[r.original.outpoint]; duplicate {
			return fail("duplicate authenticated registration")
		}
		arrivals[r.original.outpoint] = r
	}
	seen := make(map[wire.OutPoint]struct{}, len(inputs))
	records := make([]nativeXAPAcceptedPrevious, 0, len(inputs))
	// Reuse decoded blocks within this one preparation. Nothing is retained
	// across candidate parents, and this is not a new persistent index.
	blocks := make(map[chainhash.Hash]*btcutil.Block)
	receiptPlans := make(map[chainhash.Hash]*devXAPCombinedBlock)
	for _, in := range inputs {
		if in == nil {
			return fail("nil native XAP predecessor")
		}
		id := in.PreviousOutPoint
		if _, duplicate := seen[id]; duplicate {
			return fail("duplicate native XAP predecessor")
		}
		seen[id] = struct{}{}
		entry := view.LookupEntry(id)
		if entry == nil || entry.IsSpent() || entry.BlockHeight() <= 0 || entry.BlockHeight() > parent.height {
			return fail("native XAP predecessor missing from parent UTXOs")
		}
		if !entry.IsNativeXAPTransparent() && entry.SAssets() == nil {
			if len(entry.TxAssets()) != 0 && !xwire.OriginalOutput(nativeSpendEntryOutput(entry)) {
				return fail("native XAP predecessor lacks native asset custody")
			}
			continue // ordinary local sats; the input verifier checks its lock and maturity
		}
		owner := parent.Ancestor(entry.BlockHeight())
		if owner == nil || owner.parent == nil {
			return fail("native XAP predecessor birth is not on the parent branch")
		}
		// Both local births and inbound registrations must be part of a
		// validated ancestor. The registration receipt proves the source
		// binding, not the validity of its SatoshiNet containing block.
		status := b.index.NodeStatus(owner)
		if !status.KnownValid() || status.KnownInvalid() {
			return fail("native XAP predecessor birth has not been validated")
		}
		block := blocks[owner.hash]
		if block == nil {
			var err error
			block, err = dbFetchOwnedDevBTCNativeMBlock(dbTx, &owner.hash)
			if err != nil {
				return nil, nativeXAPParentNotReady(parent, err)
			}
			if block == nil || *block.Hash() != owner.hash || block.MsgBlock().Header.PrevBlock != owner.parent.hash {
				return fail("native XAP predecessor archive differs from its ancestor")
			}
			block.SetHeight(owner.height)
			if len(block.Transactions()) == 0 ||
				CalcMerkleRoot(block.Transactions(), false) != block.MsgBlock().Header.MerkleRoot {
				return fail("native XAP predecessor archive has a mismatched transaction root")
			}
			if !b.chainParams.POSV2Active(owner.height) {
				return fail("native XAP predecessor predates the supported consensus")
			}
			if err := ValidatePOSWitnessCommitment(block, false); err != nil {
				return nil, nativeXAPParentNotReady(parent, err)
			}
			blocks[owner.hash] = block
		}
		var birth *btcutil.Tx
		for _, tx := range block.Transactions() {
			if *tx.Hash() != id.Hash {
				continue
			}
			if birth != nil {
				return fail("duplicate native XAP birth transaction in archive")
			}
			birth = tx
		}
		if birth == nil || birth.MsgTx() == nil || uint64(id.Index) >= uint64(len(birth.MsgTx().TxOut)) ||
			IsCoinBase(birth) || entry.IsCoinBase() {
			return fail("native XAP predecessor is not an archived non-coinbase output")
		}
		msg := birth.MsgTx()
		ctx, _, native := msg.NativeXAPFields()
		out := msg.TxOut[id.Index]
		market := !native && b.plan.marketBirth(msg, id, entry, context)
		if market {
			ctx, native, out = context, true, nativeSpendEntryOutput(entry)
		}
		if !native || ctx != context || !equalNativeSpendOutput(out, nativeSpendEntryOutput(entry)) {
			return fail("native XAP predecessor differs from its exact archived output")
		}
		record := nativeXAPAcceptedPrevious{
			original: nativeXAPOriginal{outpoint: id, birth: ctx, spendChain: ctx.ExecChain,
				hostTxID: id.Hash, height: uint32(owner.height), blockHash: owner.hash},
			output: *cloneNativeXAPPrevious(out),
		}
		for _, a := range out.Assets {
			d, ok := registry[a.Name]
			if !ok {
				return fail("native XAP predecessor deployment is not authenticated")
			}
			record.deployments = append(record.deployments, d)
		}
		arrival, registered := arrivals[id]
		if IsAnchorTx(msg) {
			if !registered || owner.height >= parent.height || msg.HasWitness() ||
				arrival.spent || arrival.original != record.original ||
				!equalNativeSpendOutput(&arrival.output, out) ||
				!slices.Equal(arrival.deployments, record.deployments) {
				return fail("native XAP Anchor predecessor lacks matching mature source evidence")
			}
			// Plan A records the individual virtual outpoint. The actual
			// R:0, script and canonical birth above must match that owner.
			if b.plan.supportsItem(msg) {
				if arrival.planKey == "" || id.Index != 0 {
					return fail("native T registration lacks a source outpoint")
				}
				info, err := dbFetchAnchorTxInfo(dbTx, arrival.planKey)
				if err != nil {
					return nil, err
				}
				if info == nil || info.AnchorTxid != id.Hash.String() || !bytes.Equal(info.WitnessScript, msg.TxIn[0].SignatureScript) {
					return fail("native T registration differs from its source owner")
				}
				delete(arrivals, id)
				records = append(records, record)
				continue
			}
			// The supplied mature source record is not a substitute for the
			// node's own committed registration and bonded-input ownership.
			plan, found := receiptPlans[owner.hash]
			if !found {
				var err error
				plan, err = b.dbCommittedDevBTCNativeM(dbTx, owner, block, false)
				if err != nil {
					return nil, nativeXAPParentNotReady(parent, err)
				}
				receiptPlans[owner.hash] = plan
			}
			op, err := nativeXAPRegistrationFromPlan(parent, owner, plan, id)
			if err != nil {
				return nil, nativeXAPParentNotReady(parent, err)
			}
			if !equalNativeSpendOutput(op.outputs[id.Index], out) {
				return fail("native XAP Anchor differs from its committed registration")
			}
			delete(arrivals, id)
		} else {
			if registered {
				return fail("native XAP local predecessor cannot use an Anchor receipt")
			}
			if out.SAssets != nil && out.SAssets.Mode == wire.PrivacyModeFull {
				record.fullBirth = msg
			}
			if market {
				records = append(records, record)
				continue
			}
			shape, err := checkNativeSpendShape(birth, slots)
			if err != nil || !shape.local[id.Index] {
				return fail("native XAP predecessor is not a spendable local birth")
			}
		}
		records = append(records, record)
	}
	if len(arrivals) != 0 {
		return fail("authenticated registration is not consumed by this transaction")
	}
	return newNativeXAPParentSnapshotWithSlots(parent, context, records, deployments, slots)
}

func (s *nativeXAPParentSnapshot) GetInternalTip() (int, chainhash.Hash, bool) {
	if s == nil {
		return -1, chainhash.Hash{}, false
	}
	return int(s.height), s.hash, true
}

func (s *nativeXAPParentSnapshot) lookupNativeXAPPrevious(universe [32]byte, id wire.OutPoint) (*nativeXAPAcceptedPrevious, error) {
	if s == nil || universe != s.context.Universe {
		return nil, fmt.Errorf("native XAP snapshot universe mismatch")
	}
	r, ok := s.previous[id]
	if !ok {
		return nil, fmt.Errorf("native XAP snapshot predecessor unavailable")
	}
	r.output = *cloneNativeXAPPrevious(&r.output)
	r.deployments = slices.Clone(r.deployments)
	return &r, nil
}

func (s *nativeXAPParentSnapshot) lookupNativeXAPDeployment(universe [32]byte, name wire.AssetName) (nativeXAPDeploymentRef, error) {
	if s == nil || universe != s.context.Universe {
		return nativeXAPDeploymentRef{}, fmt.Errorf("native XAP snapshot universe mismatch")
	}
	d, ok := s.deployments[name]
	if !ok {
		return nativeXAPDeploymentRef{}, fmt.Errorf("native XAP snapshot deployment unavailable")
	}
	return d, nil
}

var _ nativeXAPParentReader = (*nativeXAPParentSnapshot)(nil)
