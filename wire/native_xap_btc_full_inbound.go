package wire

import xwire "github.com/sat20-labs/xaplib/wire"

const (
	nativeXAPFWordBytes = xwire.NativeXAPFWordBytes
	nativeXAPFMinCipher = xwire.NativeXAPFMinCipher
	nativeXAPFTailBytes = 1 + nativeXAPLockTimeSize // empty TxData and zero LockTime
)

// NativeXAPBTCFullOutput is the opaque selected F descriptor and receiver
// recovery group from the BTC source. The caller owns authentication of
// that original and comparison of all these bytes. No recipient key or
// opening is used by this codec.
type NativeXAPBTCFullOutput struct {
	Commitment [nativeXAPFWordBytes]byte
	Ephemeral  [nativeXAPFWordBytes]byte
	Ciphertext []byte
	Tag        [nativeXAPFWordBytes]byte
}

// NativeXAPBTCFullAnchor is a detached syntax projection, not a stock
// MsgTx. Its Output has zero Value, no TxAssets or Disclosure, and F
// SAssets.Recovery holds exactly Epk || receiver ciphertext || tag.
type NativeXAPBTCFullAnchor struct {
	AscendScript []byte
	Output       *TxOut
}
