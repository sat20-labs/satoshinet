//go:build xap_plan_chain

package blockchain

import (
	"bytes"
	"context"
	assetcommon "github.com/sat20-labs/indexer/common"
	"strconv"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/contract/template"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// Classify the local T shapes before looking up the actual inputs.
func planPayment(tx *wire.MsgTx) bool {
	if tx == nil || !tx.IsNativeXAP() || len(tx.TxIn) == 0 || len(tx.TxOut) == 0 ||
		IsAnchorTx(tx) || tx.HasSUTXOOutputs() {
		return false
	}
	if txscript.NativeTransparentD3(tx) {
		_, _, ok := txscript.PlanRecipient(tx)
		return ok
	}
	if !txscript.PlanTOutputs(tx) {
		return false
	}
	call := xwire.MarketCall(tx.TxOut)
	for i, out := range tx.TxOut {
		if call != 0 && (i == 0 || i >= call) {
			continue
		}
		if i == 0 && txscript.NativeTBurn(tx) {
			continue
		}
		if !txscript.PlanSat(out) && !xwire.OriginalOutput(out) && !validNativeTStoredOutput(out) {
			return false
		}
	}
	return true
}

func (cfg planConfig) pays(tx *wire.MsgTx) bool {
	return cfg.XAPPlan != nil && cfg.XAPPlan.Previous != nil && (planPayment(tx) || cfg.XAPPlan.M != nil && (txscript.PlanLocalM(tx) || txscript.NativeSemiD3(tx) || cfg.XAPPlan.M.LocalF(tx)) && !IsAnchorTx(tx))
}

// The approved producer reward is output zero. The commitment and
// witness outputs never receive assets.
func planReward(tx *wire.MsgTx, fees wire.TxAssets, sats int64) bool {
	if len(tx.TxOut) == 0 || tx.TxOut[0].Value != sats || !equalNativeXAPParentAssets(fees, tx.TxOut[0].Assets) {
		return false
	}
	for _, out := range tx.TxOut[1:] {
		if out.Value != 0 || len(out.Assets) != 0 {
			return false
		}
	}
	return true
}

// Independently recompute the fee from the actual spent rows on replay.
// The Indexer also verifies the source, authorization and tariff.
func addPlanGas(tx *wire.MsgTx, rows []SpentTxOut, fees *wire.TxAssets, reward *int64) error {
	originals := make([]*wire.TxOut, len(rows))
	for j, row := range rows {
		originals[j] = nativeSpendJournalOutput(row)
	}
	if d, convert, err := txscript.LocalConversion(tx, originals); err != nil {
		return err
	} else if convert {
		sum, ok := addNativeXAPSatValue(*reward, d.Sats)
		if !ok {
			return chainview.ErrHistory
		}
		*reward = sum
		if d.Fee.Sign() == 0 {
			return nil
		}
		return fees.Merge(wire.TxAssets{{Name: xwire.XAPName(xwire.SatCode), Amount: assetcommon.Decimal{Value: d.Fee}}})
	}
	var net wire.TxAssets
	var sats int64
	for _, row := range rows {
		if !row.NativeT && txscript.PlanLocalT(tx) && row.SAssets == nil && txscript.PlanSat(wire.NewTxOut(row.Amount, row.Assets, row.PkScript)) {
			n, ok := addNativeXAPSatValue(sats, row.Amount)
			if !ok {
				return chainview.ErrHistory
			}
			sats = n
			continue
		}
		if !row.NativeT || row.Amount != 0 || row.IsCoinBase || row.SAssets != nil ||
			len(row.Assets) == 0 || net.Merge(row.Assets) != nil {
			return chainview.ErrHistory
		}
	}
	// The first withdrawal output comes from the source pool. The
	// difference between real inputs and change alone pays the miner.
	outs := tx.TxOut
	if _, ok := txscript.NativeXAPWithdrawSource(tx); ok {
		outs = outs[1:]
	}
	for _, out := range outs {
		if txscript.PlanSat(out) || xwire.TemplateFunding(out) {
			if out.Value > sats {
				return chainview.ErrHistory
			}
			sats -= out.Value
			if len(out.Assets) == 0 {
				continue
			}
		}
		if net.Split(out.Assets) != nil {
			return chainview.ErrHistory
		}
	}
	if txscript.NativeTransparentD3(tx) {
		if len(net) != 0 {
			return chainview.ErrHistory
		}
		return nil
	}
	sum, ok := addNativeXAPSatValue(*reward, sats)
	if !ok {
		return chainview.ErrHistory
	}
	*reward = sum
	if len(net) == 0 && sats > 0 {
		return nil
	}
	if len(net) != 1 || net[0].Name != (xwire.XAPName("gas")) ||
		net[0].Amount.Value.Sign() <= 0 || fees.Merge(net) != nil {
		return chainview.ErrHistory
	}
	return nil
}

func (b *BlockChain) planSpend(tx *btcutil.Tx, p *devXAPCombinedBlock, tips []chainview.Observation) (*nativeXAPCheckedSpend, error) {
	if p == nil || !b.chainParams.POSV2Active(p.height) || !b.plan.active(p.height) ||
		b.devBTCNativeM != nil || b.devXAPCombined != nil || !b.plan.pays(tx.MsgTx()) {
		return nil, ErrDevXAPCombinedDisabled
	}
	if xwire.MarketCall(tx.MsgTx().TxOut) > 0 && (b.contractBlockValidator == nil || !b.chainParams.ContractsActive(p.height) || b.plan.XAPPlan.M == nil) {
		return nil, ErrDevXAPCombinedDisabled
	}
	source := b.plan.XAPPlan
	point, head, err := source.Origin()
	if err != nil || point.Height != uint64(p.height-1) || point.Hash != p.parent || head.Hash == "" ||
		p.btcHead.Hash != "" && p.btcHead != head {
		return nil, chainview.ErrNotReady
	}
	p.btcHead = head
	universe, err := envelope.NetworkUniverse(envelope.PlanNetwork)
	if err != nil {
		return nil, err
	}
	ctx := wire.NativeXAPContext{Universe: universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.PlanNetwork}}
	view, err := b.FetchUtxoView(tx)
	if err != nil {
		return nil, err
	}
	if *view.BestHash() != p.parent {
		return nil, chainview.ErrNotReady
	}
	full := source.M.LocalF(tx.MsgTx()) || tx.MsgTx().IsJointCExit() || txscript.NativeCD3(tx.MsgTx()) && tx.MsgTx().IsNativeXAPFConversion()
	semi := txscript.PlanLocalM(tx.MsgTx()) || txscript.NativeSemiD3(tx.MsgTx())
	joint := tx.MsgTx().IsNativeXAPSemiSpend() && tx.MsgTx().IsJointPaymentExit()
	if txscript.NativeSemiD3(tx.MsgTx()) || txscript.NativeFullD3(tx.MsgTx()) {
		dest, e := source.M.ExitChain(tx.MsgTx())
		if e != nil {
			return nil, e
		}
		if _, ok := planTip(tips, dest); !ok {
			return nil, chainview.ErrNotReady
		}
	}
	var slots map[byte]uint32
	if source.M != nil {
		slots = source.M.Slots()
	}
	registry := make(map[wire.AssetName]nativeXAPDeploymentRef)
	var arrivals []nativeXAPAcceptedPrevious
	origins := make(map[wire.OutPoint]txscript.NativeXAPPrevout)
	credits := make(map[wire.OutPoint]txcore.NativeCInput)
	var deps []nativeXAPDeploymentRef
	var gas *nativeXAPDeploymentRef
	for _, in := range tx.MsgTx().TxIn {
		if in == nil {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
		id := in.PreviousOutPoint
		local := view.LookupEntry(id)
		if local == nil || local.IsSpent() {
			return nil, ruleError(ErrMissingTxOut, "missing native input")
		}
		if !local.IsNativeXAPTransparent() && !(local.SAssets() != nil && (full || joint || semi && local.SAssets().Mode == wire.PrivacyModeSemi)) {
			if !txscript.PlanLocalPay(tx.MsgTx()) || !(txscript.PlanSat(nativeSpendEntryOutput(local)) || txscript.PlanLocalT(tx.MsgTx()) && xwire.OriginalOutput(nativeSpendEntryOutput(local))) {
				return nil, ruleError(ErrBadTxOutValue, "expected plain local P2TR funding")
			}
			// The shared snapshot reads the exact sat UTXO from the parent;
			// it has no asset deployment or registration receipt.
			continue
		}
		row, r, err := source.Previous(point, head, id)
		if err != nil {
			return nil, err
		}
		if row.Output == nil || row.Output.Value != 0 || !equalNativeSpendOutput(row.Output, nativeSpendEntryOutput(local)) ||
			len(row.Assets) != len(row.Output.Assets) {
			return nil, chainview.ErrHistory
		}
		if joint {
			origins[id] = row
		}
		record := nativeXAPAcceptedPrevious{output: *cloneNativeXAPPrevious(row.Output)}
		for _, a := range row.Output.Assets {
			fact, ok := row.Assets[a.Name]
			hash, err := chainhash.NewHashFromStr(fact.Deployment.HostTxID)
			if !ok || err != nil || hash.String() != fact.Deployment.HostTxID || fact.Deployment.Chain != ([2]byte{envelope.Bitcoin, envelope.PlanNetwork}) ||
				int(fact.Precision) != a.Amount.Precision {
				return nil, chainview.ErrHistory
			}
			d := nativeXAPDeploymentRef{name: a.Name, precision: fact.Precision, hostChain: fact.Deployment.Chain, hostTxID: *hash}
			if old, found := registry[a.Name]; found {
				if d != old {
					return nil, chainview.ErrHistory
				}
			} else {
				registry[a.Name] = d
				deps = append(deps, d)
				if xwire.XAPCode(d.name) == "gas" {
					gas = &d
				}
			}
			record.deployments = append(record.deployments, d)
		}
		if r.TxID != "" {
			if r.TxID != id.Hash.String() || id.Index != 0 || r.Native.Height != uint64(local.BlockHeight()) ||
				r.ETHAt != 0 || r.BTCAt != 0 || r.SourceChain != envelope.PlanBTC && r.SourceChain != accounteth.Chain || r.Source == "" || r.XAP == "" || r.Slot == 0 {
				return nil, chainview.ErrHistory
			}
			if r.Native.Height >= point.Height {
				return nil, ruleError(ErrImmatureSpend, "native registration needs its first successor")
			}
			record.original = nativeXAPOriginal{outpoint: id, birth: ctx, spendChain: ctx.ExecChain, hostTxID: id.Hash,
				height: uint32(r.Native.Height), blockHash: r.Native.Hash}
			record.planKey = planItemKey(r.SourceChain, r.XAP+":"+strconv.FormatUint(uint64(r.Index), 10))
			arrivals = append(arrivals, record)
			if row.Output.SAssets != nil && source.M.UsesBaskets() {
				if row.MChain != r.SourceChain || row.MIndex != r.Index {
					return nil, chainview.ErrHistory
				}
				origins[id] = row
				if row.Output.SAssets.IsProofAnchor() {
					if row.Credit.Ticker == "" || r.Index >= envelope.MaxTxOutputs {
						return nil, chainview.ErrHistory
					}
					credits[id] = row.Credit
				}
			}
		}
	}
	var proofView txcore.View
	if semi || full {
		proofView, gas, err = source.semiView(tx.MsgTx(), point, head, registry)
		if err != nil {
			return nil, err
		}
	} else if txscript.NativeTransparentD3(tx.MsgTx()) {
		dest, _, valid := txscript.PlanRecipient(tx.MsgTx())
		if _, ok := planTip(tips, dest); !valid || !ok {
			return nil, chainview.ErrNotReady
		}
	} else if gas == nil && !txscript.PlanLocalT(tx.MsgTx()) {
		return nil, ruleError(ErrBadFees, "missing native GAS input")
	}
	var snap *nativeXAPParentSnapshot
	b.chainLock.RLock()
	parent := b.bestChain.Tip()
	err = b.db.View(func(db database.Tx) error {
		if parent == nil || parent.hash != p.parent || parent.height != p.height-1 {
			return chainview.ErrNotReady
		}
		var err error
		snap, err = b.nativeXAPParentSnapshotFromView(db, parent, ctx, view, tx.MsgTx().TxIn, arrivals, deps, slots)
		return err
	})
	b.chainLock.RUnlock()
	if err != nil {
		return nil, err
	}
	var raw bytes.Buffer
	if err := tx.MsgTx().Serialize(&raw); err != nil {
		return nil, err
	}
	var prepared *nativeXAPPreparedInputs
	var sats int64
	var assets wire.TxAssets
	if full || txscript.NativeCD3(tx.MsgTx()) || joint && txscript.JointPayment(tx.MsgTx(), origins) {
		prepared, sats, assets, err = b.planProofSpend(tx, parent, view, ctx, snap, proofView, raw.Bytes(), origins)
	} else if semi {
		// The snapshot above checked each P:n against the node's own
		// registration and the archived R:0, including its full output.
		birthAt := func(c envelope.Context, op wire.OutPoint) (envelope.Context, uint32) {
			if r, ok := origins[op]; ok && r.MChain != 0 {
				c.Chain = r.MChain
				return c, r.MIndex
			}
			return c, op.Index
		}
		verifiers := source.M.Verifiers()
		prepared, sats, assets, err = validateIndexedNativeSemiSpend(raw.Bytes(), tx, ctx, wire.TxVersion, parent, view, b.chainParams, snap, slots, birthAt, credits, proofView, gas, verifiers, verifiers.Budget())
	} else if _, ok := txscript.NativeXAPWithdrawSource(tx.MsgTx()); ok {
		claim, e := source.planClaim(tx.MsgTx(), point, &p.planItems, tips)
		if e != nil {
			return nil, e
		}
		prepared, sats, assets, err = validateIndexedNativeWithdraw(raw.Bytes(), tx, ctx, wire.TxVersion, parent, view, b.chainParams, snap, nil, gas, claim, MaxBlockBaseSize)
	} else {
		_, prepared, sats, assets, err = validateNativeXAPTransparentSpend(raw.Bytes(), ctx, wire.TxVersion, MaxBlockBaseSize,
			*tx.Hash(), *tx.WitnessHash(), uint64(p.height), b.chainParams, parent, view, snap, gas)
	}
	if err != nil {
		return nil, err
	}
	if xwire.MarketCall(tx.MsgTx().TxOut) > 0 {
		if prepared == nil || len(assets) != 1 || assets[0].Name != planGasName || assets[0].Amount.Precision != int(source.M.Gas().Precision) {
			return nil, ruleError(ErrBadFees, "missing contract execution charge")
		}
		prev := make([]*wire.TxOut, len(prepared.ordered))
		for i, x := range prepared.ordered {
			prev[i] = x.previous
		}
		if err := template.CheckMarketFees(tx.MsgTx(), prev, sats, assets[0].Amount.Value, uint64(p.height), source.M.Gas().Precision); err != nil {
			return nil, ruleError(ErrBadFees, err.Error())
		}
	}
	if txscript.PlanLocalT(tx.MsgTx()) {
		inputs := make([]*wire.TxOut, len(prepared.ordered))
		for j, row := range prepared.ordered {
			inputs[j] = row.previous
		}
		d, convert, e := txscript.LocalConversion(tx.MsgTx(), inputs)
		if e != nil {
			return nil, e
		}
		if convert {
			if p.backing == nil {
				p.backing = make(map[string]xwire.Backing)
			}
			for code := range d.Changes {
				if _, known := p.backing[code]; known {
					continue
				}
				if source.Backing == nil {
					return nil, chainview.ErrNotReady
				}
				row, e := source.Backing(point, head, xwire.XAPName(code))
				if e != nil {
					return nil, e
				}
				if row.Amount != nil {
					p.backing[code] = row
				}
			}
			if err := d.Apply(p.backing); err != nil {
				return nil, ruleError(ErrSpendTooHigh, err.Error())
			}
		}
	}
	if !b.itemView(p.parent, p.height, head) {
		return nil, chainview.ErrNotReady
	}
	return view.prepareVerifiedNativeXAPSpend(tx, raw.Bytes(), p.height, slots, prepared, sats, assets)
}

func (b *BlockChain) planSpendRelay(tx *btcutil.Tx) (func(*UtxoViewpoint, int32) error, error) {
	best := b.BestSnapshot()
	p := newItemPlan(best.Hash, best.Height+1)
	tips, err := b.plan.tips(p.parent, p.height)
	if err != nil {
		return nil, err
	}
	checked, err := b.planSpend(tx, p, tips)
	if err != nil {
		return nil, err
	}
	current := func() bool {
		return b.BestSnapshot().Hash == p.parent && b.planCurrent(p.parent, p.height, p.btcHead, p.ethHead)
	}
	if !current() {
		return nil, chainview.ErrNotReady
	}
	return func(view *UtxoViewpoint, height int32) error {
		if height != p.height || !current() {
			return chainview.ErrNotReady
		}
		return view.installCheckedNativeXAPSpend(tx, height, checked)
	}, nil
}

func planTip(tips []chainview.Observation, chain uint32) (uint64, bool) {
	for _, tip := range tips {
		if tip.Chain == chain {
			return tip.Height, true
		}
	}
	return 0, false
}

func (s *PlanSource) planClaim(tx *wire.MsgTx, parent chainview.Point, p *planItems, tips []chainview.Observation) (indexapi.FeeClaim, error) {
	var z indexapi.FeeClaim
	_, data, _ := tx.NativeXAPFields()
	w, err := xwire.ParseWithdraw(data)
	if err != nil || s.FeeCut == nil || w.Chain != envelope.PlanBTC && w.Chain != accounteth.Chain {
		return z, wire.ErrInvalidNativeXAPFrame
	}
	tip, ok := planTip(tips, w.Chain)
	d, err := chainview.Depth(byte(w.Chain >> 8))
	if err != nil || !ok || tip < d || w.Height > tip-d {
		return z, ruleError(ErrImmatureSpend, "immature source cutoff")
	}
	q := indexapi.ExternalCut{Chain: w.Chain, Native: parent, Block: indexapi.TransactionBlock{Height: w.Height, Hash: indexapi.Hex(w.Hash)}}
	ctx, cancel := context.WithTimeout(context.Background(), devXAPCombinedPreparationTimeout)
	defer cancel()
	var facts indexapi.CutFacts
	if p.historical {
		point, eth, e := s.ETHOrigin()
		if e != nil || point != parent {
			return z, chainview.ErrNotReady
		}
		if err := p.bindETH(eth); err != nil {
			return z, err
		}
		facts, err = s.HistoricalFeeCut(ctx, p.btcHead, eth, q)
	} else {
		facts, err = s.FeeCut(ctx, p.btcHead, q)
	}
	if err != nil {
		return z, err
	}
	if facts.Block != q.Block || facts.PoolOwner != indexapi.Hex(s.PoolOwner) {
		return z, chainview.ErrHistory
	}
	return facts.Claim(w.Chain)
}
