//go:build rpctest

package mining

import (
	"bytes"
	"encoding/hex"
	"fmt"

	chainidentity "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	snindexer "github.com/sat20-labs/satoshinet/indexer/indexer"
	"github.com/sat20-labs/satoshinet/stp"
	"github.com/sat20-labs/satoshinet/wire"
)

const (
	RPCTestBTCETHFullRegHeight   = rpctestNativeMFirstHeight + 3
	RPCTestBTCETHFullChildHeight = RPCTestBTCETHFullRegHeight + 1
)

// ReadRPCTestBTCETHFullStock parses exactly one ordinary witnessless R
// carrier. It neither decides F nor authorizes the original.
func ReadRPCTestBTCETHFullStock(raw []byte) (*wire.MsgTx, chainhash.Hash, chainhash.Hash, error) {
	var zero chainhash.Hash
	fail := func() (*wire.MsgTx, chainhash.Hash, chainhash.Hash, error) {
		return nil, zero, zero, fmt.Errorf("invalid stock BTC to ETH F registration member")
	}
	if len(raw) == 0 || len(raw) > blockchain.MaxBlockBaseSize {
		return fail()
	}
	var tx wire.MsgTx
	rd := bytes.NewReader(raw)
	if tx.Deserialize(rd) != nil || rd.Len() != 0 {
		return fail()
	}
	h, ok := blockchain.DevBTCETHFullStockMember(&tx)
	r := tx.TxHash()
	var canonical bytes.Buffer
	if !ok || r == zero || r != tx.WitnessHash() || tx.Serialize(&canonical) != nil || !bytes.Equal(canonical.Bytes(), raw) {
		return fail()
	}
	return &tx, r, h, nil
}

// BuildRPCTestBTCETHFullStock assembles the genuine stock PoS work. A
// successful assembly is not source acceptance; the two nodes both prove
// the h35 member independently on their actual h34 parent.
func (g *BlkTmplGenerator) BuildRPCTestBTCETHFullStock(cfg *blockchain.DevXAPCombinedRegistrationConfig,
	index *snindexer.IndexerMgr, parent chainhash.Hash, raw []byte) (*wire.MsgBlock, error) {
	if g == nil || g.chain == nil || index == nil || g.policy == nil || g.policy.ContractResultBuilder == nil ||
		g.timeSource == nil || g.coinbaseSigner == nil || !g.chain.MatchDevBTCETHFullCombined(cfg) {
		return nil, fmt.Errorf("proposal requires the exact named BTC to ETH F chain")
	}
	best := g.chain.BestSnapshot()
	if best == nil || best.Hash != parent || !g.chain.POSReady() || !index.InternalTipReady(int(best.Height), &parent) {
		return nil, fmt.Errorf("BTC to ETH F stock parent is not ready")
	}
	var member *wire.MsgTx
	height := best.Height + 1
	bootstrapSlot := false
	switch height {
	case rpctestNativeMFirstHeight, rpctestNativeMFirstHeight + 2, RPCTestBTCETHFullChildHeight:
		if len(raw) != 0 {
			return nil, fmt.Errorf("BTC to ETH F Core plain phase cannot include a member")
		}
	case rpctestNativeMFirstHeight + 1:
		if len(raw) != 0 {
			return nil, fmt.Errorf("BTC to ETH F Bootstrap bridge must be plain")
		}
		bootstrapSlot = true
	case RPCTestBTCETHFullRegHeight:
		parsed, _, _, err := ReadRPCTestBTCETHFullStock(raw)
		if err != nil {
			return nil, err
		}
		member, bootstrapSlot = parsed, true
	default:
		return nil, fmt.Errorf("outside the controlled BTC to ETH F stock phases")
	}

	seq := index.GetSeqMgr()
	key, err := stp.GetPubKey()
	if err != nil || len(key) != 33 || seq == nil {
		return nil, fmt.Errorf("BTC to ETH F wallet or stock sorter is unavailable")
	}
	local := hex.EncodeToString(key)
	bootstrap, err := seq.POSBootstrap(int(height))
	slot := seq.GetCurrentMiningInfo()
	if err != nil || bootstrap != chainidentity.GetBootstrapPubKey() || slot == nil || slot.PubKey != local {
		return nil, fmt.Errorf("BTC to ETH F stock proposer identity is unavailable")
	}
	if bootstrapSlot {
		if local != bootstrap || slot.NodeType != chainidentity.NODE_TYPE_BOOTSTRAP || slot.Father != nil {
			return nil, fmt.Errorf("BTC to ETH F member or bridge requires the scheduled Bootstrap")
		}
	} else if local != chainidentity.GetCoreNodePubKey() || slot.NodeType != chainidentity.NODE_TYPE_CORE ||
		slot.Father == nil || slot.Father.PubKey != bootstrap {
		return nil, fmt.Errorf("BTC to ETH F plain work requires the scheduled Core")
	}
	return g.buildRPCTestNativeMProposal(index, best, seq, local, bootstrap, member)
}

