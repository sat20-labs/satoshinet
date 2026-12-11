//go:build rpctest

package blockchain

import "github.com/sat20-labs/satoshinet/wire"

// RPCTestNativeMHasExplicitSlot reports that the development fixture has an
// authenticated instance slot. It never reads it from a tx or a DB row.
func (cfg DevBTCNativeMConfig) RPCTestNativeMHasExplicitSlot() bool {
	return cfg.mStorage != nil
}

// MatchesRPCTestNativeMConfig prevents a separately selected controller or
// block builder from guessing which explicit-slot profile the node uses.
func (b *BlockChain) MatchesRPCTestNativeMConfig(cfg DevBTCNativeMConfig) bool {
	if b == nil || b.devBTCNativeM == nil || !cfg.RPCTestNativeMHasExplicitSlot() ||
		!cfg.mStorage.matchesConfig(&cfg) || !cfg.mStorage.matchesStockChain(b.chainParams) {
		return false
	}
	s, err := b.devBTCNativeM.nativeMStorageCodec()
	return err == nil && s == cfg.mStorage
}

func (cfg DevBTCNativeMConfig) rpctestNativeMFrames() (devBTCSemiFrameCodec, error) {
	if cfg.ArrivalMode != DevBTCNativeArrivalM {
		return devBTCSemiFrameCodec{}, errDevBTCNativeMDisabled
	}
	s := cfg.mStorage
	if s == nil || !s.matchesConfig(&cfg) || !s.frames.valid() {
		return devBTCSemiFrameCodec{}, errDevBTCNativeMUnavailable
	}
	return s.frames, nil
}

// ParseRPCTestNativeMAnchor is the controller and miner's view of the same
// selected FE codec that the chain and BTC source use. It only parses syntax.
func (cfg DevBTCNativeMConfig) ParseRPCTestNativeMAnchor(raw []byte, maxBytes int) (*wire.MsgTx, *wire.NativeXAPFrame, error) {
	frames, err := cfg.rpctestNativeMFrames()
	if err != nil {
		return nil, nil, err
	}
	target := wire.NativeXAPContext{Universe: cfg.Universe, ExecChain: [2]byte{1, 2}}
	return frames.parse(raw, target, cfg.TxVersion, maxBytes)
}

// ParseRPCTestNativeFAnchor pins the slot to the verified instance, never
// to the untrusted candidate output.
func (cfg DevBTCNativeMConfig) ParseRPCTestNativeFAnchor(raw []byte, maxBytes int) (wire.NativeXAPBTCFullAnchor, *wire.NativeXAPFrame, error) {
	f := cfg.fManifest
	if cfg.ArrivalMode != DevBTCNativeArrivalF || f == nil ||
		f.instance != cfg.Instance || f.btcGenesis != cfg.BitcoinGenesis || f.universe != cfg.Universe {
		return wire.NativeXAPBTCFullAnchor{}, nil, errDevBTCNativeMUnavailable
	}
	target := wire.NativeXAPContext{Universe: cfg.Universe, ExecChain: [2]byte{1, 2}}
	return parseDevBTCNativeFBase(raw, target, cfg.TxVersion, f, maxBytes)
}

// EncodeRPCTestNativeMAnchor re-encodes the one selected FE grammar for
// exact approved-block and receipt comparison; it cannot try the other one.
func (cfg DevBTCNativeMConfig) EncodeRPCTestNativeMAnchor(tx *wire.MsgTx, maxBytes int) (*wire.NativeXAPFrame, error) {
	frames, err := cfg.rpctestNativeMFrames()
	if err != nil {
		return nil, err
	}
	target := wire.NativeXAPContext{Universe: cfg.Universe, ExecChain: [2]byte{1, 2}}
	return frames.encode(tx, target, cfg.TxVersion, maxBytes)
}
