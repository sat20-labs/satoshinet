//go:build rpctest

package mining

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"

	chainidentity "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	common "github.com/sat20-labs/satoshinet/indexer/common"
	snindexer "github.com/sat20-labs/satoshinet/indexer/indexer"
	"github.com/sat20-labs/satoshinet/stp"
	"github.com/sat20-labs/satoshinet/wire"
)

// ReadRPCTestETHNativeTMember returns the only literal member for the given
// named stock phase. It never establishes source or block acceptance.
func ReadRPCTestETHNativeTMember(profile blockchain.DevBTCNativeMConfig, height int32,
	raw []byte) (*wire.MsgTx, chainhash.Hash, chainhash.Hash, error) {
	var zero chainhash.Hash
	fail := func() (*wire.MsgTx, chainhash.Hash, chainhash.Hash, error) {
		return nil, zero, zero, fmt.Errorf("invalid ETH T paired fixture member")
	}
	if profile.ArrivalMode != blockchain.DevETHNativeArrivalT || profile.FirstHeight != rpctestNativeMFirstHeight ||
		profile.EthereumSourceGenesis == "" || profile.EthereumGenesis != "" || profile.TxVersion != wire.TxVersion ||
		profile.Universe == ([32]byte{}) || len(raw) == 0 || len(raw) > blockchain.MaxBlockBaseSize {
		return fail()
	}
	var tx *wire.MsgTx
	var host chainhash.Hash
	switch height {
	case rpctestNativeMFirstHeight + 1:
		r := bytes.NewReader(raw)
		tx = &wire.MsgTx{}
		if err := tx.Deserialize(r); err != nil || r.Len() != 0 || !common.IsDevBTCETHCombinedMetadata(tx) {
			return fail()
		}
		var ok bool
		if host, ok = common.DevBTCXAPAscendHint(tx); !ok {
			return fail()
		}
	case rpctestNativeMFirstHeight + 3:
		target := wire.NativeXAPContext{Universe: profile.Universe, ExecChain: [2]byte{1, 2}}
		var frame *wire.NativeXAPFrame
		var err error
		tx, frame, err = wire.ParseNativeXAPETHInboundTBase(raw, target, profile.TxVersion, blockchain.MaxBlockBaseSize)
		if err != nil || frame == nil || frame.TxID() != tx.TxHash() || frame.WitnessID() != tx.WitnessHash() ||
			!common.IsDevETHNativeTAnchorForLegacyIndex(tx) {
			return fail()
		}
		var ok bool
		if host, ok = common.DevETHXAPAscendHint(tx); !ok {
			return fail()
		}
	default:
		return fail()
	}
	id := tx.TxHash()
	var canonical bytes.Buffer
	if host == zero || id == zero || id != tx.WitnessHash() || tx.Serialize(&canonical) != nil ||
		!bytes.Equal(canonical.Bytes(), raw) {
		return fail()
	}
	return tx, id, host, nil
}

func (g *BlkTmplGenerator) ethNativeTPairParent(profile blockchain.DevBTCNativeMConfig,
	index *snindexer.IndexerMgr, parent chainhash.Hash) (*blockchain.BestState, *common.MiningSequenceMgr, error) {
	if profile.ArrivalMode != blockchain.DevETHNativeArrivalT || profile.EthereumSourceGenesis == "" ||
		!g.isRPCTestBTCStock(profile, index, parent) || !g.chain.DevETHNativeTRegistrationEnabled() {
		return nil, nil, fmt.Errorf("ETH native T proposal requires the named stock paired chain")
	}
	best := g.chain.BestSnapshot()
	if best == nil || best.Hash != parent || !g.chain.POSReady() || !index.InternalTipReady(int(best.Height), &parent) {
		return nil, nil, fmt.Errorf("ETH native T proposal requires the actual ready parent")
	}
	seq := index.GetSeqMgr()
	if seq == nil {
		return nil, nil, fmt.Errorf("ETH native T proposal requires the actual stock sorter")
	}
	return best, seq, nil
}

// BuildRPCTestETHNativeTProposal only builds the stock work. The existing
// Bootstrap approval and Core intake independently recheck the source.
func (g *BlkTmplGenerator) BuildRPCTestETHNativeTProposal(profile blockchain.DevBTCNativeMConfig,
	index *snindexer.IndexerMgr, parent chainhash.Hash, raw []byte) (*wire.MsgBlock, error) {
	best, seq, err := g.ethNativeTPairParent(profile, index, parent)
	if err != nil {
		return nil, err
	}
	member, _, _, err := ReadRPCTestETHNativeTMember(profile, best.Height+1, raw)
	if err != nil {
		return nil, err
	}
	key, err := stp.GetPubKey()
	if err != nil {
		return nil, err
	}
	local := hex.EncodeToString(key)
	boot, err := seq.POSBootstrap(int(best.Height + 1))
	slot := seq.GetCurrentMiningInfo()
	if err != nil || local != chainidentity.GetBootstrapPubKey() || local != boot || slot == nil ||
		slot.PubKey != local || slot.NodeType != chainidentity.NODE_TYPE_BOOTSTRAP || slot.Father != nil {
		return nil, fmt.Errorf("ETH native T proposal requires the scheduled Bootstrap")
	}
	return g.buildRPCTestNativeMProposal(index, best, seq, local, boot, member)
}

func (g *BlkTmplGenerator) BuildRPCTestETHNativeTPlain(profile blockchain.DevBTCNativeMConfig,
	index *snindexer.IndexerMgr, parent chainhash.Hash) (*wire.MsgBlock, error) {
	best, seq, err := g.ethNativeTPairParent(profile, index, parent)
	if err != nil {
		return nil, err
	}
	height := best.Height + 1
	if height != rpctestNativeMFirstHeight && height != rpctestNativeMFirstHeight+2 && height != rpctestNativeMFirstHeight+4 {
		return nil, fmt.Errorf("ETH native T plain proposal is outside its stock phases")
	}
	key, err := stp.GetPubKey()
	if err != nil {
		return nil, err
	}
	local := hex.EncodeToString(key)
	boot, err := seq.POSBootstrap(int(height))
	slot := seq.GetCurrentMiningInfo()
	if err != nil || local != chainidentity.GetCoreNodePubKey() || boot != chainidentity.GetBootstrapPubKey() ||
		slot == nil || slot.PubKey != local || slot.NodeType != chainidentity.NODE_TYPE_CORE ||
		slot.Father == nil || slot.Father.PubKey != boot {
		return nil, fmt.Errorf("ETH native T plain proposal requires the scheduled direct Core")
	}
	return g.buildRPCTestNativeMProposal(index, best, seq, local, boot, nil)
}

// BuildRPCTestETHTLocalProposal wraps the actual fully signed ordinary native
// member. Its native fee comes from the current parent, not a caller number
// or the XAP fee. Approval independently runs the complete at-P36 checks.
func (g *BlkTmplGenerator) BuildRPCTestETHTLocalProposal(ctx context.Context, profile blockchain.DevBTCNativeMConfig,
	index *snindexer.IndexerMgr, parent, id chainhash.Hash, raw []byte) (*wire.MsgBlock, error) {

	best, seq, err := g.ethNativeTPairParent(profile, index, parent)
	if err != nil {
		return nil, err
	}
	height := best.Height + 1
	if ctx == nil || height != rpctestNativeMFirstHeight+5 || id == (chainhash.Hash{}) ||
		len(raw) == 0 || len(raw) > 32<<10 {
		return nil, fmt.Errorf("ETH T local spend requires its exact scheduled parent and literal signed Full")
	}
	localQuote, ok := any(g.chain).(interface {
		QuoteDevETHTLocalSats(context.Context, chainhash.Hash, chainhash.Hash, []byte) (int64, error)
	})
	if !ok {
		return nil, fmt.Errorf("ETH T local spend is unavailable on this build")
	}
	owned := bytes.Clone(raw)
	fee, err := localQuote.QuoteDevETHTLocalSats(ctx, parent, id, owned)
	if err != nil || fee <= 0 {
		return nil, fmt.Errorf("ETH T local spend requires a positive actual sats fee: %v", err)
	}
	nativeContext := wire.NativeXAPContext{Universe: profile.Universe, ExecChain: [2]byte{1, 2}}
	member, frame, err := wire.ParseNativeXAPTransparentFull(owned, nativeContext, profile.TxVersion, 32<<10)
	if err != nil || frame.TxID() != id || !bytes.Equal(frame.FullBytes(), owned) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	key, err := stp.GetPubKey()
	if err != nil {
		return nil, err
	}
	local := hex.EncodeToString(key)
	bootstrap, err := seq.POSBootstrap(int(height))
	slot, role := seq.GetCurrentMiningInfo(), seq.GetMiningInfo(local)
	if err != nil || local != chainidentity.GetBootstrapPubKey() || local != bootstrap ||
		slot == nil || role == nil || slot.PubKey != local || slot.Father != nil ||
		slot.NodeType != chainidentity.NODE_TYPE_BOOTSTRAP || role.Father != nil ||
		role.NodeType != chainidentity.NODE_TYPE_BOOTSTRAP || g.chain.BestSnapshot() != best {
		return nil, fmt.Errorf("ETH T local proposal requires the actual scheduled stock Bootstrap wallet")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return g.buildRPCTestNativeStock(index, best, seq, local, bootstrap, member, fee, true)
}
