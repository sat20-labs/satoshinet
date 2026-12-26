//go:build xap_plan_chain && xap_account_regtest

// Package xaplocal connects the two local account processes. No peer
// messages, wallet routes, shared databases or Internet listeners.
package xaplocal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Pins are public. The node never reads the Bitcoin RPC configuration.
type Pins struct {
	Instance    string
	Genesis     string
	PoolOwner   string
	Proofs      string `json:",omitempty"`
	Gas         string `json:",omitempty"`
	Precision   uint8  `json:",omitempty"`
	Start       uint64
	ETHStart    uint64
	NativeStart uint64
}

func (p Pins) Chains() []chainview.Activation {
	return []chainview.Activation{{Chain: envelope.PlanBTC, Start: p.NativeStart}, {Chain: accounteth.Chain, Start: p.NativeStart}}
}

// Accounts uses only public provisioning facts. No node endpoint, local
// credentials or wallet files enter the native process.
func (p Pins) Accounts(dir string) (indexapi.AccountStatus, *txscript.PlanM, error) {
	btc := envelope.PlanBTC
	u, err := envelope.NetworkUniverse(envelope.PlanNetwork)
	if err != nil {
		return indexapi.AccountStatus{}, nil, err
	}
	s := indexapi.AccountStatus{HostQuery: indexapi.HostQuery{Instance: p.Instance, Chain: btc, Genesis: envelope.PlanBTCParams().GenesisHash.String()}, StartHeight: p.Start, MaxActionBytes: 10000,
		Rules: account.Rules{Bitcoin: envelope.Context{Chain: btc, Universe: u}, Enabled: map[uint32]bool{btc: true, accounteth.Chain: true}, TickerRule: asset.TickerRule{Version: 1, Height: p.Start}, GasTxID: p.Gas, GasPrecision: p.Precision}}
	if p.Start == 0 || p.Start > chainindex.MaxHeight || envelope.PlanNetwork == envelope.Testnet && p.Genesis != envelope.SepoliaGenesis {
		return s, nil, indexapi.ErrInstance
	}
	s.Rules.ETHStart, s.Rules.NativeStart = p.ETHStart, p.NativeStart
	var keys *txcore.PlanKeys
	if p.Proofs != "" {
		pin, e := indexapi.ParseID(p.Proofs)
		if e != nil {
			return s, nil, e
		}
		keys, err = txcore.LoadPlanKeys(os.DirFS(filepath.Join(dir, "proofs")), pin, false)
		if err != nil {
			return s, nil, err
		}
	}
	return txscript.BindPlanKeys(s, p.Genesis, keys)
}

type Link struct {
	Profile *txscript.PlanM
	Pins
	dir string
	id  string
}

func Open(dir string) (*Link, error) {
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() || fi.Mode().Perm()&0077 != 0 {
		return nil, errors.New("XAP link requires a private directory (0700)")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "plan.json"))
	if err != nil {
		return nil, err
	}
	var p Pins
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		return nil, err
	}
	if d.Decode(new(any)) != io.EOF {
		return nil, indexapi.ErrInstance
	}
	for _, s := range []string{p.Instance, p.Genesis, p.PoolOwner} {
		if h, e := indexapi.ParseID(s); e != nil || h == ([32]byte{}) {
			return nil, indexapi.ErrInstance
		}
	}
	_, profile, err := p.Accounts(dir)
	if err != nil {
		return nil, err
	}
	if p.Proofs == "" {
		if _, err := os.Lstat(filepath.Join(dir, "proofs")); !errors.Is(err, os.ErrNotExist) {
			return nil, indexapi.ErrInstance
		}
	}
	b, _ := json.Marshal(p)
	return &Link{Profile: profile, Pins: p, dir: dir, id: indexapi.Hex(sha256.Sum256(b))}, nil
}

const (
	Archive  = "native.sock"
	Evidence = "facts.sock"
	maxBody  = 2*chainindex.MaxRecordBytes + 2*indexapi.MaxBytes
)

type Peer struct {
	client http.Client
	id     string
}

func (l *Link) Peer(name string) *Peer {
	path := filepath.Join(l.dir, name)
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}, DisableKeepAlives: true}
	return &Peer{id: l.id, client: http.Client{Transport: tr, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (p *Peer) call(ctx context.Context, path string, input, output any) error {
	data, err := json.Marshal(input)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", "http://local/"+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("X-Plan", p.id)
	r, err := p.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return chainview.ErrNotReady
	}
	defer r.Body.Close()
	switch r.StatusCode {
	case http.StatusOK:
	case http.StatusConflict:
		return chainview.ErrHistory
	case http.StatusForbidden:
		return indexapi.ErrInstance
	default:
		return chainview.ErrNotReady
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(b) > maxBody || json.Unmarshal(b, output) != nil {
		return chainview.ErrNotReady
	}
	return nil
}

func handle[I, O any](m *http.ServeMux, path string, fn func(context.Context, I) (O, error)) {
	m.HandleFunc("POST /"+path, func(w http.ResponseWriter, r *http.Request) {
		var in I
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
		dec.DisallowUnknownFields()
		if dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		out, err := fn(r.Context(), in)
		if err != nil {
			if errors.Is(err, chainview.ErrHistory) {
				w.WriteHeader(http.StatusConflict)
			} else {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			return
		}
		b, err := json.Marshal(out)
		if err != nil || len(b) > maxBody {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(b)
	})
}

type Service struct {
	server *http.Server
	Done   chan error
}

func (l *Link) Serve(name string, h http.Handler) (*Service, error) {
	if name != Archive && name != Evidence {
		return nil, indexapi.ErrRequest
	}
	ln, err := net.Listen("unix", filepath.Join(l.dir, name))
	if err != nil {
		return nil, err
	}
	srv := &http.Server{ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Plan") != l.id {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})}
	s := &Service{server: srv, Done: make(chan error, 1)}
	go func() { defer close(s.Done); s.Done <- srv.Serve(ln) }()
	return s, nil
}
func (s *Service) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := s.server.Shutdown(ctx)
	if err != nil {
		err = errors.Join(err, s.server.Close())
	}
	if e := <-s.Done; e != nil && !errors.Is(e, http.ErrServerClosed) {
		return errors.Join(err, e)
	}
	return err
}
