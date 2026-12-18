package blockchain

import (
	"bytes"
	"context"
	"fmt"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"slices"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// prepareIndexedNativeTransparentSpend obtains deployment and foreign origin
// facts from the configured effective indexer, then rebinds them to the
// node's own exact parent UTXOs and verifies the actual transaction locally.
// No source I/O is performed with the chain or database lock held.
func (b *BlockChain) prepareIndexedNativeTransparentSpend(work context.Context, tx *btcutil.Tx,
	parentHash chainhash.Hash, parentHeight int32, client *indexapi.Client, expected *indexapi.View) (*nativeXAPCheckedSpend, error) {
	if work == nil || client == nil || tx == nil || tx.MsgTx() == nil || parentHeight < 0 || parentHeight == 1<<31-1 {
		return nil, errDevBTCNativeMUnavailable
	}
	msg := tx.MsgTx()
	conversion := msg.IsNativeXAPFConversion()
	convertKind := txscript.NativeFConversionKind(msg)
	fundedF := conversion && (convertKind == txcore.LocalFundedF1 || convertKind == txcore.LocalFundedF2)
	semi := msg.IsNativeXAPSemiSpend() && !conversion
	fullMove := msg.IsNativeXAPFullMove()
	nativeCtx, data, native := msg.NativeXAPFields()
	if !native || IsAnchorTx(msg) || nativeCtx.ExecChain != ([2]byte{1, 2}) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	withdrawal, withdrawErr := xwire.ParseWithdraw(data)
	withdraw := withdrawErr == nil
	if withdraw && (semi || fullMove || conversion || byte(withdrawal.Chain) != nativeCtx.ExecChain[1]) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	// Private output classification requires the authenticated instance slots.
	// Only check pointer/vector structure before loading the parent.
	if len(msg.TxIn) == 0 || len(msg.TxOut) == 0 {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	for _, in := range msg.TxIn {
		if in == nil {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
	}
	for _, out := range msg.TxOut {
		if out == nil {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
	}
	var full bytes.Buffer
	if err := msg.Serialize(&full); err != nil {
		return nil, err
	}
	// Copy only actual parent facts while locked. The archive is used to
	// distinguish local births from registrations, not a wallet declaration.
	names := make(map[wire.AssetName]struct{})
	arrivals := make(map[wire.OutPoint]devBTCNativeMReceipt)
	localBirths := make(map[chainhash.Hash]*blockNode)
	var opening nativeFullOpening
	var conversionSource wire.OutPoint
	var creation *txcore.FullNativeCreationProof
	var best *BestState
	var storage *devBTCNativeMContext
	var parent *blockNode
	err := func() error {
		b.chainLock.RLock()
		defer b.chainLock.RUnlock()
		var err error
		parent, err = b.nativeXAPLiveParentLocked(parentHeight, parentHash)
		if err != nil {
			return err
		}
		best, storage = b.BestSnapshot(), b.devBTCNativeM
		if storage == nil || storage.target != nativeCtx || !b.chainParams.POSV2Active(parentHeight+1) || !storage.indexedNativeSpendEnabled() || (semi && storage.semiVerifiers == nil) || (fullMove && storage.fullMoveVerifier == nil) {
			return errDevBTCNativeMUnavailable
		}
		return b.db.View(func(dbTx database.Tx) error {
			if err := checkNativeXAPDurableParent(dbTx, parent); err != nil {
				return err
			}
			reader, err := b.nativeXAPParentUTXOs(dbTx, storage)
			if err != nil {
				return err
			}
			view := NewUtxoViewpoint()
			view.SetBestHash(&parentHash)
			if _, err := reader.loadInputs(view, msg, parentHeight+1); err != nil {
				return err
			}
			if err := reader.checkOutputs(tx); err != nil {
				return err
			}
			blocks := make(map[chainhash.Hash]*btcutil.Block)
			for _, in := range msg.TxIn {
				id := in.PreviousOutPoint
				entry := view.LookupEntry(id)
				private := entry.SAssets()
				if fullMove {
					switch {
					case private == nil && entry.IsNativeXAPTransparent() && storage.fullCreate != nil:
						creation = storage.fullCreate
					case private != nil && private.Mode == wire.PrivacyModeSemi && storage.fullCreateM != nil:
						creation = storage.fullCreateM
					case private != nil && private.Mode == wire.PrivacyModeFull:
					default:
						return indexapi.ErrUnsupported
					}
				} else if conversion {
					switch {
					case private == nil && entry.IsNativeXAPTransparent() && len(entry.TxAssets()) != 0:
					case private != nil && private.Mode == wire.PrivacyModeFull && conversionSource == (wire.OutPoint{}):
						conversionSource = id
					default:
						return indexapi.ErrUnsupported
					}
				} else if private != nil && (!semi || private.Mode != wire.PrivacyModeSemi) {
					return indexapi.ErrUnsupported
				}
				for _, a := range entry.TxAssets() {
					names[a.Name] = struct{}{}
				}
				if !entry.IsNativeXAPTransparent() && entry.SAssets() == nil {
					continue
				}
				owner := parent.Ancestor(entry.BlockHeight())
				if owner == nil || owner.parent == nil {
					return errDevBTCNativeMUnavailable
				}
				block := blocks[owner.hash]
				if block == nil {
					block, err = dbFetchOwnedDevBTCNativeMBlock(dbTx, &owner.hash)
					if err != nil {
						return err
					}
					block.SetHeight(owner.height)
					blocks[owner.hash] = block
				}
				var birth *btcutil.Tx
				for _, candidate := range block.Transactions() {
					if *candidate.Hash() == id.Hash {
						if birth != nil {
							return wire.ErrInvalidNativeXAPFrame
						}
						birth = candidate
					}
				}
				if birth == nil || birth.MsgTx() == nil || uint64(id.Index) >= uint64(len(birth.MsgTx().TxOut)) {
					return errDevBTCNativeMUnavailable
				}
				if !IsAnchorTx(birth.MsgTx()) {
					localBirths[id.Hash] = owner
					if fullMove && creation == nil || conversion && id == conversionSource {
						prior := birth.MsgTx()
						if !equalNativeSpendOutput(prior.TxOut[id.Index], nativeSpendEntryOutput(entry)) {
							return indexapi.ErrUnsupported
						}
						out := prior.TxOut[id.Index]
						lock, e := wire.ExtractNativeXAPFullLock(out.PkScript)
						if e != nil {
							return e
						}
						if prior.IsNativeXAPFConversion() {
							if storage.fManifest == nil {
								return indexapi.ErrInstance
							}
							var base bytes.Buffer
							if err := prior.SerializeNoWitness(&base); err != nil {
								return err
							}
							ctx := envelope.Context{Universe: nativeCtx.Universe, Chain: uint32(nativeCtx.ExecChain[0])<<8 | uint32(nativeCtx.ExecChain[1])}
							rho, n, err := txcore.NativeFundedFCoords(ctx, base.Bytes(), storage.fManifest.slots, id.Index, storage.fManifest.budgetBytes)
							if err != nil {
								return err
							}
							opening = nativeFullOpening{commitment: lock, rho: rho, recovery: bytes.Clone(out.SAssets.Recovery), entries: n}
							continue
						}
						if !prior.IsNativeXAPFullMove() {
							return indexapi.ErrUnsupported
						}
						_, data, _ := prior.NativeXAPFields()
						prev := prior.TxIn[0].PreviousOutPoint
						rho, n, e := txcore.NativeFullMoveOpeningCoordinates(envelope.Context{Universe: nativeCtx.Universe, Chain: uint32(nativeCtx.ExecChain[0])<<8 | uint32(nativeCtx.ExecChain[1])}, txcore.DevNativeFToFRecoveryFields{Index: id.Index, Previous: envelope.OutPoint{Hash: envelope.TxID(prev.Hash), Index: prev.Index}, Output: txcore.DevNativeFToFOutput{Commitment: lock, Recovery: out.SAssets.Recovery}, TxData: data}, storage.fullMoveVerifier.Budget().Bytes)
						if e != nil {
							return e
						}
						opening = nativeFullOpening{commitment: lock, rho: rho, recovery: bytes.Clone(out.SAssets.Recovery), entries: n}
					}
					continue
				}
				op, _, _, err := b.dbNativeXAPRegistrationAtParent(dbTx, parent, owner.height, id)
				if err != nil {
					return err
				}
				if !equalNativeSpendOutput(op.outputs[id.Index], nativeSpendEntryOutput(entry)) {
					return errDevBTCNativeMUnavailable
				}
				arrivals[id] = op.receipt
			}
			for _, out := range msg.TxOut {
				if out.SAssets != nil && !((fullMove || fundedF) && out.SAssets.Mode == wire.PrivacyModeFull || (semi || conversion) && out.SAssets.Mode == wire.PrivacyModeSemi) {
					return indexapi.ErrUnsupported
				}
				for _, a := range out.Assets {
					names[a.Name] = struct{}{}
				}
			}
			if conversion {
				vin, _ := msg.NativeXAPFTagVin()
				if msg.TxIn[vin].PreviousOutPoint != conversionSource {
					return wire.ErrInvalidNativeXAPFrame
				}
			}
			return nil
		})
	}()
	if err != nil {
		return nil, err
	}

	status, err := client.Status(work)
	if err != nil {
		return nil, err
	}
	snChain := uint32(nativeCtx.ExecChain[0])<<8 | uint32(nativeCtx.ExecChain[1])
	btcChain := uint32(nativeCtx.ExecChain[1])
	tip, ok := status.LiveView.Tip(snChain)
	if expected == nil || !status.LiveView.Equal(*expected) || !status.Ready || !ok || tip.Height < int64(parentHeight) ||
		tip.Height == int64(parentHeight) && tip.Hash != parentHash.String() ||
		status.Identity.Universe != indexapi.Hex(nativeCtx.Universe) || status.Identity.IssuanceChain != btcChain || status.Identity.Instance != storage.instance {
		return nil, nativeXAPParentNotReady(parent, indexapi.ErrChanged)
	}
	btcOK, snOK := false, false
	for _, h := range status.Identity.Hosts {
		if h.Chain == btcChain {
			btcOK = h.Genesis == storage.btcGenesis
		}
		if h.Chain == snChain {
			snOK = b.chainParams.GenesisHash != nil && h.Genesis == b.chainParams.GenesisHash.String()
		}
	}
	if !btcOK || !snOK {
		return nil, indexapi.ErrInstance
	}
	budget, slots, _, _, err := status.Identity.Binding()
	if err != nil {
		return nil, err
	}
	if _, err := checkNativeSpendShape(tx, slots); err != nil {
		return nil, err
	}
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &status.LiveView}
	if semi {
		if storage.semiVerifiers.Budget() != budget {
			return nil, indexapi.ErrInstance
		}
		pins := make(map[string]string, len(status.Identity.Relations))
		for _, relation := range status.Identity.Relations {
			pins[relation.Name] = relation.Fingerprint
		}
		for _, pin := range storage.semiVerifiers.Pins() {
			if pins[pin.Relation] != indexapi.Hex(pin.Fingerprint) {
				return nil, indexapi.ErrInstance
			}
		}
		names[wire.AssetName{Protocol: "xap", Type: "f", Ticker: "gas"}] = struct{}{}
	}
	if creation != nil {
		v := creation
		fp, err := v.Fingerprint()
		if err != nil || !hasNativeProofPin(status.Identity.Relations, v.Relation(), fp) {
			return nil, indexapi.ErrInstance
		}
		names[wire.AssetName{Protocol: "xap", Type: "f", Ticker: "gas"}] = struct{}{}
	} else if fullMove {
		v := storage.nativeFVerifier(msg)
		if v == nil || v.Budget() != budget {
			return nil, indexapi.ErrInstance
		}
		if !hasNativeProofPin(status.Identity.Relations, v.Relation(), v.Fingerprint()) {
			return nil, indexapi.ErrInstance
		}
		names[wire.AssetName{Protocol: "xap", Type: "f", Ticker: "gas"}] = struct{}{}
	}
	var convert *txcore.NativeFConversion
	if conversion {
		convert = storage.fullConversions[convertKind]
		if convert == nil || convert.Budget() != budget {
			return nil, indexapi.ErrUnsupported
		}
		fp, err := convert.Fingerprint()
		if err != nil || !hasNativeProofPin(status.Identity.Relations, convert.Relation(), fp) {
			return nil, indexapi.ErrInstance
		}
		names[wire.AssetName{Protocol: "xap", Type: "f", Ticker: "gas"}] = struct{}{}
	}
	var named map[string]indexapi.ParentName
	var historical map[string]indexapi.ParentAction
	if tip.Height > int64(parentHeight) {
		if withdraw {
			return nil, nativeXAPParentNotReady(parent, indexapi.ErrNotReady)
		}
		request := indexapi.NativeParentRequest{Expected: status.LiveView, Chain: snChain,
			Parent: indexapi.TransactionBlock{Height: uint64(parentHeight), Hash: parentHash.String()}}
		for name := range names {
			request.Names = append(request.Names, name.String())
		}
		for id := range localBirths {
			request.Actions = append(request.Actions, id.String())
		}
		for _, r := range arrivals {
			request.Actions = append(request.Actions, r.origin.point.Hash.String())
		}
		slices.Sort(request.Names)
		slices.Sort(request.Actions)
		request.Actions = slices.Compact(request.Actions)
		facts, err := client.NativeParent(work, request)
		if err != nil {
			return nil, nativeXAPParentNotReady(parent, err)
		}
		q.ExpectedView = &facts.View
		named = make(map[string]indexapi.ParentName, len(facts.Names))
		for i, name := range request.Names {
			named[name] = facts.Names[i]
		}
		historical = make(map[string]indexapi.ParentAction, len(facts.Actions))
		for i, id := range request.Actions {
			a := facts.Actions[i]
			if err := a.Origin.Validate(indexapi.ActionOriginRequest{Query: q, TxID: id}); err != nil {
				return nil, nativeXAPParentNotReady(parent, err)
			}
			historical[id] = a
		}
	}
	originAt := func(id string) (indexapi.ActionOriginResponse, error) {
		if historical != nil {
			a, ok := historical[id]
			if !ok {
				return indexapi.ActionOriginResponse{}, indexapi.ErrNotFound
			}
			return a.Origin, nil
		}
		return client.ActionOrigin(work, indexapi.ActionOriginRequest{Query: q, TxID: id})
	}
	actionAt := func(o indexapi.ActionOriginResponse) (indexapi.Action, uint32, error) {
		if historical != nil {
			a := historical[o.TxID]
			slot, err := a.Slot()
			if err != nil {
				return indexapi.Action{}, 0, err
			}
			return *a.Record, slot, nil
		}
		return indexapi.ReadAcceptedAction(work, client, q, o)
	}
	proofView := txcore.View{Height: uint64(parentHeight) + 1, Context: envelope.Context{Universe: nativeCtx.Universe, Chain: snChain},
		Enabled: make(map[uint32]bool), SUTXOs: make(map[envelope.OutPoint]txcore.Record), Spent: make(map[envelope.OutPoint]struct{}),
		Assets: make(map[asset.Ref]txcore.Asset), NativeAssets: make(map[string]txcore.Asset), NativeDeployments: make(map[string]txcore.NativeDeployment)}
	for _, chain := range slots {
		proofView.Enabled[chain] = true
	}

	mature := func(o indexapi.ActionOriginResponse) bool {
		for _, c := range q.ExpectedView.Chains {
			if c.Chain == o.Chain {
				return c.Mature.Height >= int64(o.Block.Height) && (c.Mature.Height != int64(o.Block.Height) || c.Mature.Hash == o.Block.Hash)
			}
		}
		return false
	}
	deployContext := envelope.Context{Universe: nativeCtx.Universe, Chain: btcChain}
	registry := make(map[wire.AssetName]nativeXAPDeploymentRef, len(names))
	deployments := make([]nativeXAPDeploymentRef, 0, len(names))
	var gas *nativeXAPDeploymentRef
	for name := range names {
		var precision uint8
		var origin indexapi.ActionOriginResponse
		if name.String() == "xap:f:gas" {
			var reg asset.Registration
			var ref asset.Ref
			var e error
			if named != nil {
				fact := named[name.String()]
				reg, ref, e = fact.GasDeployment(q, deployContext, budget, slots)
				origin = fact.Action.Origin
			} else {
				reg, ref, origin, e = client.ResolveGasDeploymentWithRef(work, q, deployContext, budget, slots)
			}
			if e != nil {
				return nil, nativeXAPParentNotReady(parent, e)
			}
			precision = reg.Definition.Precision
			if semi || creation != nil || conversion {
				key, e := reg.Key(deployContext, budget.Bytes)
				if e != nil {
					return nil, e
				}
				a := txcore.Asset{Key: key, Mode: asset.Transparent, Precision: precision}
				proofView.Policy = txcore.FeePolicy{GasRef: ref, Gas: a}
				proofView.Assets[ref] = a
				proofView.GasReady = true
			}
		} else {
			request := indexapi.NameRequest{Query: q, Name: name.String(), Chain: &btcChain}
			var d indexapi.PublicDeploymentSnapshot
			var e error
			if named != nil {
				d, e = named[name.String()].PublicDeployment(request, deployContext, budget.Bytes)
			} else {
				d, _, _, e = client.ResolvePublicDeployment(work, request, deployContext, budget.Bytes)
			}
			if e != nil {
				return nil, nativeXAPParentNotReady(parent, e)
			}
			precision, origin = d.Terms.Precision, d.Origin
		}
		if origin.System || origin.Chain != btcChain || !mature(origin) {
			return nil, nativeXAPParentNotReady(parent, indexapi.ErrNotReady)
		}
		h, e := chainhash.NewHashFromStr(origin.HostTxID)
		if e != nil || *h == (chainhash.Hash{}) {
			return nil, indexapi.ErrChanged
		}
		d := nativeXAPDeploymentRef{name: name, precision: precision, hostChain: [2]byte{0, nativeCtx.ExecChain[1]}, hostTxID: *h}
		registry[name] = d
		deployments = append(deployments, d)
		if semi || creation != nil || conversion {
			proofView.NativeDeployments[name.Ticker] = txcore.NativeDeployment{HostChain: btcChain, HostTxID: origin.HostTxID}
			if name.String() == "xap:f:gas" {
				proofView.NativeAssets[name.Ticker] = proofView.Policy.Gas
			} else {
				proofView.NativeAssets[name.Ticker] = txcore.Asset{Precision: precision}
			}
		}
		if name.String() == "xap:f:gas" {
			fixed := d
			gas = &fixed
		}
	}
	// Accepted local births are checked against the same effective view. If
	// an upstream source was frozen by a reorg, do not silently rely on a
	// physically present SatoshiNet output as sufficient external authority.
	for id, owner := range localBirths {
		o, e := originAt(id.String())
		if e != nil {
			return nil, nativeXAPParentNotReady(parent, e)
		}
		if o.System || o.Chain != snChain || o.HostTxID != id.String() || o.Block.Height != uint64(owner.height) || o.Block.Hash != owner.hash.String() {
			return nil, nativeXAPParentNotReady(parent, indexapi.ErrChanged)
		}
	}
	registrations := make([]nativeXAPAcceptedPrevious, 0, len(arrivals))
	for id, r := range arrivals {
		sourceChain := btcChain
		if r.origin.eth != nil {
			sourceChain = uint32(envelope.Ethereum)<<8 | uint32(nativeCtx.ExecChain[1])
		}
		o, e := originAt(r.origin.point.Hash.String())
		if e != nil {
			return nil, nativeXAPParentNotReady(parent, e)
		}
		// All disclosure modes use the accepted P and its literal host H.
		// A source-chain reorg may confirm that same transaction at a different
		// height or in a different block. The trusted Indexer must authenticate
		// its current occurrence and maturity; the receipt remains immutable
		// admission provenance, not an extra current-block constraint.
		// Missing/pending or different P/H sources remain unavailable. Private
		// openings and the actual registered output are still rebound below.
		if o.System || o.TxID != r.origin.point.Hash.String() || o.Chain != sourceChain ||
			o.HostTxID != r.origin.host.String() || !mature(o) {
			return nil, nativeXAPParentNotReady(parent, indexapi.ErrNotReady)
		}
		sourceOrdinal := r.origin.point.Index
		needOpening := fullMove && creation == nil || conversion && id == conversionSource
		if r.mode == devBTCBasketMode {
			row, _, err := actionAt(o)
			if err != nil {
				return nil, nativeXAPParentNotReady(parent, err)
			}
			env, err := envelope.Decode(row.Envelope, budget.Bytes)
			if err != nil || !txcore.BTCBasketExportFrame(env) {
				return nil, indexapi.ErrChanged
			}
			basket, err := txcore.ParseBTCBasket(env, budget.Bytes)
			if err != nil || basket.Body.Context != deployContext {
				return nil, indexapi.ErrChanged
			}
			sourceOrdinal, err = basket.RegistrationOrdinal(snChain, id.Index)
			if err != nil {
				return nil, indexapi.ErrChanged
			}
			if needOpening && basket.Body.Outputs[sourceOrdinal].Tier == txcore.TierFullyHidden {
				ref := envelope.OutPoint{Hash: envelope.TxID(r.origin.point.Hash), Index: sourceOrdinal}
				prior, err := basket.FullInput(ref, budget.Bytes)
				if err != nil {
					return nil, err
				}
				group := basket.Body.Recovery[prior.Output.Group]
				recovery, err := xwire.PackNativeXAPFullRecovery(basket.Body.Ephemeral, group.Ciphertext, group.Tag, budget.Bytes)
				if err != nil {
					return nil, err
				}
				opening = nativeFullOpening{commitment: prior.Output.Commitment, rho: prior.Rho, recovery: recovery, entries: prior.Output.EntryCount}
			}
		} else if semi && r.mode == wire.PrivacyModeSemi {
			row, _, e := actionAt(o)
			if e != nil {
				return nil, nativeXAPParentNotReady(parent, e)
			}
			carrier, e := envelope.Decode(row.Envelope, budget.Bytes)
			if e != nil {
				return nil, e
			}
			layout, e := txcore.ParseBTCMixedTransfer(carrier, budget.Bytes)
			if e != nil || !layout.IsSemiMixedExport() {
				return nil, indexapi.ErrChanged
			}
			var local uint32
			found := false
			for i, out := range layout.Body.Outputs {
				if out.SpendChain == snChain {
					if local == id.Index {
						sourceOrdinal, found = uint32(i), true
						break
					}
					local++
				}
			}
			if !found {
				return nil, indexapi.ErrChanged
			}
		}
		if needOpening && r.mode != devBTCBasketMode {
			if r.mode != wire.PrivacyModeFull && r.mode != devETHNativeTMode {
				return nil, indexapi.ErrUnsupported
			}
			row, _, e := actionAt(o)
			if e != nil {
				return nil, nativeXAPParentNotReady(parent, e)
			}
			original := envelope.OutPoint{Hash: envelope.TxID(r.origin.point.Hash), Index: r.origin.point.Index}
			var commitment, rho [32]byte
			var recovery []byte
			var entries int
			if r.origin.eth != nil {
				eCtx := envelope.Context{Universe: nativeCtx.Universe, Chain: sourceChain}
				carrier, err := envelope.Decode(row.Envelope, budget.Bytes)
				if err != nil {
					return nil, err
				}
				projection, err := txcore.ParseEthereumLocalFull(carrier, eCtx, budget.Bytes)
				if err != nil {
					return nil, err
				}
				commitment, recovery, rho, entries, e = projection.ETHFullAnchorOpening(o.HostTxID, original, row.Base, slots, budget.Bytes)
			} else {
				commitment, rho, recovery, entries, e = txcore.BTCFullAnchorOpening(row.Envelope, row.Base, deployContext,
					envelope.TxID(r.origin.host), original, id.Index, snChain, slots, budget.Bytes)
			}
			if e != nil {
				return nil, e
			}
			opening = nativeFullOpening{commitment: commitment, rho: rho, recovery: recovery, entries: entries}
		}
		// Re-read the actual archived output in the exact parent below, not
		// from the remote reply. This temporary record is checked again by
		// nativeXAPParentSnapshotFromView before the signature verifier runs.
		var record nativeXAPAcceptedPrevious
		e = func() error {
			b.chainLock.RLock()
			defer b.chainLock.RUnlock()
			current, e := b.nativeXAPLiveParentLocked(parentHeight, parentHash)
			if e != nil || current != parent {
				return errDevBTCNativeMUnavailable
			}
			return b.db.View(func(dbTx database.Tx) error {
				op, _, _, e := b.dbNativeXAPRegistrationAtParent(dbTx, parent, r.height, id)
				if e != nil {
					return e
				}
				if op.receipt.id != r.id || op.receipt.origin.host != r.origin.host || op.receipt.origin.point != r.origin.point {
					return indexapi.ErrChanged
				}
				record = nativeXAPAcceptedPrevious{original: nativeXAPOriginal{outpoint: id, birth: nativeCtx, spendChain: nativeCtx.ExecChain, hostTxID: id.Hash, height: uint32(r.height), blockHash: r.block}, output: *cloneNativeXAPPrevious(op.outputs[id.Index])}
				for _, a := range record.output.Assets {
					d, ok := registry[a.Name]
					if !ok {
						return indexapi.ErrChanged
					}
					record.deployments = append(record.deployments, d)
				}
				return nil
			})
		}()
		if e != nil {
			return nil, e
		}
		if sourceOrdinal != r.origin.point.Index {
			r.origin.point.Index = sourceOrdinal
			arrivals[id] = r
		}
		registrations = append(registrations, record)
	}
	view, actualParent, accepted, err := b.readNativeXAPSpendView(parentHeight, parentHash, best, tx, storage, nativeCtx, registrations, deployments, slots)
	if err != nil {
		return nil, err
	}
	if actualParent != parent {
		return nil, indexapi.ErrChanged
	}
	var inputs *nativeXAPPreparedInputs
	var sats int64
	var feeAssets wire.TxAssets
	if withdraw {
		claim, claimErr := readNativeWithdrawClaim(work, client, q, withdrawal)
		if claimErr != nil {
			return nil, claimErr
		}
		inputs, sats, feeAssets, err = validateIndexedNativeWithdraw(full.Bytes(), tx, nativeCtx, storage.version,
			parent, view, b.chainParams, accepted, slots, gas, claim, budget.Bytes)
	} else if creation != nil {
		inputs, feeAssets, err = validateIndexedFCreate(full.Bytes(), tx, nativeCtx, parent, view,
			b.chainParams, accepted, slots, arrivals, proofView, gas, creation, budget.Bytes)
	} else if fullMove {
		inputs, sats, feeAssets, err = validateIndexedNativeFullSpend(full.Bytes(), tx, nativeCtx, parent, view, b.chainParams, accepted, slots, opening, gas, storage.nativeFVerifier(msg), budget)
	} else if conversion {
		inputs, feeAssets, err = validateIndexedFConversion(full.Bytes(), tx, nativeCtx, parent, view, b.chainParams, accepted, slots, opening, gas, proofView, convert)
	} else if semi {
		inputs, sats, feeAssets, err = validateIndexedNativeSemiSpend(full.Bytes(), tx, nativeCtx, storage.version, parent, view, b.chainParams, accepted, slots, semiReceipts(arrivals).birthAt, nil, proofView, gas, storage.semiVerifiers, budget)
	} else {
		var checkedTx *wire.MsgTx
		checkedTx, inputs, sats, feeAssets, err = validateNativeXAPTransparentSpend(full.Bytes(), nativeCtx, storage.version, budget.Bytes, *tx.Hash(), *tx.WitnessHash(), uint64(parentHeight)+1, b.chainParams, parent, view, accepted, gas)
		if err == nil && checkedTx.TxHash() != *tx.Hash() {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
	}
	if err != nil {
		return nil, err
	}
	current, err := client.Status(work)
	if err != nil {
		return nil, err
	}
	if !current.Ready || !current.LiveView.Equal(status.LiveView) {
		return nil, nativeXAPParentNotReady(parent, indexapi.ErrChanged)
	}
	checked, err := view.prepareVerifiedNativeXAPSpend(tx, full.Bytes(), parentHeight+1, slots, inputs, sats, feeAssets)
	if err != nil {
		return nil, fmt.Errorf("bind indexed native spend: %w", err)
	}
	return checked, nil
}

// Route D3 to the enrolled verifier. Admission checks the complete outputs and proof.
func (m *devBTCNativeMContext) unsupportedNativeD3(tx *wire.MsgTx) bool {
	if !sindexer.HasXAPDescendD3Hint(tx) {
		return false
	}
	if !m.indexedETHInbound() {
		return true
	}
	if tx.IsNativeXAP() && sindexer.IsDevETHBTCCombined(tx) {
		return false // registration is verified through the source Anchor path
	}
	if m.indexedBTCInbound() && tx.IsNativeXAP() && wire.BTCAnchorReceiptCount(tx.TxOut) < len(tx.TxOut) {
		if _, btc := sindexer.DevBTCXAPAscendHint(tx); btc && IsAnchorTx(tx) {
			return false // the Anchor validator checks the complete signed BTC source
		}
	}
	if tx.IsNativeXAPFullMove() && m.nativeFVerifier(tx) != nil {
		return false
	}
	semiExit := txscript.NativeSemiD3(tx)
	return !(txscript.NativeTransparentD3(tx) || m.semiVerifiers != nil && semiExit)
}

func (m *devBTCNativeMContext) hasIndexedNativeTransparentBlock(block *wire.MsgBlock) bool {
	if block == nil {
		return false
	}
	for _, tx := range block.Transactions {
		if tx != nil && tx.IsNativeXAP() && !IsAnchorTx(tx) && !tx.IsNativeXAPSemiSpend() && !tx.IsNativeXAPFullMove() && !m.unsupportedNativeD3(tx) {
			return true
		}
	}
	return false
}

// Ordinary M spends use the same plan and physical state transition as T.
// Leave the existing isolated M-only handoff unchanged unless the instance
// explicitly provisions the normal verifier set.
func (m *devBTCNativeMContext) indexedNativeSpendEnabled() bool {
	return m != nil && m.indexClient != nil && (isDevNativeTArrival(m.mode) || (m.mode == wire.PrivacyModeSemi && m.semiVerifiers != nil) || (m.mode == wire.PrivacyModeFull && m.fullMoveVerifier != nil))
}
func (m *devBTCNativeMContext) hasIndexedNativeSpendBlock(block *wire.MsgBlock) bool {
	if m.hasIndexedNativeTransparentBlock(block) {
		return true
	}
	if m == nil || block == nil {
		return false
	}
	for _, tx := range block.Transactions {
		if tx != nil && (tx.IsNativeXAPSemiSpend() && m.semiVerifiers != nil || tx.IsNativeXAPFullMove() && m.fullMoveVerifier != nil) && !IsAnchorTx(tx) && !m.unsupportedNativeD3(tx) {
			return true
		}
	}
	return false
}
func (p *devXAPCombinedBlock) hasNativeSpends() bool  { return p != nil && len(p.nativeSpends) != 0 }
func (p *devXAPCombinedBlock) hasNativeEffects() bool { return p.hasNativeM() || p.hasNativeSpends() }
func (p *devXAPCombinedBlock) nativeSpendAt(i int) *nativeXAPCheckedSpend {
	if p == nil {
		return nil
	}
	return p.nativeSpends[uint32(i)]
}

const nativeMintDisabled = "native XAP minting is not allowed on SatoshiNet"

func (b *BlockChain) prepareIndexedNativeTransparentBlock(block *btcutil.Block, parent *blockNode, flags BehaviorFlags) (*devXAPCombinedBlock, error) {
	m := b.devBTCNativeM
	if !m.indexedNativeSpendEnabled() || parent == nil || block == nil ||
		block.MsgBlock().Header.PrevBlock != parent.hash || parent.height == 1<<31-1 ||
		!b.chainParams.POSV2Active(parent.height+1) || parent.height+1 < m.firstHeight {
		return nil, errDevBTCNativeMUnavailable
	}
	withdrawn := make(map[uint32]bool)
	for _, tx := range block.Transactions() {
		if tx == nil || tx.MsgTx() == nil {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
		if _, mint := txscript.NativeXAPPublicMintTicker(tx.MsgTx()); mint {
			return nil, ruleError(ErrBadTxOutValue, nativeMintDisabled)
		}
		if source, ok := txscript.NativeXAPWithdrawSource(tx.MsgTx()); ok {
			// Claims from the same parent for this source overlap, even
			// when they specify different cutoff heights and disjoint vins.
			if withdrawn[source] {
				return nil, ruleError(ErrBadTxOutValue, "overlapping XAP withdrawals from one source in block")
			}
			withdrawn[source] = true
		}
	}
	work, cancel := context.WithTimeout(context.Background(), devXAPCombinedPreparationTimeout)
	defer cancel()
	until, _ := work.Deadline()
	status, err := m.indexClient.Status(work)
	if err != nil || !status.Ready {
		return nil, errDevBTCNativeMUnavailable
	}
	p := &devXAPCombinedBlock{parent: parent.hash, hash: *block.Hash(), height: parent.height + 1, validUntil: until, nativeSpends: make(map[uint32]*nativeXAPCheckedSpend)}
	var ethHosts map[chainhash.Hash]bool
	for i, tx := range block.Transactions() {
		msg := tx.MsgTx()
		if !msg.IsNativeXAP() {
			if host, ok := sindexer.DevETHBTCCombinedHost(msg); ok {
				if i == 0 || ethHosts[host] {
					return nil, rejectDevXAPCombined("duplicate Ethereum source host in block")
				}
				r, err := b.indexedETHBTC(work, parent, status, host)
				if err != nil {
					return nil, ethBTCSourceError(err)
				}
				if ethHosts == nil {
					ethHosts = make(map[chainhash.Hash]bool)
				}
				if p.bySlot == nil {
					p.bySlot = make(map[uint32]devXAPCombinedReceipt)
				}
				ethHosts[host] = true
				r.regID, r.regWitness, r.regBlock = *tx.Hash(), *tx.WitnessHash(), p.hash
				r.regHeight, r.regIndex = p.height, uint32(i)
				p.bySlot[r.regIndex] = r
				continue
			}
			if sindexer.HasDevXAPCombinedHint(msg) || m.unsupportedNativeD3(msg) {
				return nil, errDevBTCNativeMUnavailable
			}
			continue
		}
		if i == 0 || (msg.IsNativeXAPSemiSpend() && m.semiVerifiers == nil) || (msg.IsNativeXAPFullMove() && m.fullMoveVerifier == nil) || m.unsupportedNativeD3(msg) {
			return nil, errDevBTCNativeMUnavailable
		}
		if IsAnchorTx(msg) {
			if !m.indexedETHInbound() {
				return nil, errDevBTCNativeMUnavailable
			}
			slot, err := m.candidate(msg, i)
			if err != nil {
				return nil, err
			}
			if slot.mode == devETHNativeTMode {
				if ethHosts[slot.host] {
					return nil, rejectDevXAPCombined("duplicate Ethereum source host in block")
				}
				if ethHosts == nil {
					ethHosts = make(map[chainhash.Hash]bool)
				}
				ethHosts[slot.host] = true
			}
			origin, err := b.indexedTAnchor(work, parent, status, slot)
			if err != nil {
				if IsDevXAPCombinedValidationError(err) {
					return nil, err
				}
				return nil, errDevBTCNativeMUnavailable
			}
			receipt := devBTCNativeMReceipt{origin: origin, id: slot.id, block: p.hash, parent: p.parent,
				height: p.height, slot: slot.slot, mode: slot.receiptMode(origin)}
			if !receipt.matches(slot, p) {
				return nil, errDevBTCNativeMUnavailable
			}
			if p.nativeM == nil {
				p.nativeM = make(map[uint32]*devBTCNativeMOperation)
			}
			p.nativeM[slot.slot] = &devBTCNativeMOperation{receipt: receipt, outputs: slot.outputs}
			continue
		}
		checked, err := b.prepareIndexedNativeTransparentSpend(work, tx, parent.hash, parent.height, m.indexClient, &status.LiveView)
		if err != nil {
			return nil, err
		}
		p.nativeSpends[uint32(i)] = checked
	}
	if !p.hasNativeEffects() && len(p.bySlot) == 0 || work.Err() != nil {
		return nil, errDevBTCNativeMUnavailable
	}
	if p.hasNativeM() || len(p.bySlot) != 0 {
		current, err := m.indexClient.Status(work)
		if err != nil || !current.Ready || !current.LiveView.Equal(status.LiveView) {
			return nil, errDevBTCNativeMUnavailable
		}
	}
	if err := b.checkBlockSanityForPrepared(block, flags&^BFFastAdd, p); err != nil {
		return nil, err
	}
	return p, nil
}

func checkIndexedNativeMember(tx *btcutil.Tx, checked *nativeXAPCheckedSpend) error {
	if tx == nil || tx.MsgTx() == nil || checked == nil || checked.inputs == nil || IsCoinBase(tx) || IsAnchorTx(tx.MsgTx()) ||
		*tx.Hash() != checked.id || *tx.WitnessHash() != checked.witness {
		return wire.ErrInvalidNativeXAPFrame
	}
	var full bytes.Buffer
	if err := tx.MsgTx().Serialize(&full); err != nil || !bytes.Equal(full.Bytes(), checked.full) {
		return wire.ErrInvalidNativeXAPFrame
	}
	_, err := checkNativeSpendShape(tx, checked.slots)
	return err
}

// The plan is not a remote authorization token. Only the owned result of
// local verification can pass this binding and be installed in the actual
// validation view. The parent and all physical input rows are checked again.
func (b *BlockChain) checkIndexedNativeSpendBinding(node *blockNode, block *btcutil.Block, p *devXAPCombinedBlock) error {
	m := b.devBTCNativeM
	if !m.indexedNativeSpendEnabled() || p == nil || !p.fresh() ||
		(p.hasNativeM() && !m.indexedETHInbound()) || len(p.bySlot) != 0 && !b.indexedETHBTCEnabled() || p.nativeFPairedSource != nil ||
		node == nil || node.parent == nil || node.parent != b.bestChain.Tip() ||
		node.parent.hash != p.parent || node.height != p.height || node.hash != p.hash ||
		block == nil || block.Height() != p.height || *block.Hash() != p.hash ||
		block.MsgBlock().Header.PrevBlock != p.parent || block.MsgBlock().BlockHash() != p.hash ||
		!b.chainParams.POSV2Active(node.height) || node.height < m.firstHeight {
		return errDevBTCNativeMUnavailable
	}
	if retry := p.nativeMRawRetry(); retry != nil && retry != block {
		a, e := retry.Bytes()
		c, f := block.Bytes()
		if e != nil || f != nil || !bytes.Equal(a, c) {
			return errDevBTCNativeMUnavailable
		}
	}
	count := 0
	stockCount := 0
	for i, tx := range block.Transactions() {
		if tx == nil || tx.MsgTx() == nil {
			return wire.ErrInvalidNativeXAPFrame
		}
		checked := p.nativeSpendAt(i)
		if op := p.nativeMAt(i); op != nil {
			slot, err := m.candidate(tx.MsgTx(), i)
			if err != nil || checked != nil || !op.receipt.matches(slot, p) {
				return errDevBTCNativeMUnavailable
			}
			continue
		}
		if r, supplied := p.bySlot[uint32(i)]; supplied {
			if i == 0 || checked != nil || !r.ethOrigin || !r.matchesTx(tx.MsgTx(), uint32(i), p.hash, p.height) {
				return ErrDevXAPCombinedUnavailable
			}
			stockCount++
			continue
		}
		if !tx.MsgTx().IsNativeXAP() {
			if checked != nil || sindexer.HasDevXAPCombinedHint(tx.MsgTx()) {
				return wire.ErrInvalidNativeXAPFrame
			}
			continue
		}
		if i == 0 || checked == nil || checked.parent != p.parent || checked.height != p.height || checked.inputs == nil || checked.inputs.context != m.target {
			return errDevBTCNativeMUnavailable
		}
		if err := checkIndexedNativeMember(tx, checked); err != nil {
			return err
		}
		count++
	}
	if count != len(p.nativeSpends) || stockCount != len(p.bySlot) {
		return errDevBTCNativeMUnavailable
	}
	return checkNativeXAPRegistrationMembers(block, p)
}

// Cold reads rely on the already committed native block and ordinary typed
// spend journal, not a new source RPC or a historical development receipt.
// A missing atomic state cut must still fail closed in cache recovery.
func (b *BlockChain) checkCommittedIndexedNativeBlock(dbTx database.Tx, node *blockNode, block *btcutil.Block, detachView *UtxoViewpoint, detaching bool) error {
	m := b.devBTCNativeM
	// InvalidateBlock clears statusValid before the detach preflight. That
	// administrative flag is not proof that a canonical commit disappeared.
	// Only the explicit undo callers may use the durable main-chain binding
	// without statusValid; live admission still requires fresh validation.
	if m == nil || (!isDevNativeTArrival(m.mode) && (m.mode != wire.PrivacyModeSemi || m.semiVerifiers == nil) && (m.mode != wire.PrivacyModeFull || m.fullMoveVerifier == nil)) || node == nil || node.parent == nil ||
		!b.bestChain.Contains(node) || (!detaching && !b.index.NodeStatus(node).KnownValid()) ||
		!b.chainParams.POSV2Active(node.height) || node.height < m.firstHeight ||
		block == nil || block.Height() != node.height || *block.Hash() != node.hash ||
		block.MsgBlock().BlockHash() != node.hash || block.MsgBlock().Header.PrevBlock != node.parent.hash ||
		CalcMerkleRoot(block.Transactions(), false) != block.MsgBlock().Header.MerkleRoot ||
		ValidatePOSWitnessCommitment(block, false) != nil {
		return devBTCNativeMCorruption("invalid committed native transparent block")
	}
	if detachView != nil && (!detaching || *detachView.BestHash() != node.hash) {
		return devBTCNativeMCorruption("native transparent detach parent mismatch")
	}
	canonical, err := dbFetchHashByHeight(dbTx, node.height)
	if err != nil {
		return err
	}
	if canonical == nil || *canonical != node.hash {
		return devBTCNativeMCorruption("native transparent commit missing from durable main chain")
	}
	if err := m.requireDevBTCNativeRawScope(dbTx); err != nil {
		return err
	}
	var hasWithdraw bool
	for i, tx := range block.Transactions() {
		if tx == nil || tx.MsgTx() == nil {
			return wire.ErrInvalidNativeXAPFrame
		}
		msg := tx.MsgTx()
		if !msg.IsNativeXAP() {
			continue
		}
		if m.indexedETHInbound() && IsAnchorTx(msg) {
			if _, err := m.candidate(msg, i); err != nil {
				return err
			}
			continue
		}
		ctx, _, _ := msg.NativeXAPFields()
		if i == 0 || ctx != m.target || IsAnchorTx(msg) || (msg.IsNativeXAPSemiSpend() && m.semiVerifiers == nil) || (msg.IsNativeXAPFullMove() && m.fullMoveVerifier == nil) ||
			m.unsupportedNativeD3(msg) {
			return devBTCNativeMCorruption("unexpected native member in committed transparent block")
		}
		if _, mint := txscript.NativeXAPPublicMintTicker(msg); mint && !detaching {
			return devBTCNativeMCorruption(nativeMintDisabled)
		}
		if _, ok := txscript.NativeXAPWithdrawSource(msg); ok {
			hasWithdraw = true
		}
		// Cold reads cannot query a live Indexer. The local private slot is
		// already authenticated by the durable instance storage scope.
		var slots map[byte]uint32
		for _, out := range msg.TxOut {
			if out != nil && out.SAssets != nil {
				slot, err := m.nativeXAPStorageSlot(dbTx)
				if err != nil {
					return err
				}
				slots = nativeSpendLocalSlots(msg, slot)
				if m.indexedETHInbound() && sindexer.HasXAPDescendD3Hint(msg) {
					slots = m.fManifest.slots
				}
				break
			}
		}
		if _, err := checkNativeSpendShape(tx, slots); err != nil {
			return err
		}
	}
	rows, err := dbFetchSpendJournalEntryScoped(dbTx, block, m)
	if err != nil {
		return err
	}
	if len(rows) != countSpentOutputs(block) {
		return devBTCNativeMCorruption("incomplete committed native transparent journal")
	}
	if hasWithdraw {
		return checkWithdrawJournal(block, rows, uint64(node.height))
	}
	return nil
}

// IndexedNativeSpendEnabled reports whether the configured native T admission path is available.
func (b *BlockChain) IndexedNativeSpendEnabled() bool {
	return b != nil && b.devBTCNativeM.indexedNativeSpendEnabled()
}

// PrepareIndexedNativeSpend authenticates a candidate outside pool and miner locks.
// The returned installer is bound to the exact parent, transaction and inputs.
func (b *BlockChain) PrepareIndexedNativeSpend(tx *btcutil.Tx) (func(*UtxoViewpoint, int32) error, error) {
	if tx != nil && b.plan.pays(tx.MsgTx()) {
		return b.planSpendRelay(tx)
	}
	m := b.devBTCNativeM
	if !m.indexedNativeSpendEnabled() || tx == nil || tx.MsgTx() == nil ||
		!tx.MsgTx().IsNativeXAP() || IsAnchorTx(tx.MsgTx()) || (tx.MsgTx().IsNativeXAPSemiSpend() && m.semiVerifiers == nil) ||
		(tx.MsgTx().IsNativeXAPFullMove() && m.fullMoveVerifier == nil) || m.unsupportedNativeD3(tx.MsgTx()) {
		return nil, errDevBTCNativeMUnavailable
	}
	if _, mint := txscript.NativeXAPPublicMintTicker(tx.MsgTx()); mint {
		return nil, ruleError(ErrBadTxOutValue, nativeMintDisabled)
	}
	// Do not classify private outputs against an empty slot table.
	// The authenticated shape check is performed by the parent preparation
	// before returning the checked result to the pool or miner.
	if len(tx.MsgTx().TxIn) == 0 || len(tx.MsgTx().TxOut) == 0 {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	for _, in := range tx.MsgTx().TxIn {
		if in == nil {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
	}
	for _, out := range tx.MsgTx().TxOut {
		if out == nil {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
	}
	if tx.MsgTx().SerializeSizeStripped() <= 0 || tx.MsgTx().SerializeSizeStripped() > MaxBlockBaseSize || GetTransactionWeight(tx) > MaxBlockWeight {
		return nil, ruleError(ErrTxTooBig, "native transaction exceeds block limits")
	}
	best := b.BestSnapshot()
	if best == nil || best.Height == 1<<31-1 || best.Height+1 < m.firstHeight {
		return nil, errDevBTCNativeMUnavailable
	}
	work, cancel := context.WithTimeout(context.Background(), devXAPCombinedPreparationTimeout)
	defer cancel()
	status, err := m.indexClient.Status(work)
	if err != nil {
		return nil, err
	}
	checked, err := b.prepareIndexedNativeTransparentSpend(work, tx, best.Hash, best.Height, m.indexClient, &status.LiveView)
	if err != nil {
		return nil, err
	}
	return func(view *UtxoViewpoint, height int32) error {
		current := b.BestSnapshot()
		if current == nil || current.Hash != checked.parent || current.Height != height-1 {
			return errDevBTCNativeMUnavailable
		}
		return view.installCheckedNativeXAPSpend(tx, height, checked)
	}, nil
}

// ConnectIndexedNativeTemplateSpend consumes the already verified result in
// the miner's working view, using the same typed transition as block execution.
func (view *UtxoViewpoint) ConnectIndexedNativeTemplateSpend(tx *btcutil.Tx, height int32, params *chaincfg.Params) error {
	_, err := view.applyInstalledNativeXAPSpend(tx, height, params)
	return err
}

func hasNativeProofPin(pins []indexapi.Relation, relation string, fp [32]byte) bool {
	for _, p := range pins {
		if p.Name == relation && p.Fingerprint == indexapi.Hex(fp) {
			return true
		}
	}
	return false
}
