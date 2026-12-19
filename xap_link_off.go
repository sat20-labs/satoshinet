//go:build !xap_plan_chain || !xap_account_regtest

package main

import "github.com/sat20-labs/satoshinet/blockchain"

type PlanOptions struct{}
type planLink struct{}

func (planLink) enabled() bool                       { return false }
func (planLink) configure(*blockchain.Config) error  { return nil }
func (planLink) start(*server) (func() error, error) { return func() error { return nil }, nil }
func (planLink) failure() <-chan error               { return nil }
