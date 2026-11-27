//go:build rpctest

package blockchain

import (
	"bytes"
	"context"

	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

// CheckDevNativeMToTOwnership checks the exact signed Full against the current
// durable parent of the isolated BTC M fixture. H is only a receipt lookup
// hint; the real R:0 must occur in the Full's input vector. This read does not
// check current BTC maturity, the XAP proof, fees or transaction locks. It is
// not admission and does not reserve or authorize a spend on a future parent.
func (b *BlockChain) CheckDevNativeMToTOwnership(ctx context.Context,
	parentHeight int32, parentHash, host chainhash.Hash, raw []byte) error {

	if b == nil || b.devBTCNativeM == nil || b.chainParams == nil {
		return errDevBTCNativeMDisabled
	}
	m, params := b.devBTCNativeM, b.chainParams
	if m.mode != wire.PrivacyModeSemi || m.firstHeight != devBTCNativeStockPOSV2Height ||
		m.version != wire.TxVersion || params.Net != wire.RegNet ||
		params.GenesisHash == nil || *params.GenesisHash != *chaincfg.RegressionNetParams.GenesisHash ||
		params.POSV2Height != devBTCNativeStockPOSV2Height {
		return errDevBTCNativeMDisabled
	}
	if ctx == nil || parentHeight <= m.firstHeight || parentHash == (chainhash.Hash{}) ||
		host == (chainhash.Hash{}) {
		return errDevBTCNativeMUnavailable
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	profile, err := m.nativeMStorageCodec()
	if err != nil {
		return err
	}
	full, err := wire.ParseNativeXAPSemiSpendFull(raw, m.target, m.version, wire.MaxBlockPayload)
	if err != nil {
		return err
	}
	tx, base, err := wire.ParseNativeXAPTransparentBase(full.BaseBytes(), m.target, m.version, wire.MaxBlockPayload)
	if err != nil || base.TxID() != full.TxID() {
		return wire.ErrInvalidNativeXAPFrame
	}
	registered, previous, err := b.readDevMToTPrevouts(ctx, parentHeight, parentHash, host, tx.TxIn)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var signatureErr error
	if profile == nil {
		signatureErr = txscript.CheckDevNativeXAPMToTKeyPathSignatures(full.FullBytes(), m.target,
			m.version, full.TxID(), full.WitnessID(), registered, previous, wire.MaxBlockPayload)
	} else {
		// readDevMToTPrevouts matched this facet's database seal and
		// compared the live output with the exact archived FE. Only the
		// independently verified instance supplies the expected slot.
		signatureErr = txscript.CheckDevNativeXAPMToTSlottedKeyPathSignatures(full.FullBytes(), m.target,
			m.version, full.TxID(), full.WitnessID(), registered, previous, wire.MaxBlockPayload, profile.spendChainSlot)
	}

	// No chain or DB lock covers the signature check. Do not report even
	// its verdict for a parent that stopped being the current durable one.
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	parent, err := b.devMToTLiveParentLocked(parentHeight, parentHash)
	if err != nil {
		return err
	}
	if err := b.db.View(func(dbTx database.Tx) error {
		return checkDevMToTDurableParent(dbTx, parent)
	}); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return signatureErr
}

// The caller holds chainLock for the whole snapshot or its final re-pin.
func (b *BlockChain) devMToTLiveParentLocked(height int32, hash chainhash.Hash) (*blockNode, error) {
	if b.posDurabilityErr != nil {
		return nil, b.posDurabilityErr
	}
	tip, best := b.bestChain.Tip(), b.BestSnapshot()
	if tip == nil || best == nil || tip.height != height || tip.hash != hash ||
		best.Height != height || best.Hash != hash {
		return nil, nativeXAPParentNotReady(tip, errDevBTCNativeMUnavailable)
	}
	return tip, nil
}

func checkDevMToTDurableParent(dbTx database.Tx, parent *blockNode) error {
	best, err := deserializeBestChainState(dbTx.Metadata().Get(chainStateKeyName))
	if err != nil {
		return err
	}
	if best.hash != parent.hash || best.height != uint32(parent.height) ||
		!bytes.Equal(dbFetchUtxoStateConsistency(dbTx), parent.hash[:]) {
		return nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
	}
	return nil
}

func (b *BlockChain) readDevMToTPrevouts(ctx context.Context, height int32, hash, host chainhash.Hash,
	inputs []*wire.TxIn) (wire.OutPoint, map[wire.OutPoint]*wire.TxOut, error) {

	b.chainLock.RLock()
	defer b.chainLock.RUnlock()
	parent, err := b.devMToTLiveParentLocked(height, hash)
	if err != nil {
		return wire.OutPoint{}, nil, err
	}
	m := b.devBTCNativeM
	var registered wire.OutPoint
	previous := make(map[wire.OutPoint]*wire.TxOut, len(inputs))
	err = b.db.View(func(dbTx database.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := checkDevMToTDurableParent(dbTx, parent); err != nil {
			return err
		}
		bucket := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
		if bucket == nil {
			return nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
		}
		if !bytes.Equal(bucket.Get(devBTCNativeMScopeKey), m.dbScope()) {
			return devBTCNativeMCorruption("native M spend read scope is mismatched")
		}
		r, err := dbReadDevBTCNativeMReceipt(bucket, host, wire.PrivacyModeSemi)
		if err != nil {
			return err
		}
		if r == nil || r.height >= parent.height {
			return nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
		}
		owner, child := parent.Ancestor(r.height), parent.Ancestor(r.height+1)
		if !r.onParentBranch(parent) || child == nil || child.parent != owner {
			return devBTCNativeMCorruption("native M spend receipt and successor are not on its parent branch")
		}
		registered = r.outpoint()
		found := false
		for _, in := range inputs {
			if in.PreviousOutPoint.Hash == registered.Hash {
				if found || in.PreviousOutPoint != registered {
					return wire.ErrInvalidNativeXAPFrame
				}
				found = true
			}
		}
		if !found {
			return wire.ErrInvalidNativeXAPFrame
		}
		block, err := dbFetchOwnedDevBTCNativeMBlock(dbTx, &owner.hash)
		if err != nil {
			return err
		}
		block.SetHeight(owner.height)
		plan, err := b.dbCommittedDevBTCNativeM(dbTx, owner, block, false)
		if err != nil {
			return err
		}
		op := plan.nativeMAt(int(r.slot))
		if op == nil || op.output == nil || op.receipt.id != r.id || op.receipt.origin.host != host {
			return devBTCNativeMCorruption("native M spend receipt does not match its archived FE slot")
		}

		utxos := dbTx.Metadata().Bucket(utxoSetBucketName)
		if utxos == nil {
			return devBTCNativeMCorruption("missing UTXO bucket for native M spend read")
		}
		for _, in := range inputs {
			id := in.PreviousOutPoint
			// A cached nil or spent entry is authoritative. Do not fill
			// the cache or fetch from disk over a cached tombstone.
			entry, cached := b.utxoCache.cachedEntries.get(id)
			if !cached {
				entry, err = dbFetchUtxoEntryForNative(dbTx, utxos, id, m)
				if err != nil {
					return err
				}
			}
			if entry == nil || entry.IsSpent() {
				return ruleError(ErrMissingTxOut, "native M spend input is not unspent on the current parent")
			}
			if entry.BlockHeight() < 0 || entry.BlockHeight() > parent.height {
				return nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
			}
			if entry.IsNativeXAPTransparent() || len(entry.txAssets) != 0 {
				return ruleError(ErrBadTxInput, "native M spend cannot use a transparent asset input")
			}
			// Construct owned outputs while both views are stable. The
			// generic UtxoEntry.Clone shares ordinary payment scripts.
			out := &wire.TxOut{Value: entry.Amount(), PkScript: bytes.Clone(entry.pkScript)}
			if id == registered {
				out.SAssets = entry.SAssets()
				encode := func(out *wire.TxOut) ([]byte, error) {
					return wire.EncodeNativeXAPBTCInboundMOutput(out, MaxBlockBaseSize)
				}
				if m.hasDevBTCNativeMStorage() {
					encode = func(out *wire.TxOut) ([]byte, error) {
						return m.encodeStoredNativeMInDB(dbTx, out, owner.height, false)
					}
				}
				got, gotErr := encode(out)
				want, wantErr := encode(op.output)
				if entry.IsCoinBase() || entry.BlockHeight() != owner.height ||
					gotErr != nil || wantErr != nil || !bytes.Equal(got, want) {
					return devBTCNativeMCorruption("live native M output differs from its exact archived R:0")
				}
			} else {
				if entry.sAssets != nil || out.Value <= 0 || !txscript.IsPayToTaproot(out.PkScript) {
					return ruleError(ErrBadTxInput, "native M spend funding must be an ordinary positive Taproot UTXO")
				}
				if entry.IsCoinBase() && int64(parent.height)+1-int64(entry.BlockHeight()) <
					int64(b.chainParams.CoinbaseMaturity) {
					return ruleError(ErrImmatureSpend, "native M spend coinbase funding is immature")
				}
			}
			previous[id] = out
		}
		return ctx.Err()
	})
	if err != nil {
		return wire.OutPoint{}, nil, err
	}
	return registered, previous, nil
}
