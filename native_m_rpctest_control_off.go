//go:build !rpctest

package main

import "github.com/sat20-labs/satoshinet/blockchain"

type nativeMRPCTestControl struct{}

func loadNativeMRPCTestControl(*blockchain.DevBTCNativeMConfig, *config) (*nativeMRPCTestControl, error) {
	return nil, nil
}

func preflightNativeMExplicitSlot(*blockchain.DevBTCNativeMConfig, *config) (bool, error) {
	return false, nil
}

func (*nativeMRPCTestControl) closeTransport()       {}
func (*nativeMRPCTestControl) closeAndDrain()        {}
func (*nativeMRPCTestControl) start(*server)         {}
func (*nativeMRPCTestControl) walletStarted(error)   {}
func (*nativeMRPCTestControl) outcome() <-chan error { return nil }
