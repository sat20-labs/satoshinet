//go:build !rpctest

package main

import (
	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/chaincfg"
)

func configurePOSV2TestNetwork(*chaincfg.Params) error { return nil }

func unlockRPCTestWallet() (bool, error) { return false, nil }

func devXAPCombinedRPCTestConfig(*chaincfg.Params) (*blockchain.DevXAPCombinedRegistrationConfig, error) {
	return nil, nil
}

func devBTCNativeEarlyRPCTestConfig(*chaincfg.Params, bool) (*blockchain.DevBTCNativeMConfig, error) {
	return nil, nil
}

func devBTCNativeMRPCTestConfig(*chaincfg.Params, bool) (*blockchain.DevBTCNativeMConfig, error) {
	return nil, nil
}
