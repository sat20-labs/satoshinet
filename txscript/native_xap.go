package txscript

import (
	"bytes"
	"fmt"

	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/btcec/schnorr"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
)

// CheckNativeXAPPrevouts checks the shape of the complete effective input
// snapshot before attempting to hash any prevout. The caller must have
// resolved these exact outpoints in the accepted source and supplied the
// independently configured execution context. This does not check maturity,
// interpret a payment script, verify a signature, or accept private inputs.
// It stores no transaction, prevout, or cache entry. Do not mutate the
// checked transaction or prevout map while preparing or using a fresh midstate.
func CheckNativeXAPPrevouts(tx *wire.MsgTx, expected wire.NativeXAPContext, previous map[wire.OutPoint]*wire.TxOut) error {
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
		if out.SAssets != nil || out.Value < 0 || len(out.PkScript) == 0 || len(out.PkScript) > MaxScriptSize {
			return fmt.Errorf("native XAP input %d has an unsupported physical prevout", i)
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
