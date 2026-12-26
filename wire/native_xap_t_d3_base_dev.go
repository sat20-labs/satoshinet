//go:build xapnative

package wire

import "bytes"

// NewDevNativeTBTCBase authors only the isolated zero-sat T Gas D3 draft
// with one actual registration input. The caller decodes the D3 script in
// its own package and supplies the exact existing TRANSFER TxData. This
// constructs canonical bytes; it authenticates neither chain nor prevout.
func NewDevNativeTBTCBase(expected NativeXAPContext, registration OutPoint,
	out *TxOut, txData []byte, maxBytes int) (*NativeXAPFrame, error) {

	maxBytes = min(maxBytes, MaxBlockPayload)
	if maxBytes <= nativeXAPBaseHeaderSize || !expected.regtest() || registration.Index != 0 ||
		registration.Hash == ([32]byte{}) || out == nil || out.Value != 0 || out.SAssets != nil ||
		len(out.Assets) != 1 || out.Assets[0].Name != (AssetName{Protocol: "xap"}) || len(out.PkScript) == 0 ||
		len(out.PkScript) > maxBytes || out.PkScript[0] != 0x6a || !bytes.Equal(txData, []byte{0, 0, 0}) {
		return nil, ErrInvalidNativeXAPFrame
	}
	tx := newNativeXAPTx(TxVersion, expected, txData, 0)
	tx.AddTxIn(NewTxIn(&registration, nil, nil))
	tx.AddTxOut(out)
	return EncodeNativeXAPTransparentBase(tx, expected, TxVersion, maxBytes)
}
