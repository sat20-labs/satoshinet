//go:build rpctest

package blockchain

import (
	"bytes"
	"context"

	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/wire"
)

// devNativeTBTCDescendParent owns the actual local R:0 snapshot and, for
// signed callers, the literal FF. It holds no mutable chain or DB pointers.
type devNativeTBTCDescendParent struct {
	parentHeight int32
	parentHash   chainhash.Hash
	tx           *wire.MsgTx
	full         *wire.NativeXAPFrame

	registration                       wire.OutPoint
	previous                           *wire.TxOut
	birthFE                            *wire.NativeXAPFrame
	birthHeight                        int32
	birthSlot                          uint32
	birthHash, birthParent, birthChild chainhash.Hash

	originHost, originWitness, originBlock, originParent chainhash.Hash
	originHeight, originSlot, originCarrier              uint32
	original, bonded                                     wire.OutPoint
}

// readDevNativeTBTCDescendParent derives the one local input of the first
// zero-sat T candidate from its owned Full, never a caller-supplied H. It
// binds the live flagged UTXO to the exact archived FE and its real child
// on this durable parent. This is not a lease: any later caller must re-pin
// the parent after unlocked checks. No payment authorization, D3 target,
// BTC maturity, deployment registry, fee or admission is established here.
func (b *BlockChain) readDevNativeTBTCDescendParent(ctx context.Context,
	parentHeight int32, parentHash chainhash.Hash, raw []byte) (*devNativeTBTCDescendParent, error) {

	m, err := b.devNativeTBTCDescendProfile(ctx, parentHeight, parentHash)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || len(raw) > wire.MaxBlockPayload {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	tx, full, err := wire.ParseNativeXAPTransparentFull(bytes.Clone(raw), m.target, m.version, wire.MaxBlockPayload)
	if err != nil {
		return nil, err
	}
	if len(tx.TxIn) != 1 || tx.TxIn[0] == nil || len(tx.TxOut) != 1 || tx.TxOut[0] == nil ||
		tx.TxOut[0].Value != 0 || tx.TxOut[0].SAssets != nil || len(tx.TxOut[0].Assets) == 0 ||
		full.TxID() == (chainhash.Hash{}) || full.WitnessID() == (chainhash.Hash{}) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	p, err := b.readDevNativeTBTCDescendSnapshot(ctx, parentHeight, parentHash, tx.TxIn[0].PreviousOutPoint)
	if err != nil {
		return nil, err
	}
	p.tx, p.full = tx, full
	return p, nil
}

func (b *BlockChain) devNativeTBTCDescendProfile(ctx context.Context,
	parentHeight int32, parentHash chainhash.Hash) (*devBTCNativeMContext, error) {

	if b == nil || b.devBTCNativeM == nil || b.chainParams == nil {
		return nil, errDevBTCNativeMDisabled
	}
	m, params := b.devBTCNativeM, b.chainParams
	if m.mode != devBTCNativeTMode || m.firstHeight != devBTCNativeStockPOSV2Height ||
		m.version != wire.TxVersion || m.target.ExecChain != ([2]byte{1, 2}) || params.Net != wire.RegNet ||
		params.GenesisHash == nil || *params.GenesisHash != *chaincfg.RegressionNetParams.GenesisHash ||
		params.POSV2Height != devBTCNativeStockPOSV2Height {
		return nil, errDevBTCNativeMDisabled
	}
	if ctx == nil || parentHeight <= m.firstHeight || parentHash == (chainhash.Hash{}) {
		return nil, errDevBTCNativeMUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return m, nil
}

// This read-only leaf resolves R without a proposed transaction. It uses
// the same live/durable branch, tombstone, archived FE and child checks as
// the signed wrapper, and returns no reservation or admission decision.
func (b *BlockChain) readDevNativeTBTCDescendSnapshot(ctx context.Context,
	parentHeight int32, parentHash chainhash.Hash, id wire.OutPoint) (*devNativeTBTCDescendParent, error) {

	m, err := b.devNativeTBTCDescendProfile(ctx, parentHeight, parentHash)
	if err != nil {
		return nil, err
	}
	if !validStoredNativeTKey(id) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}

	b.chainLock.RLock()
	defer b.chainLock.RUnlock()
	parent, err := b.devMToTLiveParentLocked(parentHeight, parentHash)
	if err != nil {
		return nil, err
	}
	var result *devNativeTBTCDescendParent
	err = b.db.View(func(dbTx database.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := checkDevMToTDurableParent(dbTx, parent); err != nil {
			return err
		}
		if dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket) == nil {
			return nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
		}
		if err := m.requireDevBTCNativeRawScope(dbTx); err != nil {
			return err
		}
		utxos := dbTx.Metadata().Bucket(utxoSetBucketName)
		if utxos == nil {
			return devBTCNativeMCorruption("missing UTXO bucket for native T parent read")
		}
		entry, cached := b.utxoCache.cachedEntries.get(id)
		if !cached {
			var err error
			entry, err = dbFetchUtxoEntry(dbTx, utxos, id)
			if err != nil {
				return err
			}
		}
		// A cached tombstone is authoritative. Do not resurrect it from
		// disk, hydrate the cache, or substitute an ordinary TxAssets row.
		if entry == nil || entry.IsSpent() {
			return ruleError(ErrMissingTxOut, "native T parent input is not unspent")
		}
		if !entry.IsNativeXAPTransparent() || entry.IsCoinBase() || entry.sAssets != nil {
			return ruleError(ErrBadTxInput, "native T parent input is not a flagged transparent registration")
		}
		height := entry.BlockHeight()
		if height < m.firstHeight || height >= parent.height {
			return nativeXAPParentNotReady(parent, errDevBTCNativeMUnavailable)
		}
		owner, child := parent.Ancestor(height), parent.Ancestor(height+1)
		if owner == nil || child == nil || child.parent != owner {
			return devBTCNativeMCorruption("native T birth and direct child are not on this parent branch")
		}
		block, err := dbFetchOwnedDevBTCNativeMBlock(dbTx, &owner.hash)
		if err != nil {
			return err
		}
		block.SetHeight(owner.height)
		// Read archived identities and reverse owners only. Current
		// unspent state is needed for this R, not every sibling birth.
		plan, err := b.dbCommittedDevBTCNativeM(dbTx, owner, block, false)
		if err != nil {
			return err
		}
		if plan == nil {
			return devBTCNativeMCorruption("native T UTXO birth has no archived native slots")
		}
		var match *devBTCNativeMOperation
		for slot, op := range plan.nativeM {
			if op == nil || op.receipt.outpoint() != id {
				continue
			}
			if match != nil || op.receipt.slot != slot {
				return devBTCNativeMCorruption("native T UTXO has no unique archived R slot")
			}
			match = op
		}
		if match == nil || match.output == nil || match.receipt.mode != devBTCNativeTMode ||
			len(match.receipt.origin.spends) != 1 || !match.receipt.onParentBranch(parent) {
			return devBTCNativeMCorruption("native T UTXO does not have its scoped v4 birth")
		}
		r := match.receipt
		previous := &wire.TxOut{Value: entry.Amount(), PkScript: bytes.Clone(entry.pkScript), Assets: entry.txAssets.Clone()}
		got, gotErr := wire.EncodeNativeXAPBTCInboundTOutput(previous, MaxBlockBaseSize)
		want, wantErr := wire.EncodeNativeXAPBTCInboundTOutput(match.output, MaxBlockBaseSize)
		if gotErr != nil || wantErr != nil || !bytes.Equal(got, want) {
			return devBTCNativeMCorruption("native T live UTXO differs from the exact archived R:0")
		}
		txs := block.MsgBlock().Transactions
		if r.slot == 0 || uint64(r.slot) >= uint64(len(txs)) {
			return devBTCNativeMCorruption("native T R is outside its archived block")
		}
		birthFE, err := wire.EncodeNativeXAPBTCInboundTBase(txs[r.slot], m.target, m.version, MaxBlockBaseSize)
		if err != nil || birthFE.TxID() != id.Hash || birthFE.WitnessID() != id.Hash {
			return devBTCNativeMCorruption("native T archived FE identity changed")
		}
		o := r.origin
		result = &devNativeTBTCDescendParent{
			parentHeight: parent.height, parentHash: parent.hash,
			registration: id, previous: previous, birthFE: birthFE,
			birthHeight: r.height, birthSlot: r.slot, birthHash: r.block, birthParent: r.parent, birthChild: child.hash,
			originHost: o.host, originWitness: o.witness, originBlock: o.block, originParent: o.parent,
			originHeight: o.height, originSlot: o.slot, originCarrier: o.carrier, original: o.point, bonded: o.spends[0],
		}
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
