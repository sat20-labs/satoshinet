//go:build xapnative

package txscript

import (
	"bytes"
	"fmt"
	"maps"
	"testing"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/btcec/schnorr"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/stretchr/testify/require"
)

// This fixture supplies only synthetic source facts and proof-framing bytes.
// The Taproot signatures are real. The test does not exercise proof validity,
// current/canonical ownership, block admission, or the disabled h35 transition.
func TestDevNativeMToTSlottedSignatures(t *testing.T) {
	context := wire.NativeXAPContext{Universe: [32]byte{1}, ExecChain: [2]byte{1, 2}}
	payKey, _ := btcec.PrivKeyFromBytes([]byte{3})
	fundingKey, _ := btcec.PrivKeyFromBytes([]byte{4})
	recipientKey, _ := btcec.PrivKeyFromBytes([]byte{5})
	payScript, err := PayToTaprootScript(ComputeTaprootKeyNoScript(payKey.PubKey()))
	require.NoError(t, err)
	fundingScript, err := PayToTaprootScript(ComputeTaprootKeyNoScript(fundingKey.PubKey()))
	require.NoError(t, err)
	recipientScript, err := PayToTaprootScript(ComputeTaprootKeyNoScript(recipientKey.PubKey()))
	require.NoError(t, err)
	// Reuse the stock pure-ASCEND and M2 builders, so R:0 is derived from
	// an actual native FE frame instead of borrowing the BTC source hash.
	ascend := append([]byte{34, 0, 2}, bytes.Repeat([]byte{6}, 32)...)
	ascend = append(ascend, 0, 0, 0, 0)
	selected := wire.NativeXAPBTCInboundMOutput{
		EntryCount: 2, EncryptionKey: [32]byte{7}, Commitment: [32]byte{8},
		Ephemeral: [32]byte{9}, Ciphertext: bytes.Repeat([]byte{10}, 4*32), Tag: [32]byte{11},
	}
	legacy, legacyAnchor, err := wire.NewNativeXAPBTCInboundMBase(context, wire.TxVersion, ascend, payScript, selected, wire.MaxBlockPayload)
	require.NoError(t, err)
	legacyR := wire.OutPoint{Hash: legacyAnchor.TxID()}

	funding := wire.OutPoint{Hash: chainhash.Hash{12}, Index: 1}
	outputs := []*wire.TxOut{wire.NewTxOut(0, wire.TxAssets{
		{Name: wire.AssetName{Protocol: "xap", Type: indexer.ASSET_TYPE_FT, Ticker: "gas"}, Amount: *indexer.NewDecimal(15, 0)},
		{Name: wire.AssetName{Protocol: "xap", Type: indexer.ASSET_TYPE_FT, Ticker: "token"}, Amount: *indexer.NewDecimal(90, 0)},
	}, recipientScript)}
	buildBase := func(t *testing.T, r wire.OutPoint, mPrev *wire.TxOut, fee byte, withFunding bool) (*wire.NativeXAPFrame, map[wire.OutPoint]*wire.TxOut) {
		t.Helper()
		inputs := []*wire.TxIn{{PreviousOutPoint: r, Sequence: wire.MaxTxInSequenceNum}}
		previous := map[wire.OutPoint]*wire.TxOut{r: mPrev}
		if withFunding {
			// M is vin 1 here. The sats-only input has its own key.
			inputs = append([]*wire.TxIn{{PreviousOutPoint: funding, Sequence: wire.MaxTxInSequenceNum}}, inputs...)
			previous[funding] = wire.NewTxOut(1000, nil, fundingScript)
		}
		base, err := wire.NewDevNativeXAPSpendBase(context, wire.TxVersion, inputs, outputs, []byte{fee, 0, 0}, 0, wire.MaxBlockPayload)
		require.NoError(t, err)
		return base, previous
	}
	buildFull := func(t *testing.T, base *wire.NativeXAPFrame, stacks []wire.TxWitness) *wire.NativeXAPSemiSpendFull {
		t.Helper()
		// The signature checker does not interpret these proof-framing bytes.
		full, err := wire.EncodeNativeXAPSemiSpendFull(base.BaseBytes(), stacks,
			make([]byte, wire.NativeXAPSemiSpendProofSize), context, wire.TxVersion, wire.MaxBlockPayload)
		require.NoError(t, err)
		require.Equal(t, base.TxID(), full.TxID())
		require.NotEqual(t, full.TxID(), full.WitnessID())
		return full
	}
	checkSlotted := func(full *wire.NativeXAPSemiSpendFull, r wire.OutPoint, previous map[wire.OutPoint]*wire.TxOut, expectedSlot byte) error {
		return CheckDevNativeXAPMToTSlottedKeyPathSignatures(full.FullBytes(), context, wire.TxVersion,
			full.TxID(), full.WitnessID(), r, previous, wire.MaxBlockPayload, expectedSlot)
	}
	checkLegacy := func(full *wire.NativeXAPSemiSpendFull, r wire.OutPoint, previous map[wire.OutPoint]*wire.TxOut) error {
		return CheckDevNativeXAPMToTKeyPathSignatures(full.FullBytes(), context, wire.TxVersion,
			full.TxID(), full.WitnessID(), r, previous, wire.MaxBlockPayload)
	}

	// Establish a positive legacy control, so shape/profile mismatch cannot
	// accidentally pass the negative assertions by using an invalid witness.
	legacyBase, legacyPrev := buildBase(t, legacyR, legacy.TxOut[0], 7, false)
	legacySig, err := SignDevNativeMToTInput(legacyBase.BaseBytes(), context, wire.TxVersion, legacyR,
		legacyPrev, 0, SigHashDefault, payKey, wire.MaxBlockPayload)
	require.NoError(t, err)
	legacyFull := buildFull(t, legacyBase, []wire.TxWitness{{legacySig}})
	require.NoError(t, checkLegacy(legacyFull, legacyR, legacyPrev))

	for _, slot := range []byte{0, 37} {
		t.Run(fmt.Sprintf("slot-%d", slot), func(t *testing.T) {
			m, anchor, err := wire.NewNativeXAPBTCInboundMSlottedBase(context, wire.TxVersion, ascend, payScript,
				selected, slot, wire.MaxBlockPayload)
			require.NoError(t, err)
			parsed, parsedFrame, err := wire.ParseNativeXAPBTCInboundMSlottedBase(anchor.BaseBytes(), context, wire.TxVersion, slot, wire.MaxBlockPayload)
			require.NoError(t, err)
			require.Equal(t, m.TxOut[0].SAssets, parsed.TxOut[0].SAssets)
			r := wire.OutPoint{Hash: parsedFrame.TxID()}
			require.NotEqual(t, legacyR, r)
			withFunding := slot != 0
			base, previous := buildBase(t, r, parsed.TxOut[0], 7, withFunding)
			sign := func(vin int, mode SigHashType, key *btcec.PrivateKey, pin byte) ([]byte, error) {
				return SignDevNativeMToTSlottedInput(base.BaseBytes(), context, wire.TxVersion, r,
					previous, vin, mode, key, wire.MaxBlockPayload, pin)
			}
			vin := 0
			if withFunding {
				vin = 1
			}
			paySig, err := sign(vin, SigHashDefault, payKey, slot)
			require.NoError(t, err)
			require.Len(t, paySig, schnorr.SignatureSize)
			stacks := []wire.TxWitness{{paySig}}
			if withFunding {
				fundingSig, err := sign(0, SigHashAll, fundingKey, slot)
				require.NoError(t, err)
				require.Len(t, fundingSig, schnorr.SignatureSize+1)
				require.Equal(t, byte(SigHashAll), fundingSig[schnorr.SignatureSize])
				stacks = []wire.TxWitness{{fundingSig}, {paySig}}
			}
			full := buildFull(t, base, stacks)
			require.NoError(t, checkSlotted(full, r, previous, slot))

			// Independently supplied wrong slot is a mismatch, not legacy.
			_, err = sign(vin, SigHashDefault, payKey, slot^1)
			require.ErrorIs(t, err, wire.ErrInvalidNativeXAPFrame)
			require.ErrorIs(t, checkSlotted(full, r, previous, slot^1), wire.ErrInvalidNativeXAPFrame)
			_, err = sign(vin, SigHashDefault, fundingKey, slot)
			require.Error(t, err)

			// Both directions use genuinely signed Full frames; neither can
			// be reclassified by the other entry point. Keep the R and
			// locking script fixed in a separate malformed snapshot check.
			_, err = SignDevNativeMToTInput(base.BaseBytes(), context, wire.TxVersion, r,
				previous, vin, SigHashDefault, payKey, wire.MaxBlockPayload)
			require.ErrorIs(t, err, wire.ErrInvalidNativeXAPFrame)
			require.ErrorIs(t, checkLegacy(full, r, previous), wire.ErrInvalidNativeXAPFrame)
			_, err = SignDevNativeMToTSlottedInput(legacyBase.BaseBytes(), context, wire.TxVersion, legacyR,
				legacyPrev, 0, SigHashDefault, payKey, wire.MaxBlockPayload, slot)
			require.ErrorIs(t, err, wire.ErrInvalidNativeXAPFrame)
			require.ErrorIs(t, checkSlotted(legacyFull, legacyR, legacyPrev, slot), wire.ErrInvalidNativeXAPFrame)
			mixed := maps.Clone(previous)
			mixed[r] = legacy.TxOut[0]
			require.ErrorIs(t, checkSlotted(full, r, mixed, slot), wire.ErrInvalidNativeXAPFrame)

			// Supply the changed frame's own IDs so this negative exercises
			// real signature binding, not the initial pinned-ID checks.
			changedBase, _ := buildBase(t, r, parsed.TxOut[0], 8, withFunding)
			changed := buildFull(t, changedBase, stacks)
			require.NotEqual(t, full.TxID(), changed.TxID())
			require.Error(t, checkSlotted(changed, r, previous, slot))
		})
	}
}
