//go:build !darwin && !linux

package blockchain

func openDevXAPCombinedSource(DevXAPCombinedRegistrationConfig) (devXAPCombinedSource, error) {
	return nil, ErrDevXAPCombinedUnavailable
}
