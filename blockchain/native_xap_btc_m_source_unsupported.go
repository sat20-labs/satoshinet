//go:build !darwin && !linux

package blockchain

import "context"

// No unsupported platform can construct or prepare a paired F source.
type devBTCNativeFPairedSource struct{}

func (*devBTCNativeFPairedSource) verifiedManifest() *devBTCNativeFVerifiedManifest {
	return nil
}

func (*devBTCNativeFPairedSource) prepare(context.Context, []devBTCNativeMCandidate) ([]devBTCNativeMOrigin, error) {
	return nil, errDevBTCNativeMDisabled
}

func openDevBTCNativeMSource(DevBTCNativeMConfig) (devBTCNativeMSource, error) {
	return nil, errDevBTCNativeMDisabled
}

func prepareDevBTCNativeMWithProfile(context.Context, devBTCNativeMSource, []devBTCNativeMCandidate,
	*devBTCNativeMStorage) ([]devBTCNativeMOrigin, error) {

	return nil, errDevBTCNativeMDisabled
}
