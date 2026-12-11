//go:build !rpctest && !xapnative

package wire

// The released build keeps the original M transaction and storage grammar.
const nativeXAPSlottedMEnabled = false
const nativeXAPFullMoveEnabled = false
