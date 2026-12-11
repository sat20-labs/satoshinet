//go:build rpctest

package main

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	scommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/mining"
	"github.com/sat20-labs/satoshinet/stp"
	"github.com/sat20-labs/satoshinet/wire"
)

const (
	rpctestBTCETHFullEnv = "SATOSHINET_RPCTEST_XAP_COMBINED_F_ETH"
	nativeBTCETHFullFD   = "SATOSHINET_RPCTEST_XAP_COMBINED_F_ETH_FD"
)

func selectRPCTestBTCETHFull(params *chaincfg.Params) (*blockchain.DevXAPCombinedRegistrationConfig, bool, error) {
	raw, configSet := os.LookupEnv(rpctestBTCETHFullEnv)
	fd, fdSet := os.LookupEnv(nativeBTCETHFullFD)
	if !configSet && !fdSet {
		return nil, false, nil
	}
	fail := func() (*blockchain.DevXAPCombinedRegistrationConfig, bool, error) {
		return nil, true, fmt.Errorf("invalid isolated %s enrollment or %s descriptor", rpctestBTCETHFullEnv, nativeBTCETHFullFD)
	}
	if raw == "" || fdSet && fd != "3" || len(raw) > 4096 || params == nil || params.Net != wire.RegNet ||
		params.GenesisHash == nil || *params.GenesisHash != *chaincfg.RegressionNetParams.GenesisHash ||
		params.POSV2Height != 32 {
		return fail()
	}
	for _, name := range [...]string{"SATOSHINET_RPCTEST_XAP_COMBINED", "SATOSHINET_RPCTEST_POS_V2_HEIGHT",
		rpctestNativeMEnv, nativeMControlEnv, rpctestNativeFEnv, nativeFControlEnv, rpctestNativeTEnv, nativeTControlEnv,
		rpctestETHNativeTEnv, nativeETHNativeTControlEnv} {
		if _, set := os.LookupEnv(name); set {
			return fail()
		}
	}
	var v struct {
		Socket          string `json:"socket"`
		Instance        string `json:"instance"`
		BitcoinGenesis  string `json:"bitcoin_genesis"`
		Universe        string `json:"universe"`
		BootstrapPubKey string `json:"bootstrap_pubkey"`
		EthereumGenesis string `json:"ethereum_genesis"`
	}
	if json.Unmarshal([]byte(raw), &v) != nil {
		return fail()
	}
	encoded, err := json.Marshal(v)
	if err != nil || string(encoded) != raw || !filepath.IsAbs(v.Socket) ||
		filepath.Clean(v.Socket) != v.Socket || filepath.Dir(v.Socket) == v.Socket {
		return fail()
	}
	for _, id := range [...]string{v.Instance, v.BitcoinGenesis, v.Universe, v.EthereumGenesis} {
		h, err := chainhash.NewHashFromStr(id)
		if err != nil || *h == (chainhash.Hash{}) || h.String() != id {
			return fail()
		}
	}
	universe, err := hex.DecodeString(v.Universe)
	if err != nil || len(universe) != 32 {
		return fail()
	}
	pk, err := hex.DecodeString(v.BootstrapPubKey)
	if err != nil || len(pk) != 33 || (pk[0] != 2 && pk[0] != 3) ||
		hex.EncodeToString(pk) != v.BootstrapPubKey || v.BootstrapPubKey != common.GetBootstrapPubKey() {
		return fail()
	}
	if _, err := btcec.ParsePubKey(pk); err != nil {
		return fail()
	}
	return &blockchain.DevXAPCombinedRegistrationConfig{Socket: v.Socket, Instance: v.Instance,
		BitcoinGenesis: v.BitcoinGenesis, Universe: [32]byte(universe),
		BTCETHFull: &blockchain.DevBTCETHFullCombinedProfile{EthereumGenesis: v.EthereumGenesis,
			BootstrapPubKey: v.BootstrapPubKey}}, true, nil
}

type btcETHFullMemberBlock struct {
	block    *btcutil.Block
	host, id chainhash.Hash
}

// Both notated phases use actual legacy-framed stock blocks. In h33 there
// is only the stock coinbase and no R; h35 has the single exact R at slot 1.
func readBTCETHFullMemberBlock(raw []byte, height int32, parent, blockID, r chainhash.Hash) (*btcETHFullMemberBlock, error) {
	want := 1
	if height == mining.RPCTestBTCETHFullRegHeight {
		want = 2
	} else if height != 33 {
		return nil, fmt.Errorf("outside the named Bootstrap block phases")
	}
	if (want == 1) != (r == (chainhash.Hash{})) {
		return nil, fmt.Errorf("BTC to ETH F wrong registration field for this phase")
	}
	var msg wire.MsgBlock
	rd := bytes.NewReader(raw)
	if msg.BtcDecodeLegacy(rd, 0, wire.WitnessEncoding) != nil || rd.Len() != 0 ||
		msg.BlockHash() != blockID || msg.Header.PrevBlock != parent || len(msg.Transactions) != want {
		return nil, fmt.Errorf("wrong literal BTC to ETH F Bootstrap block")
	}
	if err := checkNativeMCoinbase(msg.Transactions[0]); err != nil {
		return nil, err
	}
	var canonical bytes.Buffer
	if msg.Serialize(&canonical) != nil || !bytes.Equal(raw, canonical.Bytes()) {
		return nil, fmt.Errorf("noncanonical stock BTC to ETH F block")
	}
	block := btcutil.NewBlock(&msg)
	block.SetHeight(height)
	if err := blockchain.ValidatePOSWitnessCommitment(block, false); err != nil {
		return nil, err
	}
	m := &btcETHFullMemberBlock{block: block, id: r}
	if want == 2 {
		var member bytes.Buffer
		if msg.Transactions[1].Serialize(&member) != nil {
			return nil, fmt.Errorf("missing literal stock BTC to ETH F registration")
		}
		_, actualR, host, err := mining.ReadRPCTestBTCETHFullStock(member.Bytes())
		if err != nil || actualR != r {
			return nil, fmt.Errorf("wrong actual BTC to ETH F member at slot 1")
		}
		m.host = host
	}
	return m, nil
}

func (c *nativeMRPCTestControl) checkBTCETHFullControlReceipt(s *server, tip *blockchain.BestState,
	m *btcETHFullMemberBlock, child chainhash.Hash) error {
	p := c.btcETHFull
	if p == nil || m == nil || m.block.Height() != mining.RPCTestBTCETHFullRegHeight {
		return fmt.Errorf("BTC to ETH F named receipt is unavailable")
	}
	view, err := s.chain.ReadDevBTCETHFullArchive(m.host, p.Universe, p.Instance, p.BitcoinGenesis)
	if err != nil || view == nil || view.Registration == nil ||
		view.Mode != blockchain.DevBTCETHFullArchiveMode || view.Universe != hex.EncodeToString(p.Universe[:]) ||
		view.SourceInstance != p.Instance || view.SourceGenesis != p.BitcoinGenesis ||
		view.SatoshiNetGenesis != s.chainParams.GenesisHash.String() || view.EthereumGenesis != p.BTCETHFull.EthereumGenesis ||
		tip == nil || view.TipHash != tip.Hash.String() || view.TipHeight != tip.Height {
		return fmt.Errorf("BTC to ETH F canonical scoped receipt is unavailable")
	}
	wantTip, wantHeight, wantChild := *m.block.Hash(), m.block.Height(), ""
	if child != (chainhash.Hash{}) {
		wantTip, wantHeight, wantChild = child, wantHeight+1, child.String()
	}
	r := view.Registration
	if tip.Hash != wantTip || tip.Height != wantHeight || r.OriginChain != scommon.DevXAPBTCChain ||
		r.OriginHostTxID != m.host.String() || r.OriginWTxID == r.OriginHostTxID || r.OriginCarrierIndex != 1 ||
		r.XAPVout != 1 || r.DestinationChain != scommon.DevXAPETHChain || r.RegistrationTxID != m.id.String() ||
		r.RegistrationWTxID != m.id.String() || r.RegistrationBlockHash != m.block.Hash().String() ||
		r.RegistrationParentHash != m.block.MsgBlock().Header.PrevBlock.String() || r.RegistrationHeight != m.block.Height() ||
		r.RegistrationTxIndex != 1 || r.ConfirmationBlockHash != wantChild ||
		s.chain.BestSnapshot() != tip || s.ConnectedCount() != 0 || s.posMiner.IsMining() {
		return fmt.Errorf("BTC to ETH F receipt or its canonical position changed")
	}
	return nil
}

func (c *nativeMRPCTestControl) readBTCETHFullControlParent(s *server, best *blockchain.BestState,
	r chainhash.Hash) (*btcETHFullMemberBlock, error) {
	if !s.chain.CanServeBlock(&best.Hash) {
		return nil, fmt.Errorf("literal named parent is unavailable")
	}
	var raw []byte
	if err := s.db.View(func(tx database.Tx) error {
		value, err := tx.FetchBlock(&best.Hash)
		raw = bytes.Clone(value)
		return err
	}); err != nil {
		return nil, err
	}
	header, err := s.chain.HeaderByHash(&best.Hash)
	if err != nil {
		return nil, err
	}
	m, err := readBTCETHFullMemberBlock(raw, best.Height, header.PrevBlock, best.Hash, r)
	if err != nil {
		return nil, err
	}
	if best.Height == mining.RPCTestBTCETHFullRegHeight {
		if err := c.checkBTCETHFullControlReceipt(s, best, m, chainhash.Hash{}); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func (c *nativeMRPCTestControl) applyBTCETHFullControl(s *server, req nativeMRequest, best *blockchain.BestState,
	seq *scommon.MiningSequenceMgr, local, bootstrap string, slot, role *scommon.MiningInfo) (nativeMResult, error) {
	if s.nativeMControl != c || !s.chain.MatchDevBTCETHFullCombined(c.btcETHFull) {
		return nativeMResult{}, fmt.Errorf("controller is not scoped to the actual BTC to ETH F chain")
	}
	height := best.Height + 1
	if req.op == nativeMControlPlainPropose || req.op == nativeMControlPlainApprove {
		return c.applyBTCETHFullPlain(s, req, best, seq, local, bootstrap, slot, role)
	}
	if (height != 33 && height != mining.RPCTestBTCETHFullRegHeight) || slot.PubKey != bootstrap ||
		slot.NodeType != common.NODE_TYPE_BOOTSTRAP || slot.Father != nil ||
		(height == 33) != (req.r == (chainhash.Hash{})) {
		return nativeMResult{}, fmt.Errorf("wrong named Bootstrap phase or registration")
	}
	var block *btcutil.Block
	var host chainhash.Hash
	switch req.op {
	case nativeMControlApprove:
		if local != bootstrap || role.NodeType != common.NODE_TYPE_BOOTSTRAP || role.Father != nil {
			return nativeMResult{}, fmt.Errorf("stock BTC to ETH F approval requires its actual Bootstrap")
		}
		if height == mining.RPCTestBTCETHFullRegHeight {
			_, actualR, h, err := mining.ReadRPCTestBTCETHFullStock(req.raw)
			if err != nil || actualR != req.r {
				return nativeMResult{}, fmt.Errorf("stock registration does not match the actual request")
			}
			host = h
		} else if len(req.raw) != 0 {
			return nativeMResult{}, fmt.Errorf("stock Bootstrap bridge must not contain a transaction")
		}
		msg, err := s.rpcServer.cfg.Generator.BuildRPCTestBTCETHFullStock(c.btcETHFull, s.assetIndexer, req.parent, req.raw)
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
			return nativeMResult{}, fmt.Errorf("stock BTC to ETH F receipt requires the actual enrolled Core")
		}
		m, err := readBTCETHFullMemberBlock(req.raw, height, req.parent, req.block, req.r)
		if err != nil {
			return nativeMResult{}, err
		}
		block, host = m.block, m.host
		producer, signer, reward, err := seq.POSMiningInfo(block.MsgBlock().Transactions[0], int(height))
		if err != nil || producer != bootstrap || signer != bootstrap ||
			scommon.GetMiningAddress(block.MsgBlock(), s.chainParams) != reward || s.chain.BestSnapshot() != best ||
			!s.assetIndexer.InternalTipReady(int(best.Height), &req.parent) {
			return nativeMResult{}, fmt.Errorf("wrong stock Bootstrap signer, reward or parent")
		}
		main, orphan, err := s.chain.ProcessBlock(block, blockchain.BFNone)
		if err != nil {
			return nativeMResult{}, err
		}
		if !main || orphan {
			return nativeMResult{}, fmt.Errorf("named stock block was not adopted")
		}
	default:
		return nativeMResult{}, fmt.Errorf("outside the named BTC to ETH F operations")
	}
	tip, raw, err := nativeMCommittedBytes(s, block, req.parent, height)
	if err != nil {
		return nativeMResult{}, err
	}
	m, err := readBTCETHFullMemberBlock(raw, height, req.parent, tip.Hash, req.r)
	if err != nil || m.host != host || s.chain.BestSnapshot() != tip || s.ConnectedCount() != 0 || s.posMiner.IsMining() {
		return nativeMResult{}, fmt.Errorf("actual named stock occurrence changed")
	}
	if req.op == nativeMControlReceive && (tip.Hash != req.block || !bytes.Equal(raw, req.raw)) {
		return nativeMResult{}, fmt.Errorf("the Core did not commit the identical approved block")
	}
	if height == mining.RPCTestBTCETHFullRegHeight {
		if req.op == nativeMControlApprove {
			var member bytes.Buffer
			if m.block.MsgBlock().Transactions[1].Serialize(&member) != nil || !bytes.Equal(req.raw, member.Bytes()) {
				return nativeMResult{}, fmt.Errorf("actual committed registration differs from its request")
			}
		}
		if err := c.checkBTCETHFullControlReceipt(s, tip, m, chainhash.Hash{}); err != nil {
			return nativeMResult{}, err
		}
	}
	return nativeMResult{height: height, block: tip.Hash}, nil
}

func (c *nativeMRPCTestControl) applyBTCETHFullPlain(s *server, req nativeMRequest, best *blockchain.BestState,
	seq *scommon.MiningSequenceMgr, local, bootstrap string, slot, role *scommon.MiningInfo) (nativeMResult, error) {
	height := best.Height + 1
	if (height != 32 && height != 34 && height != mining.RPCTestBTCETHFullChildHeight) ||
		(height == mining.RPCTestBTCETHFullChildHeight) != (req.r != (chainhash.Hash{})) ||
		slot.PubKey != common.GetCoreNodePubKey() || slot.NodeType != common.NODE_TYPE_CORE ||
		slot.Father == nil || slot.Father.PubKey != bootstrap {
		return nativeMResult{}, fmt.Errorf("wrong named Core phase, parent or custody")
	}
	if req.op == nativeMControlPlainPropose {
		if local != slot.PubKey || role.NodeType != common.NODE_TYPE_CORE ||
			role.Father == nil || role.Father.PubKey != bootstrap {
			return nativeMResult{}, fmt.Errorf("named stock work needs the actual Core wallet")
		}
	} else if local != bootstrap || role.NodeType != common.NODE_TYPE_BOOTSTRAP || role.Father != nil {
		return nativeMResult{}, fmt.Errorf("named Core work needs the actual Bootstrap approver")
	}
	var prior *btcETHFullMemberBlock
	if height != 32 {
		var err error
		prior, err = c.readBTCETHFullControlParent(s, best, req.r)
		if err != nil {
			return nativeMResult{}, err
		}
	}
	pinned := func() bool {
		return s.chain.BestSnapshot() == best && s.ConnectedCount() == 0 && !s.posMiner.IsMining() &&
			s.assetIndexer.InternalTipReady(int(best.Height), &req.parent)
	}
	if req.op == nativeMControlPlainPropose {
		msg, err := s.rpcServer.cfg.Generator.BuildRPCTestBTCETHFullStock(c.btcETHFull, s.assetIndexer, req.parent, nil)
		if err != nil {
			return nativeMResult{}, err
		}
		var raw bytes.Buffer
		if msg.Serialize(&raw) != nil || raw.Len() > nativeMControlPlainLimit || !pinned() {
			return nativeMResult{}, fmt.Errorf("wrong literal Core stock work")
		}
		sig, err := stp.SignMsg(raw.Bytes())
		if err != nil || len(sig) == 0 || len(sig) > scommon.MaxPOSApprovalSignatureSize || !pinned() {
			return nativeMResult{}, fmt.Errorf("wrong real Core work signature or parent")
		}
		payload := append(binary.BigEndian.AppendUint16(nil, uint16(len(sig))), sig...)
		return nativeMResult{height: height, block: msg.BlockHash(), proposal: append(payload, raw.Bytes()...)}, nil
	}

	msg, raw, err := decodeNativeMPlainProposal(req, slot.PubKey)
	if err != nil {
		return nativeMResult{}, err
	}
	producer, signer, reward, err := seq.POSMiningInfo(msg.Transactions[0], int(height))
	if err != nil || producer != slot.PubKey || signer != bootstrap ||
		scommon.GetMiningAddress(msg, s.chainParams) != reward || !pinned() {
		return nativeMResult{}, fmt.Errorf("wrong stock Core work producer, reward or parent")
	}
	block, err := s.chain.ApprovePOSBlock(msg, bootstrap, stp.SignMsg)
	if err != nil {
		return nativeMResult{}, err
	}
	tip, full, err := nativeMCommittedBytes(s, block, req.parent, height)
	if err != nil {
		return nativeMResult{}, err
	}
	approved := block.MsgBlock().Copy()
	if tip.Hash != req.block || len(full) > nativeMControlPlainLimit+scommon.MaxPOSApprovalSignatureSize+1 ||
		len(approved.Transactions) != 1 || checkNativeMCoinbase(approved.Transactions[0]) != nil ||
		len(approved.Transactions[0].TxIn[0].Witness) != 2 {
		return nativeMResult{}, fmt.Errorf("approved stock work differs from Core work")
	}
	approved.Transactions[0].TxIn[0].Witness = approved.Transactions[0].TxIn[0].Witness[:1]
	var unsigned bytes.Buffer
	if approved.Serialize(&unsigned) != nil || !bytes.Equal(unsigned.Bytes(), raw) {
		return nativeMResult{}, fmt.Errorf("approved stock work changed the exact Core proposal")
	}
	if height == mining.RPCTestBTCETHFullChildHeight {
		if err := c.checkBTCETHFullControlReceipt(s, tip, prior, tip.Hash); err != nil {
			return nativeMResult{}, err
		}
	}
	if s.chain.BestSnapshot() != tip || s.ConnectedCount() != 0 || s.posMiner.IsMining() {
		return nativeMResult{}, fmt.Errorf("actual stock child ceased to be isolated/canonical")
	}
	return nativeMResult{height: height, block: tip.Hash}, nil
}
