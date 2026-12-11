//go:build rpctest

package blockchain

import (
	"bytes"
	"context"
	"encoding/hex"
	"slices"

	chainidentity "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/btcec/ecdsa"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

// devBTCNativeFParent owns one literal F prevout and its local provenance.
// It is not a lease, a BTC maturity check, or authorization to spend.
type devBTCNativeFParent struct {
	scope, parent chainhash.Hash
	height        int32
	registration  devBTCNativeMReceipt
	output        *wire.TxOut
}

// readDevBTCNativeFParent reads only the exact named stock P34 cut. The
// supplied H identifies the retained BTC origin, not the spendable outpoint.
// All reads are local; no source call, proof, cache fill or state mutation
// occurs. Future consumers must re-pin the parent and establish BTC maturity
// and actual spend authorization separately.
func (b *BlockChain) readDevBTCNativeFParent(ctx context.Context, parentHash, host chainhash.Hash,
	native wire.OutPoint) (devBTCNativeFParent, error) {

	var zero devBTCNativeFParent
	if !b.DevBTCNativeFRegistrationEnabled() {
		return zero, ErrDevBTCNativeFRegistrationDisabled
	}
	m, params := b.devBTCNativeM, b.chainParams
	stock := chaincfg.RegressionNetParams
	if params == nil || b.utxoCache == nil || b.devXAPCombined != nil || m.firstHeight != devBTCNativeStockPOSV2Height || m.version != wire.TxVersion ||
		params.Net != wire.RegNet || params.POSV2Height != devBTCNativeStockPOSV2Height ||
		params.GenesisHash == nil || stock.GenesisHash == nil || *params.GenesisHash != *stock.GenesisHash {
		return zero, ErrDevBTCNativeFRegistrationDisabled
	}
	if ctx == nil || parentHash == (chainhash.Hash{}) || host == (chainhash.Hash{}) ||
		native.Hash == (chainhash.Hash{}) || native.Index != 0 {
		return zero, errDevBTCNativeMUnavailable
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	// The named F profile already requires this independent stock public
	// key. Never derive an approver from a stored proposal or its producer.
	public := chainidentity.GetBootstrapPubKey()
	key, err := hex.DecodeString(public)
	if err != nil || len(key) != 33 || (key[0] != 2 && key[0] != 3) || hex.EncodeToString(key) != public {
		return zero, errDevBTCNativeMUnavailable
	}
	bootstrap, err := btcec.ParsePubKey(key)
	if err != nil {
		return zero, errDevBTCNativeMUnavailable
	}

	b.chainLock.RLock()
	defer b.chainLock.RUnlock()
	parent, err := b.nativeXAPLiveParentLocked(devBTCNativeStockPOSV2Height+2, parentHash)
	if err != nil {
		return zero, err
	}
	birth := parent.parent
	if birth == nil || birth.parent == nil || birth.height != devBTCNativeStockPOSV2Height+1 ||
		birth.parent.height != devBTCNativeStockPOSV2Height || !b.bestChain.Contains(birth) {
		return zero, devBTCNativeMCorruption("native F origin is not the direct ancestor of P34")
	}

	var result devBTCNativeFParent
	err = b.db.View(func(dbTx database.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := checkNativeXAPDurableParent(dbTx, parent); err != nil {
			return err
		}
		block, err := dbReadDevBTCNativeFBlock(dbTx, birth, bootstrap)
		if err != nil {
			return err
		}
		if _, err := dbReadDevBTCNativeFBlock(dbTx, parent, bootstrap); err != nil {
			return err
		}
		member := block.MsgBlock().Transactions[1]
		if !member.IsNativeXAP() || !IsAnchorTx(member) || member.HasWitness() {
			return devBTCNativeMCorruption("native F birth has no literal witnessless FE in slot 1")
		}

		// Authenticate the exact archived FE and all its reverse source
		// owners. Check unspentness separately against the current cut.
		plan, err := b.dbCommittedDevBTCNativeM(dbTx, birth, block, false)
		if err != nil {
			return err
		}
		if plan == nil || len(plan.nativeM) != 1 {
			return devBTCNativeMCorruption("native F birth has no unique committed receipt")
		}
		// An unknown requested R is unavailable, not archive corruption.
		if candidate := plan.nativeMAt(1); candidate == nil {
			return devBTCNativeMCorruption("native F receipt is absent from slot 1")
		} else if candidate.receipt.outpoint() != native || candidate.receipt.origin.host != host {
			return nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
		}
		op, err := nativeXAPRegistrationFromPlan(parent, birth, plan, native)
		if err != nil {
			return err
		}
		r := op.receipt
		if r.origin.host != host || r.outpoint() != native {
			return nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
		}
		if r.mode != wire.PrivacyModeFull || r.slot != 1 || !r.onParentBranch(parent) ||
			len(op.outputs) != 1 || op.outputs[0] == nil || member.TxHash() != r.id || member.WitnessHash() != r.id {
			return devBTCNativeMCorruption("native F archived identity differs from its literal FE")
		}

		reader, err := b.nativeXAPParentUTXOs(dbTx, m)
		if err != nil {
			return err
		}
		entry, err := reader.read(native)
		if err != nil {
			return err
		}
		if entry == nil || entry.IsSpent() {
			return nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
		}
		if entry.IsCoinBase() || entry.BlockHeight() != birth.height || entry.IsNativeXAPTransparent() ||
			entry.Amount() != 0 || len(entry.txAssets) != 0 || entry.sAssets == nil ||
			entry.sAssets.Mode != wire.PrivacyModeFull ||
			(m.fManifest == nil && (len(entry.pkScript) != 1 || entry.pkScript[0] != 0)) {
			return devBTCNativeMCorruption("native F R:0 is not its exact typed zero-sat output")
		}
		out := &wire.TxOut{Value: entry.Amount(), PkScript: bytes.Clone(entry.pkScript), SAssets: entry.SAssets()}
		got, gotErr := serializeStoredNativeFForManifest(out, entry.BlockHeight(), false, m.fManifest)
		want, wantErr := serializeStoredNativeFForManifest(op.outputs[0], birth.height, false, m.fManifest)
		if gotErr != nil || wantErr != nil || !bytes.Equal(got, want) {
			return devBTCNativeMCorruption("native F R:0 differs from the canonical FE output")
		}
		r.origin.spends = slices.Clone(r.origin.spends)
		result = devBTCNativeFParent{scope: m.scope, parent: parent.hash, height: parent.height, registration: r, output: out}
		return ctx.Err()
	})
	if err != nil {
		return zero, err
	}
	return result, nil
}

// DevBTCNativeFParentRead projects the exact P34 row without exposing its
// database encoding, reverse owners, or any private wallet material.
type DevBTCNativeFParentRead struct {
	OriginWitness      string
	XAPTxID            string
	XAPVout            uint32
	RegistrationBlock string
	Height             int32
	Output             []byte // canonical public F output bytes from the checked R:0
}

// ReadDevBTCNativeFParent is a scoped, point-in-time regtest observation,
// not a general UTXO lookup, maturity claim, or spending authorization.
func (b *BlockChain) ReadDevBTCNativeFParent(ctx context.Context, universe [32]byte, instance, btcGenesis, snGenesis string,
	parent, host, registration chainhash.Hash) (*DevBTCNativeFParentRead, error) {

	if !b.DevBTCNativeFRegistrationEnabled() {
		return nil, ErrDevBTCNativeFRegistrationDisabled
	}
	m, params := b.devBTCNativeM, b.chainParams
	if universe != m.target.Universe || instance != m.instance || btcGenesis != m.btcGenesis ||
		params == nil || params.GenesisHash == nil || snGenesis != params.GenesisHash.String() {
		return nil, errDevBTCNativeMUnavailable
	}
	p, err := b.readDevBTCNativeFParent(ctx, parent, host, wire.OutPoint{Hash: registration})
	if err != nil {
		return nil, err
	}
	// Bound the private response, not the on-chain output format. The
	// underlying read already compared the exact canonical F v2 row.
	output, err := encodeDevNativeFOutput(p.output, m.fManifest, 4<<10)
	if err != nil || len(output) == 0 || len(output) > 4<<10 {
		return nil, errDevBTCNativeMUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r := p.registration
	return &DevBTCNativeFParentRead{
		OriginWitness: r.origin.witness.String(),
		XAPTxID: r.origin.point.Hash.String(), XAPVout: r.origin.point.Index,
		RegistrationBlock: r.block.String(), Height: r.height, Output: output,
	}, nil
}

// The witness root does not commit the second coinbase witness item. Verify
// that literal Bootstrap approval in addition to both transaction roots.
func dbReadDevBTCNativeFBlock(dbTx database.Tx, node *blockNode, bootstrap *btcec.PublicKey) (*btcutil.Block, error) {
	if node == nil || node.parent == nil || bootstrap == nil {
		return nil, errDevBTCNativeMUnavailable
	}
	var count int
	switch node.height {
	case devBTCNativeStockPOSV2Height + 1:
		count = 2 // stock coinbase and sole F registration
	case devBTCNativeStockPOSV2Height + 2:
		count = 1 // stock direct coinbase-only successor
	default:
		return nil, errDevBTCNativeMUnavailable
	}
	indexed, err := dbFetchHashByHeight(dbTx, node.height)
	if err != nil {
		return nil, err
	}
	if indexed == nil || *indexed != node.hash {
		return nil, devBTCNativeMCorruption("native F parent archive is not canonically indexed")
	}
	block, err := dbFetchOwnedDevBTCNativeMBlock(dbTx, &node.hash)
	if err != nil {
		return nil, err
	}
	block.SetHeight(node.height)
	msg := block.MsgBlock()
	if *block.Hash() != node.hash || msg.Header.PrevBlock != node.parent.hash ||
		len(msg.Transactions) != count || (count == 2 && msg.Transactions[1] == nil) ||
		msg.Transactions[0] == nil || msg.Transactions[0].IsNativeXAP() ||
		len(msg.Transactions[0].TxIn) != 1 || msg.Transactions[0].TxIn[0] == nil || !IsCoinBaseTx(msg.Transactions[0]) {
		return nil, devBTCNativeMCorruption("native F parent archive has a mismatched literal block")
	}
	raw, err := block.Bytes()
	var roundTrip bytes.Buffer
	if err != nil || msg.Serialize(&roundTrip) != nil || !bytes.Equal(raw, roundTrip.Bytes()) ||
		CalcMerkleRoot(block.Transactions(), false) != msg.Header.MerkleRoot {
		return nil, devBTCNativeMCorruption("native F parent archive serialization or transaction merkle changed")
	}
	if err := ValidatePOSWitnessCommitment(block, false); err != nil {
		return nil, err
	}
	approval := msg.Transactions[0].TxIn[0].Witness[1]
	if len(approval) == 0 || len(approval) > sindexer.MaxPOSApprovalSignatureSize {
		return nil, devBTCNativeMCorruption("native F parent archive lacks a full Bootstrap approval")
	}
	sig, err := ecdsa.ParseDERSignature(approval)
	if err != nil || !bytes.Equal(sig.Serialize(), approval) ||
		!sindexer.VerifyMessage(bootstrap, sindexer.POSApprovalMessage(wire.RegNet, node.height, node.hash), sig) {
		return nil, devBTCNativeMCorruption("native F parent archive Bootstrap approval is invalid")
	}
	return block, nil
}
