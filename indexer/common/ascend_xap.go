package common

import (
	"bytes"
	"errors"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	xwire "github.com/sat20-labs/xaplib/wire"
)

const (
	DevXAPBTCChain uint16 = uint16(xwire.Bitcoin)<<8 | uint16(xwire.PlanNetwork)
	DevXAPSNChain  uint16 = uint16(xwire.SatoshiNet)<<8 | uint16(xwire.PlanNetwork)
	DevXAPETHChain uint16 = uint16(xwire.Ethereum)<<8 | uint16(xwire.PlanNetwork)

	pureXAPAscendUnusedFields = 4
	// A stock data push at MaxScriptElementSize uses an opcode and a uint16 length.
	maxPureXAPAscendScript = 3 + txscript.MaxScriptElementSize + pureXAPAscendUnusedFields
)

var errInvalidPureXAPAscendScript = errors.New("invalid pure XAP ASCEND script")

// DevBTCXAPAscendHint recognizes only the first push of a stock special
// input. The reference is a lookup hint, not evidence of the asset protocol.
// Recognizing it even with malformed remaining fields prevents an XAP
// attempt from falling through to STP parsing or its fee exception.
func DevBTCXAPAscendHint(tx *wire.MsgTx) (chainhash.Hash, bool) {
	var host chainhash.Hash
	if tx == nil {
		return host, false
	}
	for _, in := range tx.TxIn {
		if in == nil || in.PreviousOutPoint.Index != wire.AnchorTxOutIndex ||
			in.PreviousOutPoint.Hash != (chainhash.Hash{}) {
			continue
		}
		t := txscript.MakeScriptTokenizer(0, in.SignatureScript)
		if !t.Next() {
			continue
		}
		d := t.Data()
		if len(d) != 2+chainhash.HashSize || d[0] != 0 || d[1] != byte(DevXAPBTCChain) {
			continue
		}
		// The locator uses the bytes of display-hex H, not OutPoint order.
		for i := range host {
			host[i] = d[len(d)-1-i]
		}
		return host, true
	}
	return host, false
}

// HasXAPDescendD3Hint selects XAP D3 and malformed recognized D3 carriers
// before legacy handling. A valid canonical STP D3 is not an XAP candidate.
// This is a rejection/dispatch hint only, never source or fee authorization.
func HasXAPDescendD3Hint(tx *wire.MsgTx) bool {
	if tx == nil {
		return false
	}
	for _, out := range tx.TxOut {
		if out == nil {
			continue
		}
		// Use the generic reader for recognition, including noncanonical
		// type/data pushes. Only the strict D3 parser can validate them.
		kind, raw, err := ReadDataFromNullDataScript(out.PkScript)
		if err != nil || kind != CONTENT_TYPE_DESCENDING ||
			len(raw) == 0 || raw[0] != descendD3Prefix {
			continue
		}
		d3, err := ParseDescendD3Script(out.PkScript)
		if err != nil || d3.Kind == DescendD3XAP {
			return true
		}
	}
	return false
}

// HasDevXAPCombinedHint also detects a stock special input paired with a
// recognized XAP D3, even when its source hint is unreadable. It is only a
// reason to refuse fallback, never protocol authority.
func HasDevXAPCombinedHint(tx *wire.MsgTx) bool {
	if _, found := DevBTCXAPAscendHint(tx); found {
		return true
	}
	if tx == nil {
		return false
	}
	for _, in := range tx.TxIn {
		if in == nil || in.PreviousOutPoint.Index != wire.AnchorTxOutIndex ||
			in.PreviousOutPoint.Hash != (chainhash.Hash{}) {
			continue
		}
		return HasXAPDescendD3Hint(tx)
	}
	return false
}

// IsDevBTCETHCombinedMetadata recognizes the exact zero-balance stock
// carrier shape. Passive legacy index replay uses it ONLY on a block that
// the node already accepted. It does not authenticate the source or admit R.
func IsDevBTCETHCombinedMetadata(tx *wire.MsgTx) bool {
	if tx == nil || tx.IsNativeXAP() || len(tx.TxOut) != 1 || CheckAnchorTxEncoding(tx) != nil {
		return false
	}
	host, found := DevBTCXAPAscendHint(tx)
	if !found || host == (chainhash.Hash{}) {
		return false
	}
	if len(tx.TxIn[0].Witness) != 0 {
		return false
	}
	if _, err := ParsePureXAPAscendScript(tx.TxIn[0].SignatureScript); err != nil {
		return false
	}
	out := tx.TxOut[0]
	if out == nil || out.Value != 0 || len(out.Assets) != 0 || out.SAssets != nil {
		return false
	}
	d3, err := ParseDescendD3Script(out.PkScript)
	return err == nil && d3.Kind == DescendD3XAP && d3.Destination == DevXAPETHChain
}

// IsDevETHBTCCombinedMetadata recognizes the zero-balance ETH→BTC receipt.
// The destination UTXO is authenticated from the original ETH transaction.
func IsDevETHBTCCombinedMetadata(tx *wire.MsgTx) bool {
	_, ok := DevETHBTCCombinedHost(tx)
	return ok
}

// IsDevETHBTCCombined recognizes either a stock metadata-only R or an ETH
// native Anchor whose local outputs precede the empty BTC marker.
func IsDevETHBTCCombined(tx *wire.MsgTx) bool {
	if !tx.IsNativeXAP() {
		return IsDevETHBTCCombinedMetadata(tx)
	}
	if len(tx.TxOut) < 2 || !wire.IsEmptyBTCXAPD3(tx.TxOut[len(tx.TxOut)-1]) {
		return false
	}
	return IsDevETHNativeTAnchorForLegacyIndex(tx) || IsNativeMAnchorForLegacyIndex(tx) || IsNativeFAnchorForLegacyIndex(tx)
}

// DevETHBTCCombinedHost reads the ETH locator from exact stock metadata.
func DevETHBTCCombinedHost(tx *wire.MsgTx) (chainhash.Hash, bool) {
	var host chainhash.Hash
	if tx == nil || tx.IsNativeXAP() || len(tx.TxOut) != 1 || CheckAnchorTxEncoding(tx) != nil ||
		len(tx.TxIn[0].Witness) != 0 {
		return host, false
	}
	if !wire.IsEmptyBTCXAPD3(tx.TxOut[0]) {
		return host, false
	}
	return readETHAscendHost(tx.TxIn[0].SignatureScript)
}

// IsNativeMAnchorForLegacyIndex recognizes the admitted native shape
// for passive RegNet readers. It is not source or activation authority and
// must not be used to admit a transaction or infer protocol from a script.
func IsNativeMAnchorForLegacyIndex(tx *wire.MsgTx) bool {
	if !tx.IsNativeXAP() || len(tx.TxIn) != 1 || len(tx.TxOut) == 0 || tx.TxOut[0] == nil || tx.TxOut[0].SAssets == nil {
		return false
	}
	if tx.Version != wire.TxVersion || tx.TxIn[0] == nil || len(tx.TxIn[0].Witness) != 0 ||
		tx.TxOut[0].SAssets.Mode != wire.PrivacyModeSemi {
		return false
	}
	host, found := DevBTCXAPAscendHint(tx)
	if found && len(tx.TxOut) > 1 {
		return host != (chainhash.Hash{}) && isBTCMixedPrivateAnchor(tx)
	}
	if !found {
		host, found = DevETHXAPAscendHint(tx)
	}
	if !found || host == (chainhash.Hash{}) {
		return false
	}
	if _, explicit := tx.NativeXAPSemiSpendChainSlot(); !explicit {
		return false
	}
	// Passive projection of an already accepted block, not slot authority.
	r := tx.TxHash()
	return r != (chainhash.Hash{}) && r == tx.WitnessHash()
}

// IsNativeFAnchorForLegacyIndex recognizes the canonical explicit-slot witnessless F
// syntax only for passive projection of already accepted RegNet blocks.
// It does not authenticate the source, enroll a ChainSlot, or admit R.
func IsNativeFAnchorForLegacyIndex(tx *wire.MsgTx) bool {
	if !tx.IsNativeXAP() || tx.Version != wire.TxVersion || len(tx.TxIn) != 1 || len(tx.TxOut) == 0 {
		return false
	}
	in, out := tx.TxIn[0], tx.TxOut[0]
	if in == nil || in.PreviousOutPoint != (wire.OutPoint{Index: wire.AnchorTxOutIndex}) ||
		in.Sequence != wire.AnchorTxOutIndex || len(in.Witness) != 0 ||
		out == nil || out.Value != 0 || len(out.Assets) != 0 ||
		out.SAssets == nil || out.SAssets.Mode != wire.PrivacyModeFull {
		return false
	}
	ctx, _, _ := tx.NativeXAPFields()
	nativeTag := [2]byte{byte(DevXAPSNChain >> 8), byte(DevXAPSNChain & 0xff)}
	if ctx.Universe == ([32]byte{}) || ctx.ExecChain != nativeTag {
		return false
	}
	_, btc := DevBTCXAPAscendHint(tx)
	_, eth := DevETHXAPAscendHint(tx)
	if btc && len(tx.TxOut) > 1 {
		return isBTCMixedPrivateAnchor(tx)
	}
	if !btc && !eth || len(tx.TxOut) != 1 && (!eth || len(tx.TxOut) != 2 || !wire.IsEmptyBTCXAPD3(tx.TxOut[1])) {
		return false
	}
	// Both IDs use the checked stock serializer, which requires exact pure
	// ASCEND and F syntax and returns zero on failure. No slot is pinned here.
	r := tx.TxHash()
	return r != (chainhash.Hash{}) && r == tx.WitnessHash()
}

func isBTCMixedPrivateAnchor(tx *wire.MsgTx) bool {
	ctx, _, ok := tx.NativeXAPFields()
	assets := tx.TxOut[0].SAssets
	if !ok || assets.SpendChain > 255 {
		return false
	}
	slot := byte(assets.SpendChain)
	ascend := tx.TxIn[0].SignatureScript
	var frame *wire.NativeXAPFrame
	var err error
	switch assets.Mode {
	case wire.PrivacyModeSemi:
		frame, err = wire.NewNativeBTCMixedMBase(ctx, tx.Version, ascend, slot, tx.TxOut, wire.MaxBlockPayload)
	case wire.PrivacyModeFull:
		frame, err = wire.NewNativeBTCMixedFBase(ctx, tx.Version, ascend, slot, tx.TxOut, wire.MaxBlockPayload)
	default:
		return false
	}
	return err == nil && frame.TxID() != (chainhash.Hash{}) && frame.TxID() == tx.TxHash() && frame.WitnessID() == tx.WitnessHash()
}

// IsDevBTCNativeTAnchorForLegacyIndex selects only exact witnessless BTC T
// syntax for passive RegNet readers. The script and public basket alone are
// not enough, and this check neither authenticates the source nor admits R.
func IsDevBTCNativeTAnchorForLegacyIndex(tx *wire.MsgTx) bool {
	if !tx.IsNativeXAP() {
		return false
	}
	host, found := DevBTCXAPAscendHint(tx)
	if !found || host == (chainhash.Hash{}) {
		return false
	}
	ctx, _, _ := tx.NativeXAPFields()
	frame, err := wire.EncodeNativeXAPBTCInboundTBase(tx, ctx, tx.Version, wire.MaxBlockPayload)
	if err != nil {
		return false
	}
	r := frame.TxID()
	return r != (chainhash.Hash{}) && r == frame.WitnessID()
}

// DevETHXAPAscendHint reads the complete stock ASCEND reference of the
// named Ethereum family. It is not evidence of Ethereum origin or approval.
func DevETHXAPAscendHint(tx *wire.MsgTx) (chainhash.Hash, bool) {
	var host chainhash.Hash
	if !tx.IsNativeXAP() || len(tx.TxIn) != 1 || tx.TxIn[0] == nil ||
		tx.TxIn[0].PreviousOutPoint != (wire.OutPoint{Index: wire.AnchorTxOutIndex}) {
		return host, false
	}
	return readETHAscendHost(tx.TxIn[0].SignatureScript)
}

func readETHAscendHost(script []byte) (chainhash.Hash, bool) {
	var host chainhash.Hash
	locator, err := ParsePureXAPAscendScript(script)
	if err != nil || len(locator) != 2+chainhash.HashSize || locator[0] != 2 || locator[1] != 2 {
		return host, false
	}
	for i := range host {
		host[i] = locator[len(locator)-1-i] // ASCEND is display order
	}
	return host, host != (chainhash.Hash{})
}

// Only for passive projection of already canonical RegNet transactions.
// The virtual input is neither a legacy STP lock nor an ordinary prevout.
func IsDevETHNativeTAnchorForLegacyIndex(tx *wire.MsgTx) bool {
	if _, found := DevETHXAPAscendHint(tx); !found {
		return false
	}
	ctx, _, _ := tx.NativeXAPFields()
	frame, err := wire.EncodeNativeXAPETHInboundTBase(tx, ctx, tx.Version, wire.MaxBlockPayload)
	return err == nil && frame.TxID() != (chainhash.Hash{}) && frame.TxID() == frame.WitnessID()
}

// EncodePureXAPAscendScript builds only the five-push envelope for an already
// selected pure XAP ASCEND. The caller owns validation of the opaque origin
// reference. The four STP channel fields are represented as not applicable.
func EncodePureXAPAscendScript(origin []byte) ([]byte, error) {
	if len(origin) == 0 || len(origin) > txscript.MaxScriptElementSize {
		return nil, errInvalidPureXAPAscendScript
	}
	builder := txscript.NewScriptBuilder().AddData(origin)
	for i := 0; i < pureXAPAscendUnusedFields; i++ {
		builder.AddOp(txscript.OP_0)
	}
	script, err := builder.Script()
	if err != nil {
		return nil, err
	}
	// The STP source reference is raw pushed data, not a number opcode.
	// AddData can otherwise turn some single bytes into OP_0 or small integers.
	if script[0] < txscript.OP_DATA_1 || script[0] > txscript.OP_PUSHDATA4 {
		return nil, errInvalidPureXAPAscendScript
	}
	return script, nil
}

// ParsePureXAPAscendScript checks only the envelope and returns owned origin
// bytes. The caller must establish the asset protocol from authenticated
// source evidence, not from these fields or whether parsing succeeds. A parse
// failure is not a reason to try the legacy STP path.
func ParsePureXAPAscendScript(script []byte) ([]byte, error) {
	if len(script) < 2+pureXAPAscendUnusedFields || len(script) > maxPureXAPAscendScript {
		return nil, errInvalidPureXAPAscendScript
	}
	tokenizer := txscript.MakeScriptTokenizer(0, script)
	if !tokenizer.Next() {
		return nil, errInvalidPureXAPAscendScript
	}
	origin := tokenizer.Data()
	for i := 0; i < pureXAPAscendUnusedFields; i++ {
		if !tokenizer.Next() || tokenizer.Opcode() != txscript.OP_0 {
			return nil, errInvalidPureXAPAscendScript
		}
	}
	if tokenizer.Next() || tokenizer.Err() != nil {
		return nil, errInvalidPureXAPAscendScript
	}
	canonical, err := EncodePureXAPAscendScript(origin)
	if err != nil || !bytes.Equal(canonical, script) {
		return nil, errInvalidPureXAPAscendScript
	}
	return bytes.Clone(origin), nil
}
