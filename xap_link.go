//go:build xap_plan_chain && xap_account_regtest

package main

import (
	"context"
	"errors"

	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/satoshinet/xaplocal"
)

type PlanOptions struct {
	XAPPlanDir string `long:"xapplan" description:"Local regtest XAP account link directory"`
}

type planLink struct {
	cfg    *xaplocal.Link
	reader *xaplocal.Reader
	srv    *xaplocal.Service
}

func (p *planLink) enabled() bool { return p.cfg != nil }
func (p *planLink) configure(c *blockchain.Config) error {
	if cfg.XAPPlanDir == "" {
		return nil
	}
	if !cfg.RegressionTest || c.ChainParams.Net != wire.RegNet || c.Prune != 0 || c.DevXAPCombinedRegistration != nil || c.DevBTCNativeM != nil {
		return errors.New("XAP plan requires an unpruned, dedicated regression network")
	}
	l, err := xaplocal.Open(cfg.XAPPlanDir)
	if err != nil {
		return err
	}
	p.cfg = l
	p.reader = l.Reader()
	c.XAPPlan = p.reader.Source(l)
	return nil
}
func (p *planLink) start(s *server) (func() error, error) {
	srv, err := p.cfg.Serve(xaplocal.Archive, xaplocal.NativeHandler(s.chain, s.txMemPool))
	if err != nil {
		return nil, err
	}
	p.srv = srv
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.reader.Run(ctx) }()
	return func() error { cancel(); <-done; return srv.Close() }, nil
}
func (p *planLink) failure() <-chan error {
	if p.srv == nil {
		return nil
	}
	return p.srv.Done
}
