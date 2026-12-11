package wire

import (
	"bytes"
	"io"

	xwire "github.com/sat20-labs/xaplib/wire"
)

// NewNativeXAPBTCInboundTBase constructs one detached pure BTC-to-SatoshiNet
// regtest T Anchor. Use only the original source's complete P2TR script and
// asset basket. This syntax helper does not authenticate either or admit R.
func NewNativeXAPBTCInboundTBase(expected NativeXAPContext, expectedVersion int32,
	ascendScript, pkScript []byte, assets TxAssets, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {

	if !isNativeXAPAscendScriptFor(ascendScript, nativeXAPBitcoin) {
		return nil, nil, ErrInvalidNativeXAPFrame
	}
	return NewNativeXAPInboundTBase(expected, expectedVersion, ascendScript, []*TxOut{NewTxOut(0, assets, pkScript)}, maxBytes)
}

// ParseNativeXAPBTCInboundTBase accepts the exact witnessless BTC T profile,
// not BTC M/F, any other source family or an ordinary unsigned spend.
func ParseNativeXAPBTCInboundTBase(raw []byte, expected NativeXAPContext, expectedVersion int32, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {
	return parseNativeXAPPureAscendBase(raw, expected, expectedVersion, maxBytes, nativeXAPBitcoin, true)
}

// EncodeNativeXAPBTCInboundTBase is the matching pure BTC T encoder. The
// resulting TxID and WitnessID identify the actual native R, not source P:n.
func EncodeNativeXAPBTCInboundTBase(tx *MsgTx, expected NativeXAPContext, expectedVersion int32, maxBytes int) (*NativeXAPFrame, error) {
	return encodeNativeXAPPureAscendBase(tx, expected, expectedVersion, maxBytes, nativeXAPBitcoin, true)
}

// EncodeNativeXAPBTCInboundTOutput writes one existing canonical pure BTC T
// output for local storage. It does not encode an output vector or a transaction.
func EncodeNativeXAPBTCInboundTOutput(out *TxOut, maxBytes int) ([]byte, error) {
	if !isNativeXAPETHInboundTOutput(out) {
		return nil, ErrInvalidNativeXAPFrame
	}
	var raw bytes.Buffer
	buf := binarySerializer.Borrow()
	defer binarySerializer.Return(buf)
	if err := writeNativeXAPTransparentOutput(&raw, out, min(maxBytes, MaxBlockPayload), buf); err != nil {
		return nil, err
	}
	return raw.Bytes(), nil
}

// DecodeNativeXAPBTCInboundTOutput reads one existing canonical pure BTC T
// output from a prefix. The caller checks consumption of the enclosing record.
// Output data does not alias the input.
func DecodeNativeXAPBTCInboundTOutput(raw []byte, maxBytes int) (*TxOut, int, error) {
	limit := min(len(raw), maxBytes, MaxBlockPayload)
	if limit <= 0 {
		return nil, 0, ErrInvalidNativeXAPFrame
	}
	r := &io.LimitedReader{R: bytes.NewReader(raw), N: int64(limit)}
	buf := binarySerializer.Borrow()
	defer binarySerializer.Return(buf)
	out, err := readNativeXAPTransparentOutput(r, buf)
	if err != nil {
		return nil, 0, err
	}
	if !isNativeXAPETHInboundTOutput(out) {
		return nil, 0, ErrInvalidNativeXAPFrame
	}
	return out, limit - int(r.N), nil
}

// NativeXAPBTCInboundMOutput is the selected original carrier's public M
// descriptor and receiver recovery group. The caller owns authenticating
// the source and matching the actual payment script to its commitment.
type NativeXAPBTCInboundMOutput = xwire.NativeXAPSemiOutputData

func newNativeInboundMBase(expected NativeXAPContext, expectedVersion int32,
	ascendScript, pkScript []byte, selected NativeXAPBTCInboundMOutput, slot *byte, maxBytes int,
	btcMarker ...*TxOut) (*MsgTx, *NativeXAPFrame, error) {

	maxBytes = min(maxBytes, MaxBlockPayload)
	family, ok := nativeXAPAscendScriptFamily(ascendScript)
	if slot == nil || !nativeXAPSlottedMEnabled || !expected.regtest() || !ok ||
		(family != nativeXAPBitcoin && family != nativeXAPEthereum) || !isNativeXAPAnchorPaymentScript(pkScript) ||
		maxBytes < xwire.NativeXAPMSlottedMinBody || len(selected.Ciphertext) > maxBytes ||
		!nativeXAPMRecoveryMatches(selected.EntryCount, len(selected.Ciphertext)) {
		return nil, nil, ErrInvalidNativeXAPFrame
	}
	tx := newNativeXAPTx(expectedVersion, expected, nil, 0)
	spendChain := uint32(*slot)
	tx.AddTxIn(&TxIn{
		PreviousOutPoint: OutPoint{Index: AnchorTxOutIndex},
		SignatureScript:  bytes.Clone(ascendScript),
		Sequence:         AnchorTxOutIndex,
	})
	out, err := xwire.NewNativeXAPSemiOutput(pkScript, spendChain, selected, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	tx.AddTxOut(out)
	if len(btcMarker) != 0 {
		if len(btcMarker) != 1 || family != nativeXAPEthereum || !IsEmptyBTCXAPD3(btcMarker[0]) {
			return nil, nil, ErrInvalidNativeXAPFrame
		}
		tx.AddTxOut(NewTxOut(0, nil, bytes.Clone(btcMarker[0].PkScript)))
	}
	frame, err := encodeNativeInboundMBase(tx, expected, expectedVersion, slot, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	return tx, frame, nil
}

func encodeNativeInboundMBase(tx *MsgTx, expected NativeXAPContext, expectedVersion int32,
	slot *byte, maxBytes int) (*NativeXAPFrame, error) {

	if slot == nil || !nativeXAPSlottedMEnabled || !tx.IsNativeXAP() ||
		tx.nativeXAP.context != expected || !expected.regtest() || !isNativeXAPPureAscend(tx.TxIn) {
		return nil, ErrInvalidNativeXAPFrame
	}
	return encodeNativeXAPTypedFrameWithOutputSyntax(tx, expectedVersion, min(maxBytes, MaxBlockPayload),
		nil, true, nativeXAPOutputSyntax{semiSlot: slot})
}

// NewNativeInboundMBase uses the shared explicit-slot FE grammar for a
// BTC or ETH M anchor. An ETH combined registration can add its empty BTC
// D3 marker after the M payment. Callers authenticate the source separately.
func NewNativeInboundMBase(expected NativeXAPContext, version int32, ascend, script []byte,
	data NativeXAPBTCInboundMOutput, slot byte, maxBytes int, btcMarker ...*TxOut) (*MsgTx, *NativeXAPFrame, error) {
	return newNativeInboundMBase(expected, version, ascend, script, data, &slot, maxBytes, btcMarker...)
}

func ParseNativeInboundMBase(raw []byte, expected NativeXAPContext, version int32,
	slot byte, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {
	return parseNativeXAPTypedFrameWithOutputSyntax(raw, expected, version, NativeXAPBaseForm,
		min(maxBytes, MaxBlockPayload), true, nativeXAPOutputSyntax{semiSlot: &slot})
}

func EncodeNativeInboundMBase(tx *MsgTx, expected NativeXAPContext, version int32,
	slot byte, maxBytes int) (*NativeXAPFrame, error) {
	return encodeNativeInboundMBase(tx, expected, version, &slot, maxBytes)
}

// NewNativeBTCMixedMBase uses the existing witnessless Anchor frame for the
// ordered Bitcoin M receipts followed by their Ethereum D3 markers.
func NewNativeBTCMixedMBase(expected NativeXAPContext, version int32, ascend []byte, slot byte,
	outputs []*TxOut, maxBytes int) (*NativeXAPFrame, error) {
	start := BTCETHD3Start(outputs)
	if !isNativeXAPAscendScriptFor(ascend, nativeXAPBitcoin) || start == 0 || start == len(outputs) ||
		outputs[0] == nil || outputs[0].SAssets == nil || outputs[0].SAssets.Mode != PrivacyModeSemi {
		return nil, ErrInvalidNativeXAPFrame
	}
	tx := newNativeXAPTx(version, expected, nil, 0)
	tx.AddTxIn(&TxIn{PreviousOutPoint: OutPoint{Index: AnchorTxOutIndex}, Sequence: AnchorTxOutIndex, SignatureScript: ascend})
	tx.TxOut = outputs
	return EncodeNativeInboundMBase(tx, expected, version, slot, maxBytes)
}

// BTCAnchorReceiptCount separates actual SatoshiNet outputs from the ordered
// ETH D3 suffix. The source verifier matches the complete vector afterwards.
func BTCAnchorReceiptCount(outputs []*TxOut) int {
	i := len(outputs)
	for i > 0 && (IsETHXAPEOAD3(outputs[i-1]) || isETHXAPFullD3(outputs[i-1])) {
		i--
	}
	return i
}

// NewNativeBTCBasketAnchor writes a witnessless BTC registration with the
// usual Anchor framing and the exact outputs supplied by the source reader.
func NewNativeBTCBasketAnchor(ctx NativeXAPContext, version int32, ascend []byte, slot byte,
	outputs []*TxOut, maxBytes int) (*NativeXAPFrame, error) {
	if !isNativeXAPAscendScriptFor(ascend, nativeXAPBitcoin) {
		return nil, ErrInvalidNativeXAPFrame
	}
	tx := newNativeXAPTx(version, ctx, nil, 0)
	tx.AddTxIn(&TxIn{PreviousOutPoint: OutPoint{Index: AnchorTxOutIndex}, Sequence: AnchorTxOutIndex, SignatureScript: ascend})
	tx.TxOut = outputs
	return encodeNativeXAPTypedFrameWithOutputSyntax(tx, version, min(maxBytes, MaxBlockPayload),
		nil, true, nativeXAPOutputSyntax{basketSlot: &slot})
}

func ParseNativeBTCBasketAnchor(raw []byte, ctx NativeXAPContext, version int32,
	slot byte, maxBytes int) (*MsgTx, *NativeXAPFrame, error) {
	return parseNativeXAPTypedFrameWithOutputSyntax(raw, ctx, version, NativeXAPBaseForm,
		min(maxBytes, MaxBlockPayload), true, nativeXAPOutputSyntax{basketSlot: &slot})
}

func checkBTCBasketAnchorOuts(outputs []*TxOut, expected *byte) error {
	slot := expected
	local := BTCAnchorReceiptCount(outputs)
	for _, out := range outputs[:local] {
		if out == nil || out.Value != 0 {
			return ErrInvalidNativeXAPFrame
		}
		if out.SAssets == nil {
			if !isNativeXAPETHInboundTOutput(out) {
				return ErrInvalidNativeXAPFrame
			}
			continue
		}
		assets := out.SAssets
		if assets.SpendChain > 255 || len(out.Assets) != 0 || slot != nil && assets.SpendChain != uint32(*slot) {
			return ErrInvalidNativeXAPFrame
		}
		if slot == nil {
			first := byte(assets.SpendChain)
			slot = &first
		}
		switch assets.Mode {
		case PrivacyModeSemi:
			if !nativeXAPSlottedMEnabled || !xwire.IsNativeXAPP2TRScript(out.PkScript) {
				return ErrInvalidNativeXAPFrame
			}
		case PrivacyModeFull:
			if _, err := xwire.ExtractNativeXAPFullLock(out.PkScript); err != nil {
				return ErrInvalidNativeXAPFrame
			}
		default:
			return ErrInvalidNativeXAPFrame
		}
	}
	return nil
}

// Mode selects wire syntax only. A BTC ASCEND source is authenticated later.
func nativeXAPBTCInboundMode(tx *MsgTx) PrivacyMode {
	if tx == nil || len(tx.TxOut) == 0 || tx.TxOut[0] == nil || tx.TxOut[0].SAssets == nil {
		return 0
	}
	return tx.TxOut[0].SAssets.Mode
}

func encodeNativeXAPBTCInboundMOutput(out *TxOut, slot *byte, maxBytes int) ([]byte, error) {
	var raw bytes.Buffer
	if err := writeNativeXAPBTCInboundMOutput(&raw, out, min(maxBytes, MaxBlockPayload), slot); err != nil {
		return nil, err
	}
	return raw.Bytes(), nil
}

func decodeNativeXAPBTCInboundMOutput(raw []byte, slot *byte, maxBytes int) (*TxOut, int, error) {
	limit := min(len(raw), maxBytes, MaxBlockPayload)
	if limit <= 0 {
		return nil, 0, ErrInvalidNativeXAPFrame
	}
	r := &io.LimitedReader{R: bytes.NewReader(raw), N: int64(limit)}
	if slot == nil || !nativeXAPSlottedMEnabled {
		return nil, 0, ErrInvalidNativeXAPFrame
	}
	out, err := xwire.ReadTxOutput(r)
	if err != nil || out.SAssets == nil || out.SAssets.Mode != PrivacyModeSemi ||
		out.SAssets.SpendChain != uint32(*slot) || !xwire.IsNativeXAPP2TRScript(out.PkScript) {
		return nil, 0, ErrInvalidNativeXAPFrame
	}
	return out, limit - int(r.N), nil
}

// The original one-member M group uses one seed field and ceil(32*n/31)
// packed fields (32 entry bytes in 31-byte limbs), each encoded in 32 bytes.
// Bound the count by the available ciphertext before performing arithmetic.
func nativeXAPMRecoveryMatches(entries uint64, cipherBytes int) bool {
	return xwire.NativeXAPMRecoveryMatches(entries, cipherBytes)
}

func writeNativeXAPBTCInboundMOutput(w *bytes.Buffer, out *TxOut, maxBytes int, slot *byte) error {
	if slot == nil || !nativeXAPSlottedMEnabled || out == nil || out.SAssets == nil ||
		out.SAssets.Mode != PrivacyModeSemi || out.SAssets.SpendChain != uint32(*slot) ||
		!xwire.IsNativeXAPP2TRScript(out.PkScript) {
		return ErrInvalidNativeXAPFrame
	}
	return xwire.WriteTxOutput(w, out, maxBytes)
}
