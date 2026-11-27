//go:build rpctest

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"

	"github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	scommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/mining"
	"github.com/sat20-labs/satoshinet/stp"
	"github.com/sat20-labs/satoshinet/wire"
)

const (
	rpctestETHNativeTEnv       = "SATOSHINET_RPCTEST_XAP_ETH_NATIVE_T"
	nativeETHNativeTControlEnv = "SATOSHINET_RPCTEST_XAP_ETH_NATIVE_T_FD"
)

func selectRPCTestETHNativeT() (string, bool, error) {
	raw, config := os.LookupEnv(rpctestETHNativeTEnv)
	fd, control := os.LookupEnv(nativeETHNativeTControlEnv)
	if !config && !control {
		return "", false, nil
	}
	if raw == "" || fd != "3" {
		return "", true, fmt.Errorf("%s and %s=3 are required together", rpctestETHNativeTEnv, nativeETHNativeTControlEnv)
	}
	for _, other := range [...]string{rpctestNativeMEnv, nativeMControlEnv, rpctestNativeFEnv, nativeFControlEnv,
		rpctestNativeTEnv, nativeTControlEnv, "SATOSHINET_RPCTEST_XAP_COMBINED"} {
		if _, set := os.LookupEnv(other); set {
			return "", true, fmt.Errorf("%s cannot be combined with %s", rpctestETHNativeTEnv, other)
		}
	}
	return raw, true, nil
}

type ethTPairStockMember struct {
	block    *btcutil.Block
	host, id chainhash.Hash
	height   int32
	raw      []byte
}

func (c *nativeMRPCTestControl) readETHNativeTPairMember(raw []byte, height int32,
	wantBlock, wantID chainhash.Hash) (*ethTPairStockMember, error) {
	r := bytes.NewReader(raw)
	var msg wire.MsgBlock
	if err := msg.Deserialize(r); err != nil || r.Len() != 0 || msg.BlockHash() != wantBlock || len(msg.Transactions) != 2 {
		return nil, fmt.Errorf("paired ETH T requires the exact canonical full member block")
	}
	if err := checkNativeMCoinbase(msg.Transactions[0]); err != nil {
		return nil, err
	}
	var member, canonical bytes.Buffer
	if msg.Transactions[1] == nil || msg.Transactions[1].Serialize(&member) != nil ||
		msg.Serialize(&canonical) != nil || !bytes.Equal(canonical.Bytes(), raw) {
		return nil, fmt.Errorf("paired ETH T full member block does not round trip")
	}
	_, id, host, err := mining.ReadRPCTestETHNativeTMember(c.profile, height, member.Bytes())
	if err != nil || id != wantID {
		return nil, fmt.Errorf("paired ETH T requires the exact slot-1 member")
	}
	block := btcutil.NewBlock(&msg)
	block.SetHeight(height)
	if err := blockchain.ValidatePOSWitnessCommitment(block, false); err != nil {
		return nil, err
	}
	return &ethTPairStockMember{block: block, host: host, id: id, height: height, raw: raw}, nil
}

func (c *nativeMRPCTestControl) checkETHNativeTPairReceipt(s *server, tip *blockchain.BestState,
	m *ethTPairStockMember, confirmation chainhash.Hash) error {
	if m == nil || tip == nil || s.chain.BestSnapshot() != tip {
		return fmt.Errorf("paired ETH T canonical observation changed")
	}
	child, height := "", m.height
	current := *m.block.Hash()
	if confirmation != (chainhash.Hash{}) {
		child, height, current = confirmation.String(), height+1, confirmation
	}
	if tip.Height != height || tip.Hash != current {
		return fmt.Errorf("paired ETH T member is not at its exact registration or child")
	}
	universe := hex.EncodeToString(c.profile.Universe[:])
	switch m.height {
	case c.profile.FirstHeight + 1:
		read, err := s.chain.ReadDevXAPCombinedRegistration(m.host)
		if err != nil || read == nil || read.Registration == nil || read.TipHash != current.String() || read.TipHeight != height {
			return fmt.Errorf("paired BTC-to-ETH registration is unavailable")
		}
		r := read.Registration
		if r.Universe != universe || r.OriginChain != scommon.DevXAPBTCChain || r.OriginHostTxID != m.host.String() ||
			r.DestinationChain != scommon.DevXAPETHChain || r.RegistrationTxID != m.id.String() ||
			r.RegistrationWTxID != m.id.String() || r.RegistrationHeight != m.height || r.RegistrationTxIndex != 1 ||
			r.RegistrationBlockHash != m.block.Hash().String() || r.ConfirmationBlockHash != child {
			return fmt.Errorf("paired BTC-to-ETH registration does not match its committed member")
		}
	case c.profile.FirstHeight + 3:
		read, err := s.chain.ReadDevETHNativeTRegistration(m.host, c.profile.Universe, c.profile.Instance, c.profile.EthereumSourceGenesis)
		if err != nil || read == nil || read.Registration == nil || read.Mode != blockchain.DevETHNativeTRegistrationMode ||
			read.Universe != universe || read.SourceInstance != c.profile.Instance || read.SourceGenesis != c.profile.EthereumSourceGenesis ||
			read.BitcoinGenesis != c.profile.BitcoinGenesis || read.SatoshiNetGenesis != s.chainParams.GenesisHash.String() ||
			read.TipHash != current.String() || read.TipHeight != height {
			return fmt.Errorf("paired ETH native registration archive is unavailable")
		}
		r := read.Registration
		if r.OriginChain != scommon.DevXAPETHChain || r.OriginHostTxID != m.host.String() ||
			r.DestinationChain != scommon.DevXAPSNChain || r.RegistrationTxID != m.id.String() ||
			r.RegistrationWTxID != m.id.String() || r.RegistrationVout != 0 || r.RegistrationHeight != m.height ||
			r.RegistrationTxIndex != 1 || r.RegistrationBlockHash != m.block.Hash().String() ||
			r.RegistrationParentHash != m.block.MsgBlock().Header.PrevBlock.String() || r.ConfirmationBlockHash != child {
			return fmt.Errorf("paired ETH native registration does not match its actual R:0")
		}
	default:
		return fmt.Errorf("no paired registration in this phase")
	}
	if s.chain.BestSnapshot() != tip || s.ConnectedCount() != 0 || s.posMiner.IsMining() {
		return fmt.Errorf("paired ETH T fixture ceased to be isolated")
	}
	return nil
}

func (c *nativeMRPCTestControl) readETHNativeTPairParent(s *server, best *blockchain.BestState,
	id chainhash.Hash) (*ethTPairStockMember, error) {
	if best == nil || id == (chainhash.Hash{}) || !s.chain.CanServeBlock(&best.Hash) {
		return nil, fmt.Errorf("paired ETH T fixture must name a canonical registration parent")
	}
	var raw []byte
	err := s.db.View(func(tx database.Tx) error {
		a, err := tx.FetchBlock(&best.Hash)
		raw = bytes.Clone(a)
		return err
	})
	if err != nil {
		return nil, err
	}
	m, err := c.readETHNativeTPairMember(raw, best.Height, best.Hash, id)
	if err != nil {
		return nil, err
	}
	return m, c.checkETHNativeTPairReceipt(s, best, m, chainhash.Hash{})
}

// XER1 uses the established literal member/approved-block framing. Handler
// identity requires the exact pair, not just RegNet or a valid FE grammar.
func (c *nativeMRPCTestControl) applyETHNativeTPair(s *server, req nativeMRequest, best *blockchain.BestState,
	seq *scommon.MiningSequenceMgr, local, bootstrap string, slot, role *scommon.MiningInfo) (nativeMResult, error) {
	if s.nativeMControl != c || !s.chain.DevETHNativeTRegistrationEnabled() || c.profile.FirstHeight != 32 {
		return nativeMResult{}, fmt.Errorf("paired ETH T controller requires the actual named chain")
	}
	if req.op == nativeMControlPlainPropose || req.op == nativeMControlPlainApprove {
		return c.applyETHNativeTPlain(s, req, best, seq, local, bootstrap, slot, role)
	}
	if req.op == nativeETHTLocalApprove || req.op == nativeETHTLocalReceive {
		return c.applyETHNativeTLocal(s, req, best, seq, local, bootstrap, slot, role)
	}
	height := best.Height + 1
	if (height != c.profile.FirstHeight+1 && height != c.profile.FirstHeight+3) ||
		slot.PubKey != bootstrap || slot.NodeType != common.NODE_TYPE_BOOTSTRAP || slot.Father != nil {
		return nativeMResult{}, fmt.Errorf("paired member requires its scheduled Bootstrap phase")
	}
	var block *btcutil.Block
	var host chainhash.Hash
	switch req.op {
	case nativeMControlApprove:
		if local != bootstrap || role.NodeType != common.NODE_TYPE_BOOTSTRAP || role.Father != nil {
			return nativeMResult{}, fmt.Errorf("paired member approval requires the actual Bootstrap")
		}
		_, id, source, err := mining.ReadRPCTestETHNativeTMember(c.profile, height, req.raw)
		if err != nil || id != req.r {
			return nativeMResult{}, fmt.Errorf("paired member approval does not match the literal transaction")
		}
		host = source
		msg, err := s.rpcServer.cfg.Generator.BuildRPCTestETHNativeTProposal(c.profile, s.assetIndexer, req.parent, req.raw)
		if err != nil {
			return nativeMResult{}, err
		}
		block, err = s.chain.ApprovePOSBlock(msg, bootstrap, stp.SignMsg)
		if err != nil {
			return nativeMResult{}, err
		}
	case nativeMControlReceive:
		if local != common.GetCoreNodePubKey() || local == bootstrap || role.NodeType != common.NODE_TYPE_CORE ||
			role.Father == nil || role.Father.PubKey != bootstrap {
			return nativeMResult{}, fmt.Errorf("paired member intake requires the actual enrolled Core")
		}
		m, err := c.readETHNativeTPairMember(req.raw, height, req.block, req.r)
		if err != nil {
			return nativeMResult{}, err
		}
		block, host = m.block, m.host
		producer, signer, reward, err := seq.POSMiningInfo(block.MsgBlock().Transactions[0], int(height))
		if err != nil || producer != bootstrap || signer != bootstrap || block.MsgBlock().Header.PrevBlock != req.parent ||
			scommon.GetMiningAddress(block.MsgBlock(), s.chainParams) != reward || s.chain.BestSnapshot() != best ||
			!s.assetIndexer.InternalTipReady(int(best.Height), &req.parent) {
			return nativeMResult{}, fmt.Errorf("paired member intake has an unexpected producer, reward or parent")
		}
		canonical, orphan, err := s.chain.ProcessBlock(block, blockchain.BFNone)
		if err != nil {
			return nativeMResult{}, err
		}
		if !canonical || orphan {
			return nativeMResult{}, fmt.Errorf("paired member did not become canonical")
		}
	default:
		return nativeMResult{}, fmt.Errorf("unknown paired ETH T operation")
	}
	tip, raw, err := nativeMCommittedBytes(s, block, req.parent, height)
	if err != nil {
		return nativeMResult{}, err
	}
	m, err := c.readETHNativeTPairMember(raw, height, tip.Hash, req.r)
	if err != nil || m.host != host {
		return nativeMResult{}, fmt.Errorf("committed paired member changed")
	}
	if req.op == nativeMControlReceive {
		if tip.Hash != req.block || !bytes.Equal(raw, req.raw) {
			return nativeMResult{}, fmt.Errorf("Core committed different paired block bytes")
		}
	} else {
		var literal bytes.Buffer
		if block.MsgBlock().Transactions[1].Serialize(&literal) != nil || !bytes.Equal(literal.Bytes(), req.raw) {
			return nativeMResult{}, fmt.Errorf("Bootstrap committed a different paired member")
		}
	}
	if err := c.checkETHNativeTPairReceipt(s, tip, m, chainhash.Hash{}); err != nil {
		return nativeMResult{}, err
	}
	return nativeMResult{height: height, block: tip.Hash}, nil
}

func (c *nativeMRPCTestControl) applyETHNativeTPlain(s *server, req nativeMRequest, best *blockchain.BestState,
	seq *scommon.MiningSequenceMgr, local, bootstrap string, slot, role *scommon.MiningInfo) (nativeMResult, error) {
	height := best.Height + 1
	if slot.PubKey != common.GetCoreNodePubKey() || slot.NodeType != common.NODE_TYPE_CORE ||
		slot.Father == nil || slot.Father.PubKey != bootstrap {
		return nativeMResult{}, fmt.Errorf("paired stock child requires the actual scheduled Core")
	}
	if req.op == nativeMControlPlainPropose {
		if local != slot.PubKey || role != slot {
			return nativeMResult{}, fmt.Errorf("paired stock proposal requires the scheduled Core wallet")
		}
	} else if local != bootstrap || role.NodeType != common.NODE_TYPE_BOOTSTRAP || role.Father != nil {
		return nativeMResult{}, fmt.Errorf("paired stock approval requires the actual Bootstrap wallet")
	}

	var prior *ethTPairStockMember
	switch height {
	case c.profile.FirstHeight:
		if req.r != (chainhash.Hash{}) {
			return nativeMResult{}, fmt.Errorf("paired h32 must not claim a registration")
		}
	case c.profile.FirstHeight + 2, c.profile.FirstHeight + 4:
		var err error
		prior, err = c.readETHNativeTPairParent(s, best, req.r)
		if err != nil {
			return nativeMResult{}, err
		}
	default:
		return nativeMResult{}, fmt.Errorf("paired stock plain block is outside the named phases")
	}
	pinned := func() bool {
		return s.chain.BestSnapshot() == best && s.assetIndexer.InternalTipReady(int(best.Height), &req.parent) &&
			s.assetIndexer.GetSeqMgr() == seq && s.ConnectedCount() == 0 && !s.posMiner.IsMining()
	}
	if !pinned() {
		return nativeMResult{}, fmt.Errorf("paired stock parent changed")
	}
	if req.op == nativeMControlPlainPropose {
		msg, err := s.rpcServer.cfg.Generator.BuildRPCTestETHNativeTPlain(c.profile, s.assetIndexer, req.parent)
		if err != nil {
			return nativeMResult{}, err
		}
		var raw bytes.Buffer
		if err := msg.Serialize(&raw); err != nil || raw.Len() == 0 || raw.Len() > nativeMControlPlainLimit {
			return nativeMResult{}, fmt.Errorf("paired plain proposal is not bounded canonical work")
		}
		sig, err := stp.SignMsg(raw.Bytes())
		if err != nil || len(sig) == 0 || len(sig) > scommon.MaxPOSApprovalSignatureSize || !pinned() {
			return nativeMResult{}, fmt.Errorf("paired plain Core signature or parent is unavailable")
		}
		payload := append(binary.BigEndian.AppendUint16(nil, uint16(len(sig))), sig...)
		return nativeMResult{height: height, block: msg.BlockHash(), proposal: append(payload, raw.Bytes()...)}, nil
	}
	proposal, raw, err := decodeNativeMPlainProposal(req, slot.PubKey)
	if err != nil {
		return nativeMResult{}, err
	}
	producer, signer, reward, err := seq.POSMiningInfo(proposal.Transactions[0], int(height))
	if err != nil || producer != slot.PubKey || signer != bootstrap ||
		scommon.GetMiningAddress(proposal, s.chainParams) != reward || !pinned() {
		return nativeMResult{}, fmt.Errorf("paired plain proposal does not match its real producer, reward or parent")
	}
	if prior != nil {
		same, err := c.readETHNativeTPairParent(s, best, req.r)
		if err != nil || same.host != prior.host || !bytes.Equal(same.raw, prior.raw) || !pinned() {
			return nativeMResult{}, fmt.Errorf("paired child lost its actual registration parent")
		}
	}
	block, err := s.chain.ApprovePOSBlock(proposal, bootstrap, stp.SignMsg)
	if err != nil {
		return nativeMResult{}, err
	}
	tip, full, err := nativeMCommittedBytes(s, block, req.parent, height)
	if err != nil {
		return nativeMResult{}, err
	}
	approved := block.MsgBlock().Copy()
	if tip.Hash != req.block || len(full) > nativeMControlPlainLimit+scommon.MaxPOSApprovalSignatureSize+1 ||
		len(approved.Transactions) != 1 || !blockchain.IsCoinBaseTx(approved.Transactions[0]) ||
		len(approved.Transactions[0].TxIn[0].Witness) != 2 {
		return nativeMResult{}, fmt.Errorf("paired plain approval differs from the Core proposal")
	}
	approved.Transactions[0].TxIn[0].Witness = approved.Transactions[0].TxIn[0].Witness[:1]
	var unsigned bytes.Buffer
	if approved.Serialize(&unsigned) != nil || !bytes.Equal(unsigned.Bytes(), raw) {
		return nativeMResult{}, fmt.Errorf("paired plain approval did not preserve Core's exact bytes")
	}
	if prior != nil {
		if err := c.checkETHNativeTPairReceipt(s, tip, prior, tip.Hash); err != nil {
			return nativeMResult{}, err
		}
	}
	if s.chain.BestSnapshot() != tip || s.ConnectedCount() != 0 || s.posMiner.IsMining() {
		return nativeMResult{}, fmt.Errorf("paired plain commit ceased to be the isolated canonical tip")
	}
	return nativeMResult{height: height, block: tip.Hash}, nil
}

func (c *nativeMRPCTestControl) applyETHNativeTLocal(s *server, req nativeMRequest, best *blockchain.BestState,
	seq *scommon.MiningSequenceMgr, local, bootstrap string, slot, role *scommon.MiningInfo) (nativeMResult, error) {

	approve := req.op == nativeETHTLocalApprove
	if c.profile.ArrivalMode != blockchain.DevETHNativeArrivalT || best == nil ||
		best.Height != c.profile.FirstHeight+4 || slot.PubKey != bootstrap ||
		slot.NodeType != common.NODE_TYPE_BOOTSTRAP || slot.Father != nil ||
		req.r == (chainhash.Hash{}) || len(req.raw) == 0 {
		return nativeMResult{}, fmt.Errorf("paired ETH T local spend requires the stock h37 Bootstrap slot")
	}
	lane, ok := any(s.chain).(interface {
		ApproveDevETHTLocalBlock(context.Context, chainhash.Hash, chainhash.Hash, []byte, string,
			func([]byte) ([]byte, error)) (*btcutil.Block, error)
		AcceptDevETHTLocalBlock(context.Context, chainhash.Hash, chainhash.Hash, chainhash.Hash, []byte) (*btcutil.Block, error)
		CheckDevETHTLocalCommit(context.Context, chainhash.Hash, chainhash.Hash, chainhash.Hash, []byte) error
	})
	if !ok {
		return nativeMResult{}, fmt.Errorf("paired ETH T local spend is unavailable on this build")
	}
	pinned := func() bool {
		return s.chain.BestSnapshot() == best && s.assetIndexer.InternalTipReady(int(best.Height), &req.parent) &&
			s.assetIndexer.GetSeqMgr() == seq && s.ConnectedCount() == 0 && !s.posMiner.IsMining()
	}
	if !pinned() {
		return nativeMResult{}, fmt.Errorf("paired ETH T local spend parent changed")
	}
	ctx := context.Background()
	var block *btcutil.Block
	var err error
	if approve {
		if local != bootstrap || role.NodeType != common.NODE_TYPE_BOOTSTRAP || role.Father != nil ||
			req.block != (chainhash.Hash{}) {
			return nativeMResult{}, fmt.Errorf("paired ETH T local spend approval requires the actual Bootstrap")
		}
		msg, err := s.rpcServer.cfg.Generator.BuildRPCTestETHTLocalProposal(ctx, c.profile, s.assetIndexer,
			req.parent, req.r, req.raw)
		if err != nil {
			return nativeMResult{}, err
		}
		var raw bytes.Buffer
		if err := msg.Serialize(&raw); err != nil || !pinned() {
			return nativeMResult{}, fmt.Errorf("paired ETH T local spend proposal changed")
		}
		block, err = lane.ApproveDevETHTLocalBlock(ctx, req.parent, req.r, raw.Bytes(), bootstrap, stp.SignMsg)
		if err != nil {
			return nativeMResult{}, err
		}
	} else {
		if local == bootstrap || local != common.GetCoreNodePubKey() ||
			role.NodeType != common.NODE_TYPE_CORE || role.Father == nil || role.Father.PubKey != bootstrap ||
			req.block == (chainhash.Hash{}) {
			return nativeMResult{}, fmt.Errorf("paired ETH T local spend intake requires the actual enrolled Core")
		}
		block, err = lane.AcceptDevETHTLocalBlock(ctx, req.parent, req.r, req.block, req.raw)
		if err != nil {
			return nativeMResult{}, err
		}
	}
	height := best.Height + 1
	tip, raw, err := nativeMCommittedBytes(s, block, req.parent, height)
	if err != nil {
		return nativeMResult{}, err
	}
	if approve {
		locs, err := block.TxLoc()
		if err != nil || len(locs) != 2 {
			return nativeMResult{}, fmt.Errorf("paired ETH T local spend lost its actual native slot")
		}
		loc := locs[1]
		if loc.TxStart < 0 || loc.TxStart > len(raw) || loc.TxLen <= 0 || loc.TxLen > len(raw)-loc.TxStart ||
			!bytes.Equal(raw[loc.TxStart:loc.TxStart+loc.TxLen], req.raw) {
			return nativeMResult{}, fmt.Errorf("paired ETH T local spend approval changed the requested Full")
		}
	} else if tip.Hash != req.block || !bytes.Equal(raw, req.raw) {
		return nativeMResult{}, fmt.Errorf("Core committed different paired ETH T local spend bytes")
	}
	if err := lane.CheckDevETHTLocalCommit(ctx, req.parent, req.r, tip.Hash, raw); err != nil {
		return nativeMResult{}, err
	}
	if s.ConnectedCount() != 0 || s.posMiner.IsMining() || s.chain.BestSnapshot() != tip {
		return nativeMResult{}, fmt.Errorf("paired ETH T local spend did not remain the isolated canonical tip")
	}
	return nativeMResult{height: height, block: tip.Hash}, nil
}
