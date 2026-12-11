//go:build rpctest && (darwin || linux)

package blockchain

import (
	"errors"

	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
)

var errDevBTCNativeMManifest = errors.New("invalid or unpinned development BTC native M manifest")

// DevVerifiedRPCTestNativeMManifest holds an independently verified
// instance projection for the explicit-slot BTC-to-SatoshiNet M profile.
// This projection alone does not enable admission or alter the legacy DB.
type DevVerifiedRPCTestNativeMManifest struct {
	instance, btcGenesis string
	universe             [32]byte
	snGenesis            chainhash.Hash
	projection           devBTCNativeManifestProjection
}

// SpendChainSlot returns the authenticated SatoshiNet slot of this instance.
// A nil or zero-value binding has no slot. Slot zero with true is real.
func (m *DevVerifiedRPCTestNativeMManifest) SpendChainSlot() (byte, bool) {
	if m == nil || m.instance == "" {
		return 0, false
	}
	return m.projection.spendChainSlot, true
}

// WithVerifiedRPCTestNativeMManifest checks the existing binary Manifest
// against independently configured pins. It retains only private value
// fields, not the raw Manifest, caller-owned pointers or a free-standing slot.
func (cfg DevBTCNativeMConfig) WithVerifiedRPCTestNativeMManifest(raw []byte,
	params *chaincfg.Params) (*DevVerifiedRPCTestNativeMManifest, error) {

	if cfg.ArrivalMode != DevBTCNativeArrivalM || cfg.fManifest != nil || cfg.mStorage != nil ||
		cfg.EthereumGenesis != "" || cfg.EthereumSourceGenesis != "" {
		return nil, errDevBTCNativeMManifest
	}
	projected, ok := projectDevBTCNativeManifest(raw, &cfg, params)
	if !ok {
		return nil, errDevBTCNativeMManifest
	}
	return &DevVerifiedRPCTestNativeMManifest{
		instance: cfg.Instance, btcGenesis: cfg.BitcoinGenesis, universe: cfg.Universe,
		snGenesis: *params.GenesisHash, projection: projected,
	}, nil
}

// WithVerifiedRPCTestNativeMRuntimeManifest binds the existing M development
// fixture to its default instance slot. The slot is instance identity data,
// not a switch to select the legacy format. The chain rechecks the actual
// node parameters before using the private facet.
func (cfg DevBTCNativeMConfig) WithVerifiedRPCTestNativeMRuntimeManifest(raw []byte,
	params *chaincfg.Params) (*DevBTCNativeMConfig, error) {

	token, err := cfg.WithVerifiedRPCTestNativeMManifest(raw, params)
	if err != nil {
		return nil, err
	}
	s, err := token.nativeMStorageCodec()
	if err != nil {
		return nil, err
	}
	if !s.matchesConfig(&cfg) || !s.matchesStockChain(params) {
		return nil, errDevBTCNativeMManifest
	}
	cfg.mStorage = s
	return &cfg, nil
}

// Only the explicitly verified development binder supplies the slot to these
// functions. They are used for the candidate and for its BTC-based rebuild.
func devBTCSemiSlottedFrameCodec(slot byte) devBTCSemiFrameCodec {
	return devBTCSemiFrameCodec{
		slot: slot,
		parse: func(raw []byte, target wire.NativeXAPContext, version int32, limit int) (*wire.MsgTx, *wire.NativeXAPFrame, error) {
			return wire.ParseNativeXAPBTCInboundMSlottedBase(raw, target, version, slot, limit)
		},
		rebuild: func(target wire.NativeXAPContext, version int32, ascend, payment []byte,
			selected wire.NativeXAPBTCInboundMOutput, limit int) (*wire.MsgTx, *wire.NativeXAPFrame, error) {

			return wire.NewNativeXAPBTCInboundMSlottedBase(target, version, ascend, payment, selected, slot, limit)
		},
		encode: func(tx *wire.MsgTx, target wire.NativeXAPContext, version int32, limit int) (*wire.NativeXAPFrame, error) {
			return wire.EncodeNativeXAPBTCInboundMSlottedBase(tx, target, version, slot, limit)
		},
	}
}
