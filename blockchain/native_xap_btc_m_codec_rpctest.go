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
	if s := cfg.mStorage; s != nil {
		if !s.matchesConfig(&cfg) || !s.frames.valid() {
			return devBTCSemiFrameCodec{}, errDevBTCNativeMUnavailable
		}
		return s.frames, nil
	}
	return devBTCSemiFrameCodec{
		parse:   wire.ParseNativeXAPBTCInboundMBase,
		rebuild: wire.NewNativeXAPBTCInboundMBase,
		encode:  wire.EncodeNativeXAPBTCInboundMBase,
	}, nil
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
