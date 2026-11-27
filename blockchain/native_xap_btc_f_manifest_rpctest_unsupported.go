//go:build rpctest && !darwin && !linux

package blockchain

import "github.com/sat20-labs/satoshinet/chaincfg"

// WithVerifiedRPCTestNativeFManifest is unavailable where the existing
// development ASCEND source is unsupported.
func (DevBTCNativeMConfig) WithVerifiedRPCTestNativeFManifest([]byte,
	*chaincfg.Params) (*DevBTCNativeMConfig, error) {

	return nil, errDevBTCNativeMDisabled
}

func (DevBTCNativeMConfig) WithVerifiedRPCTestNativeMRuntimeManifest([]byte,
	*chaincfg.Params) (*DevBTCNativeMConfig, error) {

	return nil, errDevBTCNativeMDisabled
}
