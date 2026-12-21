package txscript

import (
	"bytes"
	"fmt"

	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/btcec/schnorr"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// CheckNativeXAPPrevouts checks the shape of the complete effective input
// snapshot before attempting to hash any prevout. The caller must have
// resolved these exact outpoints in the accepted source and supplied the
// independently configured execution context. This does not check maturity,
// interpret a payment script, verify a signature, or accept private inputs.
// It stores no transaction, prevout, or cache entry. Do not mutate the
// checked transaction or prevout map while preparing or using a fresh midstate.
func CheckNativeXAPPrevouts(tx *wire.MsgTx, expected wire.NativeXAPContext, previous map[wire.OutPoint]*wire.TxOut) error {
	return checkNativeXAPPrevouts(tx, expected, previous, nil, 0, false)
}

func checkNativeXAPPrevouts(tx *wire.MsgTx, expected wire.NativeXAPContext, previous map[wire.OutPoint]*wire.TxOut, slot *byte, maxBytes int, convertF bool) error {
	if tx == nil {
		return wire.ErrInvalidNativeXAPFrame
	}
	ctx, _, ok := tx.NativeXAPFields()
	if !ok {
		return wire.ErrNotNativeXAPFrame
	}
	if expected.Universe == ([32]byte{}) || expected.ExecChain == ([2]byte{}) || ctx != expected || len(tx.TxIn) == 0 {
		return wire.ErrInvalidNativeXAPFrame
	}
	seen := make(map[wire.OutPoint]struct{}, len(tx.TxIn))
	for i, in := range tx.TxIn {
		if in == nil || in.PreviousOutPoint.Hash == ([32]byte{}) || len(in.SignatureScript) != 0 {
			return fmt.Errorf("native XAP input %d: %w", i, wire.ErrInvalidNativeXAPFrame)
		}
		id := in.PreviousOutPoint
		if _, duplicate := seen[id]; duplicate {
			return fmt.Errorf("native XAP input %d duplicates a prevout: %w", i, wire.ErrInvalidNativeXAPFrame)
		}
		seen[id] = struct{}{}
		out := previous[id]
		if out == nil {
			return fmt.Errorf("native XAP input %d lacks an authenticated prevout", i)
		}
		if out.Value < 0 || len(out.PkScript) == 0 || len(out.PkScript) > MaxScriptSize {
			return fmt.Errorf("native XAP input %d has an unsupported physical prevout", i)
		}
		if out.SAssets != nil {
			if convertF && out.SAssets.Mode == wire.PrivacyModeFull {
				if slot == nil {
					return wire.ErrInvalidNativeXAPFrame
				}
				if _, err := wire.EncodeNativeXAPFullLocalOutput(out, *slot, maxBytes); err != nil {
					return err
				}
				continue
			}
			if slot == nil || out.SAssets.Mode != wire.PrivacyModeSemi || len(out.Assets) != 0 ||
				out.SAssets.SpendChain != uint32(*slot) || !IsPayToTaproot(out.PkScript) {
				return fmt.Errorf("native XAP input %d has an unsupported private prevout", i)
			}
			var encoded bytes.Buffer
			if err := xwire.WriteTxOutput(&encoded, out, maxBytes); err != nil {
				return err
			}
		}
		for _, a := range out.Assets {
			if err := a.Amount.Validate(); err != nil {
				return fmt.Errorf("native XAP input %d has a malformed prevout amount: %w", i, err)
			}
		}
	}
	if len(previous) != len(seen) {
		return fmt.Errorf("native XAP prevout snapshot includes an unreferenced output")
	}
	return nil
}

// CheckNativeXAPTaprootRequest preflights one ordinary key-path input in a
// typed native XAP transaction. The caller supplies the entire authenticated
// effective prevout snapshot, not just this signer's previous output. The
// first transparent candidate accepts only DEFAULT or ALL. The selected
// witness can be empty in a signing draft; an existing witness must be the
// stock single-signature stack with the requested hash type.
//
// A successful check is request shape only. It neither constructs a digest
// nor approves a spend or the other inputs. The ordinary signing and Engine
// entry points do not admit this native profile.
func CheckNativeXAPTaprootRequest(tx *wire.MsgTx, expected wire.NativeXAPContext, previous map[wire.OutPoint]*wire.TxOut,
	idx int, hashType SigHashType) error {
	if !tx.IsNativeXAP() {
		return wire.ErrNotNativeXAPFrame
	}
	if idx < 0 || idx >= len(tx.TxIn) {
		return scriptError(ErrInvalidIndex, fmt.Sprintf("native XAP input index %d outside %d inputs", idx, len(tx.TxIn)))
	}
	if hashType != SigHashDefault && hashType != SigHashAll {
		return scriptError(ErrInvalidSigHashType, "native XAP Taproot request requires DEFAULT or ALL")
	}
	if err := CheckNativeXAPPrevouts(tx, expected, previous); err != nil {
		return err
	}
	in := tx.TxIn[idx]
	prev := previous[in.PreviousOutPoint]
	if !IsPayToTaproot(prev.PkScript) {
		return scriptError(ErrWitnessProgramWrongLength, "native XAP Taproot request requires a P2TR prevout")
	}
	rawSig, err := nativeXAPKeyPathSignature(in.Witness)
	if err != nil {
		return err
	}
	if rawSig == nil {
		return nil
	}
	_, program, err := ExtractWitnessProgramInfo(prev.PkScript)
	if err != nil {
		return err
	}
	_, _, actual, err := parseTaprootSigAndPubKey(program, rawSig)
	if err != nil {
		return err
	}
	if actual != hashType {
		return scriptError(ErrInvalidSigHashType, "native XAP Taproot witness has the wrong requested hash type")
	}
	return nil
}

// A signing draft can leave this input empty. Any actual witness must be
// exactly one stock key-path signature; annex and script-path stacks cannot
// be silently projected to a signature. The stock parser handles its bytes.
func nativeXAPKeyPathSignature(witness wire.TxWitness) ([]byte, error) {
	if len(witness) == 0 {
		return nil, nil
	}
	if len(witness) != 1 {
		return nil, scriptError(ErrInvalidTaprootSigLen, "native XAP requires a single key-path signature")
	}
	sig := witness[0]
	if len(sig) != schnorr.SignatureSize && len(sig) != schnorr.SignatureSize+1 {
		return nil, scriptError(ErrInvalidTaprootSigLen, "invalid native XAP key-path signature length")
	}
	return sig, nil
}

// verifyNativeXAPTaprootInputs checks every input in the private snapshot
// prepared from the exact original native transaction and the authenticated
// parent view. Unlike the draft preflight, no empty witness can succeed.
// This dormant leaf neither authenticates the source nor admits a spend.
func verifyNativeXAPTaprootInputs(parts *nativeXAPTaprootIngredients) error {
	if parts == nil || len(parts.inputs) == 0 {
		return wire.ErrNativeXAPWireDisabled
	}
	for i := range parts.inputs {
		if err := verifyNativeXAPTaprootInput(parts, i); err != nil {
			return fmt.Errorf("native XAP input %d: %w", i, err)
		}
	}
	return nil
}

func verifyNativeXAPTaprootInput(parts *nativeXAPTaprootIngredients, idx int) error {
	in := parts.inputs[idx] // only the complete verifier's bounded loop calls this
	if len(in.signature) == 0 {
		return scriptError(ErrWitnessProgramEmpty, "missing native XAP key-path signature")
	}
	if !IsPayToTaproot(in.pkScript) {
		return scriptError(ErrWitnessProgramWrongLength, "native XAP Taproot input requires a P2TR prevout")
	}
	_, program, err := ExtractWitnessProgramInfo(in.pkScript)
	if err != nil {
		return err
	}
	pubKey, sig, hashType, err := parseTaprootSigAndPubKey(program, in.signature)
	if err != nil {
		return err
	}
	digest, err := calcNativeXAPTaprootSignatureHash(parts, hashType, idx)
	if err != nil {
		return err
	}
	if !sig.Verify(digest, pubKey) { // the stock Taproot verifier's Schnorr primitive
		return scriptError(ErrTaprootSigInvalid, "invalid native XAP key-path signature")
	}
	return nil
}

// CheckNativeXAPTransparentKeyPathSignatures checks all original input
// witnesses in one exact, pinned native Full frame, relative to the supplied
// previous outputs and deployment facts. Both IDs must be pinned by the
// caller. A successful result does not authenticate those facts or admit a
// spend. The chain caller must resolve them from its accepted parent; an
// effective foreign prevout does not become a host UTXO here, and a wallet
// map is not source evidence.
// Neither the ordinary Engine nor any signing entry point is enabled here.
func CheckNativeXAPTransparentKeyPathSignatures(full []byte, expected wire.NativeXAPContext,
	expectedVersion int32, baseID, witnessID chainhash.Hash, previous map[wire.OutPoint]NativeXAPPrevout,
	maxBytes int) error {
	if baseID == (chainhash.Hash{}) || witnessID == (chainhash.Hash{}) {
		return wire.ErrInvalidNativeXAPFrame
	}
	tx, frame, err := wire.ParseNativeXAPTransparentFull(full, expected, expectedVersion, maxBytes)
	if err != nil {
		return err
	}
	if frame.TxID() != baseID || frame.WitnessID() != witnessID {
		return wire.ErrInvalidNativeXAPFrame
	}
	parts, err := prepareNativeXAPTaprootIngredients(tx, expectedVersion, expected, previous, maxBytes)
	if err != nil {
		return err
	}
	if err := verifyNativeXAPTaprootInputs(parts); err != nil {
		return scriptError(ErrTaprootSigInvalid, err.Error())
	}
	return nil
}

// CheckNativeSemiSignatures authenticates the actual ordered P2TR witnesses
// of a native semi-private Full. The
// caller supplies the independently authenticated parent prevouts, including
// registry facts for T entries and the real local ChainSlot for M entries.
// This verifies ownership only; the same Full still requires the applicable
// proof, fee, maturity and conservation checks before state application.
func CheckNativeSemiSignatures(raw []byte, expected wire.NativeXAPContext,
	expectedVersion int32, baseID, witnessID chainhash.Hash,
	previous map[wire.OutPoint]NativeXAPPrevout, maxBytes int, spendSlot byte) error {

	maxBytes = min(maxBytes, wire.MaxBlockPayload)
	if maxBytes <= 0 || expectedVersion < 1 || baseID == (chainhash.Hash{}) || witnessID == (chainhash.Hash{}) {
		return wire.ErrInvalidNativeXAPFrame
	}
	full, err := wire.ParseNativeXAPSemiSpendFull(raw, expected, expectedVersion, maxBytes)
	if err != nil {
		return err
	}
	if full.TxID() != baseID || full.WitnessID() != witnessID {
		return wire.ErrInvalidNativeXAPFrame
	}
	tx, base, err := wire.ParseNativeXAPSpendBase(full.BaseBytes(), expected, expectedVersion, maxBytes)
	if err != nil {
		return err
	}
	stacks := full.InputWitnesses()
	if base.TxID() != baseID || len(stacks) != len(tx.TxIn) {
		return wire.ErrInvalidNativeXAPFrame
	}
	for i, in := range tx.TxIn {
		in.Witness = stacks[i]
	}
	parts, err := nativePrivateParts(tx, expectedVersion, expected, previous, maxBytes, spendSlot)
	if err != nil {
		return err
	}
	return verifyNativeXAPTaprootInputs(parts)
}

// SignNativeXAPSemiInput signs one actual native M/T input of an explicitly
// approved Base. It uses the same complete authenticated prevout projection
// as the normal node verifier, without a fixture registration or input ordinal.
// The caller owns the selected account key and assembles all witnesses and
// the applicable proof; signing alone does not authorize a state transition.
func SignNativeXAPSemiInput(base []byte, expected wire.NativeXAPContext,
	expectedVersion int32, approvedID chainhash.Hash, previous map[wire.OutPoint]NativeXAPPrevout,
	vin int, hashType SigHashType, key *btcec.PrivateKey, maxBytes int, spendSlot byte) ([]byte, error) {

	if hashType != SigHashDefault && hashType != SigHashAll {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	_, parts, err := prepareNativeXAPSemiSigning(base, expected, expectedVersion, approvedID, previous, maxBytes, spendSlot)
	if err != nil {
		return nil, err
	}
	return signNativeXAPTaprootInput(parts, vin, hashType, key, nil)
}

// SignNativeXAPSemiBase signs every input using the selected account's
// payment key and attaches the supplied transaction-wide proof. The proof
// remains subject to independent node verification, as do fees and maturity.
func SignNativeXAPSemiBase(base []byte, expected wire.NativeXAPContext,
	expectedVersion int32, approvedID chainhash.Hash, previous map[wire.OutPoint]NativeXAPPrevout,
	hashType SigHashType, key *btcec.PrivateKey, proof []byte, maxBytes int, spendSlot byte) (*wire.NativeXAPSemiSpendFull, error) {

	if (hashType != SigHashDefault && hashType != SigHashAll) || len(proof) != wire.NativeXAPSemiSpendProofSize {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	tx, parts, err := prepareNativeXAPSemiSigning(base, expected, expectedVersion, approvedID, previous, maxBytes, spendSlot)
	if err != nil {
		return nil, err
	}
	stacks := make([]wire.TxWitness, len(tx.TxIn))
	for i := range tx.TxIn {
		sig, err := signNativeXAPTaprootInput(parts, i, hashType, key, nil)
		if err != nil {
			return nil, err
		}
		stacks[i] = wire.TxWitness{sig}
	}
	full, err := wire.EncodeNativeXAPSemiSpendFull(base, stacks, proof, expected, expectedVersion, maxBytes)
	if err != nil {
		return nil, err
	}
	if full.TxID() != approvedID || full.WitnessID() == approvedID || !bytes.Equal(full.BaseBytes(), base) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	if err := CheckNativeSemiSignatures(full.FullBytes(), expected,
		expectedVersion, approvedID, full.WitnessID(), previous, maxBytes, spendSlot); err != nil {
		return nil, err
	}
	return full, nil
}

func prepareNativeXAPSemiSigning(base []byte, expected wire.NativeXAPContext,
	expectedVersion int32, approvedID chainhash.Hash, previous map[wire.OutPoint]NativeXAPPrevout,
	maxBytes int, spendSlot byte) (*wire.MsgTx, *nativeXAPTaprootIngredients, error) {

	maxBytes = min(maxBytes, wire.MaxBlockPayload)
	if approvedID == (chainhash.Hash{}) || maxBytes <= 0 || len(base) > maxBytes {
		return nil, nil, wire.ErrInvalidNativeXAPFrame
	}
	tx, frame, err := wire.ParseNativeXAPSpendBase(base, expected, expectedVersion, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	if frame.TxID() != approvedID || !bytes.Equal(frame.BaseBytes(), base) {
		return nil, nil, wire.ErrInvalidNativeXAPFrame
	}
	parts, err := nativePrivateParts(tx, expectedVersion, expected, previous, maxBytes, spendSlot)
	if err != nil {
		return nil, nil, err
	}
	return tx, parts, nil
}

// Both actual T/M inputs authorize a funded F creation using the
// existing two-signature frame. No F spend tag is valid here.
func nativeFundedCreate(tx *wire.MsgTx) bool {
	if !tx.IsNativeFundedCreation() {
		return false
	}
	if len(tx.TxOut) == 1 || xwire.HasPaidFChange(tx.TxOut) {
		return true
	}
	// A funded creation does not spend an F basket. Its first
	// output width selects a creation proof, not an F spend kind.
	out := tx.TxOut[0]
	if _, err := wire.ExtractNativeXAPFullLock(out.PkScript); err != nil {
		return false
	}
	_, cipher, _, err := xwire.UnpackNativeXAPFullRecovery(out.SAssets.Recovery, wire.MaxBlockPayload)
	if err != nil {
		return false
	}
	n, ok := xwire.NativeXAPFRecoveryEntries(len(cipher))
	return ok && n > 0
}

func nativePrivateParts(tx *wire.MsgTx, version int32, ctx wire.NativeXAPContext, prev map[wire.OutPoint]NativeXAPPrevout, limit int, slot byte) (*nativeXAPTaprootIngredients, error) {
	if tx.IsJointExit() {
		// Expand only verified F locks in the signature projection. Keep
		// the physical prevouts unchanged for maturity and spending.
		resolved := make(map[wire.OutPoint]NativeXAPPrevout, len(prev))
		for id, row := range prev {
			if row.Full != nil {
				out, e := row.ProofF()
				if e != nil {
					return nil, e
				}
				row.Output = out
			}
			resolved[id] = row
		}
		return prepareNativeTaproot(tx, version, ctx, resolved, limit, &slot, true, true)
	}
	if tx.IsNativeFAllocation() {
		for _, o := range tx.TxOut {
			if o.SAssets != nil && o.SAssets.Mode == wire.PrivacyModeFull {
				if _, err := wire.EncodeNativeXAPFullLocalOutput(o, slot, limit); err != nil {
					return nil, err
				}
			}
		}
		return prepareNativeTaproot(tx, version, ctx, prev, limit, &slot, true, false)
	}
	if nativeFundedCreate(tx) {
		if _, err := wire.EncodeNativeXAPFullLocalOutput(tx.TxOut[0], slot, limit); err != nil {
			return nil, err
		}
		return prepareNativeTaproot(tx, version, ctx, prev, limit, &slot, true, false)
	}
	if err := checkNativeSemiSpendShape(tx, prev, slot); err != nil {
		return nil, err
	}
	return prepareNativeXAPTaprootIngredientsWithSemi(tx, version, ctx, prev, limit, &slot)
}

// Native M signatures apply to spending an M prevout or creating an M
// payment on this chain. The proof separately enforces conservation.
func checkNativeSemiSpendShape(tx *wire.MsgTx, previous map[wire.OutPoint]NativeXAPPrevout, spendSlot byte) error {
	hasM := false
	for _, in := range tx.TxIn {
		if in == nil {
			return wire.ErrInvalidNativeXAPFrame
		}
		out := previous[in.PreviousOutPoint].Output
		if out == nil {
			return wire.ErrInvalidNativeXAPFrame
		}
		hasM = hasM || out.SAssets != nil && out.SAssets.Mode == wire.PrivacyModeSemi
	}
	if hasM {
		return nil
	}
	// All T predecessors fund the same external receipt.
	if nativePrivateD3(tx) && tx.TxOut[0].SAssets.SpendChain != uint32(spendSlot) {
		for _, in := range tx.TxIn {
			if !NativeTPrivateInput(tx, previous[in.PreviousOutPoint].Output) {
				return wire.ErrInvalidNativeXAPFrame
			}
		}
		return nil
	}
	for _, out := range tx.TxOut {
		if out == nil || !IsPayToTaproot(out.PkScript) {
			return wire.ErrInvalidNativeXAPFrame
		}
		hasM = hasM || out.SAssets != nil && out.SAssets.Mode == wire.PrivacyModeSemi &&
			out.SAssets.SpendChain == uint32(spendSlot)
	}
	if !hasM {
		return wire.ErrInvalidNativeXAPFrame
	}
	return nil
}

// signNativeXAPTaprootInput is the dormant key-path signer for one selected
// input of the same private, authenticated snapshot as the verifier. The
// caller supplies its internal account key and exact Taproot root (nil for
// the stock no-script tweak); this never tries a different key or root. It
// returns only the signature element and neither installs it into any input
// nor approves another input or the transaction itself.
func signNativeXAPTaprootInput(parts *nativeXAPTaprootIngredients, idx int, hashType SigHashType,
	key *btcec.PrivateKey, scriptRoot *chainhash.Hash) ([]byte, error) {
	if parts == nil {
		return nil, wire.ErrNativeXAPWireDisabled
	}
	if idx < 0 || idx >= len(parts.inputs) {
		return nil, scriptError(ErrInvalidIndex, fmt.Sprintf("native XAP input index %d outside %d inputs", idx, len(parts.inputs)))
	}
	if key == nil || key.Key.IsZero() {
		return nil, scriptError(ErrTaprootSigInvalid, "invalid native XAP key-path signing key")
	}
	pkScript := parts.inputs[idx].pkScript
	if !IsPayToTaproot(pkScript) {
		return nil, scriptError(ErrWitnessProgramWrongLength, "native XAP signing requires a P2TR prevout")
	}
	_, program, err := ExtractWitnessProgramInfo(pkScript)
	if err != nil {
		return nil, err
	}
	var root []byte
	if scriptRoot != nil {
		root = scriptRoot[:]
	}
	tweakedKey := TweakTaprootPrivKey(*key, root)
	if tweakedKey.Key.IsZero() || !bytes.Equal(schnorr.SerializePubKey(tweakedKey.PubKey()), program) {
		return nil, scriptError(ErrTaprootSigInvalid, "native XAP signing key does not match the selected prevout")
	}
	digest, err := calcNativeXAPTaprootSignatureHash(parts, hashType, idx)
	if err != nil {
		return nil, err
	}
	return signTaprootKeyPathDigest(tweakedKey, digest, hashType)
}
