package blockchain

import (
	"context"
	"slices"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func (b *BlockChain) indexedETHBTCEnabled() bool {
	return b.devXAPCombined != nil && !b.DevBTCETHFullCombinedEnabled() && b.devBTCNativeM.indexedETHInbound()
}

func (b *BlockChain) indexedETHBTC(ctx context.Context, parent *blockNode, status indexapi.Status,
	host chainhash.Hash) (devXAPCombinedReceipt, error) {
	var zero devXAPCombinedReceipt
	if !b.indexedETHBTCEnabled() || parent == nil || parent.height+1 < b.devBTCNativeM.firstHeight {
		return zero, ErrDevXAPCombinedDisabled
	}
	read, err := b.readIndexedETHSource(ctx, parent, status, host, true)
	if err != nil {
		return zero, err
	}
	route, err := b.indexedETHBTCRoute(status, read)
	if err != nil {
		return zero, err
	}
	if route.HasSN {
		return zero, rejectDevXAPCombined("Ethereum source requires the native combined registration")
	}
	o, err := b.readIndexedETHPosition(ctx, read, read.action.Base)
	if err != nil {
		return zero, err
	}
	return devXAPCombinedReceipt{ethOrigin: true, originHost: host, originWitness: host,
		originBlock: o.block, originHeight: o.height, originIndex: o.slot,
		xap: wire.OutPoint{Hash: chainhash.Hash(route.Source.Hash), Index: route.Source.Index}}, nil
}

func (b *BlockChain) indexedETHBTCRoute(status indexapi.Status, read indexedETHSource) (txcore.EthereumBTCTransfer, error) {
	var zero txcore.EthereumBTCTransfer
	const btc = uint32(sindexer.DevXAPBTCChain)
	if _, ok := status.LiveView.Tip(btc); !ok {
		return zero, indexapi.ErrInstance
	}
	var genesis string
	for _, source := range status.Identity.Hosts {
		if source.Chain == btc {
			genesis = source.Genesis
			break
		}
	}
	if genesis == "" || genesis != b.devBTCNativeM.btcGenesis {
		return zero, indexapi.ErrInstance
	}
	route, err := txcore.CheckEthereumBTCTransfer(read.action.Envelope, read.action.Base, read.ctx, read.host.String(), read.slots, read.budget.Bytes)
	if err != nil || route.Source.Hash.String() != read.action.TxID {
		return zero, rejectDevXAPCombined("Ethereum source does not authorize canonical BTC metadata")
	}
	if route.Tier != txcore.TierFullyHidden {
		if len(read.btcTargets) != 1 {
			return zero, indexapi.ErrNotReady
		}
		fact := read.btcTargets[0]
		tip, ok := read.q.ExpectedView.Tip(btc)
		if !ok || tip.Height < 0 || fact.Birth.Height > uint64(tip.Height) ||
			!chainindex.ValidHash(fact.Birth.Hash) || fact.Birth.Height == uint64(tip.Height) && fact.Birth.Hash != tip.Hash ||
			fact.Source != route.Source.String() || fact.Target != route.Target.String() ||
			fact.Status != "empty" && fact.Status != "occupied" {
			return zero, indexapi.ErrChanged
		}
		// The valid receipt can either bind or burn this output. The Indexer
		// settles it at the actual slot, after prior registrations in the block.
	} else if len(read.btcTargets) != 0 {
		return zero, indexapi.ErrChanged
	}
	if route.Tier == txcore.TierFullyHidden && b.devBTCNativeM.fullMoveVerifier == nil {
		return zero, ErrDevXAPCombinedDisabled
	}
	if route.Tier == txcore.TierFullyHidden && route.HasSN {
		opt, _ := txcore.EthereumLocalFullMixed.Option()
		pin := b.devBTCNativeM.fManifest.namedFullPins[opt.Relation]
		if pin == ([32]byte{}) {
			return zero, ErrDevXAPCombinedDisabled
		}
		expected := indexapi.Relation{Name: opt.Relation, Fingerprint: indexapi.Hex(pin)}
		if !slices.Contains(status.Identity.Relations, expected) {
			return zero, indexapi.ErrInstance
		}
	}
	if len(route.Inputs) != len(read.action.Inputs) || len(route.Outputs) != len(read.action.SUTXOIDs) {
		return zero, indexapi.ErrRequest
	}
	for i, in := range route.Inputs {
		if in.String() != read.action.Inputs[i] {
			return zero, indexapi.ErrChanged
		}
	}
	for i, id := range route.Outputs {
		if id.String() != read.action.SUTXOIDs[i] {
			return zero, indexapi.ErrChanged
		}
	}
	return route, nil
}

func ethBTCMember(block *wire.MsgBlock) bool {
	for _, tx := range block.Transactions {
		if sindexer.IsDevETHBTCCombinedMetadata(tx) {
			return true
		}
	}
	return false
}

func ethBTCSourceError(err error) error {
	if IsDevXAPCombinedValidationError(err) {
		return err
	}
	return ErrDevXAPCombinedUnavailable
}
