//go:build darwin || linux

package blockchain

import (
	"context"
	"slices"
	"sync"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
)

type devBTCNativePrepareFn func(context.Context, []devBTCNativeMCandidate) ([]devBTCNativeMOrigin, error)

func (f devBTCNativePrepareFn) prepare(ctx context.Context, slots []devBTCNativeMCandidate) ([]devBTCNativeMOrigin, error) {
	return f(ctx, slots)
}

// Only the M adapter can use the same pinned issuer for a detached spend
// proof. The ordinary preparation function remains the only F/T interface.
type devNativeMBridgeSource struct {
	devBTCNativePrepareFn
	get func() *devASCENDClient
	cfg DevBTCNativeMConfig // same independently pinned configuration used by get
}

type devETHNativeTLocalSource struct {
	devBTCNativePrepareFn
	get func() *devASCENDClient
}

type devNativeTBridgeSource struct {
	devBTCNativePrepareFn
	get func() *devASCENDClient
}

// The paired F adapter is constructed only from the verified startup
// config. Its concrete client cannot be supplied as a preparation callback.
type devBTCNativeFPairedSource struct {
	cfg    DevBTCNativeMConfig
	mu     sync.Mutex
	client *devASCENDClient
}

func (s *devBTCNativeFPairedSource) verifiedManifest() *devBTCNativeFVerifiedManifest {
	return s.cfg.fManifest
}

func (s *devBTCNativeFPairedSource) prepare(ctx context.Context,
	slots []devBTCNativeMCandidate) ([]devBTCNativeMOrigin, error) {

	if s == nil || s.cfg.ArrivalMode != DevBTCNativeArrivalF || s.cfg.fManifest == nil ||
		ctx == nil || ctx.Err() != nil || len(slots) == 0 {
		return nil, errDevBTCNativeFManifestLiveUnavailable
	}
	s.mu.Lock()
	if s.client == nil {
		s.client, _ = newDevASCENDClient(s.cfg.Socket, s.cfg.Instance, s.cfg.BitcoinGenesis, s.cfg.Universe)
	}
	c := s.client
	s.mu.Unlock()
	target := wire.NativeXAPContext{Universe: s.cfg.Universe, ExecChain: [2]byte{1, 2}}
	return prepareDevBTCNativeMOrigins(ctx, c, s.cfg, target, slots, nil)
}

func openDevBTCNativeMSource(cfg DevBTCNativeMConfig) (devBTCNativeMSource, error) {
	if !validDevASCENDIdentity(cfg.Socket, cfg.Instance, cfg.BitcoinGenesis, cfg.Universe) {
		return nil, errDevBTCNativeMUnavailable
	}
	if f := cfg.fManifest; f != nil {
		if cfg.ArrivalMode != DevBTCNativeArrivalF || f.instance != cfg.Instance ||
			f.btcGenesis != cfg.BitcoinGenesis || f.universe != cfg.Universe {
			return nil, errDevBTCNativeFManifestLiveUnavailable
		}
		return &devBTCNativeFPairedSource{cfg: cfg}, nil
	}
	// Pin the private socket lazily. Reopening canonical chain state, replay
	// and disconnection need no live BTC connection.
	var mu sync.Mutex
	var client *devASCENDClient
	target := wire.NativeXAPContext{Universe: cfg.Universe, ExecChain: [2]byte{1, 2}}
	get := func() *devASCENDClient {
		mu.Lock()
		defer mu.Unlock()
		if client == nil {
			client, _ = newDevASCENDClient(cfg.Socket, cfg.Instance, cfg.BitcoinGenesis, cfg.Universe)
		}
		return client
	}
	prepare := devBTCNativePrepareFn(func(ctx context.Context, slots []devBTCNativeMCandidate) ([]devBTCNativeMOrigin, error) {
		return prepareDevBTCNativeMOrigins(ctx, get(), cfg, target, slots, nil)
	})
	if cfg.ArrivalMode == DevBTCNativeArrivalM {
		return &devNativeMBridgeSource{devBTCNativePrepareFn: prepare, get: get, cfg: cfg}, nil
	}
	if cfg.ArrivalMode == DevBTCNativeArrivalT {
		return &devNativeTBridgeSource{devBTCNativePrepareFn: prepare, get: get}, nil
	}
	if cfg.ArrivalMode == DevETHNativeArrivalT {
		return &devETHNativeTLocalSource{devBTCNativePrepareFn: prepare, get: get}, nil
	}
	return prepare, nil
}

// The node's slotted M profile can use only the already pinned, concrete M
// source adapter. A different adapter, instance or chain must not cause an
// attempt with the legacy codec or the legacy source configuration.
func prepareDevBTCNativeMWithProfile(ctx context.Context, source devBTCNativeMSource,
	slots []devBTCNativeMCandidate, profile *devBTCNativeMStorage) ([]devBTCNativeMOrigin, error) {

	s, ok := source.(*devNativeMBridgeSource)
	if !ok || s == nil || s.get == nil || profile == nil || ctx == nil || ctx.Err() != nil || len(slots) == 0 {
		return nil, errDevBTCNativeMUnavailable
	}
	cfg := s.cfg
	if cfg.mStorage != profile || !profile.matchesConfig(&cfg) {
		return nil, errDevBTCNativeMUnavailable
	}
	target := wire.NativeXAPContext{Universe: cfg.Universe, ExecChain: [2]byte{1, 2}}
	return prepareDevBTCNativeMOrigins(ctx, s.get(), cfg, target, slots, profile)
}

// Keep the exact per-slot evidence and common source cut checks shared by
// the existing profiles and the concrete paired F adapter.
func prepareDevBTCNativeMOrigins(ctx context.Context, c *devASCENDClient, cfg DevBTCNativeMConfig,
	target wire.NativeXAPContext, slots []devBTCNativeMCandidate, profile *devBTCNativeMStorage) ([]devBTCNativeMOrigin, error) {

	if c == nil {
		return nil, errDevBTCNativeMUnavailable
	}
	if profile != nil && (cfg.ArrivalMode != DevBTCNativeArrivalM || !profile.frames.valid() ||
		profile.instance != c.request.Instance || profile.btcGenesis != c.request.Genesis ||
		profile.universe != target.Universe) {
		return nil, errDevBTCNativeMUnavailable
	}
	if cfg.ArrivalMode == DevETHNativeArrivalT {
		if len(slots) != 1 {
			return nil, errDevBTCNativeMUnavailable
		}
		origin, err := prepareDevETHNativeTInbound(ctx, c, cfg, target, slots[0])
		if err != nil {
			return nil, errDevBTCNativeMUnavailable
		}
		return []devBTCNativeMOrigin{origin}, nil
	}
	origins := make([]devBTCNativeMOrigin, 0, len(slots))
	var fence devASCENDFence
	var sourceCut devBTCNativeMSourceCut
	for i, slot := range slots {
		var native wire.OutPoint
		var original nativeXAPOriginal
		var witness chainhash.Hash
		var parentHash string
		var txIndex, carrierIndex uint32
		var spends []wire.OutPoint
		var replyFence devASCENDFence
		switch {
		case cfg.ArrivalMode == DevBTCNativeArrivalM && slot.mode == wire.PrivacyModeSemi:
			var p devBTCSemiASCENDPreparation
			var err error
			if profile == nil {
				p, err = prepareDevBTCSemiInbound(ctx, c, target, cfg.TxVersion, slot.raw, slot.id)
			} else {
				p, err = prepareDevBTCSemiInboundWithCodec(ctx, c, target, cfg.TxVersion, slot.raw, slot.id, profile.frames)
			}
			if err != nil {
				return nil, errDevBTCNativeMUnavailable
			}
			native, original, witness, spends = p.native, p.original, chainhash.Hash(p.source.witnessID), p.source.spends
			r := p.source.reply
			parentHash, txIndex, carrierIndex, replyFence = r.ParentHash, r.TxIndex, r.CarrierIndex, r.Fence
		case cfg.ArrivalMode == DevBTCNativeArrivalF && slot.mode == wire.PrivacyModeFull:
			p, err := prepareDevBTCFullInboundForManifest(ctx, c, target, cfg.TxVersion, slot.raw, slot.id, cfg.fManifest)
			if err != nil {
				return nil, errDevBTCNativeMUnavailable
			}
			native, original, witness, spends = p.native, p.original, chainhash.Hash(p.source.witnessID), p.source.spends
			r := p.source.reply
			parentHash, txIndex, carrierIndex, replyFence = r.ParentHash, r.TxIndex, r.CarrierIndex, r.Fence
		case cfg.ArrivalMode == DevBTCNativeArrivalT && slot.mode == devBTCNativeTMode:
			p, err := prepareDevBTCNativeTInbound(ctx, c, target, cfg.TxVersion, slot.raw, slot.id)
			if err != nil {
				return nil, errDevBTCNativeMUnavailable
			}
			native, original, witness = p.native, p.original, chainhash.Hash(p.source.witnessID)
			spends = []wire.OutPoint{p.bonded}
			r := p.source.reply
			parentHash, txIndex, carrierIndex, replyFence = r.ParentHash, r.TxIndex, r.CarrierIndex, r.Fence
		default:
			return nil, errDevBTCNativeMUnavailable
		}
		if native.Hash != slot.id || native.Index != 0 || original.hostTxID != slot.host {
			return nil, errDevBTCNativeMUnavailable
		}
		if i == 0 {
			fence = replyFence
			var ok bool
			sourceCut, ok = devBTCNativeMSemiSourceCut(fence)
			if !ok {
				return nil, errDevBTCNativeMUnavailable
			}
		} else if fence.Instance != replyFence.Instance || fence.ReplayEpoch != replyFence.ReplayEpoch ||
			fence.Scope != replyFence.Scope || !slices.Equal(fence.Chains, replyFence.Chains) {
			return nil, errDevBTCNativeMUnavailable
		}
		parent, err := chainhash.NewHashFromStr(parentHash)
		if err != nil {
			return nil, errDevBTCNativeMUnavailable
		}
		// The pinned provider checked the original action (including any
		// required proof), inclusion and input maturity at the original cut.
		// The source output itself need not
		// be H+6 to register. No spend capability is created by this path.
		origins = append(origins, devBTCNativeMOrigin{
			host: original.hostTxID, witness: witness,
			block: original.blockHash, parent: *parent, point: original.outpoint,
			height: original.height, slot: txIndex, carrier: carrierIndex,
			spends: slices.Clone(spends), cut: sourceCut,
		})
	}
	return origins, nil
}

// The full view is compared across the prepared slots. Retain the BTC live
// boundary and replay identity relevant to this strictly BTC-source profile.
func devBTCNativeMSemiSourceCut(fence devASCENDFence) (devBTCNativeMSourceCut, bool) {
	var zero devBTCNativeMSourceCut
	epoch, err := chainhash.NewHashFromStr(fence.ReplayEpoch)
	if err != nil {
		return zero, false
	}
	for _, chain := range fence.Chains {
		if chain.Chain != devASCENDBTC {
			continue
		}
		tip, err := chainhash.NewHashFromStr(chain.Live.Hash)
		if err != nil || chain.Live.Height < 1 || chain.Live.Height > devASCENDMaxHeight {
			return zero, false
		}
		return devBTCNativeMSourceCut{epoch: *epoch, tip: *tip, height: uint32(chain.Live.Height)}, true
	}
	return zero, false
}
