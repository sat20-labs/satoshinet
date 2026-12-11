package wire

import xwire "github.com/sat20-labs/xaplib/wire"

// NewNativeXAPETHInboundTBase constructs a detached native ETH registration.
// Outputs contain all signed SatoshiNet payments in actual vout order,
// optionally followed by the empty BTC D3 for a mixed destination.
func NewNativeXAPETHInboundTBase(expected NativeXAPContext, expectedVersion int32,
	ascendScript []byte, outputs []*TxOut, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {
	if !isNativeXAPAscendScriptFor(ascendScript, nativeXAPEthereum) {
		return nil, nil, ErrInvalidNativeXAPFrame
	}
	return NewNativeXAPInboundTBase(expected, expectedVersion, ascendScript, outputs, maxBytes)
}

// NewNativeXAPInboundTBase builds the complete ordered T Anchor vector for
// the Bitcoin or Ethereum source named by the canonical ASCEND script.
func NewNativeXAPInboundTBase(expected NativeXAPContext, expectedVersion int32,
	ascendScript []byte, outputs []*TxOut, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {
	family, ok := nativeXAPAscendScriptFamily(ascendScript)
	if !ok || family != nativeXAPBitcoin && family != nativeXAPEthereum {
		return nil, nil, ErrInvalidNativeXAPFrame
	}
	tx := newNativeXAPTx(expectedVersion, expected, nil, 0)
	tx.AddTxIn(&TxIn{
		PreviousOutPoint: OutPoint{Index: AnchorTxOutIndex},
		SignatureScript:  ascendScript,
		Sequence:         AnchorTxOutIndex,
	})
	tx.TxOut = outputs
	frame, err := encodeNativeXAPPureAscendBase(tx, expected, expectedVersion, maxBytes, family, true)
	if err != nil {
		return nil, nil, err
	}
	// The encoder first validates the complete bounded basket. Return a
	// detached copy of its amounts and scripts, not a caller-owned slice.
	return tx.Copy(), frame, nil
}

// ParseNativeXAPETHInboundTBase parses exactly one detached 00 FE ETH
// regtest Anchor. Its actual vouts follow the source SatoshiNet outputs.
func ParseNativeXAPETHInboundTBase(raw []byte, expected NativeXAPContext, expectedVersion int32, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {
	return parseNativeXAPPureAscendBase(raw, expected, expectedVersion, maxBytes, nativeXAPEthereum, true)
}

// EncodeNativeXAPETHInboundTBase is the matching witnessless encoder. It
// cannot produce an ordinary unsigned spend or encode the stock STP wire.
func EncodeNativeXAPETHInboundTBase(tx *MsgTx, expected NativeXAPContext, expectedVersion int32, maxBytes int) (*NativeXAPFrame, error) {
	return encodeNativeXAPPureAscendBase(tx, expected, expectedVersion, maxBytes, nativeXAPEthereum, true)
}

// This is the ETH Anchor-specific output restriction. The shared native T
// output codec supplies canonical asset syntax and checks every BindingSat.
func isNativeXAPETHInboundTOutput(out *TxOut) bool {
	return out != nil && out.Value == 0 && out.SAssets == nil && len(out.Assets) != 0 &&
		isNativeXAPAnchorPaymentScript(out.PkScript)
}

// IsEmptyBTCXAPD3 recognizes the zero-value BTC marker of an ETH combined R.
func IsEmptyBTCXAPD3(out *TxOut) bool {
	if out == nil || out.Value != 0 || len(out.Assets) != 0 || out.SAssets != nil {
		return false
	}
	chain, body, err := xwire.ParseXAPDescendD3Script(out.PkScript)
	return err == nil && chain == uint32(nativeXAPBitcoin)<<8|uint32(nativeXAPRegtest) && len(body) == 0
}

// IsETHXAPEOAD3 identifies the metadata-only Ethereum payment in a BTC R.
func IsETHXAPEOAD3(out *TxOut) bool {
	if out == nil || out.Value != 0 || len(out.Assets) != 0 || out.SAssets != nil {
		return false
	}
	chain, _, err := xwire.ParsePaymentD3Script(out.PkScript)
	return err == nil && chain == uint32(nativeXAPEthereum)<<8|uint32(nativeXAPRegtest)
}

// BTCETHD3Start returns the index of the first ETH marker in the suffix.
// Callers authenticate the source and match the complete output vector.
func BTCETHD3Start(outputs []*TxOut) int {
	i := len(outputs)
	for i > 0 && IsETHXAPEOAD3(outputs[i-1]) {
		i--
	}
	return i
}

// BTCETHFullD3Start returns the suffix of ETH markers that carry the
// original F commitments, in their order in the Bitcoin source.
func BTCETHFullD3Start(outputs []*TxOut) int {
	i := len(outputs)
	for i > 0 && isETHXAPFullD3(outputs[i-1]) {
		i--
	}
	return i
}

func isETHXAPFullD3(out *TxOut) bool {
	if out == nil || out.Value != 0 || len(out.Assets) != 0 || out.SAssets != nil {
		return false
	}
	chain, _, err := xwire.ParseFullD3Script(out.PkScript)
	return err == nil && chain == uint32(nativeXAPEthereum)<<8|uint32(nativeXAPRegtest)
}
