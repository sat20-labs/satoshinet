//go:build rpctest && (darwin || linux)

package blockchain

import "github.com/sat20-labs/satoshinet/chaincfg"

// WithVerifiedRPCTestNativeFManifest returns a copy bound to an independently
// pinned development F manifest. It neither opens the source nor changes the
// native wire, admission, or database format.
func (cfg DevBTCNativeMConfig) WithVerifiedRPCTestNativeFManifest(raw []byte,
	params *chaincfg.Params) (*DevBTCNativeMConfig, error) {

	projected, err := projectDevBTCNativeFManifest(raw, &cfg, params)
	if err != nil {
		return nil, err
	}
	cfg.fManifest = &devBTCNativeFVerifiedManifest{
		policyPin:       projected.policyPin,
		instance:        cfg.Instance,
		btcGenesis:      cfg.BitcoinGenesis,
		universe:        cfg.Universe,
		snGenesis:       *params.GenesisHash,
		spendChainSlot:  projected.spendChainSlot,
		startHeight:     projected.startHeight,
		budgetBytes:     projected.budgetBytes,
		budgetWork:      projected.budgetWork,
		moveRelation:    projected.moveRelation,
		moveFingerprint: projected.moveFingerprint,
		semiPins:        projected.semiPins,
		namedFullPins:   projected.namedFullPins,
		slots:           projected.slots,
	}
	return &cfg, nil
}
