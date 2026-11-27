package wire

// NewNativeXAPETHInboundTBase constructs one detached pure ETH-to-SatoshiNet
// regtest Anchor using the existing transparent output vector. The caller
// must supply the actual signed ETH payment script and asset basket; this
// helper does not verify source evidence, a receipt, or a fee.
func NewNativeXAPETHInboundTBase(expected NativeXAPContext, expectedVersion int32,
	ascendScript, pkScript []byte, assets TxAssets, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {

	tx := newNativeXAPTx(expectedVersion, expected, nil, 0)
	tx.AddTxIn(&TxIn{
		PreviousOutPoint: OutPoint{Index: AnchorTxOutIndex},
		SignatureScript:  ascendScript,
		Sequence:         AnchorTxOutIndex,
	})
	tx.AddTxOut(NewTxOut(0, assets, pkScript))
	frame, err := EncodeNativeXAPETHInboundTBase(tx, expected, expectedVersion, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	// The encoder first validates the complete bounded basket. Return a
	// detached copy of its amounts and scripts, not a caller-owned slice.
	return tx.Copy(), frame, nil
}

// ParseNativeXAPETHInboundTBase parses exactly one detached 00 FE ETH
// regtest Anchor. Its sole actual TxOut is not the source's logical P:0.
func ParseNativeXAPETHInboundTBase(raw []byte, expected NativeXAPContext, expectedVersion int32, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {
	return parseNativeXAPPureAscendBase(raw, expected, expectedVersion, maxBytes, nativeXAPEthereum)
}

// EncodeNativeXAPETHInboundTBase is the matching witnessless encoder. It
// cannot produce an ordinary unsigned spend or encode the stock STP wire.
func EncodeNativeXAPETHInboundTBase(tx *MsgTx, expected NativeXAPContext, expectedVersion int32, maxBytes int) (*NativeXAPFrame, error) {
	return encodeNativeXAPPureAscendBase(tx, expected, expectedVersion, maxBytes, nativeXAPEthereum)
}

// This is the ETH Anchor-specific output restriction. The shared native T
// output codec supplies canonical asset syntax and checks every BindingSat.
func isNativeXAPETHInboundTOutput(out *TxOut) bool {
	return out != nil && out.Value == 0 && out.SAssets == nil && len(out.Assets) != 0 &&
		isNativeXAPAnchorPaymentScript(out.PkScript)
}
