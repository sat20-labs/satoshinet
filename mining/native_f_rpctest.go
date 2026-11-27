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

// ReadRPCTestBTCFAnchor checks the exact owned F registration bytes for the
// private fixture. It checks syntax only; chain approval must authenticate
// the source and, for local F, pin the slot independently.
func ReadRPCTestBTCFAnchor(profile blockchain.DevBTCNativeMConfig, rawR []byte) (*wire.MsgTx, *wire.NativeXAPFrame, chainhash.Hash, error) {
	var noHost chainhash.Hash
	const frameHeaderSize = 6 // Version and 00 FE
	if profile.ArrivalMode != blockchain.DevBTCNativeArrivalF || profile.FirstHeight != rpctestNativeMFirstHeight ||
		profile.TxVersion != wire.TxVersion || profile.Universe == ([32]byte{}) ||
		len(rawR) < frameHeaderSize || len(rawR) > blockchain.MaxBlockBaseSize {
		return nil, nil, noHost, fmt.Errorf("native BTC F proposal requires one bounded stock F transaction")
	}
	raw := bytes.Clone(rawR)
	if raw[4] != wire.TxFlagMarker || raw[5] != byte(wire.NativeXAPBaseForm) {
		return nil, nil, noHost, fmt.Errorf("invalid native BTC F FE transaction")
	}
	var tx wire.MsgTx
	rd := bytes.NewReader(raw)
	if err := tx.Deserialize(rd); err != nil || rd.Len() != 0 || !tx.IsNativeXAP() ||
		tx.Version != profile.TxVersion || len(tx.TxIn) != 1 || len(tx.TxOut) != 1 {
		return nil, nil, noHost, fmt.Errorf("native BTC F requires the exact stock transaction")
	}
	target := wire.NativeXAPContext{Universe: profile.Universe, ExecChain: [2]byte{1, 2}}
	ctx, data, _ := tx.NativeXAPFields()
	in, out := tx.TxIn[0], tx.TxOut[0]
	if ctx != target || len(data) != 0 || tx.LockTime != 0 || tx.IsNativeXAPSemiSpend() ||
		in == nil || in.PreviousOutPoint != (wire.OutPoint{Index: wire.AnchorTxOutIndex}) ||
		in.Sequence != wire.AnchorTxOutIndex || len(in.Witness) != 0 ||
		out == nil || out.Value != 0 || len(out.Assets) != 0 ||
		out.SAssets == nil || out.SAssets.Mode != wire.PrivacyModeFull {
		return nil, nil, noHost, fmt.Errorf("native BTC F requires the exact stock transaction")
	}
	var frame *wire.NativeXAPFrame
	var err error
	switch len(out.PkScript) {
	case 1: // legacy one-byte lock
		_, frame, err = wire.ParseNativeXAPBTCFullBase(raw, target, profile.TxVersion, blockchain.MaxBlockBaseSize)
	case 34: // native commitment lock
		slot := out.SAssets.SpendChain
		if slot > 0xff {
			return nil, nil, noHost, fmt.Errorf("invalid native BTC F FE transaction")
		}
		// This encoded byte is only for a strict reread of the same frame.
		// It does not establish the enrolled slot or select chain policy.
		_, frame, err = wire.ParseNativeXAPBTCFullLocalBase(raw, target, profile.TxVersion, byte(slot), blockchain.MaxBlockBaseSize)
	default:
		return nil, nil, noHost, fmt.Errorf("invalid native BTC F FE transaction")
	}
	if err != nil || frame == nil {
		return nil, nil, noHost, fmt.Errorf("invalid native BTC F FE transaction")
	}
	r := frame.TxID()
	if r == noHost || frame.WitnessID() != r || !bytes.Equal(frame.FullBytes(), raw) {
		return nil, nil, noHost, fmt.Errorf("invalid native BTC F FE transaction")
	}
	if tx.TxHash() != r || tx.WitnessHash() != r {
		return nil, nil, noHost, fmt.Errorf("native BTC F requires the exact stock transaction")
	}
	var encoded bytes.Buffer
	if err := tx.Serialize(&encoded); err != nil || !bytes.Equal(encoded.Bytes(), raw) {
		return nil, nil, noHost, fmt.Errorf("native BTC F transaction was not preserved")
	}
	host, ok := common.DevBTCXAPAscendHint(&tx)
	if !ok || host == noHost {
		return nil, nil, noHost, fmt.Errorf("missing Bitcoin host on native F transaction")
	}
	return &tx, frame, host, nil
}

// BuildRPCTestBTCFProposal assembles the first controlled F candidate on
// the actual ready stock h32 parent. The real chain still owns approval.
func (g *BlkTmplGenerator) BuildRPCTestBTCFProposal(profile blockchain.DevBTCNativeMConfig,
	index *snindexer.IndexerMgr, parent chainhash.Hash, rawR []byte) (*wire.MsgBlock, error) {
	if profile.ArrivalMode != blockchain.DevBTCNativeArrivalF || !g.isRPCTestBTCStock(profile, index, parent) ||
		!g.chain.DevBTCNativeFRegistrationEnabled() {
		return nil, fmt.Errorf("native BTC F proposal requires the isolated stock F profile")
	}
	tx, _, host, err := ReadRPCTestBTCFAnchor(profile, rawR)
	if err != nil {
		return nil, err
	}
	best := g.chain.BestSnapshot()
	if best == nil || best.Hash != parent || best.Height != profile.FirstHeight ||
		!g.chain.POSReady() || !g.chainParams.POSV2Active(best.Height+1) || !index.InternalTipReady(int(best.Height), &parent) {
		return nil, fmt.Errorf("native BTC F proposal requires its ready h32 parent")
	}
	// An empty canonical F receipt is only a duplicate preflight. It says
	// nothing about proof validity or economic readiness of the BTC source.
	scoped, err := g.chain.ReadDevBTCNativeFRegistration(host, profile.Universe, profile.Instance, profile.BitcoinGenesis)
	if err != nil {
		return nil, err
	}
	if scoped == nil || scoped.Mode != blockchain.DevBTCNativeFRegistrationMode || scoped.TipHeight != best.Height ||
		scoped.TipHash != parent.String() || scoped.SourceInstance != profile.Instance || scoped.SourceGenesis != profile.BitcoinGenesis ||
		scoped.Universe != hex.EncodeToString(profile.Universe[:]) || scoped.Registration != nil {
		return nil, fmt.Errorf("native BTC F proposal scope, parent or registration changed")
	}
	seq := index.GetSeqMgr()
	if seq == nil {
		return nil, fmt.Errorf("native BTC F proposal parent sorter is unavailable")
	}
	walletKey, err := stp.GetPubKey()
	if err != nil {
		return nil, err
	}
	local := hex.EncodeToString(walletKey)
	bootstrap, err := seq.POSBootstrap(int(best.Height + 1))
	slot := seq.GetCurrentMiningInfo()
	if err != nil || len(walletKey) != 33 || local != chainidentity.GetBootstrapPubKey() || bootstrap != local ||
		slot == nil || slot.PubKey != local || slot.NodeType != chainidentity.NODE_TYPE_BOOTSTRAP || slot.Father != nil {
		return nil, fmt.Errorf("native BTC F proposal requires the scheduled Bootstrap wallet")
	}
	return g.buildRPCTestNativeMProposal(index, best, seq, local, bootstrap, tx)
}

// BuildRPCTestBTCFPlain assembles a coinbase-only bridge or successor on
// the real scheduled direct Core. The controller checks the h34 F parent.
func (g *BlkTmplGenerator) BuildRPCTestBTCFPlain(profile blockchain.DevBTCNativeMConfig,
	index *snindexer.IndexerMgr, parent chainhash.Hash) (*wire.MsgBlock, error) {
	if profile.ArrivalMode != blockchain.DevBTCNativeArrivalF || !g.isRPCTestBTCStock(profile, index, parent) ||
		!g.chain.DevBTCNativeFRegistrationEnabled() {
		return nil, fmt.Errorf("native BTC F plain proposal requires the isolated stock F profile")
	}
	return g.buildRPCTestBTCPlain(profile, index, parent, "F")
}
