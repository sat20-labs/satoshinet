//go:build rpctest

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
)

const (
	nativeFArchivePath          = "/internal/xap/native-f/registration"
	nativeTArchivePath          = "/internal/xap/native-t/registration"
	nativeTD3ArchivePath        = "/internal/xap/native-t/descend"
	nativeTETHD3ArchivePath     = "/internal/xap/native-t/descend-eth"
	nativeETHNativeTArchivePath = "/internal/xap/native-t/eth-inbound"
	nativeBTCETHFullArchivePath = "/internal/xap/combined-f-eth/registration"
	nativeMToTArchivePath       = "/internal/xap/native-m/spend"
	nativeFArchiveMaxQuery      = 512
	nativeFArchiveMaxReply      = 16 << 20
	nativeFArchiveWriteLimit    = 10 * time.Second
)

const (
	nativeFParentPath     = "/internal/xap/native-f/parent"
	nativeFParentDomain   = "xap/dev/native-btc-f-parent/v1\x00"
	nativeFParentVersion  = uint32(1)
	nativeFParentMaxQuery = 1 << 10
	nativeFParentMaxReply = 16 << 10
)

const (
	nativeTParentPath   = "/internal/xap/native-t/parent"
	nativeTParentDomain = "xap/dev/native-btc-t-parent/v1\x00"
)

type nativeFArchiveQuery struct {
	HostTxID       string `json:"host_txid"`
	SourceInstance string `json:"source_instance"`
	SourceGenesis  string `json:"source_genesis"`
	Universe       string `json:"universe"`
}

// This private HTTP hook reserves the exact F and T parent paths so they
// cannot fall through to JSON-RPC. Archives retain their profile gating.
func (s *rpcServer) mountDevBTCNativeFRegistration(mux *http.ServeMux) {
	mux.HandleFunc(nativeFParentPath, s.serveDevBTCNativeFParent)
	mux.HandleFunc(nativeTParentPath, s.serveDevBTCNativeTParent)
	var path string
	var serve http.HandlerFunc
	switch {
	case s.cfg.Chain.DevBTCNativeFRegistrationEnabled():
		path, serve = nativeFArchivePath, s.serveDevBTCNativeFRegistration
	case s.cfg.Chain.DevBTCNativeTArchiveEnabled():
		path, serve = nativeTArchivePath, s.serveDevBTCNativeTRegistration
	case s.cfg.Chain.DevETHNativeTRegistrationEnabled():
		path, serve = nativeETHNativeTArchivePath, s.serveDevETHNativeTRegistration
	case s.cfg.Chain.DevBTCETHFullCombinedEnabled():
		path, serve = nativeBTCETHFullArchivePath, s.serveDevBTCETHFullRegistration
	case s.cfg.Chain.DevBTCNativeMToTArchiveEnabled():
		path, serve = nativeMToTArchivePath, s.serveDevBTCNativeMToTArchive
	default:
		return
	}
	if len(s.cfg.Listeners) == 0 {
		return
	}
	for _, listener := range s.cfg.Listeners {
		if listener == nil || !nativeFArchiveLoopbackTCP(listener.Addr()) {
			return
		}
	}
	mux.HandleFunc(path, serve)
	if path != nativeFArchivePath && s.cfg.Chain.DevBTCNativeFArchiveEnabled() {
		mux.HandleFunc(nativeFArchivePath, s.serveDevBTCNativeFRegistration)
	}
	if path == nativeTArchivePath {
		switch {
		case s.cfg.Chain.DevBTCNativeTD3ArchiveEnabled():
			mux.HandleFunc(nativeTD3ArchivePath, s.serveDevBTCNativeTD3Archive)
		case s.cfg.Chain.DevBTCNativeTETHD3ArchiveEnabled():
			mux.HandleFunc(nativeTETHD3ArchivePath, s.serveDevBTCNativeTETHD3Archive)
		}
	}
}

func nativeFArchiveLoopbackTCP(addr net.Addr) bool {
	a, ok := addr.(*net.TCPAddr)
	return ok && a != nil && a.Zone == "" && a.IP.IsLoopback() && a.Port > 0 && a.Port <= 65535
}

func nativeFArchiveAuthority(raw string) (net.IP, int, bool) {
	host, port, err := net.SplitHostPort(raw)
	ip := net.ParseIP(host)
	n, portErr := strconv.Atoi(port)
	return ip, n, err == nil && ip.IsLoopback() && portErr == nil && n > 0 && n <= 65535 && strconv.Itoa(n) == port
}

func nativeFArchiveHash(s string) (chainhash.Hash, bool) {
	var zero chainhash.Hash
	if len(s) != 2*chainhash.HashSize {
		return zero, false
	}
	h, err := chainhash.NewHashFromStr(s)
	if err != nil || *h == zero || h.String() != s {
		return zero, false
	}
	return *h, true
}

func (s *rpcServer) serveDevBTCNativeFRegistration(w http.ResponseWriter, r *http.Request) {
	chain := s.cfg.Chain
	serveDevBTCNativeArchive(s, w, r, nativeFArchivePath,
		chain.DevBTCNativeFArchiveEnabled, chain.ReadDevBTCNativeFRegistration)
}

func (s *rpcServer) serveDevBTCNativeTRegistration(w http.ResponseWriter, r *http.Request) {
	chain := s.cfg.Chain
	serveDevBTCNativeArchive(s, w, r, nativeTArchivePath,
		chain.DevBTCNativeTArchiveEnabled, chain.ReadDevBTCNativeTRegistration)
}

// In this paired lane host_txid names the original signed Ethereum host H.
func (s *rpcServer) serveDevETHNativeTRegistration(w http.ResponseWriter, r *http.Request) {
	chain := s.cfg.Chain
	serveDevBTCNativeArchive(s, w, r, nativeETHNativeTArchivePath,
		chain.DevETHNativeTRegistrationEnabled, chain.ReadDevETHNativeTRegistration)
}

func (s *rpcServer) serveDevBTCETHFullRegistration(w http.ResponseWriter, r *http.Request) {
	chain := s.cfg.Chain
	serveDevBTCNativeArchive(s, w, r, nativeBTCETHFullArchivePath,
		chain.DevBTCETHFullCombinedEnabled, chain.ReadDevBTCETHFullArchive)
}

// In the M spend archive host_txid names the native SatoshiNet spend N.
func (s *rpcServer) serveDevBTCNativeMToTArchive(w http.ResponseWriter, r *http.Request) {
	chain := s.cfg.Chain
	serveDevBTCNativeArchive(s, w, r, nativeMToTArchivePath,
		chain.DevBTCNativeMToTArchiveEnabled, chain.ReadDevBTCNativeMToTArchive)
}

func (s *rpcServer) serveDevBTCNativeTD3Archive(w http.ResponseWriter, r *http.Request) {
	chain := s.cfg.Chain
	serveDevBTCNativeArchive(s, w, r, nativeTD3ArchivePath,
		chain.DevBTCNativeTD3ArchiveEnabled, chain.ReadDevBTCNativeTD3Archive)
}

func (s *rpcServer) serveDevBTCNativeTETHD3Archive(w http.ResponseWriter, r *http.Request) {
	chain := s.cfg.Chain
	serveDevBTCNativeArchive(s, w, r, nativeTETHD3ArchivePath,
		chain.DevBTCNativeTETHD3ArchiveEnabled, chain.ReadDevBTCNativeTETHD3Archive)
}

// beginDevBTCNativeArchive applies the same private transport guard to
// each exact route. A successful caller must defer the returned release.
func beginDevBTCNativeArchive(s *rpcServer, w http.ResponseWriter, r *http.Request, path string,
	enabled func() bool) (release func()) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "close")
	r.Close = true
	if atomic.LoadInt32(&s.shutdown) != 0 {
		w.WriteHeader(http.StatusServiceUnavailable)
		return nil
	}
	local, _ := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	_, _, peerOK := nativeFArchiveAuthority(r.RemoteAddr)
	host, port, hostOK := nativeFArchiveAuthority(r.Host)
	if !peerOK || !hostOK || !nativeFArchiveLoopbackTCP(local) || !host.Equal(local.IP) || port != local.Port ||
		!enabled() || r.URL.IsAbs() || r.URL.EscapedPath() != path ||
		r.URL.RawQuery != "" || r.URL.ForceQuery || r.Header.Get("Origin") != "" ||
		r.Header.Get("Forwarded") != "" || r.Header.Get("X-Forwarded-For") != "" ||
		r.Header.Get("X-Forwarded-Host") != "" || r.Header.Get("X-Forwarded-Proto") != "" {
		w.WriteHeader(http.StatusNotFound)
		return nil
	}
	if s.limitConnections(w, r.RemoteAddr) {
		return nil
	}
	s.incrementClients()
	defer func() {
		if release == nil {
			s.decrementClients()
		}
	}()
	if len(r.Header.Values("Authorization")) != 1 {
		jsonAuthFail(w)
		return nil
	}
	if authorized, admin, err := s.checkAuth(r, true); err != nil || !authorized {
		jsonAuthFail(w)
		return nil
	} else if !admin {
		w.WriteHeader(http.StatusForbidden)
		return nil
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return nil
	}
	if r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Content-Encoding") != "" {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return nil
	}
	return s.decrementClients
}

// The server route supplies the matching path, enable check and scoped read.
func serveDevBTCNativeArchive[Reply any](s *rpcServer, w http.ResponseWriter, r *http.Request, path string,
	enabled func() bool, readRegistration func(chainhash.Hash, [32]byte, string, string) (*Reply, error)) {
	release := beginDevBTCNativeArchive(s, w, r, path, enabled)
	if release == nil {
		return
	}
	defer release()
	if r.ContentLength > nativeFArchiveMaxQuery {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	body := http.MaxBytesReader(w, r.Body, nativeFArchiveMaxQuery)
	defer body.Close()
	raw, err := io.ReadAll(body)
	var q nativeFArchiveQuery
	if err != nil || json.Unmarshal(raw, &q) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	encoded, err := json.Marshal(q)
	h, hostValid := nativeFArchiveHash(q.HostTxID)
	_, instanceValid := nativeFArchiveHash(q.SourceInstance)
	_, genesisValid := nativeFArchiveHash(q.SourceGenesis)
	u, universeErr := hex.DecodeString(q.Universe)
	if err != nil || !bytes.Equal(encoded, raw) || !hostValid || !instanceValid || !genesisValid ||
		universeErr != nil || len(u) != 32 || ([32]byte)(u) == ([32]byte{}) || hex.EncodeToString(u) != q.Universe {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if r.Context().Err() != nil || atomic.LoadInt32(&s.shutdown) != 0 {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	read, err := readRegistration(h, ([32]byte)(u), q.SourceInstance, q.SourceGenesis)
	if err != nil || read == nil || r.Context().Err() != nil || atomic.LoadInt32(&s.shutdown) != 0 {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	encoded, err = json.Marshal(read)
	if err != nil || len(encoded) > nativeFArchiveMaxReply ||
		http.NewResponseController(w).SetWriteDeadline(time.Now().Add(nativeFArchiveWriteLimit)) != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(encoded)
}

type nativeFParentQuery struct {
	Version           uint32 `json:"version"`
	Nonce             string `json:"nonce"`
	SourceInstance    string `json:"source_instance"`
	Universe          string `json:"universe"`
	BitcoinGenesis    string `json:"bitcoin_genesis"`
	SatoshiNetGenesis string `json:"satoshinet_genesis"`
	ParentHash        string `json:"parent_hash"`
	OriginHostTxID    string `json:"origin_host_txid"`
	RegistrationTxID  string `json:"registration_txid"`
}

type nativeFParentPrevout struct {
	Height     int32  `json:"height"`
	IsCoinbase bool   `json:"is_coinbase"`
	OutputHex  string `json:"output_hex"`
}

type nativeFParentReply struct {
	Version               uint32               `json:"version"`
	RequestSHA256         string               `json:"request_sha256"`
	OriginWitness         string               `json:"origin_wtxid"`
	XAPTxID               string               `json:"xap_txid"`
	XAPVout               uint32               `json:"xap_vout"`
	RegistrationBlockHash string               `json:"registration_block_hash"`
	Previous              nativeFParentPrevout `json:"previous"`
}

// The additional read is only offered by the same real F fixture server
// that owns its inherited control connection. The old archive does not
// require a controller and is deliberately not changed.
func (s *rpcServer) nativeFParentControl() *nativeMRPCTestControl {
	if len(s.cfg.Listeners) == 0 {
		return nil
	}
	for _, listener := range s.cfg.Listeners {
		if listener == nil || !nativeFArchiveLoopbackTCP(listener.Addr()) {
			return nil
		}
	}
	mgr, ok := s.cfg.ConnMgr.(*rpcConnManager)
	if !ok || mgr == nil || mgr.server == nil || mgr.server.rpcServer != s ||
		mgr.server.chain != s.cfg.Chain || !s.cfg.Chain.DevBTCNativeFRegistrationEnabled() {
		return nil
	}
	control := mgr.server.nativeMControl
	if control == nil || !control.full() || control.profile.FirstHeight != 32 {
		return nil
	}
	return control
}

func nativeFParentReady(control *nativeMRPCTestControl) bool {
	if control == nil || !control.started.Load() {
		return false
	}
	select {
	case <-control.stop:
		return false
	default:
	}
	select {
	case <-control.walletReady:
		return true
	default:
		return false
	}
}

func (s *rpcServer) serveDevBTCNativeFParent(w http.ResponseWriter, r *http.Request) {
	control := s.nativeFParentControl()
	release := beginDevBTCNativeArchive(s, w, r, nativeFParentPath, func() bool { return control != nil })
	if release == nil {
		return
	}
	defer release()
	if r.ContentLength > nativeFParentMaxQuery {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	body := http.MaxBytesReader(w, r.Body, nativeFParentMaxQuery)
	defer body.Close()
	raw, err := io.ReadAll(body)
	var q nativeFParentQuery
	if err != nil || json.Unmarshal(raw, &q) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	canonical, err := json.Marshal(q)
	parent, pOK := nativeFArchiveHash(q.ParentHash)
	host, hOK := nativeFArchiveHash(q.OriginHostTxID)
	registration, rOK := nativeFArchiveHash(q.RegistrationTxID)
	_, nonceOK := nativeFArchiveHash(q.Nonce)
	_, instanceOK := nativeFArchiveHash(q.SourceInstance)
	_, btcOK := nativeFArchiveHash(q.BitcoinGenesis)
	_, snOK := nativeFArchiveHash(q.SatoshiNetGenesis)
	u, uErr := hex.DecodeString(q.Universe)
	if err != nil || !bytes.Equal(canonical, raw) || q.Version != nativeFParentVersion ||
		!pOK || !hOK || !rOK || !nonceOK || !instanceOK || !btcOK || !snOK ||
		uErr != nil || len(u) != 32 || ([32]byte)(u) == ([32]byte{}) || hex.EncodeToString(u) != q.Universe {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	universe := ([32]byte)(u)
	if r.Context().Err() != nil || atomic.LoadInt32(&s.shutdown) != 0 || !nativeFParentReady(control) ||
		control.profile.Instance != q.SourceInstance || control.profile.BitcoinGenesis != q.BitcoinGenesis ||
		control.profile.Universe != universe {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	previous, err := s.cfg.Chain.ReadDevBTCNativeFParent(r.Context(), universe, q.SourceInstance,
		q.BitcoinGenesis, q.SatoshiNetGenesis, parent, host, registration)
	if err != nil || previous == nil || r.Context().Err() != nil ||
		atomic.LoadInt32(&s.shutdown) != 0 || !nativeFParentReady(control) {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	digest := sha256.Sum256(append([]byte(nativeFParentDomain), raw...))
	reply := nativeFParentReply{
		Version: nativeFParentVersion, RequestSHA256: hex.EncodeToString(digest[:]),
		OriginWitness: previous.OriginWitness, XAPTxID: previous.XAPTxID, XAPVout: previous.XAPVout,
		RegistrationBlockHash: previous.RegistrationBlock,
		Previous:              nativeFParentPrevout{Height: previous.Height, IsCoinbase: false, OutputHex: hex.EncodeToString(previous.Output)},
	}
	encoded, err := json.Marshal(reply)
	if err != nil || len(encoded) > nativeFParentMaxReply ||
		http.NewResponseController(w).SetWriteDeadline(time.Now().Add(nativeFArchiveWriteLimit)) != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(encoded)
}

// nativeTParentControl returns only the enrolled stock BTC T controller.
// This observation is not available from the ordinary node or another lane.
func (s *rpcServer) nativeTParentControl() *nativeMRPCTestControl {
	if len(s.cfg.Listeners) == 0 {
		return nil
	}
	for _, listener := range s.cfg.Listeners {
		if listener == nil || !nativeFArchiveLoopbackTCP(listener.Addr()) {
			return nil
		}
	}
	mgr, ok := s.cfg.ConnMgr.(*rpcConnManager)
	if !ok || mgr == nil || mgr.server == nil || mgr.server.rpcServer != s ||
		mgr.server.chain != s.cfg.Chain || !s.cfg.Chain.DevBTCNativeTRegistrationEnabled() {
		return nil
	}
	control := mgr.server.nativeMControl
	if control == nil || !control.transparent() || control.profile.FirstHeight != 32 ||
		control.profile.EthereumGenesis != "" || control.profile.EthereumSourceGenesis != "" {
		return nil
	}
	return control
}

func (s *rpcServer) serveDevBTCNativeTParent(w http.ResponseWriter, r *http.Request) {
	control := s.nativeTParentControl()
	release := beginDevBTCNativeArchive(s, w, r, nativeTParentPath, func() bool { return control != nil })
	if release == nil {
		return
	}
	defer release()
	// The parent observations share a canonical DTO and bounds, but the
	// paths, transcript domains and chain readers are not interchangeable.
	if r.ContentLength > nativeFParentMaxQuery {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	body := http.MaxBytesReader(w, r.Body, nativeFParentMaxQuery)
	defer body.Close()
	raw, err := io.ReadAll(body)
	var q nativeFParentQuery
	if err != nil || json.Unmarshal(raw, &q) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	canonical, err := json.Marshal(q)
	parent, pOK := nativeFArchiveHash(q.ParentHash)
	host, hOK := nativeFArchiveHash(q.OriginHostTxID)
	registration, rOK := nativeFArchiveHash(q.RegistrationTxID)
	_, nonceOK := nativeFArchiveHash(q.Nonce)
	_, instanceOK := nativeFArchiveHash(q.SourceInstance)
	_, btcOK := nativeFArchiveHash(q.BitcoinGenesis)
	_, snOK := nativeFArchiveHash(q.SatoshiNetGenesis)
	u, uErr := hex.DecodeString(q.Universe)
	if err != nil || !bytes.Equal(canonical, raw) || q.Version != nativeFParentVersion ||
		!pOK || !hOK || !rOK || !nonceOK || !instanceOK || !btcOK || !snOK || host == registration ||
		uErr != nil || len(u) != 32 || ([32]byte)(u) == ([32]byte{}) || hex.EncodeToString(u) != q.Universe {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	universe := ([32]byte)(u)
	if r.Context().Err() != nil || atomic.LoadInt32(&s.shutdown) != 0 || !nativeFParentReady(control) ||
		control.profile.Instance != q.SourceInstance || control.profile.BitcoinGenesis != q.BitcoinGenesis ||
		control.profile.Universe != universe {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	previous, err := s.cfg.Chain.ReadDevBTCNativeTParent(r.Context(), universe, q.SourceInstance,
		q.BitcoinGenesis, q.SatoshiNetGenesis, parent, host, registration)
	if err != nil || previous == nil || r.Context().Err() != nil ||
		atomic.LoadInt32(&s.shutdown) != 0 || !nativeFParentReady(control) {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	// This digest correlates the canonical request and reply. The
	// authenticated local node read, not the digest, supplies custody.
	digest := sha256.Sum256(append([]byte(nativeTParentDomain), raw...))
	reply := nativeFParentReply{
		Version: nativeFParentVersion, RequestSHA256: hex.EncodeToString(digest[:]),
		OriginWitness: previous.OriginWitness, XAPTxID: previous.XAPTxID, XAPVout: previous.XAPVout,
		RegistrationBlockHash: previous.RegistrationBlock,
		Previous:              nativeFParentPrevout{Height: previous.Height, IsCoinbase: false, OutputHex: hex.EncodeToString(previous.Output)},
	}
	encoded, err := json.Marshal(reply)
	if err != nil || len(encoded) > nativeFParentMaxReply ||
		http.NewResponseController(w).SetWriteDeadline(time.Now().Add(nativeFArchiveWriteLimit)) != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(encoded)
}
