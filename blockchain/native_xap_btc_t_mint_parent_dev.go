//go:build rpctest

package blockchain

import (
	"bytes"
	"context"
	"encoding/hex"

	chainidentity "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/btcec/schnorr"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/wire"
)

const devBTCTParentMaxOutput = 4 << 10

// DevBTCNativeTParentRead reports only the public wire output and its
// checked provenance at the stock P34 cut. Output is not a DB encoding.
type DevBTCNativeTParentRead struct {
	OriginWitness     string
	XAPTxID           string
	XAPVout           uint32
	RegistrationBlock string
	Height            int32
	Output            []byte
}

// ReadDevBTCNativeTParent observes only the Gas-only R:0 in the named BTC
// T fixture. It neither checks current Bitcoin maturity nor authorizes a
// spend, mint, or any other state transition. No source I/O or cache fill.
func (b *BlockChain) ReadDevBTCNativeTParent(ctx context.Context, universe [32]byte, instance, btcGenesis, snGenesis string,
	parentHash, host, registration chainhash.Hash) (*DevBTCNativeTParentRead, error) {

	if !b.DevBTCNativeTRegistrationEnabled() {
		return nil, ErrDevBTCNativeTRegistrationDisabled
	}
	m, params := b.devBTCNativeM, b.chainParams
	stock := chaincfg.RegressionNetParams
	if params == nil || b.utxoCache == nil || b.devXAPCombined != nil || m.ethGenesis != "" || m.ethSourceGenesis != "" ||
		m.firstHeight != devBTCNativeStockPOSV2Height || m.version != wire.TxVersion || m.target.ExecChain != ([2]byte{1, 2}) ||
		params.Net != wire.RegNet || params.POSV2Height != devBTCNativeStockPOSV2Height ||
		params.GenesisHash == nil || stock.GenesisHash == nil || *params.GenesisHash != *stock.GenesisHash {
		return nil, ErrDevBTCNativeTRegistrationDisabled
	}
	var zero chainhash.Hash
	if ctx == nil || universe != m.target.Universe || instance != m.instance || btcGenesis != m.btcGenesis ||
		snGenesis != params.GenesisHash.String() || parentHash == zero || host == zero || registration == zero || host == registration {
		return nil, errDevBTCNativeMUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// The stock Bootstrap public key, not the block producer or a key
	// supplied by the requester, verifies the actual approval witness.
	public := chainidentity.GetBootstrapPubKey()
	key, err := hex.DecodeString(public)
	if err != nil || len(key) != 33 || (key[0] != 2 && key[0] != 3) || hex.EncodeToString(key) != public {
		return nil, errDevBTCNativeMUnavailable
	}
	bootstrap, err := btcec.ParsePubKey(key)
	if err != nil {
		return nil, errDevBTCNativeMUnavailable
	}

	b.chainLock.RLock()
	defer b.chainLock.RUnlock()
	parent, err := b.devMToTLiveParentLocked(devBTCNativeStockPOSV2Height+2, parentHash)
	if err != nil {
		return nil, err
	}
	birth := parent.parent
	if birth == nil || birth.parent == nil || birth.height != devBTCNativeStockPOSV2Height+1 ||
		birth.parent.height != devBTCNativeStockPOSV2Height || !b.bestChain.Contains(birth) || !b.bestChain.Contains(birth.parent) {
		return nil, devBTCNativeMCorruption("native T birth is not the direct ancestor of P34")
	}

	native := wire.OutPoint{Hash: registration, Index: 0}
	var result *DevBTCNativeTParentRead
	err = b.db.View(func(dbTx database.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := checkDevMToTDurableParent(dbTx, parent); err != nil {
			return err
		}
		p32, err := dbFetchHashByHeight(dbTx, birth.parent.height)
		if err != nil {
			return err
		}
		if p32 == nil || *p32 != birth.parent.hash {
			return devBTCNativeMCorruption("native T parent P32 is not canonically indexed")
		}
		// The existing stock F archive block reader checks the common
		// h33/h34 block grammar, both roots and the actual DER approval.
		// T-specific scope and member validation stay here.
		block, err := dbReadDevBTCNativeFBlock(dbTx, birth, bootstrap)
		if err != nil {
			return err
		}
		if _, err := dbReadDevBTCNativeFBlock(dbTx, parent, bootstrap); err != nil {
			return err
		}
		plan, err := b.dbCommittedDevBTCNativeM(dbTx, birth, block, false)
		if err != nil {
			return err
		}
		if plan == nil || len(plan.nativeM) != 1 {
			return devBTCNativeMCorruption("native T birth has no unique committed receipt")
		}
		op := plan.nativeMAt(1)
		if op == nil || op.output == nil {
			return devBTCNativeMCorruption("native T receipt is absent from slot 1")
		}
		r := op.receipt
		if r.origin.host != host || r.outpoint() != native {
			return nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
		}
		member := block.MsgBlock().Transactions[1]
		if r.mode != devBTCNativeTMode || r.slot != 1 || !r.onParentBranch(parent) ||
			len(r.origin.spends) != 1 || !member.IsNativeXAP() || !IsAnchorTx(member) || member.HasWitness() ||
			member.TxHash() != registration || member.WitnessHash() != registration {
			return devBTCNativeMCorruption("native T archived identity differs from its literal FE")
		}
		// Gas-only is the observation profile, not a rule for other T
		// births. The caller must separately pin the actual Gas deployment.
		gas := wire.AssetName{Protocol: "xap", Type: chainidentity.ASSET_TYPE_FT, Ticker: "gas"}
		if len(op.output.Assets) != 1 || op.output.Assets[0].Name != gas {
			return nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
		}
		want, err := wire.EncodeNativeXAPBTCInboundTOutput(op.output, MaxBlockBaseSize)
		if err != nil || len(op.output.PkScript) != 34 {
			return devBTCNativeMCorruption("native T archive has an invalid canonical output")
		}
		if _, err := schnorr.ParsePubKey(op.output.PkScript[2:]); err != nil {
			return devBTCNativeMCorruption("native T archive has an invalid P2TR key")
		}

		// A known nil/spent cache entry is authoritative. Only a true
		// miss may fall back to the scoped v3 decoder in this same view.
		entry, cached := b.utxoCache.cachedEntries.get(native)
		if !cached {
			utxos := dbTx.Metadata().Bucket(utxoSetBucketName)
			if utxos == nil {
				return devBTCNativeMCorruption("missing canonical UTXO bucket for native T")
			}
			entry, err = dbFetchUtxoEntry(dbTx, utxos, native)
			if err != nil {
				return err
			}
		}
		if entry == nil || entry.IsSpent() {
			return nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
		}
		if !entry.IsNativeXAPTransparent() || entry.IsCoinBase() || entry.BlockHeight() != birth.height ||
			entry.Amount() != 0 || entry.sAssets != nil {
			return devBTCNativeMCorruption("native T R:0 is not its exact typed zero-sat output")
		}
		out := &wire.TxOut{Value: entry.Amount(), PkScript: bytes.Clone(entry.pkScript), Assets: entry.txAssets.Clone()}
		actual, err := wire.EncodeNativeXAPBTCInboundTOutput(out, MaxBlockBaseSize)
		if err != nil || !bytes.Equal(actual, want) {
			return devBTCNativeMCorruption("native T R:0 differs from the canonical FE output")
		}
		if len(actual) == 0 || len(actual) > devBTCTParentMaxOutput {
			return errDevBTCNativeMUnavailable
		}
		result = &DevBTCNativeTParentRead{
			OriginWitness: r.origin.witness.String(),
			XAPTxID: r.origin.point.Hash.String(), XAPVout: r.origin.point.Index,
			RegistrationBlock: r.block.String(), Height: r.height, Output: actual,
		}
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
