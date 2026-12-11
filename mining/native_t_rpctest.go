//go:build rpctest

package mining

import (
	"bytes"
	"encoding/hex"
	"fmt"

	chainidentity "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/indexer/common"
	snindexer "github.com/sat20-labs/satoshinet/indexer/indexer"
	"github.com/sat20-labs/satoshinet/stp"
	"github.com/sat20-labs/satoshinet/wire"
)

// ReadRPCTestBTCTAnchor validates one literal T fixture frame, not its source.
func ReadRPCTestBTCTAnchor(profile blockchain.DevBTCNativeMConfig, raw []byte) (*wire.MsgTx, *wire.NativeXAPFrame, chainhash.Hash, error) {
	var zero chainhash.Hash
	if profile.ArrivalMode != blockchain.DevBTCNativeArrivalT || profile.FirstHeight != rpctestNativeMFirstHeight ||
		profile.TxVersion != wire.TxVersion || profile.Universe == ([32]byte{}) || len(raw) == 0 || len(raw) > blockchain.MaxBlockBaseSize {
		return nil, nil, zero, fmt.Errorf("native BTC T proposal requires one bounded stock T transaction")
	}
	target := wire.NativeXAPContext{Universe: profile.Universe, ExecChain: [2]byte{1, 2}}
	tx, frame, err := wire.ParseNativeXAPBTCInboundTBase(bytes.Clone(raw), target, profile.TxVersion, blockchain.MaxBlockBaseSize)
	if err != nil || tx == nil || frame == nil || frame.TxID() == zero || frame.WitnessID() != frame.TxID() ||
		!tx.IsNativeXAP() || tx.TxHash() != frame.TxID() || tx.WitnessHash() != frame.WitnessID() || !bytes.Equal(frame.FullBytes(), raw) {
		return nil, nil, zero, fmt.Errorf("invalid native BTC T FE transaction")
	}
	var encoded bytes.Buffer
	if err := tx.Serialize(&encoded); err != nil || !bytes.Equal(encoded.Bytes(), raw) {
		return nil, nil, zero, fmt.Errorf("native BTC T transaction was not preserved")
	}
	host, ok := common.DevBTCXAPAscendHint(tx)
	if !ok || host == zero {
		return nil, nil, zero, fmt.Errorf("missing Bitcoin host on native T transaction")
	}
	return tx, frame, host, nil
}

// BuildRPCTestBTCTProposal assembles only the designated first T candidate.
// The Bootstrap's ordinary approval path must independently read the source.
func (g *BlkTmplGenerator) BuildRPCTestBTCTProposal(profile blockchain.DevBTCNativeMConfig,
	index *snindexer.IndexerMgr, parent chainhash.Hash, raw []byte) (*wire.MsgBlock, error) {
	if profile.ArrivalMode != blockchain.DevBTCNativeArrivalT || !g.isRPCTestBTCStock(profile, index, parent) ||
		!g.chain.DevBTCNativeTRegistrationEnabled() {
		return nil, fmt.Errorf("native BTC T proposal requires the isolated stock T profile")
	}
	tx, _, host, err := ReadRPCTestBTCTAnchor(profile, raw)
	if err != nil {
		return nil, err
	}
	best := g.chain.BestSnapshot()
	if best == nil || best.Hash != parent || best.Height != profile.FirstHeight || !g.chain.POSReady() ||
		!g.chainParams.POSV2Active(best.Height+1) || !index.InternalTipReady(int(best.Height), &parent) {
		return nil, fmt.Errorf("native BTC T proposal requires its ready h32 parent")
	}
	read, err := g.chain.ReadDevBTCNativeTRegistration(host, profile.Universe, profile.Instance, profile.BitcoinGenesis)
	if err != nil {
		return nil, err
	}
	if read == nil || read.Mode != blockchain.DevBTCNativeTRegistrationMode || read.TipHeight != best.Height || read.TipHash != parent.String() ||
		read.SourceInstance != profile.Instance || read.SourceGenesis != profile.BitcoinGenesis || read.Universe != hex.EncodeToString(profile.Universe[:]) ||
		read.Registration != nil {
		return nil, fmt.Errorf("native BTC T proposal scope, parent or registration changed")
	}
	seq := index.GetSeqMgr()
	if seq == nil {
		return nil, fmt.Errorf("native BTC T proposal parent sorter is unavailable")
	}
	key, err := stp.GetPubKey()
	if err != nil {
		return nil, err
	}
	local := hex.EncodeToString(key)
	bootstrap, err := seq.POSBootstrap(int(best.Height + 1))
	slot := seq.GetCurrentMiningInfo()
	if err != nil || len(key) != 33 || local != chainidentity.GetBootstrapPubKey() || local != bootstrap || slot == nil ||
		slot.PubKey != local || slot.NodeType != chainidentity.NODE_TYPE_BOOTSTRAP || slot.Father != nil {
		return nil, fmt.Errorf("native BTC T proposal requires the scheduled Bootstrap wallet")
	}
	return g.buildRPCTestNativeMProposal(index, best, seq, local, bootstrap, tx)
}

func (g *BlkTmplGenerator) BuildRPCTestBTCTPlain(profile blockchain.DevBTCNativeMConfig,
	index *snindexer.IndexerMgr, parent chainhash.Hash) (*wire.MsgBlock, error) {
	if profile.ArrivalMode != blockchain.DevBTCNativeArrivalT || !g.isRPCTestBTCStock(profile, index, parent) ||
		!g.chain.DevBTCNativeTRegistrationEnabled() {
		return nil, fmt.Errorf("native BTC T plain proposal requires the isolated stock T profile")
	}
	return g.buildRPCTestBTCPlain(profile, index, parent, "T")
}

// BuildRPCTestBTCTDescend delegates to the stock zero native-fee proposal
// builder. The separately named chain entry must independently authenticate
// the spend before Bootstrap signs or stores anything.
func (g *BlkTmplGenerator) BuildRPCTestBTCTDescend(profile blockchain.DevBTCNativeMConfig,
	index *snindexer.IndexerMgr, parent, R chainhash.Hash, raw []byte) (*wire.MsgBlock, error) {
	return g.buildRPCTestBTCTDescend(profile, index, parent, R, raw, false)
}

func (g *BlkTmplGenerator) BuildRPCTestBTCTETHDescend(profile blockchain.DevBTCNativeMConfig,
	index *snindexer.IndexerMgr, parent, R chainhash.Hash, raw []byte) (*wire.MsgBlock, error) {
	return g.buildRPCTestBTCTDescend(profile, index, parent, R, raw, true)
}

func (g *BlkTmplGenerator) buildRPCTestBTCTDescend(profile blockchain.DevBTCNativeMConfig,
	index *snindexer.IndexerMgr, parent, R chainhash.Hash, raw []byte, eth bool) (*wire.MsgBlock, error) {
	if profile.ArrivalMode != blockchain.DevBTCNativeArrivalT || !g.isRPCTestBTCStock(profile, index, parent) ||
		(profile.EthereumGenesis != "") != eth || len(raw) == 0 || len(raw) > 32<<10 ||
		(eth && !g.chain.DevBTCNativeTETHD3ArchiveEnabled()) || (!eth && !g.chain.DevBTCNativeTD3ArchiveEnabled()) {
		return nil, fmt.Errorf("native T D3 proposal requires the isolated stock T profile")
	}
	ctx := wire.NativeXAPContext{Universe: profile.Universe, ExecChain: [2]byte{1, 2}}
	tx, frame, err := wire.ParseNativeXAPTransparentFull(bytes.Clone(raw), ctx, profile.TxVersion, 32<<10)
	if err != nil || len(tx.TxIn) != 1 || tx.TxIn[0].PreviousOutPoint != (wire.OutPoint{Hash: R}) ||
		!bytes.Equal(frame.FullBytes(), raw) || len(tx.TxOut) != 1 || tx.TxOut[0].Value != 0 {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	if eth {
		exports, _, err := common.ClassifyNativeXAPDescends(tx, nil)
		if err != nil || len(exports) != 1 || exports[0].Vout != 0 || exports[0].Mode != 0 ||
			exports[0].Descend.Destination != common.DevXAPETHChain {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
		pay := exports[0].Descend.PayScript
		if len(pay) != 21 || pay[0] != 0x01 || [20]byte(pay[1:]) == ([20]byte{}) {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
	} else if err := blockchain.CheckRPCTestBTCTD3Shape(tx); err != nil {
		return nil, err
	}
	best := g.chain.BestSnapshot()
	if best == nil || best.Height != profile.FirstHeight+2 || best.Hash != parent || !g.chain.POSReady() ||
		!index.InternalTipReady(int(best.Height), &parent) {
		return nil, fmt.Errorf("native T D3 requires the ready stock parent")
	}
	seq := index.GetSeqMgr()
	key, err := stp.GetPubKey()
	if err != nil || len(key) != 33 || seq == nil {
		return nil, fmt.Errorf("native T D3 lacks the actual proposer wallet or sorter")
	}
	local := hex.EncodeToString(key)
	bootstrap, err := seq.POSBootstrap(int(best.Height + 1))
	slot := seq.GetCurrentMiningInfo()
	if err != nil || local != bootstrap || local != chainidentity.GetBootstrapPubKey() || slot == nil ||
		slot.PubKey != local || slot.NodeType != chainidentity.NODE_TYPE_BOOTSTRAP || slot.Father != nil {
		return nil, fmt.Errorf("native T D3 requires the scheduled Bootstrap wallet")
	}
	return g.buildRPCTestNativeMProposal(index, best, seq, local, bootstrap, tx)
}

// BuildRPCTestBTCTD3Child constructs only the actual Core's stock plain
// proposal on the committed D3. It leaves the old T/F/M h32/h34 builder alone.
func (g *BlkTmplGenerator) BuildRPCTestBTCTD3Child(profile blockchain.DevBTCNativeMConfig,
	index *snindexer.IndexerMgr, parent, N chainhash.Hash) (*wire.MsgBlock, error) {
	return g.buildRPCTestBTCTD3Child(profile, index, parent, N, false)
}

func (g *BlkTmplGenerator) BuildRPCTestBTCTETHD3Child(profile blockchain.DevBTCNativeMConfig,
	index *snindexer.IndexerMgr, parent, N chainhash.Hash) (*wire.MsgBlock, error) {
	return g.buildRPCTestBTCTD3Child(profile, index, parent, N, true)
}

func (g *BlkTmplGenerator) buildRPCTestBTCTD3Child(profile blockchain.DevBTCNativeMConfig,
	index *snindexer.IndexerMgr, parent, N chainhash.Hash, eth bool) (*wire.MsgBlock, error) {
	if profile.ArrivalMode != blockchain.DevBTCNativeArrivalT || !g.isRPCTestBTCStock(profile, index, parent) ||
		(profile.EthereumGenesis != "") != eth ||
		(eth && !g.chain.DevBTCNativeTETHD3ArchiveEnabled()) || (!eth && !g.chain.DevBTCNativeTD3ArchiveEnabled()) {
		return nil, fmt.Errorf("native T D3 child requires the isolated stock T profile")
	}
	best := g.chain.BestSnapshot()
	if best == nil || best.Height != profile.FirstHeight+3 || best.Hash != parent || !g.chain.POSReady() ||
		!index.InternalTipReady(int(best.Height), &parent) {
		return nil, fmt.Errorf("native T D3 child requires its ready current parent")
	}
	readArchive, mode := g.chain.ReadDevBTCNativeTD3Archive, blockchain.DevBTCNativeTD3ArchiveMode
	if eth {
		readArchive, mode = g.chain.ReadDevBTCNativeTETHD3Archive, blockchain.DevBTCNativeTETHD3ArchiveMode
	}
	read, err := readArchive(N, profile.Universe, profile.Instance, profile.BitcoinGenesis)
	if err != nil || read == nil || read.Mode != mode ||
		read.Height != best.Height || read.BlockHash != parent.String() || read.TxID != N.String() || read.ConfirmationBlockHash != "" {
		return nil, fmt.Errorf("native T D3 child requires the committed D3 without a child")
	}
	seq := index.GetSeqMgr()
	key, err := stp.GetPubKey()
	if err != nil || len(key) != 33 || seq == nil {
		return nil, fmt.Errorf("native T D3 child lacks the actual Core wallet or sorter")
	}
	local := hex.EncodeToString(key)
	bootstrap, err := seq.POSBootstrap(int(best.Height + 1))
	slot := seq.GetCurrentMiningInfo()
	if err != nil || bootstrap != chainidentity.GetBootstrapPubKey() || local != chainidentity.GetCoreNodePubKey() ||
		slot == nil || slot != seq.GetMiningInfo(local) || slot.PubKey != local ||
		slot.NodeType != chainidentity.NODE_TYPE_CORE || slot.Father == nil || slot.Father.PubKey != bootstrap {
		return nil, fmt.Errorf("native T D3 child requires the scheduled direct Core")
	}
	return g.buildRPCTestNativeMProposal(index, best, seq, local, bootstrap, nil)
}
