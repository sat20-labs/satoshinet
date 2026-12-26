package wire

import (
	"bytes"
	"io"

	"github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	xwire "github.com/sat20-labs/xaplib/wire"
)

const (
	nativeXAPOutPointSize = xwire.OutPointSize
	nativeXAPInputSize    = xwire.TxInSize // CompactSize(36), OutPoint, Sequence
	nativeXAPContextSize  = xwire.ContextSize
	// The shared XAP ChainTag writes the family byte then the network byte.
	nativeXAPBitcoin    = 0
	nativeXAPSatoshiNet = 1
	nativeXAPEthereum   = 2
	// Keep the internal codec name shared by existing call sites. The
	// account testnet build binds this check to the testnet network byte.
	nativeXAPRegtest = xwire.PlanNetwork

	// Stock ASCEND uses one minimal data push for family/network and
	// display-order host H, followed by four OP_0 (N/A) fields.
	nativeXAPAscendScriptSize    = xwire.AnchorSourceScriptSize
	nativeXAPAnchorPayScriptSize = xwire.NativeXAPP2TRScriptSize
	nativeXAPPurePrefixSize      = nativeXAPContextSize + 1 + nativeXAPInputSize + 1 + nativeXAPAscendScriptSize

	nativeXAPFullMovePrefixSize = nativeXAPContextSize + 1 + nativeXAPInputSize

	nativeXAPOutputPublic    = xwire.OutputPublic
	nativeXAPMaxOutputs      = xwire.MaxTxOutputs
	nativeXAPMinPublicOutput = xwire.NativeXAPMinPublicOutput
)

// NativeXAPBasePrefix is the decided core prefix immediately after the
// native Version and 00 FE/FF frame header. ExecChain uses the common
// family/network byte order, identical to the external-host transaction context.
// This is not a complete core or a separately hashable transaction.
type NativeXAPBasePrefix struct {
	Universe  [32]byte
	ExecChain [2]byte
	Inputs    []*TxIn
}

// ReadNativeXAPBasePrefix reads the context and input vector without
// consuming outputs, TxData, LockTime or witness. Ordinary references
// contain only the long OutPoint and Sequence. The sole stock ASCEND
// sentinel instead retains its canonical input script in the Base. This
// is only a prefix; the complete transaction profile and source evidence
// must be checked separately. maxBytes bounds this prefix.
func ReadNativeXAPBasePrefix(r io.Reader, maxBytes int) (NativeXAPBasePrefix, error) {
	var zero NativeXAPBasePrefix
	if r == nil || maxBytes < nativeXAPContextSize+1+nativeXAPInputSize {
		return zero, ErrInvalidNativeXAPFrame
	}
	limit := &io.LimitedReader{R: r, N: int64(maxBytes)}
	var prefix NativeXAPBasePrefix
	ctx, err := xwire.ReadContext(limit)
	if err != nil {
		return zero, err
	}
	prefix.Universe = ctx.Universe
	prefix.ExecChain, err = xwire.EncodeChainTag(ctx.Chain)
	if err != nil {
		return zero, err
	}
	context := NativeXAPContext{Universe: prefix.Universe, ExecChain: prefix.ExecChain}
	if !context.regtest() {
		return zero, ErrInvalidNativeXAPFrame
	}
	inputs, err := xwire.ReadTxInputs(limit, true)
	if err != nil || len(inputs) == 0 {
		return zero, ErrInvalidNativeXAPFrame
	}
	for _, in := range inputs {
		if in.IsAnchor() {
			if _, known := nativeXAPAscendScriptFamily(in.SignatureScript); !known {
				return zero, ErrInvalidNativeXAPFrame
			}
		}
	}
	prefix.Inputs = nativeXAPInputs(inputs)
	return prefix, nil
}

// Native inputs retain the historical host hash type at the API boundary.
// All XAP serialization uses the shared input model.
func nativeXAPInputs(inputs []*xwire.TxIn) []*TxIn {
	out := make([]*TxIn, len(inputs))
	for i, in := range inputs {
		if in != nil {
			out[i] = &TxIn{
				PreviousOutPoint: OutPoint{Hash: chainhash.Hash(in.PreviousOutPoint.Hash), Index: in.PreviousOutPoint.Index},
				SignatureScript:  in.SignatureScript,
				Witness:          in.Witness,
				Sequence:         in.Sequence,
			}
		}
	}
	return out
}

func sharedNativeXAPInputs(inputs []*TxIn) []*xwire.TxIn {
	out := make([]*xwire.TxIn, len(inputs))
	for i, in := range inputs {
		if in != nil {
			out[i] = &xwire.TxIn{
				PreviousOutPoint: xwire.OutPoint{Hash: xwire.TxID(in.PreviousOutPoint.Hash), Index: in.PreviousOutPoint.Index},
				SignatureScript:  in.SignatureScript,
				Witness:          in.Witness,
				Sequence:         in.Sequence,
			}
		}
	}
	return out
}

func isNativeXAPAscendInput(in *TxIn) bool {
	return in != nil && in.PreviousOutPoint == (OutPoint{Index: AnchorTxOutIndex})
}

// This selects the virtual-input shape only, not the asset protocol or
// whether the script, source evidence or outputs are valid.
func isNativeXAPPureAscend(inputs []*TxIn) bool {
	return len(inputs) == 1 && isNativeXAPAscendInput(inputs[0])
}

// nativeXAPAscendScriptFamily recognizes only the existing minimal
// five-push envelope and the two configured source tags. The family
// selects the detached codec shape, not the asset protocol or authenticity.
func nativeXAPAscendScriptFamily(script []byte) (byte, bool) {
	tag, err := xwire.AnchorSourceTag(script)
	if err != nil || byte(tag) != nativeXAPRegtest {
		return 0, false
	}
	return byte(tag >> 8), true
}

func isNativeXAPAscendScriptFor(script []byte, expectedFamily byte) bool {
	family, known := nativeXAPAscendScriptFamily(script)
	return known && family == expectedFamily
}

// The first detached Anchor profiles use a standard, ordinary P2TR script.
// The x-only key and the binding to the original payment are verified later.
func isNativeXAPAnchorPaymentScript(script []byte) bool {
	return xwire.IsNativeXAPP2TRScript(script)
}

// WriteNativeXAPBasePrefix writes the same canonical prefix. Only the
// sole stock ASCEND input has a Base SignatureScript; ordinary inputs
// have no script placeholder. No input witness is silently dropped.
func WriteNativeXAPBasePrefix(w io.Writer, prefix NativeXAPBasePrefix, maxBytes int) error {
	return writeNativeXAPBasePrefix(w, prefix, maxBytes, false)
}

func writeNativeXAPBasePrefix(w io.Writer, prefix NativeXAPBasePrefix, maxBytes int, stripWitness bool) error {
	count := len(prefix.Inputs)
	overhead := nativeXAPContextSize + VarIntSerializeSize(uint64(count))
	if count == 0 || maxBytes < overhead || count > (maxBytes-overhead)/nativeXAPInputSize {
		return ErrInvalidNativeXAPFrame
	}
	for _, in := range prefix.Inputs {
		if in == nil || (!stripWitness && len(in.Witness) != 0) {
			return ErrInvalidNativeXAPFrame
		}
		if isNativeXAPAscendInput(in) {
			if _, known := nativeXAPAscendScriptFamily(in.SignatureScript); !known {
				return ErrInvalidNativeXAPFrame
			}
		}
	}
	context := NativeXAPContext{Universe: prefix.Universe, ExecChain: prefix.ExecChain}
	if err := writeNativeXAPContext(w, context); err != nil {
		return err
	}
	return xwire.WriteTxInputs(w, sharedNativeXAPInputs(prefix.Inputs), maxBytes-nativeXAPContextSize, true)
}

// Native ticker, Decimal, and transparent output rules are protocol-owned.
func ReadNativeXAPTransparentTicker(r io.Reader) (string, error) {
	return xwire.ReadNativeXAPTransparentTicker(r)
}

func WriteNativeXAPTransparentTicker(w io.Writer, ticker string) error {
	return xwire.WriteNativeXAPTransparentTicker(w, ticker)
}

func ReadNativeXAPTransparentAmount(r io.Reader, precision uint8) (common.Decimal, error) {
	return xwire.ReadNativeXAPTransparentAmount(r, precision)
}

func WriteNativeXAPTransparentAmount(w io.Writer, amount *common.Decimal, precision uint8) error {
	return xwire.WriteNativeXAPTransparentAmount(w, amount, precision)
}

func CheckNativeXAPTransparentOutput(out *TxOut, precisions map[string]uint8) error {
	return xwire.CheckNativeXAPTransparentOutput(out, precisions)
}

func validNativeXAPFullMovePrevious(previous OutPoint) bool {
	return previous.Hash != ([32]byte{}) && previous.Index < nativeXAPMaxOutputs
}

func (move *nativeXAPFullMoveSyntax) matchesPrefix(prefix NativeXAPBasePrefix) bool {
	if prefix.Universe != move.context.Universe || prefix.ExecChain != move.context.ExecChain ||
		len(prefix.Inputs) != 1 || !validNativeXAPFullMovePrevious(move.previous) {
		return false
	}
	in := prefix.Inputs[0]
	return in != nil && in.PreviousOutPoint == move.previous &&
		in.Sequence == MaxTxInSequenceNum && len(in.SignatureScript) == 0 && len(in.Witness) == 0
}

// checkNativeXAPSpendShape preserves host profile restrictions after the
// common core decoder. A private output decoding successfully is not
// permission to spend it in the current node path.
func checkNativeXAPSpendShape(prefix NativeXAPBasePrefix, outputs []*TxOut, syntax nativeXAPOutputSyntax) error {
	context := NativeXAPContext{Universe: prefix.Universe, ExecChain: prefix.ExecChain}
	if !context.regtest() || len(prefix.Inputs) == 0 || isNativeXAPPureAscend(prefix.Inputs) {
		return ErrInvalidNativeXAPFrame
	}
	if syntax.move != nil {
		if !syntax.move.matchesPrefix(prefix) || !isNativeXAPFullMoveOutput(outputs) {
			return ErrInvalidNativeXAPFrame
		}
		for _, out := range outputs {
			if out.SAssets.SpendChain == uint32(syntax.move.slot) {
				if _, err := xwire.ExtractNativeXAPFullLock(out.PkScript); err != nil {
					return err
				}
			} else if _, _, err := xwire.ParseFullD3Script(out.PkScript); err != nil {
				return err
			}
		}
		return nil
	}
	// Common native framing can carry mixed outputs. Whether the
	// configured verifier supports the complete input/output relation is
	// a consensus decision, not a reason to introduce another Base codec.
	// Explicit T-only callers still reject all private outputs.
	assetBearing := false
	for _, out := range outputs {
		if out == nil {
			return ErrInvalidNativeXAPFrame
		}
		if out.SAssets != nil {
			if !syntax.stock {
				return ErrInvalidNativeXAPFrame
			}
			switch out.SAssets.Mode {
			case PrivacyModeSemi:
				if !nativeXAPSlottedMEnabled {
					return ErrNativeXAPWireDisabled
				}
			case PrivacyModeFull:
				if !nativeXAPFullMoveEnabled {
					return ErrNativeXAPWireDisabled
				}
			default:
				return ErrInvalidNativeXAPFrame
			}
			assetBearing = true
			continue
		}
		assetBearing = assetBearing || len(out.Assets) != 0
	}
	if !assetBearing && !xwire.NativeCEnabled {
		return ErrInvalidNativeXAPFrame
	}
	return nil
}

// Named T and explicitly slotted M/F Anchor profiles use the canonical
// common core. Keep source, output mode and verified slot checks at the
// host boundary; codec success is not source authentication.
func checkNativeXAPCommonAnchor(prefix NativeXAPBasePrefix, outputs []*TxOut, syntax nativeXAPOutputSyntax) error {
	context := NativeXAPContext{Universe: prefix.Universe, ExecChain: prefix.ExecChain}
	if !context.regtest() || !isNativeXAPPureAscend(prefix.Inputs) || syntax.move != nil ||
		len(prefix.Inputs[0].Witness) != 0 || len(outputs) == 0 {
		return ErrInvalidNativeXAPFrame
	}
	family, known := nativeXAPAscendScriptFamily(prefix.Inputs[0].SignatureScript)
	if !known {
		return ErrInvalidNativeXAPFrame
	}
	// An H:n F registration carries a reference, not a full basket lock.
	// AnchorSourceTag above has validated the source and item ordinal.
	if outputs[0].IsFAnchor() {
		if len(outputs) != 1 || len(prefix.Inputs[0].SignatureScript) <= nativeXAPAscendScriptSize ||
			family != nativeXAPBitcoin && family != nativeXAPEthereum || syntax.basketSlot != nil ||
			syntax.semiSlot != nil || syntax.tAnchor || !syntax.stock && syntax.fullSlot == nil ||
			syntax.fullSlot != nil && outputs[0].SAssets.SpendChain != uint32(*syntax.fullSlot) {
			return ErrInvalidNativeXAPFrame
		}
		return nil
	}
	if syntax.basketSlot != nil || family == nativeXAPBitcoin && syntax.stock {
		if family != nativeXAPBitcoin {
			return ErrInvalidNativeXAPFrame
		}
		return checkBTCBasketAnchorOuts(outputs, syntax.basketSlot)
	}
	if (family == nativeXAPBitcoin || family == nativeXAPEthereum) && syntax.semiSlot == nil && syntax.fullSlot == nil &&
		(syntax.tAnchor || syntax.stock && outputs[0] != nil && outputs[0].SAssets == nil) {
		local := len(outputs)
		if family == nativeXAPBitcoin {
			local = BTCETHD3Start(outputs)
			if local == 0 {
				return ErrInvalidNativeXAPFrame
			}
		}
		for i, out := range outputs[:local] {
			if !isNativeXAPETHInboundTOutput(out) {
				if family == nativeXAPEthereum && i > 0 && i == len(outputs)-1 && IsEmptyBTCXAPD3(out) {
					return nil
				}
				return ErrInvalidNativeXAPFrame
			}
		}
		return nil
	}
	if family == nativeXAPBitcoin && !syntax.tAnchor && outputs[0] != nil && outputs[0].SAssets != nil &&
		outputs[0].SAssets.Mode == PrivacyModeSemi {
		local := BTCETHD3Start(outputs)
		if local > 0 && local < len(outputs) {
			if !nativeXAPSlottedMEnabled || syntax.fullSlot != nil || !syntax.stock && syntax.semiSlot == nil {
				return ErrInvalidNativeXAPFrame
			}
			slot := outputs[0].SAssets.SpendChain
			if slot > 255 || syntax.semiSlot != nil && slot != uint32(*syntax.semiSlot) {
				return ErrInvalidNativeXAPFrame
			}
			for _, out := range outputs[:local] {
				if out == nil || out.Value != 0 || out.SAssets == nil || out.SAssets.Mode != PrivacyModeSemi ||
					out.SAssets.SpendChain != slot || len(out.Assets) != 0 || !xwire.IsNativeXAPP2TRScript(out.PkScript) {
					return ErrInvalidNativeXAPFrame
				}
			}
			return nil
		}
	}
	fullMarkers := BTCETHFullD3Start(outputs)
	if family == nativeXAPBitcoin && !syntax.tAnchor && syntax.semiSlot == nil && (syntax.stock || syntax.fullSlot != nil) &&
		len(outputs) == 4 && fullMarkers != 0 && fullMarkers != len(outputs) {
		if outputs[0] == nil || outputs[0].SAssets == nil {
			return ErrInvalidNativeXAPFrame
		}
		slot := outputs[0].SAssets.SpendChain
		if slot > 255 || syntax.fullSlot != nil && slot != uint32(*syntax.fullSlot) {
			return ErrInvalidNativeXAPFrame
		}
		for _, out := range outputs[:fullMarkers] {
			if out == nil || out.Value != 0 || out.SAssets == nil || out.SAssets.Mode != PrivacyModeFull ||
				out.SAssets.SpendChain != slot || len(out.Assets) != 0 {
				return ErrInvalidNativeXAPFrame
			}
			if _, err := xwire.ExtractNativeXAPFullLock(out.PkScript); err != nil {
				return ErrInvalidNativeXAPFrame
			}
		}
		return nil
	}
	if outputs[0] == nil || len(outputs) != 1 &&
		(!hasNativeETHBTCTail(outputs, family) || outputs[0].SAssets == nil) {
		return ErrInvalidNativeXAPFrame
	}
	// Stock framing uses the same explicit-slot output codec as named
	// profiles. A decoded slot is syntax only; admission must authenticate it.
	// Never select the retired implicit-slot grammar from the output length.
	if syntax.stock && syntax.semiSlot == nil && syntax.fullSlot == nil {
		out := outputs[0].SAssets
		if family != nativeXAPBitcoin && family != nativeXAPEthereum || out == nil || out.SpendChain > 255 {
			return ErrInvalidNativeXAPFrame
		}
		switch out.Mode {
		case PrivacyModeSemi:
			if nativeXAPSlottedMEnabled && xwire.IsNativeXAPP2TRScript(outputs[0].PkScript) {
				return nil
			}
		case PrivacyModeFull:
			if _, err := xwire.ExtractNativeXAPFullLock(outputs[0].PkScript); err == nil {
				return nil
			}
		}
		return ErrInvalidNativeXAPFrame
	}
	if syntax.tAnchor {
		return ErrInvalidNativeXAPFrame
	}
	if family != nativeXAPBitcoin && family != nativeXAPEthereum || outputs[0].SAssets == nil {
		return ErrInvalidNativeXAPFrame
	}
	out := outputs[0].SAssets
	switch {
	case syntax.semiSlot != nil && syntax.fullSlot == nil && nativeXAPSlottedMEnabled:
		if out.Mode == PrivacyModeSemi && out.SpendChain == uint32(*syntax.semiSlot) &&
			xwire.IsNativeXAPP2TRScript(outputs[0].PkScript) {
			return nil
		}
	case syntax.fullSlot != nil && syntax.semiSlot == nil:
		if out.Mode == PrivacyModeFull && out.SpendChain == uint32(*syntax.fullSlot) {
			_, err := xwire.ExtractNativeXAPFullLock(outputs[0].PkScript)
			return err
		}
	}
	return ErrInvalidNativeXAPFrame
}

func hasNativeETHBTCTail(outputs []*TxOut, family byte) bool {
	return family == nativeXAPEthereum && len(outputs) == 2 && IsEmptyBTCXAPD3(outputs[1])
}

func readNativeXAPTransparentOutput(r *io.LimitedReader, buf []byte) (*TxOut, error) {
	return xwire.ReadNativeXAPTransparentOutput(r, buf)
}

// WriteNativeXAPOutputs writes the canonical ordered output vector, including
// mixed T/M/F and sats-only outputs. It commits to the actual output indexes.
// This codec does not select a proof profile or authorize an asset transfer;
// current proof-free callers must separately enforce their T-only rules.
func (msg *MsgTx) WriteNativeXAPOutputs(w io.Writer, maxBytes int) error {
	if w == nil || !msg.IsNativeXAP() || len(msg.TxOut) == 0 || isNativeXAPPureAscend(msg.TxIn) {
		return ErrInvalidNativeXAPFrame
	}
	var raw bytes.Buffer
	if err := xwire.WriteTxOutputs(&raw, msg.TxOut, maxBytes); err != nil {
		return err
	}
	return writeNativeXAPProjection(w, raw.Bytes())
}

func writeNativeXAPTransparentOutput(w *bytes.Buffer, out *TxOut, maxBytes int, buf []byte) error {
	return xwire.WriteNativeXAPTransparentOutput(w, out, maxBytes, buf)
}
