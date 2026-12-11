package blockchain

import (
	"bytes"
	"context"
	"fmt"

	"github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

func (m *devBTCNativeMContext) indexedETHInbound() bool {
	return m != nil && m.mode == devETHNativeTMode && m.indexClient != nil
}

func (m *devBTCNativeMContext) indexedBTCInbound() bool {
	return m.indexedETHInbound() && m.source != nil
}

func (m *devBTCNativeMContext) supportsArrival(mode wire.PrivacyMode) bool {
	return mode == m.mode || m.indexedBTCInbound() &&
		(mode == devBTCBasketMode || mode == devBTCNativeTMode || mode == wire.PrivacyModeSemi && m.semiVerifiers != nil ||
			mode == wire.PrivacyModeFull && m.fullMoveVerifier != nil)
}

func (b *BlockChain) indexedTAnchor(ctx context.Context, parent *blockNode, status indexapi.Status,
	slot devBTCNativeMCandidate) (devBTCNativeMOrigin, error) {
	if slot.mode != devBTCNativeTMode && slot.mode != wire.PrivacyModeSemi && slot.mode != wire.PrivacyModeFull {
		return b.indexedETHAnchor(ctx, parent, status, slot)
	}
	var zero devBTCNativeMOrigin
	m := b.devBTCNativeM
	if !m.indexedBTCInbound() || parent == nil || !status.Ready || status.Identity.Instance != m.instance ||
		status.Identity.Universe != indexapi.Hex(m.target.Universe) || b.chainParams.GenesisHash == nil {
		return zero, indexapi.ErrNotReady
	}
	var btcGenesis, snGenesis string
	for _, host := range status.Identity.Hosts {
		switch host.Chain {
		case devASCENDBTC:
			btcGenesis = host.Genesis
		case devASCENDSN:
			snGenesis = host.Genesis
		}
	}
	if btcGenesis != m.btcGenesis || snGenesis != b.chainParams.GenesisHash.String() {
		return zero, indexapi.ErrInstance
	}
	btc, hasBTC := status.LiveView.Tip(devASCENDBTC)
	sn, hasSN := status.LiveView.Tip(devASCENDSN)
	if !hasBTC || !hasSN || (sn.Height != int64(parent.height) || sn.Hash != parent.hash.String()) &&
		(sn.Height != -1 || parent.height+1 != m.firstHeight) {
		return zero, indexapi.ErrChanged
	}
	budget, slots, _, _, err := status.Identity.Binding()
	if err != nil {
		return zero, err
	}
	slot.btcMSlots = slots
	request := indexapi.TransactionRequest{HostQuery: indexapi.HostQuery{Instance: m.instance, Chain: devASCENDBTC, Genesis: btcGenesis},
		HostTxID: slot.host.String()}
	var observed indexapi.TransactionResponse
	if err := m.indexClient.Call(ctx, "/v1/xap/transaction", request, &observed); err != nil {
		return zero, err
	}
	if err := observed.Validate(request); err != nil {
		return zero, err
	}
	if observed.HostState != "mined" || observed.Block == nil || observed.View == nil || !observed.View.Equal(status.LiveView) || len(observed.Actions) != 1 {
		return zero, indexapi.ErrNotReady
	}
	action := observed.Actions[0]
	if action.State == "rejected" {
		return zero, rejectDevXAPCombined("Bitcoin source failed XAP validation")
	}
	if action.State != "accepted" {
		return zero, indexapi.ErrNotReady
	}
	env, err := envelope.Decode(action.Envelope, budget.Bytes)
	if err != nil {
		return zero, err
	}
	var o devBTCNativeMOrigin
	switch {
	case txcore.BTCBasketExportFrame(env):
		source, ok := m.source.(interface {
			prepareBasket(context.Context, wire.NativeXAPContext, int32, devBTCNativeMCandidate, indexapi.TransactionResponse, txcore.Budget) (devBTCNativeMOrigin, error)
		})
		if !slot.btcIndexed || !ok {
			return zero, errDevBTCNativeMUnavailable
		}
		o, err = source.prepareBasket(ctx, m.target, m.version, slot, observed, budget)
		if err != nil {
			return zero, err
		}
	case txcore.BTCTransferFrame(env):
		origins, err := m.source.prepare(ctx, []devBTCNativeMCandidate{slot})
		if IsDevXAPCombinedValidationError(err) {
			return zero, err
		}
		if err != nil || len(origins) != 1 {
			return zero, fmt.Errorf("%w: witnessed Bitcoin source unavailable", errDevBTCNativeMUnavailable)
		}
		o = origins[0]
	default:
		return zero, indexapi.ErrUnsupported
	}
	if o.host != slot.host || o.cut.epoch.String() != status.LiveView.ReplayEpoch ||
		int64(o.cut.height) != btc.Height || o.cut.tip.String() != btc.Hash || o.point.Hash.String() != action.TxID {
		return zero, indexapi.ErrChanged
	}
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &status.LiveView}
	origin, err := m.indexClient.ActionOrigin(ctx, indexapi.ActionOriginRequest{Query: q, TxID: o.point.Hash.String()})
	if err != nil {
		return zero, err
	}
	if origin.System || origin.Chain != devASCENDBTC || origin.HostTxID != slot.host.String() ||
		origin.Block.Height != uint64(o.height) || origin.Block.Hash != o.block.String() {
		return zero, indexapi.ErrChanged
	}
	return o, ctx.Err()
}

func (m *devBTCNativeMContext) hasIndexedAnchors(block *wire.MsgBlock) bool {
	for _, tx := range block.Transactions {
		if _, ok := sindexer.DevETHXAPAscendHint(tx); ok {
			return true
		}
		if m.indexedBTCInbound() && tx != nil && tx.IsNativeXAP() {
			if _, ok := sindexer.DevBTCXAPAscendHint(tx); ok && IsAnchorTx(tx) {
				return true
			}
		}
	}
	return false
}

type indexedETHSource struct {
	q          indexapi.Query
	ctx        envelope.Context
	budget     txcore.Budget
	slots      map[byte]uint32
	host       chainhash.Hash
	block      indexapi.TransactionBlock
	action     indexapi.CarrierResult
	parentFact *indexapi.ParentAction
	btcTargets []indexapi.ParentBTCTarget
}

// Both native ETH Anchors and stock ETH→BTC receipts authenticate the exact
// host and accepted action at the same held SatoshiNet parent.
func (b *BlockChain) readIndexedETHSource(ctx context.Context, parent *blockNode, status indexapi.Status,
	host chainhash.Hash, requireBTC bool) (indexedETHSource, error) {
	var zero indexedETHSource
	m := b.devBTCNativeM
	if !m.indexedETHInbound() || parent == nil || !status.Ready || status.Identity.Instance != m.instance ||
		status.Identity.Universe != indexapi.Hex(m.target.Universe) {
		return zero, indexapi.ErrNotReady
	}
	snChain, err := envelope.DecodeChainTag(m.target.ExecChain)
	if err != nil {
		return zero, err
	}
	ethChain, err := envelope.ChainTag(envelope.Ethereum, m.target.ExecChain[1])
	if err != nil {
		return zero, err
	}
	tip, snOK := status.LiveView.Tip(snChain)
	_, ethOK := status.LiveView.Tip(ethChain)
	if !snOK || !ethOK || tip.Height < int64(parent.height) || tip.Height == int64(parent.height) && tip.Hash != parent.hash.String() {
		return zero, indexapi.ErrChanged
	}
	var snGenesis, ethGenesis string
	for _, host := range status.Identity.Hosts {
		switch host.Chain {
		case snChain:
			snGenesis = host.Genesis
		case ethChain:
			ethGenesis = host.Genesis
		}
	}
	if b.chainParams.GenesisHash == nil || snGenesis != b.chainParams.GenesisHash.String() ||
		ethGenesis == "" || ethGenesis != m.ethSourceGenesis {
		return zero, indexapi.ErrInstance
	}
	budget, slots, _, _, err := status.Identity.Binding()
	if err != nil {
		return zero, err
	}
	request := indexapi.TransactionRequest{
		HostQuery: indexapi.HostQuery{Instance: m.instance, Chain: ethChain, Genesis: ethGenesis},
		HostTxID:  host.String(),
	}
	var observed indexapi.TransactionResponse
	var parentFact *indexapi.ParentAction
	var btcTargets []indexapi.ParentBTCTarget
	view := status.LiveView
	if requireBTC || tip.Height > int64(parent.height) {
		facts, err := m.indexClient.NativeParent(ctx, indexapi.NativeParentRequest{
			Expected: status.LiveView, Chain: snChain, ETHHosts: []string{host.String()},
			Parent: indexapi.TransactionBlock{Height: uint64(parent.height), Hash: parent.hash.String()},
		})
		if err != nil {
			return zero, err
		}
		observed = facts.ETHHosts[0].Transaction
		parentFact = &facts.ETHHosts[0].Action
		btcTargets = facts.ETHHosts[0].BTCTargets
		view = facts.View
	} else {
		if err := m.indexClient.Call(ctx, "/v1/xap/transaction", request, &observed); err != nil {
			return zero, err
		}
	}
	if err := observed.Validate(request); err != nil {
		return zero, err
	}
	if observed.HostState == "reverted" {
		return zero, rejectDevXAPCombined("Ethereum source execution reverted")
	}
	if observed.HostState != "mined" || observed.View == nil || !observed.View.Equal(view) ||
		len(observed.Actions) != 1 {
		return zero, indexapi.ErrNotReady
	}
	action := observed.Actions[0]
	if action.State == "rejected" {
		return zero, rejectDevXAPCombined("Ethereum source failed XAP validation")
	}
	if action.State != "accepted" {
		return zero, indexapi.ErrNotReady
	}
	if action.Index != 0 || len(action.Base) == 0 {
		return zero, indexapi.ErrRequest
	}
	return indexedETHSource{
		q:   indexapi.Query{Scope: indexapi.Live, ExpectedView: &view},
		ctx: envelope.Context{Universe: m.target.Universe, Chain: ethChain}, budget: budget, slots: slots,
		host: host, block: *observed.Block, action: action, parentFact: parentFact, btcTargets: btcTargets,
	}, nil
}

// Read the accepted source on the same effective view as the actual
// candidate parent, then compare the output authorized by Ethereum with R.
func (b *BlockChain) indexedETHAnchor(ctx context.Context, parent *blockNode, status indexapi.Status,
	slot devBTCNativeMCandidate) (devBTCNativeMOrigin, error) {
	var zero devBTCNativeMOrigin
	if slot.mode != devETHNativeTMode {
		return zero, indexapi.ErrNotReady
	}
	read, err := b.readIndexedETHSource(ctx, parent, status, slot.host, slot.btcMixed)
	if err != nil {
		return zero, err
	}
	m := b.devBTCNativeM
	snChain, err := envelope.DecodeChainTag(m.target.ExecChain)
	if err != nil {
		return zero, err
	}
	budget, slots, xctx, action := read.budget, read.slots, read.ctx, read.action
	e, err := envelope.Decode(action.Envelope, budget.Bytes)
	if err != nil {
		return zero, err
	}
	var base []byte
	var p envelope.TxID
	private := len(slot.outputs) == 1 && slot.outputs[0].SAssets != nil
	semi := private && slot.outputs[0].SAssets.Mode == wire.PrivacyModeSemi
	if slot.btcMixed {
		if !b.indexedETHBTCEnabled() {
			return zero, ErrDevXAPCombinedDisabled
		}
		route, err := b.indexedETHBTCRoute(status, read)
		if err != nil {
			return zero, err
		}
		tier := txcore.TierTransparent
		if semi {
			tier = txcore.TierAssetHidden
		} else if private {
			tier = txcore.TierFullyHidden
		}
		if !route.HasSN || route.Tier != tier {
			return zero, rejectDevXAPCombined("Ethereum source does not authorize the combined payments")
		}
		base, p = action.Base, route.Source.Hash
	}
	if semi {
		payment, err := txcore.ParseEthereumSemiLocal(action.Envelope, xctx, budget.Bytes)
		if err != nil || !payment.ExportsToSN() {
			return zero, indexapi.ErrRequest
		}
		if !slot.btcMixed {
			base, p, _, err = payment.CanonicalBase(read.host.String(), [20]byte{}, slots, nil, budget.Bytes)
			if err != nil {
				return zero, err
			}
		}
		actual := slot.outputs[0]
		data, err := payment.SatoshiNetSemiPayment(actual.PkScript, budget.Bytes)
		if err != nil {
			return zero, err
		}
		chainSlot, err := xwire.ResolveChainSlot(slots, snChain)
		if err != nil {
			return zero, err
		}
		projected, err := xwire.NewNativeXAPSemiOutput(actual.PkScript, uint32(chainSlot), data, budget.Bytes)
		if err != nil || !equalNativeSpendOutput(projected, actual) {
			return zero, rejectDevXAPCombined("Ethereum source does not authorize the native M Anchor")
		}
	} else if private {
		projection, err := txcore.ParseEthereumLocalFull(e, xctx, budget.Bytes)
		if err != nil || !projection.ExportsToSN() || projection.ExportsToBTC() != slot.btcMixed || m.fullMoveVerifier == nil {
			return zero, indexapi.ErrRequest
		}
		if !slot.btcMixed {
			base, p, _, err = projection.CanonicalBase(read.host.String(), slots, nil, budget.Bytes)
			if err != nil {
				return zero, err
			}
		}
		source := envelope.OutPoint{Hash: p}
		commitment, recovery, _, entries, err := projection.ETHFullAnchorOpening(read.host.String(), source, base, slots, budget.Bytes)
		actual := slot.outputs[0]
		lock, lockErr := wire.ExtractNativeXAPFullLock(actual.PkScript)
		if err != nil || lockErr != nil || commitment != lock || entries != m.fullMoveVerifier.Entries() ||
			!bytes.Equal(recovery, actual.SAssets.Recovery) {
			return zero, rejectDevXAPCombined("Ethereum source does not authorize the native F Anchor")
		}
	} else if !slot.btcMixed {
		base, p, err = txcore.ReconstructEthereumSNTransparentBase(e, xctx, read.host.String(), nil, budget.Bytes)
		if err != nil {
			return zero, indexapi.ErrRequest
		}
	}
	if p.String() != action.TxID || !bytes.Equal(base, action.Base) {
		return zero, indexapi.ErrRequest
	}
	t, err := txcore.DecodeTieredTransfer(e.Data, budget.Bytes)
	if err != nil || len(t.Inputs) != len(action.Inputs) || len(t.Outputs) != len(action.SUTXOIDs) {
		return zero, indexapi.ErrRequest
	}
	spends := make([]wire.OutPoint, len(t.Inputs))
	for i, in := range t.Inputs {
		if in.PreviousOutPoint.String() != action.Inputs[i] {
			return zero, indexapi.ErrChanged
		}
		spends[i] = wire.OutPoint{Hash: chainhash.Hash(in.PreviousOutPoint.Hash), Index: in.PreviousOutPoint.Index}
	}
	var source wire.OutPoint
	vout := 0
	for i, desc := range t.Outputs {
		id := envelope.OutPoint{Hash: p, Index: uint32(i)}
		if id.String() != action.SUTXOIDs[i] {
			return zero, indexapi.ErrChanged
		}
		if desc.SpendChain != snChain {
			if desc.SpendChain != xctx.Chain && !slot.btcMixed {
				return zero, rejectDevXAPCombined("Ethereum source requires a combined registration")
			}
			continue
		}
		if vout >= len(slot.outputs) || !private && !matchesIndexedETHOutput(slot.outputs[vout], desc) {
			return zero, rejectDevXAPCombined("Ethereum source does not authorize the native Anchor outputs")
		}
		// The receipt retains P and the first signed SatoshiNet ordinal.
		// The authenticated registration block owns the actual output vector.
		if vout == 0 {
			source = wire.OutPoint{Hash: chainhash.Hash(p), Index: uint32(i)}
		}
		vout++
	}
	if vout == 0 || vout != len(slot.outputs) {
		return zero, rejectDevXAPCombined("Ethereum source does not authorize the native Anchor outputs")
	}
	o, err := b.readIndexedETHPosition(ctx, read, base)
	if err != nil {
		return zero, err
	}
	o.point, o.spends, o.eth = source, spends, &devETHNativeTOrigin{}
	return o, nil
}

func (b *BlockChain) readIndexedETHPosition(ctx context.Context, read indexedETHSource, base []byte) (devBTCNativeMOrigin, error) {
	var zero devBTCNativeMOrigin
	client := b.devBTCNativeM.indexClient
	request := indexapi.ActionOriginRequest{Query: read.q, TxID: read.action.TxID}
	var origin indexapi.ActionOriginResponse
	var err error
	if read.parentFact != nil {
		origin = read.parentFact.Origin
		err = origin.Validate(request)
	} else {
		origin, err = client.ActionOrigin(ctx, request)
	}
	if err != nil {
		return zero, err
	}
	if origin.System || origin.Chain != read.ctx.Chain || origin.HostTxID != read.host.String() || origin.Block != read.block {
		return zero, indexapi.ErrChanged
	}
	var row indexapi.Action
	var index uint32
	if read.parentFact != nil {
		index, err = read.parentFact.Slot()
		if err == nil {
			row = *read.parentFact.Record
		}
	} else {
		row, index, err = indexapi.ReadAcceptedAction(ctx, client, read.q, origin)
	}
	if err != nil {
		return zero, err
	}
	if !bytes.Equal(row.Base, base) || !bytes.Equal(row.Envelope, read.action.Envelope) {
		return zero, indexapi.ErrChanged
	}
	block, err := chainhash.NewHashFromStr(origin.Block.Hash)
	if err != nil {
		return zero, err
	}
	if ctx.Err() != nil || origin.Block.Height > uint64(^uint32(0)) {
		return zero, indexapi.ErrNotReady
	}
	return devBTCNativeMOrigin{host: read.host, block: *block, height: uint32(origin.Block.Height), slot: index}, nil
}

func matchesIndexedETHOutput(out *wire.TxOut, desc txcore.TieredTransferOutput) bool {
	if out == nil || out.Value != 0 || out.SAssets != nil || desc.Tier != txcore.TierTransparent ||
		!bytes.Equal(out.PkScript, desc.PublicCondition) || len(out.Assets) != len(desc.PublicAssets) {
		return false
	}
	for i, want := range desc.PublicAssets {
		have := out.Assets[i]
		if have.Name != (wire.AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: want.Ticker}) ||
			have.BindingSat != 0 || have.Amount.Value == nil || want.Amount == nil ||
			have.Amount.Precision != int(want.Precision) || have.Amount.Value.Cmp(want.Amount) != 0 {
			return false
		}
	}
	return true
}
