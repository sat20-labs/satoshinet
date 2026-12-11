//go:build rpctest

package mining

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"math"

	chainidentity "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcec/schnorr"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	contractapi "github.com/sat20-labs/satoshinet/contract"
	"github.com/sat20-labs/satoshinet/indexer/common"
	snindexer "github.com/sat20-labs/satoshinet/indexer/indexer"
	"github.com/sat20-labs/satoshinet/stp"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

const rpctestNativeMFirstHeight int32 = 32

// BuildRPCTestBTCNativeMProposal builds exactly one detached coinbase+R
// proposal on the caller's expected canonical parent. The caller supplies the
// same actual compiling index used by the local chain. This first fixture
// shape is for the currently scheduled Bootstrap itself, not a substitute.
// It does not read the BTC proof, approve the block, or register the output.
func (g *BlkTmplGenerator) BuildRPCTestBTCNativeMProposal(profile blockchain.DevBTCNativeMConfig,
	index *snindexer.IndexerMgr, parent chainhash.Hash, rawR []byte) (*wire.MsgBlock, error) {

	if err := g.checkRPCTestNativeMProfile(profile, index, parent); err != nil {
		return nil, err
	}
	if len(rawR) == 0 || len(rawR) > blockchain.MaxBlockBaseSize {
		return nil, fmt.Errorf("native BTC M proposal requires one bounded FE transaction")
	}
	raw := bytes.Clone(rawR)
	tx, frame, err := profile.ParseRPCTestNativeMAnchor(raw, blockchain.MaxBlockBaseSize)
	if err != nil || frame.TxID() == (chainhash.Hash{}) || frame.TxID() != frame.WitnessID() ||
		!bytes.Equal(frame.FullBytes(), raw) {
		return nil, fmt.Errorf("invalid native BTC M FE transaction")
	}
	host, ok := common.DevBTCXAPAscendHint(tx)
	if !ok || host == (chainhash.Hash{}) {
		return nil, fmt.Errorf("missing Bitcoin host on native M transaction")
	}
	script := tx.TxOut[0].PkScript
	if !txscript.IsPayToTaproot(script) {
		return nil, fmt.Errorf("native BTC M transaction requires a Taproot receiver")
	}
	_, program, err := txscript.ExtractWitnessProgramInfo(script)
	if err != nil {
		return nil, err
	}
	if _, err := schnorr.ParsePubKey(program); err != nil {
		return nil, fmt.Errorf("invalid native BTC M Taproot receiver")
	}

	best := g.chain.BestSnapshot()
	if best == nil || best.Hash != parent || best.Height < 0 || best.Height == math.MaxInt32 ||
		!g.chain.POSReady() || !index.InternalTipReady(int(best.Height), &parent) {
		return nil, fmt.Errorf("native BTC M proposal parent is not ready")
	}
	height := best.Height + 1
	if !g.chainParams.POSV2Active(height) {
		return nil, fmt.Errorf("native BTC M proposal requires active PoS v2")
	}
	// This local snapshot proves the actual chain enabled this source scope.
	// A null registration is only a duplicate preflight, not a BTC verdict.
	scoped, err := g.chain.ReadDevBTCNativeMRegistration(host)
	if err != nil {
		return nil, err
	}
	if scoped == nil || scoped.TipHeight != best.Height || scoped.TipHash != parent.String() ||
		scoped.SourceInstance != profile.Instance || scoped.SourceGenesis != profile.BitcoinGenesis ||
		scoped.Universe != hex.EncodeToString(profile.Universe[:]) || scoped.Registration != nil {
		return nil, fmt.Errorf("native BTC M proposal scope, parent or registration changed")
	}

	seq := index.GetSeqMgr()
	if seq == nil {
		return nil, fmt.Errorf("native BTC M proposal parent sorter is unavailable")
	}
	walletKey, err := stp.GetPubKey()
	if err != nil {
		return nil, err
	}
	local := hex.EncodeToString(walletKey)
	bootstrap, err := seq.POSBootstrap(int(height))
	slot := seq.GetCurrentMiningInfo()
	if err != nil || local == "" || local != chainidentity.GetBootstrapPubKey() ||
		bootstrap != local || slot == nil || slot.PubKey != local {
		return nil, fmt.Errorf("native BTC M proposal requires the scheduled Bootstrap wallet")
	}
	return g.buildRPCTestNativeMProposal(index, best, seq, local, bootstrap, tx)
}

// BuildRPCTestBTCNativeMPlainProposal constructs the stock bridge at 32 or
// the stock successor at 34, on the currently scheduled direct Core's wallet.
// The private controller owns authenticating the latter's native M parent.
// The returned block is only a proposal, without Bootstrap approval.
func (g *BlkTmplGenerator) BuildRPCTestBTCNativeMPlainProposal(profile blockchain.DevBTCNativeMConfig,
	index *snindexer.IndexerMgr, parent chainhash.Hash) (*wire.MsgBlock, error) {

	if err := g.checkRPCTestNativeMProfile(profile, index, parent); err != nil {
		return nil, err
	}
	return g.buildRPCTestBTCPlain(profile, index, parent, "M")
}

// The ordinary coinbase-only template is identical for the isolated M and
// F controllers. Their separate named entry points check the lane first.
func (g *BlkTmplGenerator) buildRPCTestBTCPlain(profile blockchain.DevBTCNativeMConfig,
	index *snindexer.IndexerMgr, parent chainhash.Hash, tier string) (*wire.MsgBlock, error) {
	best := g.chain.BestSnapshot()
	if best == nil || best.Hash != parent ||
		(best.Height != profile.FirstHeight-1 && best.Height != profile.FirstHeight+1 &&
			!(best.Height == profile.FirstHeight+3 && (tier == "T" || tier == "F") && g.chain.IndexedNativeSpendEnabled() && profile.EthereumGenesis == "")) ||
		!g.chain.POSReady() || !index.InternalTipReady(int(best.Height), &parent) {
		return nil, fmt.Errorf("native BTC %s plain proposal requires its exact ready stock parent", tier)
	}
	seq := index.GetSeqMgr()
	if seq == nil {
		return nil, fmt.Errorf("native BTC %s plain proposal parent sorter is unavailable", tier)
	}
	walletKey, err := stp.GetPubKey()
	if err != nil {
		return nil, err
	}
	local := hex.EncodeToString(walletKey)
	bootstrap, err := seq.POSBootstrap(int(best.Height + 1))
	slot := seq.GetCurrentMiningInfo()
	if err != nil || len(walletKey) != 33 || local != chainidentity.GetCoreNodePubKey() ||
		bootstrap != chainidentity.GetBootstrapPubKey() || slot == nil || slot.PubKey != local ||
		slot.NodeType != chainidentity.NODE_TYPE_CORE || slot.Father == nil || slot.Father.PubKey != bootstrap {
		return nil, fmt.Errorf("native BTC %s plain proposal requires the scheduled direct Core wallet", tier)
	}
	return g.buildRPCTestNativeMProposal(index, best, seq, local, bootstrap, nil)
}

func (g *BlkTmplGenerator) checkRPCTestNativeMProfile(profile blockchain.DevBTCNativeMConfig,
	index *snindexer.IndexerMgr, parent chainhash.Hash) error {
	if profile.ArrivalMode != blockchain.DevBTCNativeArrivalM || !g.isRPCTestBTCStock(profile, index, parent) {
		return fmt.Errorf("native BTC M proposal requires the isolated stock RegNet profile")
	}
	if profile.RPCTestNativeMHasExplicitSlot() && !g.chain.MatchesRPCTestNativeMConfig(profile) {
		return fmt.Errorf("native BTC M explicit-slot proposal requires the node's verified profile")
	}
	return nil
}

func (g *BlkTmplGenerator) isRPCTestBTCStock(profile blockchain.DevBTCNativeMConfig,
	index *snindexer.IndexerMgr, parent chainhash.Hash) bool {
	return g != nil && g.chain != nil && g.policy != nil && g.policy.ContractResultBuilder != nil &&
		g.timeSource != nil && g.coinbaseSigner != nil && g.chainParams != nil && index != nil &&
		g.chainParams.Net == wire.RegNet && g.chainParams.GenesisHash != nil &&
		chaincfg.RegressionNetParams.GenesisHash != nil &&
		*g.chainParams.GenesisHash == *chaincfg.RegressionNetParams.GenesisHash &&
		g.chainParams.POSV2Height == rpctestNativeMFirstHeight && profile.FirstHeight == rpctestNativeMFirstHeight &&
		profile.TxVersion == wire.TxVersion && profile.Universe != ([32]byte{}) && profile.Instance != "" &&
		profile.BitcoinGenesis != "" && parent != (chainhash.Hash{})
}

func (g *BlkTmplGenerator) buildRPCTestNativeMProposal(index *snindexer.IndexerMgr, best *blockchain.BestState,
	seq *common.MiningSequenceMgr, local, bootstrap string, member *wire.MsgTx) (*wire.MsgBlock, error) {

	return g.buildRPCTestNativeMWithFee(index, best, seq, local, bootstrap, member, 0)
}

// BuildRPCTestNativeMToTProposal assembles the actual stock h35 Bootstrap
// proposal around the exact signed FF supplied by the controlled owner.
func (g *BlkTmplGenerator) BuildRPCTestNativeMToTProposal(ctx context.Context, profile blockchain.DevBTCNativeMConfig,
	index *snindexer.IndexerMgr, parent, host, registration chainhash.Hash, raw []byte) (*wire.MsgBlock, error) {
	if err := g.checkRPCTestNativeMProfile(profile, index, parent); err != nil {
		return nil, err
	}
	best := g.chain.BestSnapshot()
	if best == nil || best.Hash != parent || best.Height != rpctestNativeMFirstHeight+2 ||
		!g.chain.POSReady() || !index.InternalTipReady(int(best.Height), &parent) || ctx == nil ||
		len(raw) == 0 || len(raw) > 32<<10 {
		return nil, fmt.Errorf("native M to T proposal requires its exact live parent")
	}
	quote, ok := any(g.chain).(interface {
		QuoteDevNativeMToTSats(context.Context, int32, chainhash.Hash, chainhash.Hash, chainhash.Hash, []byte) (int64, error)
	})
	if !ok {
		return nil, fmt.Errorf("native M to T proposal is unavailable on this build")
	}
	actual := bytes.Clone(raw)
	fee, err := quote.QuoteDevNativeMToTSats(ctx, best.Height, parent, host, registration, actual)
	if err != nil {
		return nil, fmt.Errorf("native M to T actual sats fee is unavailable: %w", err)
	}
	if fee <= 0 {
		return nil, fmt.Errorf("native M to T requires a positive actual sats fee")
	}
	var member wire.MsgTx
	if err := member.DeserializeBytes(actual); err != nil || !member.IsNativeXAPSemiSpend() {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	seq := index.GetSeqMgr()
	wallet, err := stp.GetPubKey()
	if err != nil || seq == nil || len(wallet) != 33 {
		return nil, fmt.Errorf("native M to T proposer wallet or sorter is unavailable")
	}
	local := hex.EncodeToString(wallet)
	bootstrap, err := seq.POSBootstrap(int(best.Height + 1))
	slot, role := seq.GetCurrentMiningInfo(), seq.GetMiningInfo(local)
	if err != nil || bootstrap != local || local != chainidentity.GetBootstrapPubKey() || slot == nil ||
		slot.PubKey != local || role == nil || role.NodeType != chainidentity.NODE_TYPE_BOOTSTRAP || role.Father != nil {
		return nil, fmt.Errorf("native M to T requires the scheduled Bootstrap proposal")
	}
	return g.buildRPCTestNativeMWithFee(index, best, seq, local, bootstrap, &member, fee)
}

func (g *BlkTmplGenerator) buildRPCTestNativeMWithFee(index *snindexer.IndexerMgr, best *blockchain.BestState,
	seq *common.MiningSequenceMgr, local, bootstrap string, member *wire.MsgTx, satsFee int64) (*wire.MsgBlock, error) {
	return g.buildRPCTestNativeStock(index, best, seq, local, bootstrap, member, satsFee, false)
}

// Only the paired local T wrapper can opt into the ordinary two-input
// positive-fee member. Old call sites retain the exact M proof guard.
func (g *BlkTmplGenerator) buildRPCTestNativeStock(index *snindexer.IndexerMgr, best *blockchain.BestState,
	seq *common.MiningSequenceMgr, local, bootstrap string, member *wire.MsgTx, satsFee int64,
	ethLocal bool) (*wire.MsgBlock, error) {

	height, parent := best.Height+1, best.Hash
	reward, err := seq.POSReward(int(height), local)
	if err != nil {
		return nil, err
	}
	payTo, err := btcutil.DecodeAddress(reward, g.chainParams)
	if err != nil {
		return nil, err
	}
	coinbaseScript, err := g.standardCoinbaseScript(height, 0)
	if err != nil {
		return nil, err
	}
	coinbase, err := createCoinbaseTx(g.chainParams, coinbaseScript, height, payTo)
	if err != nil {
		return nil, err
	}
	if ethLocal && (height != rpctestNativeMFirstHeight+5 || !g.chain.DevETHNativeTRegistrationEnabled() ||
		member == nil || !member.IsNativeXAP() || member.IsNativeXAPSemiSpend() || satsFee <= 0) {
		return nil, fmt.Errorf("positive ordinary native fee requires the exact paired ETH T local spend")
	}
	if satsFee != 0 {
		out := coinbase.MsgTx().TxOut[0]
		if member == nil || !ethLocal && !member.IsNativeXAPSemiSpend() || satsFee < 0 ||
			out.Value < 0 || out.Value > btcutil.MaxSatoshi-satsFee {
			return nil, fmt.Errorf("native M to T coinbase fee is out of range")
		}
		out.Value += satsFee
	}
	producer, approver, payout, err := seq.POSMiningInfo(coinbase.MsgTx(), int(height))
	if err != nil || producer != local || approver != bootstrap || payout != reward {
		return nil, fmt.Errorf("native BTC M coinbase does not match the scheduled signer and reward")
	}

	ts := medianAdjustedTime(best, g.timeSource)
	txs := []*btcutil.Tx{coinbase}
	// The actual contract coordinator must carry the parent state forward
	// even with no ordinary work. A fixture with result work is out of scope.
	_, _, resultFees, _, fees, feeAssets, err := g.addContractResultsToTemplate(&txs, coinbase,
		blockchain.NewUtxoViewpoint(), height, parent, ts, true,
		uint32(blockchain.GetTransactionWeight(coinbase)), int64(blockchain.CountSigOps(coinbase))*blockchain.WitnessScaleFactor)
	if err != nil {
		return nil, err
	}
	root, found, err := contractapi.FindCoinbaseStateRoot(coinbase.MsgTx())
	if err != nil || !found || root.StateRoot == ([32]byte{}) || len(txs) != 1 || len(resultFees) != 0 ||
		fees != 0 || len(feeAssets) != 0 {
		return nil, fmt.Errorf("native BTC M proposal requires the real contract root and no other work or fees")
	}

	bits, err := g.chain.CalcNextRequiredDifficulty(ts)
	if err != nil {
		return nil, err
	}
	version, err := g.chain.CalcNextBlockVersion()
	if err != nil {
		return nil, err
	}
	if member != nil {
		txs = append(txs, btcutil.NewTx(member))
	}
	AddWitnessCommitment(coinbase, txs) // PoS v2 also requires the root for coinbase-only or witnessless work.
	msg := &wire.MsgBlock{Header: wire.BlockHeader{Version: version, PrevBlock: parent,
		MerkleRoot: blockchain.CalcMerkleRoot(txs, false), Timestamp: ts, Bits: bits}}
	for _, member := range txs {
		if err := msg.AddTransaction(member.MsgTx()); err != nil {
			return nil, err
		}
	}
	proposal := btcutil.NewBlock(msg)
	proposal.SetHeight(height)
	if err := blockchain.ValidatePOSWitnessCommitment(proposal, true); err != nil {
		return nil, err
	}
	if msg.SerializeSizeStripped() > blockchain.MaxBlockBaseSize ||
		blockchain.GetBlockWeight(proposal)+1+common.MaxPOSApprovalSignatureSize > blockchain.MaxBlockWeight {
		return nil, fmt.Errorf("native BTC M proposal exceeds the block limits with approval")
	}
	if g.chain.BestSnapshot() != best || !g.chain.POSReady() ||
		!index.InternalTipReady(int(best.Height), &parent) || index.GetSeqMgr() != seq {
		return nil, fmt.Errorf("native BTC M proposal parent changed during assembly")
	}
	return msg, nil
}
