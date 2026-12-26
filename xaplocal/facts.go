//go:build xap_plan_chain && xap_account_regtest

package xaplocal

import (
	"context"
	xwire "github.com/sat20-labs/xaplib/wire"
	"net/http"
	"slices"
	"sync/atomic"
	"time"

	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// No indexer database or implementation is linked into the node.
type Ledger interface {
	NodeView(context.Context) View
	NativeBacking(chainview.Point, indexapi.Frontier, wire.AssetName) (xwire.Backing, error)
	NativeRegistered(chainview.Point, indexapi.Frontier, wire.AssetName) (txscript.NativeXAPRegisteredAsset, error)
	PlanExport(context.Context, uint32, string) (indexapi.ExportSource, error)
	NativePrevious(chainview.Point, indexapi.Frontier, wire.OutPoint) (txscript.NativeXAPPrevout, indexapi.PlanReceipt, error)
	NativeFeeCut(context.Context, indexapi.Frontier, indexapi.ExternalCut) (indexapi.CutFacts, error)
	HistoricalFeeCut(context.Context, indexapi.Frontier, indexapi.Frontier, indexapi.ExternalCut) (indexapi.CutFacts, error)
}

type Origin struct {
	Parent chainview.Point
	Head   indexapi.Frontier
}
type View struct {
	BTC, ETH *Origin
	Current  *chainview.View
}

const viewLifetime = time.Second

type prevQuery struct {
	Point chainview.Point
	Head  indexapi.Frontier
	ID    wire.OutPoint
}
type assetQuery struct {
	Point chainview.Point
	Head  indexapi.Frontier
	Name  wire.AssetName
}
type prevResult struct {
	MChain, MIndex uint32
	Credit         txcore.NativeCInput
	Full           *txcore.NativeFSource
	Expanded       []byte
	Raw            []byte
	Assets         []txscript.NativeXAPRegisteredAsset
	Receipt        indexapi.PlanReceipt
}
type locator struct {
	Chain uint32
	ID    string
}
type cut struct {
	BTC, ETH indexapi.Frontier
	Query    indexapi.ExternalCut
}

func FactsHandler(l Ledger) http.Handler {
	m := http.NewServeMux()
	handle(m, "view", func(ctx context.Context, _ struct{}) (View, error) {
		// Leave time to return the historical prefix if a live host stalls.
		probe, cancel := context.WithTimeout(ctx, viewLifetime/2)
		defer cancel()
		return l.NodeView(probe), nil
	})
	handle(m, "export", func(ctx context.Context, q locator) (indexapi.ExportSource, error) {
		return l.PlanExport(ctx, q.Chain, q.ID)
	})
	handle(m, "cut", func(ctx context.Context, q cut) (indexapi.CutFacts, error) {
		return l.NativeFeeCut(ctx, q.BTC, q.Query)
	})
	handle(m, "history", func(ctx context.Context, q cut) (indexapi.CutFacts, error) {
		return l.HistoricalFeeCut(ctx, q.BTC, q.ETH, q.Query)
	})
	handle(m, "backing", func(_ context.Context, q assetQuery) (xwire.Backing, error) {
		return l.NativeBacking(q.Point, q.Head, q.Name)
	})
	handle(m, "registered", func(_ context.Context, q assetQuery) (txscript.NativeXAPRegisteredAsset, error) {
		return l.NativeRegistered(q.Point, q.Head, q.Name)
	})
	handle(m, "prev", func(_ context.Context, q prevQuery) (prevResult, error) {
		row, r, err := l.NativePrevious(q.Point, q.Head, q.ID)
		if err != nil {
			return prevResult{}, err
		}
		if row.Output == nil || len(row.Assets) != len(row.Output.Assets) {
			return prevResult{}, indexapi.ErrUnsupported
		}
		raw, err := outputBytes(row.Output)
		if err != nil {
			return prevResult{}, err
		}
		out := prevResult{Raw: raw, Receipt: r, MChain: row.MChain, MIndex: row.MIndex, Credit: row.Credit, Full: row.Full}
		if row.ExpandedF != nil {
			out.Expanded, err = outputBytes(row.ExpandedF)
			if err != nil {
				return prevResult{}, err
			}
		}
		for _, a := range row.Output.Assets {
			reg, ok := row.Assets[a.Name]
			if !ok {
				return prevResult{}, chainview.ErrHistory
			}
			out.Assets = append(out.Assets, reg)
		}
		return out, nil
	})
	return m
}

type observed struct {
	View
	expires time.Time
}
type Reader struct {
	peer *Peer
	view atomic.Pointer[observed]
}

func (l *Link) Reader() *Reader { return &Reader{peer: l.Peer(Evidence)} }

// Current and both Origins run under chain locks. Refresh outside those
// locks and discard on any failed read, process shutdown or missed deadline.
func (r *Reader) Run(ctx context.Context) {
	defer r.view.Store(nil)
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for ctx.Err() == nil {
		until := time.Now().Add(viewLifetime)
		read, cancel := context.WithDeadline(ctx, until)
		var s View
		err := r.peer.call(read, "view", struct{}{}, &s)
		cancel()
		if err != nil {
			r.view.Store(nil)
		} else {
			r.view.Store(&observed{s, until})
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
func (r *Reader) last() View {
	if v := r.view.Load(); v != nil && time.Now().Before(v.expires) {
		return v.View
	}
	return View{}
}
func (r *Reader) current() (chainview.View, error) {
	v := r.last().Current
	if v == nil {
		return chainview.View{}, chainview.ErrNotReady
	}
	return chainview.View{Parent: v.Parent, Hosts: slices.Clone(v.Hosts)}, nil
}
func (o *Origin) get() (chainview.Point, indexapi.Frontier, error) {
	if o == nil {
		return chainview.Point{}, indexapi.Frontier{}, chainview.ErrNotReady
	}
	return o.Parent, o.Head, nil
}
func (r *Reader) previous(p chainview.Point, h indexapi.Frontier, id wire.OutPoint) (txscript.NativeXAPPrevout, indexapi.PlanReceipt, error) {
	var z txscript.NativeXAPPrevout
	var a prevResult
	err := r.peer.call(context.Background(), "prev", prevQuery{p, h, id}, &a)
	if err != nil {
		return z, indexapi.PlanReceipt{}, err
	}
	o, err := readOutput(a.Raw)
	if err != nil || len(o.Assets) != len(a.Assets) {
		return z, indexapi.PlanReceipt{}, chainview.ErrHistory
	}
	z.Output = o
	z.MChain, z.MIndex, z.Credit, z.Full = a.MChain, a.MIndex, a.Credit, a.Full
	if len(a.Expanded) > 0 {
		z.ExpandedF, err = readOutput(a.Expanded)
		if err != nil || !o.IsFAnchor() || z.Full == nil || z.ExpandedF.SAssets == nil || z.ExpandedF.SAssets.Mode != wire.PrivacyModeFull {
			return txscript.NativeXAPPrevout{}, indexapi.PlanReceipt{}, chainview.ErrHistory
		}
	}
	z.Assets = make(map[wire.AssetName]txscript.NativeXAPRegisteredAsset)
	for i, item := range o.Assets {
		z.Assets[item.Name] = a.Assets[i]
	}
	return z, a.Receipt, nil
}
func (r *Reader) Source(l *Link) *blockchain.PlanSource {
	owner, _ := indexapi.ParseID(l.PoolOwner)
	id, _ := indexapi.ParseID(l.id)
	s := &blockchain.PlanSource{
		ConfigID: id,
		Chains:   l.Chains(), PoolOwner: owner, Current: r.current, Previous: r.previous,
		Backing: func(p chainview.Point, h indexapi.Frontier, n wire.AssetName) (xwire.Backing, error) {
			var out xwire.Backing
			err := r.peer.call(context.Background(), "backing", assetQuery{p, h, n}, &out)
			return out, err
		},
		Origin:    func() (chainview.Point, indexapi.Frontier, error) { return r.last().BTC.get() },
		ETHOrigin: func() (chainview.Point, indexapi.Frontier, error) { return r.last().ETH.get() },
		Export: func(ctx context.Context, c uint32, id string) (indexapi.ExportSource, error) {
			var out indexapi.ExportSource
			err := r.peer.call(ctx, "export", locator{c, id}, &out)
			if err == nil && out.Status.Instance != l.Instance {
				return indexapi.ExportSource{}, indexapi.ErrInstance
			}
			return out, err
		},
		FeeCut: func(ctx context.Context, b indexapi.Frontier, q indexapi.ExternalCut) (indexapi.CutFacts, error) {
			var out indexapi.CutFacts
			err := r.peer.call(ctx, "cut", cut{BTC: b, Query: q}, &out)
			return out, err
		},
		HistoricalFeeCut: func(ctx context.Context, b, e indexapi.Frontier, q indexapi.ExternalCut) (indexapi.CutFacts, error) {
			var out indexapi.CutFacts
			err := r.peer.call(ctx, "history", cut{b, e, q}, &out)
			return out, err
		},
	}
	if l.Profile != nil {
		s.M = l.Profile
		s.Registered = func(p chainview.Point, h indexapi.Frontier, name wire.AssetName) (txscript.NativeXAPRegisteredAsset, error) {
			var out txscript.NativeXAPRegisteredAsset
			err := r.peer.call(context.Background(), "registered", assetQuery{p, h, name}, &out)
			return out, err
		}
	}
	return s
}
