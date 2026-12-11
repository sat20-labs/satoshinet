//go:build rpctest

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/anchortx"
	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/btcec/ecdsa"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	scommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/mining"
	"github.com/sat20-labs/satoshinet/stp"
	"github.com/sat20-labs/satoshinet/wire"
)

const (
	nativeMControlEnv                    = "SATOSHINET_RPCTEST_XAP_NATIVE_M_FD"
	nativeFControlEnv                    = "SATOSHINET_RPCTEST_XAP_NATIVE_F_FD"
	nativeTControlEnv                    = "SATOSHINET_RPCTEST_XAP_NATIVE_T_FD"
	nativeMControlApprove           byte = 1
	nativeMControlReceive           byte = 2
	nativeMControlPlainPropose      byte = 3
	nativeMControlPlainApprove      byte = 4
	nativeMControlSpendApprove      byte = 5
	nativeMControlSpendReceive      byte = 6
	nativeTControlDescendApprove    byte = 7
	nativeTControlDescendReceive    byte = 8
	nativeTControlETHDescendApprove byte = 9
	nativeTControlETHDescendReceive byte = 10
	nativeETHTLocalApprove          byte = 11
	nativeETHTLocalReceive          byte = 12
	nativeFControlSpendCheck        byte = 13
	nativeTControlMinePool          byte = 14
	nativeTControlPoolPropose       byte = 15
	nativeTControlPoolApprove       byte = 16
	nativeMControlHeader                 = 4 + 1 + 3*chainhash.HashSize + 4
	nativeMControlReply                  = 4 + 1 + 4 + 2*chainhash.HashSize
	nativeMControlPlainLimit             = 4096 // bounded coinbase-only proposal, not a consensus limit
	nativeMControlSignedPlainLimit       = 2 + scommon.MaxPOSApprovalSignatureSize + nativeMControlPlainLimit
	nativeMControlIOTimeout              = 5 * time.Second
)

// nativeMRPCTestControl owns one inherited connection. Possession of its
// opposite socketpair end, not an asserted peer identity, is the control
// capability. There is no listener, RPC method, or production config.
type nativeMRPCTestControl struct {
	conn       *net.UnixConn
	profile    blockchain.DevBTCNativeMConfig
	btcETHFull *blockchain.DevXAPCombinedRegistrationConfig // separate stock metadata lane, no native arrival

	walletReady chan struct{}
	stop        chan struct{}
	drained     chan struct{}
	result      chan error
	started     atomic.Bool
	closeOnce   sync.Once
	resultOnce  sync.Once
}

func loadNativeMRPCTestControl(profile *blockchain.DevBTCNativeMConfig, cfg *config) (*nativeMRPCTestControl, error) {
	combinedF, btcETHFull, err := selectRPCTestBTCETHFull(activeNetParams.Params)
	if err != nil {
		return nil, err
	}
	if btcETHFull && profile != nil {
		return nil, fmt.Errorf("BTC to ETH F combined control cannot use a native arrival profile")
	}
	_, ethPair, err := selectRPCTestETHNativeT()
	if err != nil {
		return nil, err
	}
	if ethPair {
		return nil, nil
	}
	_, transparent, err := selectRPCTestNativeT()
	if err != nil {
		return nil, err
	}
	if transparent != (profile != nil && profile.ArrivalMode == blockchain.DevBTCNativeArrivalT) {
		return nil, fmt.Errorf("native T control requires the exact paired T enrollment")
	}
	_, full, err := selectRPCTestNativeF()
	if err != nil {
		return nil, err
	}
	if full != (profile != nil && profile.ArrivalMode == blockchain.DevBTCNativeArrivalF) {
		return nil, fmt.Errorf("native F control requires the exact paired F enrollment")
	}
	env, name, tier := nativeMControlEnv, "native-m-fixture-control", "M"
	slottedM, err := preflightNativeMExplicitSlot(profile, cfg)
	if err != nil {
		return nil, err
	}
	if full {
		env, name, tier = nativeFControlEnv, "native-f-fixture-control", "F"
		if os.Getenv("SATOSHINET_RPCTEST_POS_V2_HEIGHT") != "" {
			return nil, fmt.Errorf("native F control requires the stock PoS v2 schedule")
		}
		if err := checkNativeMControlConfig(profile, cfg, tier); err != nil {
			return nil, err // do not adopt or close FD 3 for an invalid F configuration
		}
	}
	if transparent {
		env, name, tier = nativeTControlEnv, "native-t-fixture-control", "T"
		if os.Getenv("SATOSHINET_RPCTEST_POS_V2_HEIGHT") != "" {
			return nil, fmt.Errorf("native T control requires the stock PoS v2 schedule")
		}
		if err := checkNativeMControlConfig(profile, cfg, tier); err != nil {
			return nil, err // never adopt FD 3 for an invalid T profile
		}
	}
	if btcETHFull {
		env, name, tier = nativeBTCETHFullFD, "btc-eth-f-combined-control", "BTC to ETH F"
		if _, requested := os.LookupEnv(env); !requested {
			return nil, nil
		}
		if err := checkNativeFixtureControlConfig(combinedF != nil, cfg, tier, true); err != nil {
			return nil, err
		}
	}
	value, requested := os.LookupEnv(env)
	if !requested {
		return nil, nil
	}
	if value != "3" {
		return nil, fmt.Errorf("%s requires the owned descriptor 3", env)
	}
	file := os.NewFile(3, name)
	if file == nil {
		return nil, fmt.Errorf("native %s control descriptor is unavailable", tier)
	}
	defer file.Close() // FileConn owns a duplicate, or there is no adopted connection.
	if !full && !transparent && !btcETHFull && !slottedM {
		if err := checkNativeMControlConfig(profile, cfg, tier); err != nil {
			return nil, err
		}
	}
	conn, err := net.FileConn(file)
	if err != nil {
		return nil, fmt.Errorf("native %s control requires a connected anonymous Unix stream", tier)
	}
	unix, ok := conn.(*net.UnixConn)
	if !ok || !nativeMUnnamedStream(conn.LocalAddr()) || !nativeMUnnamedStream(conn.RemoteAddr()) {
		_ = conn.Close()
		return nil, fmt.Errorf("native %s control requires a connected anonymous Unix stream", tier)
	}
	control := &nativeMRPCTestControl{
		conn: unix, btcETHFull: combinedF, walletReady: make(chan struct{}), stop: make(chan struct{}),
		drained: make(chan struct{}), result: make(chan error, 1),
	}
	if profile != nil {
		control.profile = *profile
	}
	return control, nil
}

func checkNativeMControlConfig(profile *blockchain.DevBTCNativeMConfig, cfg *config, tier string) error {
	return checkNativeFixtureControlConfig(profile != nil, cfg, tier, tier == "F" || tier == "T" || tier == "ETH T")
}

// Share the explicit enrollment preflight between the early startup fence and
// the real transport loader. The latter authenticates the inherited socket
// before the node opens its chain database.
func preflightNativeMExplicitSlot(profile *blockchain.DevBTCNativeMConfig, cfg *config) (bool, error) {
	if profile == nil || !profile.RPCTestNativeMHasExplicitSlot() {
		return false, nil
	}
	if os.Getenv(nativeMControlEnv) != "3" {
		return true, fmt.Errorf("native M explicit-slot control requires the owned descriptor 3")
	}
	if err := checkNativeFixtureControlConfig(true, cfg, "M explicit-slot", true); err != nil {
		return true, err
	}
	if cfg.Profile != "" || cfg.CPUProfile != "" || cfg.MemoryProfile != "" ||
		cfg.DropAddrIndex || cfg.DropTxIndex || cfg.DropCfIndex {
		return true, fmt.Errorf("native M explicit-slot startup does not allow profiling or index removal")
	}
	return true, nil
}

func checkNativeFixtureControlConfig(enrolled bool, cfg *config, tier string, needAdmin bool) error {
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("inherited native %s fixture control is supported only on Darwin", tier)
	}
	if !enrolled || cfg == nil || !cfg.Generate || cfg.DisableRPC || cfg.BTCLuckyMining ||
		cfg.Prune != 0 || cfg.SyncToHeight != 0 || !cfg.DisableListen || !cfg.DisableDNSSeed ||
		cfg.MaxPeers != 0 || len(cfg.AddPeers) != 0 || len(cfg.ConnectPeers) != 0 {
		return fmt.Errorf("native %s control requires an unpruned generated-wallet %s fixture with RPC and no ordinary peers or other mining", tier, tier)
	}
	if needAdmin && (cfg.RPCUser == "" || cfg.RPCPass == "" || len(cfg.RPCListeners) == 0) {
		return fmt.Errorf("native %s control requires administrator RPC and explicit loopback listeners", tier)
	}
	// Existing RPC is used for ordinary warm-up and canonical readback.
	for _, addr := range cfg.RPCListeners {
		host, _, err := net.SplitHostPort(addr)
		if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
			return fmt.Errorf("native %s control requires loopback RPC listeners", tier)
		}
	}
	return nil
}

func (c *nativeMRPCTestControl) full() bool {
	return c.profile.ArrivalMode == blockchain.DevBTCNativeArrivalF
}

func (c *nativeMRPCTestControl) transparent() bool {
	return c.profile.ArrivalMode == blockchain.DevBTCNativeArrivalT
}

func (c *nativeMRPCTestControl) scopedRegistration() bool {
	return c.full() || c.transparent() || c.profile.RPCTestNativeMHasExplicitSlot()
}

func (c *nativeMRPCTestControl) scopedTier() string {
	if c.profile.RPCTestNativeMHasExplicitSlot() {
		return "M explicit-slot"
	}
	if c.transparent() {
		return "T"
	}
	return "F"
}

func (c *nativeMRPCTestControl) magics() (request, ack, proposal string) {
	if c.btcETHFull != nil {
		return "XBR1", "XBA1", "XBP1"
	}
	switch c.profile.ArrivalMode {
	case blockchain.DevBTCNativeArrivalM:
		return "XMR1", "XMA1", "XMP1"
	case blockchain.DevBTCNativeArrivalF:
		return "XFR1", "XFA1", "XFP1"
	case blockchain.DevBTCNativeArrivalT:
		return "XTR1", "XTA1", "XTP1"
	case blockchain.DevETHNativeArrivalT:
		return "XER1", "XEA1", "XEP1"
	default:
		return "", "", ""
	}
}

func nativeMUnnamedStream(addr net.Addr) bool {
	unix, ok := addr.(*net.UnixAddr)
	return ok && unix != nil && unix.Net == "unix" && unix.Name == ""
}

func (c *nativeMRPCTestControl) closeTransport() {
	c.closeOnce.Do(func() {
		close(c.stop)
		_ = c.conn.Close()
	})
}

func (c *nativeMRPCTestControl) closeAndDrain() {
	c.closeTransport()
	if c.started.Load() {
		<-c.drained
	}
}

func (c *nativeMRPCTestControl) outcome() <-chan error { return c.result }

func (c *nativeMRPCTestControl) finish(err error) {
	c.resultOnce.Do(func() { c.result <- err })
}

func (c *nativeMRPCTestControl) walletStarted(err error) {
	if err != nil {
		c.finish(fmt.Errorf("native M fixture STP startup: %w", err))
		c.closeTransport()
		return
	}
	close(c.walletReady)
}

func (c *nativeMRPCTestControl) start(s *server) {
	c.started.Store(true)
	go func() {
		defer close(c.drained)
		defer c.closeTransport()
		err := c.serve(s)
		select {
		case <-c.stop:
			// An owned close interrupts only the FD, not active chain work.
			c.finish(nil)
		default:
			c.finish(err)
		}
	}()
}

type nativeMRequest struct {
	op               byte
	parent, r, block chainhash.Hash
	raw              []byte
}

// XMR1 (M) or XFR1 (F) || op || parent || R || block || lenBE32 || bytes. Hash fields use
// chainhash's internal byte order. Ops 2/4 name a block, op 3 has no body.
// Plain h32 and the isolated T/F rollback replacement at h36 leave R zero. M-only ops 5/6 prefix
// the body with H, then the exact FF (5) or exact approved block (6).
// The T-only BTC pair 7/8 and ETH pair 9/10 each send the exact FF or
// approved block with no H prefix. The D3 h36 plain pair references N, not R.
// The named XER1-only ops 11/12 name N and carry the exact local T Full or
// final h37 block. Their R:0 is the signed vin 0, not separate frame data.
// F-only op 13 checks H || Full against P34 without advancing the tip.
func (c *nativeMRPCTestControl) read() (nativeMRequest, error) {
	var req nativeMRequest
	var header [nativeMControlHeader]byte
	// Running an ordinary pre-v2 warm-up does not start a request deadline.
	// After the first byte, both the remaining header and body are bounded.
	if _, err := io.ReadFull(c.conn, header[:1]); err != nil {
		return req, err
	}
	if err := c.conn.SetReadDeadline(time.Now().Add(nativeMControlIOTimeout)); err != nil {
		return req, err
	}
	if _, err := io.ReadFull(c.conn, header[1:]); err != nil {
		return req, fmt.Errorf("incomplete native M control header: %w", err)
	}
	req.op = header[4]
	copy(req.parent[:], header[5:37])
	copy(req.r[:], header[37:69])
	copy(req.block[:], header[69:101])
	length := binary.BigEndian.Uint32(header[101:])
	limit := uint32(wire.MaxBlockPayload)
	needsR := false
	namedCombinedF := c.btcETHFull != nil
	if namedCombinedF && (req.op < nativeMControlApprove || req.op > nativeMControlPlainApprove) {
		return req, fmt.Errorf("operation unavailable in the named BTC to ETH F lane")
	}
	switch req.op {
	case nativeMControlApprove:
		limit = blockchain.MaxBlockBaseSize
		needsR = !namedCombinedF
		if namedCombinedF && ((length == 0) != (req.r == (chainhash.Hash{}))) {
			return req, fmt.Errorf("named BTC to ETH F request must name a member or plain bridge, not both")
		}
		if req.block != (chainhash.Hash{}) || needsR && length == 0 {
			return req, fmt.Errorf("native M approval request has a block hash")
		}
	case nativeMControlReceive:
		needsR = !namedCombinedF
		if namedCombinedF && req.r == (chainhash.Hash{}) {
			limit = nativeMControlPlainLimit + scommon.MaxPOSApprovalSignatureSize + 1
		}
		if req.block == (chainhash.Hash{}) || length == 0 {
			return req, fmt.Errorf("native M receive request has no block hash")
		}
	case nativeMControlPlainPropose:
		if req.block != (chainhash.Hash{}) || length != 0 {
			return req, fmt.Errorf("plain Core proposal request must contain only its parent and R reference")
		}
	case nativeMControlPlainApprove:
		limit = nativeMControlSignedPlainLimit
		if req.block == (chainhash.Hash{}) || length <= 2 {
			return req, fmt.Errorf("plain Bootstrap approval request needs its signed Core block")
		}
	case nativeMControlSpendApprove, nativeMControlSpendReceive:
		if c.full() || c.profile.ArrivalMode != blockchain.DevBTCNativeArrivalM || length <= chainhash.HashSize {
			return req, fmt.Errorf("native M spend fixture request is unavailable")
		}
		needsR = true
		if req.op == nativeMControlSpendApprove {
			limit = chainhash.HashSize + (32 << 10)
			if req.block != (chainhash.Hash{}) {
				return req, fmt.Errorf("native M spend proposal cannot already name a block")
			}
		} else {
			limit += chainhash.HashSize
			if req.block == (chainhash.Hash{}) {
				return req, fmt.Errorf("native M spend delivery must name its approved block")
			}
		}
	case nativeTControlDescendApprove, nativeTControlDescendReceive:
		if !c.transparent() || c.profile.EthereumGenesis != "" || length == 0 {
			return req, fmt.Errorf("native T D3 fixture request is unavailable")
		}
		needsR = true
		if req.op == nativeTControlDescendApprove {
			limit = 32 << 10
			if req.block != (chainhash.Hash{}) {
				return req, fmt.Errorf("native T D3 proposal cannot already name a block")
			}
		} else if req.block == (chainhash.Hash{}) {
			return req, fmt.Errorf("native T D3 delivery must name its approved block")
		}
	case nativeTControlETHDescendApprove, nativeTControlETHDescendReceive:
		if !c.transparent() || c.profile.EthereumGenesis == "" || length == 0 {
			return req, fmt.Errorf("native T ETH D3 fixture request is unavailable")
		}
		needsR = true
		if req.op == nativeTControlETHDescendApprove {
			limit = 32 << 10
			if req.block != (chainhash.Hash{}) {
				return req, fmt.Errorf("native T ETH D3 proposal cannot already name a block")
			}
		} else if req.block == (chainhash.Hash{}) {
			return req, fmt.Errorf("native T ETH D3 delivery must name its approved block")
		}
	case nativeTControlMinePool:
		if !(c.transparent() || c.profile.ArrivalMode == blockchain.DevBTCNativeArrivalM || c.full()) || length != 0 || req.block != (chainhash.Hash{}) {
			return req, fmt.Errorf("native pool mining requires its configured fixture")
		}
		needsR = true
	case nativeTControlPoolPropose, nativeTControlPoolApprove:
		if !(c.transparent() || c.profile.ArrivalMode == blockchain.DevBTCNativeArrivalM && c.profile.SemiVerifiers != nil || c.full() && c.profile.FullMoveVerifier != nil) || c.profile.IndexerEndpoint == "" {
			return req, fmt.Errorf("native T pool proposal requires the configured indexed fixture")
		}
		needsR = true
		if req.op == nativeTControlPoolPropose {
			if length != 0 || req.block != (chainhash.Hash{}) {
				return req, fmt.Errorf("unexpected Core proposal body")
			}
		} else if length <= 2 || req.block == (chainhash.Hash{}) {
			return req, fmt.Errorf("missing signed Core proposal")
		}
	case nativeFControlSpendCheck:
		if !c.full() || length <= chainhash.HashSize || req.block != (chainhash.Hash{}) {
			return req, fmt.Errorf("native F spend preflight is unavailable")
		}
		needsR = true
		limit = chainhash.HashSize + (32 << 10)
	case nativeETHTLocalApprove, nativeETHTLocalReceive:
		if c.profile.ArrivalMode != blockchain.DevETHNativeArrivalT || length == 0 {
			return req, fmt.Errorf("paired ETH T local spend request is unavailable")
		}
		needsR = true // the existing ID field is N, not R, for this operation
		if req.op == nativeETHTLocalApprove {
			limit = 32 << 10
			if req.block != (chainhash.Hash{}) {
				return req, fmt.Errorf("paired ETH T local proposal cannot name an approved block")
			}
		} else if req.block == (chainhash.Hash{}) {
			return req, fmt.Errorf("paired ETH T local delivery must name its approved block")
		}
	default:
		return req, fmt.Errorf("unknown native M control operation")
	}
	request, _, _ := c.magics()
	if string(header[:4]) != request || req.parent == (chainhash.Hash{}) ||
		(needsR && req.r == (chainhash.Hash{})) || length > limit {
		return req, fmt.Errorf("invalid native M control frame")
	}
	req.raw = make([]byte, int(length))
	if _, err := io.ReadFull(c.conn, req.raw); err != nil {
		return req, fmt.Errorf("incomplete native M control body: %w", err)
	}
	if err := c.conn.SetReadDeadline(time.Time{}); err != nil {
		return req, err
	}
	return req, nil
}

type nativeMResult struct {
	height   int32
	block    chainhash.Hash
	proposal []byte // op 3 only: unsigned block with an authenticated Core transport signature
}

// XMA1 (M) or XFA1 (F) || status || heightBE32 || block || R. Status 0 acknowledges the
// actual canonical result; status 1 supplies no state claim or coordinates.
// Op 3 instead has an XMP1 (M) or XFP1 (F) reply with an extra lenBE32 and the signed Core
// proposal frame. This reply is never an acknowledgement of chain state.
func (c *nativeMRPCTestControl) reply(req nativeMRequest, result nativeMResult, err error) error {
	var header [nativeMControlReply + 4]byte
	msg := header[:nativeMControlReply]
	_, ack, proposal := c.magics()
	copy(msg[:4], ack)
	if req.op == nativeMControlPlainPropose || req.op == nativeTControlPoolPropose {
		msg = header[:]
		copy(msg[:4], proposal)
		limit := nativeMControlSignedPlainLimit
		if req.op == nativeTControlPoolPropose {
			limit = wire.MaxBlockPayload
		}
		if err == nil && (len(result.proposal) == 0 || len(result.proposal) > limit) {
			err = fmt.Errorf("invalid plain Core reply")
		}
	}
	if err != nil {
		msg[4] = 1
	} else {
		binary.BigEndian.PutUint32(msg[5:9], uint32(result.height))
		copy(msg[9:41], result.block[:])
		copy(msg[41:nativeMControlReply], req.r[:])
		if req.op == nativeMControlPlainPropose || req.op == nativeTControlPoolPropose {
			binary.BigEndian.PutUint32(msg[nativeMControlReply:], uint32(len(result.proposal)))
			msg = append(msg, result.proposal...)
		}
	}
	if err := c.conn.SetWriteDeadline(time.Now().Add(nativeMControlIOTimeout)); err != nil {
		return err
	}
	n, err := c.conn.Write(msg)
	if err == nil && n != len(msg) {
		return io.ErrShortWrite
	}
	return err
}

func (c *nativeMRPCTestControl) serve(s *server) error {
	for {
		req, err := c.read()
		if err == io.EOF {
			return nil // owner's clean close is not an operation acknowledgement
		}
		if err != nil {
			return err
		}
		select {
		case <-c.stop:
			return nil
		case <-c.walletReady:
		default:
			// A pre-ready request is never held until wallet startup:
			// its owner may already be gone before readiness changes.
			if err := c.reply(req, nativeMResult{}, fmt.Errorf("native M fixture wallet is not ready")); err != nil {
				return err
			}
			continue
		}
		select {
		case <-c.stop:
			return nil
		default:
		}
		result, opErr := c.apply(s, req)
		if opErr != nil {
			srvrLog.Warnf("Native XAP fixture operation %d rejected: %v", req.op, opErr)
		}
		if err := c.reply(req, result, opErr); err != nil {
			return err
		}
	}
}

func (c *nativeMRPCTestControl) apply(s *server, req nativeMRequest) (nativeMResult, error) {
	if c.full() && (s.nativeMControl != c || !s.chain.DevBTCNativeFRegistrationEnabled() || c.profile.FirstHeight != 32) {
		return nativeMResult{}, fmt.Errorf("native F controller requires the actual stock F chain scope")
	}
	if c.transparent() && (s.nativeMControl != c || !s.chain.DevBTCNativeTRegistrationEnabled() || c.profile.FirstHeight != 32) {
		return nativeMResult{}, fmt.Errorf("native T controller requires the actual stock T chain scope")
	}
	if c.profile.RPCTestNativeMHasExplicitSlot() && (s.nativeMControl != c || !s.chain.MatchesRPCTestNativeMConfig(c.profile)) {
		return nativeMResult{}, fmt.Errorf("native M controller requires the actual explicit-slot chain profile")
	}
	if s.chainParams.Net != wire.RegNet || !s.chain.IsCurrent() || !s.chain.POSReady() ||
		s.ConnectedCount() != 0 || s.posMiner.IsMining() {
		return nativeMResult{}, fmt.Errorf("native M fixture parent or peer isolation is not ready")
	}
	best := s.chain.BestSnapshot()
	if best == nil || best.Hash != req.parent || best.Height < 0 || best.Height == math.MaxInt32 ||
		!s.assetIndexer.InternalTipReady(int(best.Height), &req.parent) {
		return nativeMResult{}, fmt.Errorf("native M fixture requires its exact current parent")
	}
	height := best.Height + 1
	first := c.profile.FirstHeight
	if c.btcETHFull != nil {
		first = 32
	}
	if height < first || !s.chainParams.POSV2Active(height) {
		return nativeMResult{}, fmt.Errorf("native M fixture requires active PoS v2")
	}
	wallet, err := stp.GetPubKey()
	if err != nil {
		return nativeMResult{}, err
	}
	local := hex.EncodeToString(wallet)
	seq := s.assetIndexer.GetSeqMgr()
	if seq == nil || len(wallet) != 33 || local != s.miningPubKey {
		return nativeMResult{}, fmt.Errorf("native M fixture wallet or sorter is unavailable")
	}
	bootstrap, err := seq.POSBootstrap(int(height))
	slot, role := seq.GetCurrentMiningInfo(), seq.GetMiningInfo(local)
	if err != nil || bootstrap != common.GetBootstrapPubKey() || slot == nil || role == nil {
		return nativeMResult{}, fmt.Errorf("native M fixture lacks the actual stock signer or live slot")
	}
	if c.profile.ArrivalMode == blockchain.DevETHNativeArrivalT {
		return c.applyETHNativeTPair(s, req, best, seq, local, bootstrap, slot, role)
	}
	if c.btcETHFull != nil {
		return c.applyBTCETHFullControl(s, req, best, seq, local, bootstrap, slot, role)
	}
	if req.op == nativeMControlPlainPropose || req.op == nativeMControlPlainApprove {
		return c.applyPlain(s, req, best, seq, local, bootstrap, slot, role)
	}
	if req.op == nativeMControlSpendApprove || req.op == nativeMControlSpendReceive {
		// The verified explicit-slot profile is checked above; the
		// conversion also requires the exact owned proof source and parent.
		return c.applyMToT(s, req, best, seq, local, bootstrap, slot, role)
	}
	if req.op == nativeTControlDescendApprove || req.op == nativeTControlDescendReceive ||
		req.op == nativeTControlETHDescendApprove || req.op == nativeTControlETHDescendReceive {
		return c.applyTD3(s, req, best, seq, local, bootstrap, slot, role)
	}
	if req.op == nativeTControlMinePool {
		privateArrival := (c.profile.ArrivalMode == blockchain.DevBTCNativeArrivalM || c.full()) &&
			height == c.profile.FirstHeight+1
		if (!privateArrival && !s.chain.IndexedNativeSpendEnabled()) || local != bootstrap || slot.PubKey != local || role.NodeType != common.NODE_TYPE_BOOTSTRAP {
			return nativeMResult{}, fmt.Errorf("pool mining requires the actual scheduled Bootstrap")
		}
		msg, err := s.posMiner.OnTimeGenerateBlock()
		if err != nil {
			return nativeMResult{}, fmt.Errorf("pool template generation: %w", err)
		}
		if msg.Header.PrevBlock != req.parent || len(msg.Transactions) != 2 || msg.Transactions[1].TxHash() != req.r {
			return nativeMResult{}, fmt.Errorf("ordinary template did not select the expected pool transaction")
		}
		block, err := s.chain.ApprovePOSBlock(msg, bootstrap, stp.SignMsg)
		if err != nil {
			return nativeMResult{}, fmt.Errorf("pool approval: %w", err)
		}
		if !s.chain.MainChainHasBlock(block.Hash()) {
			return nativeMResult{}, fmt.Errorf("pool block is not canonical")
		}
		return nativeMResult{height: height, block: *block.Hash()}, nil
	}
	if req.op == nativeTControlPoolPropose || req.op == nativeTControlPoolApprove {
		return c.applyNativeTPoolCore(s, req, best, local, bootstrap, slot, role)
	}
	if req.op == nativeFControlSpendCheck {
		if !c.full() || best.Height != c.profile.FirstHeight+2 || slot.PubKey != bootstrap ||
			len(req.raw) <= chainhash.HashSize ||
			!(local == bootstrap && role.NodeType == common.NODE_TYPE_BOOTSTRAP && role.Father == nil ||
				local == common.GetCoreNodePubKey() && role.NodeType == common.NODE_TYPE_CORE &&
					role.Father != nil && role.Father.PubKey == bootstrap) {
			return nativeMResult{}, fmt.Errorf("native F spend preflight requires the exact enrolled parent and wallet")
		}
		lane, ok := any(s.chain).(interface {
			CheckDevNativeFSpendProof(context.Context, int32, chainhash.Hash, chainhash.Hash, chainhash.Hash, []byte) error
		})
		if !ok {
			return nativeMResult{}, fmt.Errorf("native F spend preflight is unavailable on this build")
		}
		var host chainhash.Hash
		copy(host[:], req.raw[:chainhash.HashSize])
		if host == (chainhash.Hash{}) {
			return nativeMResult{}, fmt.Errorf("native F spend requires H")
		}
		if err := lane.CheckDevNativeFSpendProof(context.Background(), best.Height, req.parent, host, req.r, req.raw[chainhash.HashSize:]); err != nil {
			return nativeMResult{}, err
		}
		if s.chain.BestSnapshot() != best || !s.assetIndexer.InternalTipReady(int(best.Height), &req.parent) ||
			s.assetIndexer.GetSeqMgr() != seq || s.ConnectedCount() != 0 || s.posMiner.IsMining() {
			return nativeMResult{}, fmt.Errorf("native F spend preflight parent changed")
		}
		// The acknowledgement is explicitly the unchanged parent, not an
		// admission receipt or an approved block.
		return nativeMResult{height: best.Height, block: best.Hash}, nil
	}
	scoped := c.scopedRegistration()
	if scoped && height != c.profile.FirstHeight+1 {
		return nativeMResult{}, fmt.Errorf("native %s controller only accepts the stock registration slot at h33", c.scopedTier())
	}
	if slot.PubKey != bootstrap {
		return nativeMResult{}, fmt.Errorf("native M fixture requires the scheduled Bootstrap slot")
	}

	var block *btcutil.Block
	var host chainhash.Hash
	switch req.op {
	case nativeMControlApprove:
		if local != bootstrap || role.NodeType != common.NODE_TYPE_BOOTSTRAP || scoped && role.Father != nil {
			return nativeMResult{}, fmt.Errorf("native M approval requires the actual Bootstrap wallet")
		}
		var msg *wire.MsgBlock
		if c.full() {
			_, frame, actualHost, parseErr := mining.ReadRPCTestBTCFAnchor(c.profile, req.raw)
			if parseErr != nil || frame.TxID() != req.r || frame.WitnessID() != req.r {
				return nativeMResult{}, fmt.Errorf("native F approval requires the exact expected FE")
			}
			host = actualHost
			msg, err = s.rpcServer.cfg.Generator.BuildRPCTestBTCFProposal(c.profile, s.assetIndexer, req.parent, req.raw)
		} else if c.transparent() {
			_, frame, actualHost, parseErr := mining.ReadRPCTestBTCTAnchor(c.profile, req.raw)
			if parseErr != nil || frame.TxID() != req.r || frame.WitnessID() != req.r {
				return nativeMResult{}, fmt.Errorf("native T approval requires the exact expected FE")
			}
			host = actualHost
			msg, err = s.rpcServer.cfg.Generator.BuildRPCTestBTCTProposal(c.profile, s.assetIndexer, req.parent, req.raw)
		} else {
			original, frame, parseErr := c.profile.ParseRPCTestNativeMAnchor(req.raw, blockchain.MaxBlockBaseSize)
			if parseErr != nil || frame.TxID() != req.r || frame.WitnessID() != req.r {
				return nativeMResult{}, fmt.Errorf("native M approval requires the exact expected FE")
			}
			var ok bool
			host, ok = scommon.DevBTCXAPAscendHint(original)
			if !ok || host == (chainhash.Hash{}) {
				return nativeMResult{}, fmt.Errorf("native M approval has no actual source host")
			}
			msg, err = s.rpcServer.cfg.Generator.BuildRPCTestBTCNativeMProposal(c.profile, s.assetIndexer, req.parent, req.raw)
		}
		if err != nil {
			return nativeMResult{}, err
		}
		block, err = s.chain.ApprovePOSBlock(msg, bootstrap, stp.SignMsg)
		if err != nil {
			return nativeMResult{}, err
		}
	case nativeMControlReceive:
		if local == bootstrap || role.NodeType != common.NODE_TYPE_CORE || role.Father == nil || role.Father.PubKey != bootstrap ||
			scoped && local != common.GetCoreNodePubKey() {
			return nativeMResult{}, fmt.Errorf("native M receipt delivery requires the actual enrolled Core wallet")
		}
		var err error
		block, host, err = c.decodeApproved(req)
		if err != nil {
			return nativeMResult{}, err
		}
		producer, signer, _, err := seq.POSMiningInfo(block.MsgBlock().Transactions[0], int(height))
		if err != nil || producer != bootstrap || signer != bootstrap ||
			s.chain.BestSnapshot() != best || !s.assetIndexer.InternalTipReady(int(best.Height), &req.parent) {
			return nativeMResult{}, fmt.Errorf("native M delivery has an unexpected producer or parent")
		}
		// Source replay and Bootstrap approval verification belong to this
		// Core's ordinary chain entry. No outer miner or writer lock is held.
		canonical, orphan, err := s.chain.ProcessBlock(block, blockchain.BFNone)
		if err != nil {
			return nativeMResult{}, err
		}
		if !canonical || orphan {
			return nativeMResult{}, fmt.Errorf("native M block did not become canonical")
		}
	default:
		return nativeMResult{}, fmt.Errorf("unknown native M operation")
	}
	return c.checkCommitted(s, req, block, host, height)
}

func (c *nativeMRPCTestControl) applyMToT(s *server, req nativeMRequest, best *blockchain.BestState,
	seq *scommon.MiningSequenceMgr, local, bootstrap string, slot, role *scommon.MiningInfo) (nativeMResult, error) {
	if s.nativeMControl != c || c.profile.ArrivalMode != blockchain.DevBTCNativeArrivalM || c.profile.FirstHeight != 32 ||
		best.Height != c.profile.FirstHeight+2 || slot.PubKey != bootstrap || len(req.raw) <= chainhash.HashSize {
		return nativeMResult{}, fmt.Errorf("native M spend fixture requires the stock closed Bootstrap slot")
	}
	lane, ok := any(s.chain).(interface {
		ApproveDevNativeMToTBlock(context.Context, int32, chainhash.Hash, chainhash.Hash, chainhash.Hash, []byte, string,
			func([]byte) ([]byte, error)) (*btcutil.Block, error)
		AcceptDevNativeMToTBlock(context.Context, int32, chainhash.Hash, chainhash.Hash, chainhash.Hash, chainhash.Hash, []byte) (*btcutil.Block, error)
		CheckDevNativeMToTCommit(context.Context, chainhash.Hash, chainhash.Hash, chainhash.Hash, chainhash.Hash, []byte) error
	})
	if !ok {
		return nativeMResult{}, fmt.Errorf("native M spend fixture is unavailable on this build")
	}
	var host chainhash.Hash
	copy(host[:], req.raw[:chainhash.HashSize])
	if host == (chainhash.Hash{}) || req.r == (chainhash.Hash{}) {
		return nativeMResult{}, fmt.Errorf("native M spend requires H and R")
	}
	body := req.raw[chainhash.HashSize:]
	pinned := func() bool {
		return s.chain.BestSnapshot() == best && s.assetIndexer.InternalTipReady(int(best.Height), &req.parent) &&
			s.assetIndexer.GetSeqMgr() == seq && s.ConnectedCount() == 0 && !s.posMiner.IsMining()
	}
	if !pinned() {
		return nativeMResult{}, fmt.Errorf("native M spend fixture parent changed")
	}
	ctx := context.Background()
	var block *btcutil.Block
	var err error
	if req.op == nativeMControlSpendApprove {
		if local != bootstrap || role.NodeType != common.NODE_TYPE_BOOTSTRAP || role.Father != nil {
			return nativeMResult{}, fmt.Errorf("native M spend approval requires the actual Bootstrap wallet")
		}
		msg, buildErr := s.rpcServer.cfg.Generator.BuildRPCTestNativeMToTProposal(ctx, c.profile, s.assetIndexer, req.parent, host, req.r, body)
		if buildErr != nil {
			return nativeMResult{}, buildErr
		}
		var raw bytes.Buffer
		if err := msg.Serialize(&raw); err != nil || !pinned() {
			return nativeMResult{}, fmt.Errorf("native M spend requires an exact current proposal")
		}
		block, err = lane.ApproveDevNativeMToTBlock(ctx, best.Height, req.parent, host, req.r, raw.Bytes(), bootstrap, stp.SignMsg)
	} else {
		if local == bootstrap || local != common.GetCoreNodePubKey() || role.NodeType != common.NODE_TYPE_CORE ||
			role.Father == nil || role.Father.PubKey != bootstrap {
			return nativeMResult{}, fmt.Errorf("native M spend delivery requires the actual Core wallet")
		}
		block, err = lane.AcceptDevNativeMToTBlock(ctx, best.Height, req.parent, host, req.r, req.block, body)
	}
	if err != nil {
		return nativeMResult{}, err
	}
	height := best.Height + 1
	tip, raw, err := nativeMCommittedBytes(s, block, req.parent, height)
	if err != nil {
		return nativeMResult{}, err
	}
	if req.op == nativeMControlSpendReceive {
		if tip.Hash != req.block || !bytes.Equal(raw, body) {
			return nativeMResult{}, fmt.Errorf("native M spend delivery did not preserve the approved bytes")
		}
	} else {
		locs, err := block.TxLoc()
		if err != nil || len(locs) != 2 {
			return nativeMResult{}, fmt.Errorf("native M spend did not commit its exact slot")
		}
		loc := locs[1]
		if loc.TxStart < 0 || loc.TxStart > len(raw) || loc.TxLen <= 0 || loc.TxLen > len(raw)-loc.TxStart ||
			!bytes.Equal(raw[loc.TxStart:loc.TxStart+loc.TxLen], body) {
			return nativeMResult{}, fmt.Errorf("native M spend approval changed the requested FF")
		}
	}
	if err := lane.CheckDevNativeMToTCommit(ctx, req.parent, host, req.r, tip.Hash, raw); err != nil {
		return nativeMResult{}, err
	}
	if s.ConnectedCount() != 0 || s.posMiner.IsMining() || s.chain.BestSnapshot() != tip {
		return nativeMResult{}, fmt.Errorf("native M spend is not the isolated canonical tip")
	}
	return nativeMResult{height: height, block: tip.Hash}, nil
}

func (c *nativeMRPCTestControl) applyTD3(s *server, req nativeMRequest, best *blockchain.BestState,
	seq *scommon.MiningSequenceMgr, local, bootstrap string, slot, role *scommon.MiningInfo) (nativeMResult, error) {
	eth := req.op == nativeTControlETHDescendApprove || req.op == nativeTControlETHDescendReceive
	approving := req.op == nativeTControlDescendApprove || req.op == nativeTControlETHDescendApprove
	if s.nativeMControl != c || !c.transparent() || c.profile.FirstHeight != 32 ||
		best.Height != c.profile.FirstHeight+2 || slot.PubKey != bootstrap || req.r == (chainhash.Hash{}) ||
		(c.profile.EthereumGenesis != "") != eth ||
		(eth && !s.chain.DevBTCNativeTETHD3ArchiveEnabled()) || (!eth && !s.chain.DevBTCNativeTD3ArchiveEnabled()) {
		return nativeMResult{}, fmt.Errorf("native T D3 fixture requires the stock closed Bootstrap slot")
	}
	var (
		approveBlock func(context.Context, chainhash.Hash, chainhash.Hash, []byte, string, func([]byte) ([]byte, error)) (*btcutil.Block, error)
		acceptBlock  func(context.Context, chainhash.Hash, chainhash.Hash, chainhash.Hash, []byte) (*btcutil.Block, error)
		checkCommit  func(context.Context, chainhash.Hash, chainhash.Hash, chainhash.Hash, []byte) error
	)
	if eth {
		lane, ok := any(s.chain).(interface {
			ApproveDevTETHD3Block(context.Context, chainhash.Hash, chainhash.Hash, []byte, string,
				func([]byte) ([]byte, error)) (*btcutil.Block, error)
			AcceptDevTETHD3Block(context.Context, chainhash.Hash, chainhash.Hash, chainhash.Hash, []byte) (*btcutil.Block, error)
			CheckDevTETHD3Commit(context.Context, chainhash.Hash, chainhash.Hash, chainhash.Hash, []byte) error
		})
		if !ok {
			return nativeMResult{}, fmt.Errorf("native T ETH D3 fixture is unavailable on this build")
		}
		approveBlock, acceptBlock, checkCommit = lane.ApproveDevTETHD3Block, lane.AcceptDevTETHD3Block, lane.CheckDevTETHD3Commit
	} else {
		lane, ok := any(s.chain).(interface {
			ApproveDevTD3Block(context.Context, chainhash.Hash, chainhash.Hash, []byte, string,
				func([]byte) ([]byte, error)) (*btcutil.Block, error)
			AcceptDevTD3Block(context.Context, chainhash.Hash, chainhash.Hash, chainhash.Hash, []byte) (*btcutil.Block, error)
			CheckDevTD3Commit(context.Context, chainhash.Hash, chainhash.Hash, chainhash.Hash, []byte) error
		})
		if !ok {
			return nativeMResult{}, fmt.Errorf("native T D3 fixture is unavailable on this build")
		}
		approveBlock, acceptBlock, checkCommit = lane.ApproveDevTD3Block, lane.AcceptDevTD3Block, lane.CheckDevTD3Commit
	}
	pinned := func() bool {
		return s.chain.BestSnapshot() == best && s.assetIndexer.InternalTipReady(int(best.Height), &req.parent) &&
			s.assetIndexer.GetSeqMgr() == seq && s.ConnectedCount() == 0 && !s.posMiner.IsMining()
	}
	if !pinned() {
		return nativeMResult{}, fmt.Errorf("native T D3 fixture parent changed")
	}
	ctx := context.Background()
	var block *btcutil.Block
	var err error
	if approving {
		if local != bootstrap || role.NodeType != common.NODE_TYPE_BOOTSTRAP || role.Father != nil {
			return nativeMResult{}, fmt.Errorf("native T D3 approval requires the actual Bootstrap wallet")
		}
		build := s.rpcServer.cfg.Generator.BuildRPCTestBTCTDescend
		if eth {
			build = s.rpcServer.cfg.Generator.BuildRPCTestBTCTETHDescend
		}
		msg, buildErr := build(c.profile, s.assetIndexer, req.parent, req.r, req.raw)
		if buildErr != nil {
			return nativeMResult{}, buildErr
		}
		var raw bytes.Buffer
		if err := msg.Serialize(&raw); err != nil || !pinned() {
			return nativeMResult{}, fmt.Errorf("native T D3 proposal changed")
		}
		block, err = approveBlock(ctx, req.parent, req.r, raw.Bytes(), bootstrap, stp.SignMsg)
	} else {
		if local == bootstrap || local != common.GetCoreNodePubKey() || role.NodeType != common.NODE_TYPE_CORE ||
			role.Father == nil || role.Father.PubKey != bootstrap {
			return nativeMResult{}, fmt.Errorf("native T D3 delivery requires the actual Core wallet")
		}
		block, err = acceptBlock(ctx, req.parent, req.r, req.block, req.raw)
	}
	if err != nil {
		return nativeMResult{}, err
	}
	height := best.Height + 1
	tip, raw, err := nativeMCommittedBytes(s, block, req.parent, height)
	if err != nil {
		return nativeMResult{}, err
	}
	if !approving {
		if tip.Hash != req.block || !bytes.Equal(raw, req.raw) {
			return nativeMResult{}, fmt.Errorf("native T D3 delivery did not preserve the approved block")
		}
	} else {
		locs, err := block.TxLoc()
		if err != nil || len(locs) != 2 {
			return nativeMResult{}, fmt.Errorf("native T D3 approval lost the exact FF slot")
		}
		loc := locs[1]
		if loc.TxStart < 0 || loc.TxStart > len(raw) || loc.TxLen <= 0 || loc.TxLen > len(raw)-loc.TxStart ||
			!bytes.Equal(raw[loc.TxStart:loc.TxStart+loc.TxLen], req.raw) {
			return nativeMResult{}, fmt.Errorf("native T D3 approval changed the requested FF")
		}
	}
	if err := checkCommit(ctx, req.parent, req.r, tip.Hash, raw); err != nil {
		return nativeMResult{}, err
	}
	if s.ConnectedCount() != 0 || s.posMiner.IsMining() || s.chain.BestSnapshot() != tip {
		return nativeMResult{}, fmt.Errorf("native T D3 is not the isolated canonical tip")
	}
	return nativeMResult{height: height, block: tip.Hash}, nil
}

func (c *nativeMRPCTestControl) readPlainTD3Parent(s *server, B, N chainhash.Hash,
	child string) (*blockchain.DevBTCNativeTD3ArchiveRead, error) {
	if !c.transparent() || N == (chainhash.Hash{}) {
		return nil, fmt.Errorf("plain T D3 successor must name its actual export")
	}
	readArchive, mode := s.chain.ReadDevBTCNativeTD3Archive, blockchain.DevBTCNativeTD3ArchiveMode
	if c.profile.EthereumGenesis != "" {
		readArchive, mode = s.chain.ReadDevBTCNativeTETHD3Archive, blockchain.DevBTCNativeTETHD3ArchiveMode
	}
	r, err := readArchive(N, c.profile.Universe, c.profile.Instance, c.profile.BitcoinGenesis)
	if err != nil || r == nil || r.Mode != mode ||
		r.Height != c.profile.FirstHeight+3 || r.BlockHash != B.String() || r.TxID != N.String() || r.ConfirmationBlockHash != child {
		return nil, fmt.Errorf("plain T D3 successor does not pin the actual committed export and successor")
	}
	return r, nil
}

// The real Core proposes; the Bootstrap validates that exact proposal on
// its own parent. T can add a plain h36 on its exact canonical D3;
// indexed T/F can also replace a detached h36 with a coinbase-only block.
// Stock submitblock can later deliver the approved plain block.
func (c *nativeMRPCTestControl) applyPlain(s *server, req nativeMRequest, best *blockchain.BestState,
	seq *scommon.MiningSequenceMgr, local, bootstrap string, slot, role *scommon.MiningInfo) (nativeMResult, error) {

	height := best.Height + 1
	if s.nativeMControl != c || c.profile.ArrivalMode != blockchain.DevBTCNativeArrivalM && !c.full() && !c.transparent() || c.profile.FirstHeight != 32 ||
		slot.PubKey != common.GetCoreNodePubKey() || slot.NodeType != common.NODE_TYPE_CORE ||
		slot.Father == nil || slot.Father.PubKey != bootstrap {
		return nativeMResult{}, fmt.Errorf("plain fixture block requires the stock direct Core slot")
	}
	if req.op == nativeMControlPlainPropose {
		if local != slot.PubKey || role != slot {
			return nativeMResult{}, fmt.Errorf("plain fixture proposal requires the scheduled Core wallet")
		}
	} else if local != bootstrap || role.NodeType != common.NODE_TYPE_BOOTSTRAP || role.Father != nil {
		return nativeMResult{}, fmt.Errorf("plain fixture approval requires the stock Bootstrap wallet")
	}
	var registration *btcutil.Block
	var export *blockchain.DevBTCNativeTD3ArchiveRead
	var host chainhash.Hash
	switch height {
	case c.profile.FirstHeight:
		if req.r != (chainhash.Hash{}) {
			return nativeMResult{}, fmt.Errorf("stock bridge must not name a registration")
		}
	case c.profile.FirstHeight + 2:
		if req.r == (chainhash.Hash{}) {
			return nativeMResult{}, fmt.Errorf("stock successor must name its actual parent registration")
		}
		var err error
		registration, host, err = c.plainRegistrationParent(s, best, req.r)
		if err != nil {
			return nativeMResult{}, err
		}
	case c.profile.FirstHeight + 4:
		if req.r == (chainhash.Hash{}) && (c.full() || c.transparent()) && s.chain.IndexedNativeSpendEnabled() && c.profile.EthereumGenesis == "" {
			// A real conflicting child after operator rollback, not a synthetic
			// shortened head. The plain template and stock approval still apply.
			break
		}
		var err error
		export, err = c.readPlainTD3Parent(s, req.parent, req.r, "")
		if err != nil {
			return nativeMResult{}, err
		}
	default:
		return nativeMResult{}, fmt.Errorf("plain fixture block is not the stock bridge or successor")
	}
	pinned := func() bool {
		return s.chain.BestSnapshot() == best && s.assetIndexer.InternalTipReady(int(best.Height), &req.parent) &&
			s.assetIndexer.GetSeqMgr() == seq && s.ConnectedCount() == 0 && !s.posMiner.IsMining()
	}
	if !pinned() {
		return nativeMResult{}, fmt.Errorf("plain fixture block parent changed")
	}
	if req.op == nativeMControlPlainPropose {
		var msg *wire.MsgBlock
		var err error
		if export != nil && c.profile.EthereumGenesis != "" {
			msg, err = s.rpcServer.cfg.Generator.BuildRPCTestBTCTETHD3Child(c.profile, s.assetIndexer, req.parent, req.r)
		} else if export != nil {
			msg, err = s.rpcServer.cfg.Generator.BuildRPCTestBTCTD3Child(c.profile, s.assetIndexer, req.parent, req.r)
		} else if c.full() {
			msg, err = s.rpcServer.cfg.Generator.BuildRPCTestBTCFPlain(c.profile, s.assetIndexer, req.parent)
		} else if c.transparent() {
			msg, err = s.rpcServer.cfg.Generator.BuildRPCTestBTCTPlain(c.profile, s.assetIndexer, req.parent)
		} else {
			msg, err = s.rpcServer.cfg.Generator.BuildRPCTestBTCNativeMPlainProposal(c.profile, s.assetIndexer, req.parent)
		}
		if err != nil {
			return nativeMResult{}, err
		}
		var raw bytes.Buffer
		if err := msg.Serialize(&raw); err != nil || raw.Len() == 0 || raw.Len() > nativeMControlPlainLimit {
			return nativeMResult{}, fmt.Errorf("plain Core proposal is not bounded canonical work")
		}
		// Match the existing PoS producer transport signature over the entire
		// unsigned block, not just the coinbase height and nonce.
		sig, err := stp.SignMsg(raw.Bytes())
		if err != nil || len(sig) == 0 || len(sig) > scommon.MaxPOSApprovalSignatureSize || !pinned() {
			return nativeMResult{}, fmt.Errorf("plain Core proposal signature or parent is unavailable")
		}
		payload := binary.BigEndian.AppendUint16(nil, uint16(len(sig)))
		payload = append(payload, sig...)
		payload = append(payload, raw.Bytes()...)
		return nativeMResult{height: height, block: msg.BlockHash(), proposal: payload}, nil
	}

	proposal, raw, err := decodeNativeMPlainProposal(req, slot.PubKey)
	if err != nil {
		return nativeMResult{}, err
	}
	producer, signer, reward, err := seq.POSMiningInfo(proposal.Transactions[0], int(height))
	if err != nil || producer != slot.PubKey || signer != bootstrap ||
		scommon.GetMiningAddress(proposal, s.chainParams) != reward || !pinned() {
		return nativeMResult{}, fmt.Errorf("plain Core proposal does not match the exact scheduled producer, reward and parent")
	}
	if c.scopedRegistration() && registration != nil {
		// h34 may approve only on the actual scoped B, still without a
		// child. Re-read that raw block and receipt after verifying the Core
		// signature. Do not hold a fixture lock across stock approval.
		current, currentHost, err := c.plainRegistrationParent(s, best, req.r)
		if err != nil || current == nil || *current.Hash() != *registration.Hash() || currentHost != host || !pinned() {
			return nativeMResult{}, fmt.Errorf("plain %s successor's exact registration parent or receipt changed", c.scopedTier())
		}
	}
	if export != nil {
		current, err := c.readPlainTD3Parent(s, req.parent, req.r, "")
		if err != nil || current.RawSHA256 != export.RawSHA256 || current.WitnessID != export.WitnessID || !pinned() {
			return nativeMResult{}, fmt.Errorf("plain T D3 successor's exact parent changed")
		}
	}
	block, err := s.chain.ApprovePOSBlock(proposal, bootstrap, stp.SignMsg)
	if err != nil {
		return nativeMResult{}, err
	}
	tip, committed, err := nativeMCommittedBytes(s, block, req.parent, height)
	if err != nil {
		return nativeMResult{}, err
	}
	// An approved byte match must include the coinbase witness. Removing only
	// its real approval must recreate the exact Core-signed proposal.
	approved := block.MsgBlock().Copy()
	if tip.Hash != req.block || len(committed) > nativeMControlPlainLimit+scommon.MaxPOSApprovalSignatureSize+1 ||
		len(approved.Transactions) != 1 || !blockchain.IsCoinBaseTx(approved.Transactions[0]) ||
		len(approved.Transactions[0].TxIn[0].Witness) != 2 {
		return nativeMResult{}, fmt.Errorf("plain approved block differs from the Core proposal")
	}
	approved.Transactions[0].TxIn[0].Witness = approved.Transactions[0].TxIn[0].Witness[:1]
	var unsigned bytes.Buffer
	if err := approved.Serialize(&unsigned); err != nil || !bytes.Equal(unsigned.Bytes(), raw) {
		return nativeMResult{}, fmt.Errorf("plain approved block did not preserve Core's exact bytes")
	}
	if registration != nil {
		if err := c.checkReceiptAt(s, tip, registration, best.Height, host, req.r, tip.Hash); err != nil {
			return nativeMResult{}, err
		}
	}
	if export != nil {
		current, err := c.readPlainTD3Parent(s, req.parent, req.r, tip.Hash.String())
		if err != nil || current.RawSHA256 != export.RawSHA256 || current.WitnessID != export.WitnessID {
			return nativeMResult{}, fmt.Errorf("plain T D3 successor did not extend the committed export")
		}
	}
	if s.ConnectedCount() != 0 || s.posMiner.IsMining() || s.chain.BestSnapshot() != tip {
		return nativeMResult{}, fmt.Errorf("plain approved block is no longer the isolated canonical tip")
	}
	return nativeMResult{height: height, block: tip.Hash}, nil
}

// Exercise the ordinary miner on the actual Core slot. This is only an
// owned test transport; both nodes still run the stock PoS validation.
func (c *nativeMRPCTestControl) applyNativeTPoolCore(s *server, req nativeMRequest, best *blockchain.BestState,
	local, bootstrap string, slot, role *scommon.MiningInfo) (nativeMResult, error) {
	height := best.Height + 1
	if !s.chain.IndexedNativeSpendEnabled() || slot.PubKey != common.GetCoreNodePubKey() ||
		slot.NodeType != common.NODE_TYPE_CORE || slot.Father == nil || slot.Father.PubKey != bootstrap {
		return nativeMResult{}, fmt.Errorf("pool proposal requires actual scheduled Core")
	}
	pinned := func() bool {
		return s.chain.BestSnapshot() == best && s.assetIndexer.InternalTipReady(int(best.Height), &req.parent) &&
			s.ConnectedCount() == 0 && !s.posMiner.IsMining()
	}
	match := func(msg *wire.MsgBlock) bool {
		return msg != nil && msg.Header.PrevBlock == req.parent && len(msg.Transactions) == 2 &&
			msg.Transactions[1].IsNativeXAP() && msg.Transactions[1].TxHash() == req.r
	}
	if req.op == nativeTControlPoolPropose {
		if local != slot.PubKey || role != slot || !pinned() {
			return nativeMResult{}, fmt.Errorf("wrong Core pool producer")
		}
		msg, err := s.posMiner.OnTimeGenerateBlock()
		if err != nil {
			return nativeMResult{}, err
		}
		if !match(msg) {
			return nativeMResult{}, fmt.Errorf("Core ordinary template omitted expected pool transaction")
		}
		var raw bytes.Buffer
		if err := msg.Serialize(&raw); err != nil {
			return nativeMResult{}, err
		}
		sig, err := stp.SignMsg(raw.Bytes())
		if err != nil || len(sig) == 0 || len(sig) > scommon.MaxPOSApprovalSignatureSize || !pinned() {
			return nativeMResult{}, fmt.Errorf("Core pool signature or parent unavailable")
		}
		payload := binary.BigEndian.AppendUint16(nil, uint16(len(sig)))
		payload = append(payload, sig...)
		payload = append(payload, raw.Bytes()...)
		if len(payload) > wire.MaxBlockPayload {
			return nativeMResult{}, fmt.Errorf("Core pool proposal too large")
		}
		return nativeMResult{height: height, block: msg.BlockHash(), proposal: payload}, nil
	}
	if local != bootstrap || role.NodeType != common.NODE_TYPE_BOOTSTRAP || role.Father != nil || !pinned() {
		return nativeMResult{}, fmt.Errorf("wrong pool proposal approver")
	}
	n := int(binary.BigEndian.Uint16(req.raw[:2]))
	if n == 0 || n > scommon.MaxPOSApprovalSignatureSize || n >= len(req.raw)-2 {
		return nativeMResult{}, fmt.Errorf("invalid Core pool signature frame")
	}
	der, raw := req.raw[2:2+n], req.raw[2+n:]
	pubBytes, err := hex.DecodeString(slot.PubKey)
	if err != nil {
		return nativeMResult{}, err
	}
	pub, err := btcec.ParsePubKey(pubBytes)
	if err != nil {
		return nativeMResult{}, err
	}
	sig, err := ecdsa.ParseDERSignature(der)
	if err != nil || !bytes.Equal(sig.Serialize(), der) || !anchortx.VerifyMessage(pub, raw, sig) {
		return nativeMResult{}, fmt.Errorf("invalid scheduled Core pool signature")
	}
	rd := bytes.NewReader(raw)
	var msg wire.MsgBlock
	if err := msg.Deserialize(rd); err != nil || rd.Len() != 0 || !match(&msg) || msg.BlockHash() != req.block {
		return nativeMResult{}, fmt.Errorf("Core pool proposal differs from expected block")
	}
	var canonical bytes.Buffer
	if err := msg.Serialize(&canonical); err != nil || !bytes.Equal(canonical.Bytes(), raw) {
		return nativeMResult{}, fmt.Errorf("noncanonical Core pool proposal")
	}
	if err := blockchain.ValidatePOSWitnessCommitment(btcutil.NewBlock(&msg), true); err != nil {
		return nativeMResult{}, err
	}
	seq := s.assetIndexer.GetSeqMgr()
	producer, signer, reward, err := seq.POSMiningInfo(msg.Transactions[0], int(height))
	if err != nil || producer != slot.PubKey || signer != bootstrap ||
		scommon.GetMiningAddress(&msg, s.chainParams) != reward || !pinned() {
		return nativeMResult{}, fmt.Errorf("Core pool proposal producer, reward or parent changed")
	}
	block, err := s.chain.ApprovePOSBlock(&msg, bootstrap, stp.SignMsg)
	if err != nil {
		return nativeMResult{}, err
	}
	tip, _, err := nativeMCommittedBytes(s, block, req.parent, height)
	if err != nil {
		return nativeMResult{}, err
	}
	approved := block.MsgBlock().Copy()
	if tip.Hash != req.block || !match(approved) || len(approved.Transactions[0].TxIn[0].Witness) != 2 {
		return nativeMResult{}, fmt.Errorf("approved Core pool block differs")
	}
	approved.Transactions[0].TxIn[0].Witness = approved.Transactions[0].TxIn[0].Witness[:1]
	var unsigned bytes.Buffer
	if err := approved.Serialize(&unsigned); err != nil || !bytes.Equal(unsigned.Bytes(), raw) {
		return nativeMResult{}, fmt.Errorf("approval changed Core pool proposal bytes")
	}
	return nativeMResult{height: height, block: tip.Hash}, nil
}

// The op 4 body is u16BE(DER length) || DER || canonical unsigned block.
func decodeNativeMPlainProposal(req nativeMRequest, core string) (*wire.MsgBlock, []byte, error) {
	if len(req.raw) <= 2 {
		return nil, nil, fmt.Errorf("plain Core proposal has no authentic frame")
	}
	n := int(binary.BigEndian.Uint16(req.raw[:2]))
	if n == 0 || n > scommon.MaxPOSApprovalSignatureSize || n >= len(req.raw)-2 || len(req.raw)-2-n > nativeMControlPlainLimit {
		return nil, nil, fmt.Errorf("plain Core proposal has an invalid bounded frame")
	}
	der, raw := req.raw[2:2+n], req.raw[2+n:]
	pubBytes, err := hex.DecodeString(core)
	if err != nil {
		return nil, nil, err
	}
	pub, err := btcec.ParsePubKey(pubBytes)
	if err != nil {
		return nil, nil, err
	}
	sig, err := ecdsa.ParseDERSignature(der)
	if err != nil || !bytes.Equal(sig.Serialize(), der) || !anchortx.VerifyMessage(pub, raw, sig) {
		return nil, nil, fmt.Errorf("plain proposal lacks the actual scheduled Core signature")
	}
	rd := bytes.NewReader(raw)
	var msg wire.MsgBlock
	if err := msg.BtcDecodeLegacy(rd, 0, wire.WitnessEncoding); err != nil || rd.Len() != 0 ||
		msg.Header.PrevBlock != req.parent || msg.BlockHash() != req.block || len(msg.Transactions) != 1 {
		return nil, nil, fmt.Errorf("plain Core proposal must be one ordinary coinbase on the expected parent")
	}
	if err := checkNativeMCoinbase(msg.Transactions[0]); err != nil {
		return nil, nil, err
	}
	var same bytes.Buffer
	if err := msg.Serialize(&same); err != nil || !bytes.Equal(same.Bytes(), raw) {
		return nil, nil, fmt.Errorf("plain Core proposal is not canonical unsigned bytes")
	}
	if err := blockchain.ValidatePOSWitnessCommitment(btcutil.NewBlock(&msg), true); err != nil {
		return nil, nil, err
	}
	return &msg, raw, nil
}

func (c *nativeMRPCTestControl) plainRegistrationParent(s *server, best *blockchain.BestState,
	r chainhash.Hash) (*btcutil.Block, chainhash.Hash, error) {

	var noHost chainhash.Hash
	if !s.chain.CanServeBlock(&best.Hash) {
		return nil, noHost, fmt.Errorf("plain successor's registration parent is not canonical")
	}
	var raw []byte
	if err := s.db.View(func(tx database.Tx) error {
		got, err := tx.FetchBlock(&best.Hash)
		if err != nil {
			return err
		}
		raw = bytes.Clone(got)
		return nil
	}); err != nil {
		return nil, noHost, err
	}
	rd := bytes.NewReader(raw)
	var msg wire.MsgBlock
	if err := msg.Deserialize(rd); err != nil || rd.Len() != 0 || msg.BlockHash() != best.Hash {
		return nil, noHost, fmt.Errorf("plain successor's archived registration parent does not match")
	}
	block, host, err := c.matchApproved(&msg, raw, r)
	if err != nil {
		return nil, noHost, err
	}
	if err := c.checkReceiptAt(s, best, block, best.Height, host, r, chainhash.Hash{}); err != nil {
		return nil, noHost, err
	}
	return block, host, nil
}

func (c *nativeMRPCTestControl) decodeApproved(req nativeMRequest) (*btcutil.Block, chainhash.Hash, error) {
	rd := bytes.NewReader(req.raw)
	var msg wire.MsgBlock
	if err := msg.Deserialize(rd); err != nil || rd.Len() != 0 ||
		msg.Header.PrevBlock != req.parent || msg.BlockHash() != req.block {
		return nil, chainhash.Hash{}, fmt.Errorf("native M delivery requires the exact approved parent and block")
	}
	return c.matchApproved(&msg, req.raw, req.r)
}

func checkNativeMCoinbase(coinbase *wire.MsgTx) error {
	if coinbase == nil || !blockchain.IsCoinBaseTx(coinbase) || len(coinbase.TxOut) != 3 {
		return fmt.Errorf("native M fixture requires its actual coinbase")
	}
	for _, out := range coinbase.TxOut {
		if out == nil || out.Value != 0 || len(out.Assets) != 0 || out.SAssets != nil {
			return fmt.Errorf("native M fixture coinbase cannot carry a fee")
		}
	}
	return nil
}

func (c *nativeMRPCTestControl) matchApproved(msg *wire.MsgBlock, raw []byte, r chainhash.Hash) (*btcutil.Block, chainhash.Hash, error) {
	var noHost chainhash.Hash
	if len(msg.Transactions) != 2 {
		return nil, noHost, fmt.Errorf("native M delivery requires the exact full two-transaction block")
	}
	if err := checkNativeMCoinbase(msg.Transactions[0]); err != nil {
		return nil, noHost, err
	}
	tx := msg.Transactions[1]
	var host chainhash.Hash
	if c.full() {
		var anchor bytes.Buffer
		if tx == nil || tx.SerializeSize() > blockchain.MaxBlockBaseSize || tx.Serialize(&anchor) != nil {
			return nil, noHost, fmt.Errorf("native F delivery requires one bounded stock F transaction")
		}
		_, frame, actualHost, err := mining.ReadRPCTestBTCFAnchor(c.profile, anchor.Bytes())
		if err != nil || frame.TxID() != r || frame.WitnessID() != r {
			return nil, noHost, fmt.Errorf("native F delivery requires the exact FE at slot 1")
		}
		host = actualHost
	} else if c.transparent() {
		var anchor bytes.Buffer
		if tx == nil || tx.SerializeSize() > blockchain.MaxBlockBaseSize || tx.Serialize(&anchor) != nil {
			return nil, noHost, fmt.Errorf("native T delivery requires one bounded stock T transaction")
		}
		_, frame, actualHost, err := mining.ReadRPCTestBTCTAnchor(c.profile, anchor.Bytes())
		if err != nil || frame.TxID() != r || frame.WitnessID() != r {
			return nil, noHost, fmt.Errorf("native T delivery requires the exact FE at slot 1")
		}
		host = actualHost
	} else {
		frame, err := c.profile.EncodeRPCTestNativeMAnchor(tx, blockchain.MaxBlockBaseSize)
		if err != nil || frame.TxID() != r || frame.WitnessID() != r {
			return nil, noHost, fmt.Errorf("native M delivery requires the exact FE at slot 1")
		}
		var ok bool
		host, ok = scommon.DevBTCXAPAscendHint(tx)
		if !ok || host == (chainhash.Hash{}) {
			return nil, noHost, fmt.Errorf("native M delivery has no actual source host")
		}
	}
	var roundtrip bytes.Buffer
	if err := msg.Serialize(&roundtrip); err != nil || !bytes.Equal(roundtrip.Bytes(), raw) {
		return nil, noHost, fmt.Errorf("native M delivery is not canonical full block bytes")
	}
	block := btcutil.NewBlock(msg)
	if err := blockchain.ValidatePOSWitnessCommitment(block, false); err != nil {
		return nil, noHost, err
	}
	return block, host, nil
}

func (c *nativeMRPCTestControl) checkCommitted(s *server, req nativeMRequest, block *btcutil.Block,
	host chainhash.Hash, height int32) (nativeMResult, error) {

	tip, raw, err := nativeMCommittedBytes(s, block, req.parent, height)
	if err != nil {
		return nativeMResult{}, err
	}
	if req.op == nativeMControlReceive && !bytes.Equal(raw, req.raw) {
		return nativeMResult{}, fmt.Errorf("native M full committed bytes changed")
	}
	if c.scopedRegistration() {
		_, actual, err := c.matchApproved(block.MsgBlock(), raw, req.r)
		if err != nil || actual != host {
			return nativeMResult{}, fmt.Errorf("native %s committed slot differs from the approved block", c.scopedTier())
		}
		if req.op == nativeMControlApprove {
			var member bytes.Buffer
			if err := block.MsgBlock().Transactions[1].Serialize(&member); err != nil || !bytes.Equal(member.Bytes(), req.raw) {
				return nativeMResult{}, fmt.Errorf("native %s committed FE differs from the requested transaction", c.scopedTier())
			}
		}
	}
	if err := c.checkReceiptAt(s, tip, block, height, host, req.r, chainhash.Hash{}); err != nil {
		return nativeMResult{}, err
	}
	return nativeMResult{height: height, block: tip.Hash}, nil
}

func nativeMCommittedBytes(s *server, block *btcutil.Block, parent chainhash.Hash, height int32) (*blockchain.BestState, []byte, error) {
	tip := s.chain.BestSnapshot()
	if block == nil || tip == nil || tip.Height != height || tip.Hash != *block.Hash() ||
		block.MsgBlock().Header.PrevBlock != parent || !s.chain.CanServeBlock(block.Hash()) {
		return nil, nil, fmt.Errorf("native M canonical block is not available")
	}
	want, err := block.Bytes()
	if err != nil {
		return nil, nil, err
	}
	if err := s.db.View(func(dbTx database.Tx) error {
		got, err := dbTx.FetchBlock(block.Hash())
		if err != nil || !bytes.Equal(got, want) {
			return fmt.Errorf("native M raw database block does not match")
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	return tip, want, nil
}

func (c *nativeMRPCTestControl) checkReceiptAt(s *server, tip *blockchain.BestState, block *btcutil.Block,
	height int32, host, r, successor chainhash.Hash) error {

	child := ""
	if successor == (chainhash.Hash{}) {
		if tip.Height != height || tip.Hash != *block.Hash() {
			return fmt.Errorf("native M receipt is not at its exact registration point")
		}
	} else {
		if tip.Height != height+1 || tip.Hash != successor {
			return fmt.Errorf("native M receipt does not have the exact next canonical point")
		}
		child = successor.String()
	}
	var view *blockchain.DevBTCNativeMRegistrationRead
	if c.full() {
		f, err := s.chain.ReadDevBTCNativeFRegistration(host, c.profile.Universe, c.profile.Instance, c.profile.BitcoinGenesis)
		if err != nil {
			return err
		}
		if f == nil || f.Mode != blockchain.DevBTCNativeFRegistrationMode {
			return fmt.Errorf("native F scoped canonical receipt is unavailable")
		}
		view = &f.DevBTCNativeMRegistrationRead
	} else if c.transparent() {
		t, err := s.chain.ReadDevBTCNativeTRegistration(host, c.profile.Universe, c.profile.Instance, c.profile.BitcoinGenesis)
		if err != nil {
			return err
		}
		if t == nil || t.Mode != blockchain.DevBTCNativeTRegistrationMode || t.Registration == nil || len(t.Registration.SourceSpends) != 1 {
			return fmt.Errorf("native T scoped canonical receipt is unavailable")
		}
		view = &t.DevBTCNativeMRegistrationRead
	} else {
		var err error
		view, err = s.chain.ReadDevBTCNativeMRegistration(host)
		if err != nil {
			return err
		}
	}
	if view == nil || view.TipHeight != tip.Height || view.TipHash != tip.Hash.String() ||
		view.Universe != hex.EncodeToString(c.profile.Universe[:]) || view.SourceInstance != c.profile.Instance ||
		view.SourceGenesis != c.profile.BitcoinGenesis || view.Registration == nil {
		return fmt.Errorf("native M scoped canonical receipt is unavailable")
	}
	record := view.Registration
	if record.OriginChain != scommon.DevXAPBTCChain || record.OriginHostTxID != host.String() ||
		record.DestinationChain != scommon.DevXAPSNChain || record.RegistrationTxID != r.String() ||
		record.RegistrationWTxID != r.String() || record.RegistrationVout == nil || *record.RegistrationVout != 0 || record.RegistrationTxIndex != 1 ||
		record.RegistrationHeight != height || record.RegistrationBlockHash != block.Hash().String() ||
		record.RegistrationParentHash != block.MsgBlock().Header.PrevBlock.String() || record.ConfirmationBlockHash != child ||
		s.ConnectedCount() != 0 || s.chain.BestSnapshot() != tip {
		return fmt.Errorf("native M canonical receipt does not match the requested slot and successor")
	}
	return nil
}
