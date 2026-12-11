//go:build rpctest

package blockchain

import (
	"encoding/hex"

	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/wire"
)

const DevBTCNativeMToTArchiveMode = "sn-native-m-to-t/h35/v1"

type DevBTCNativeMToTArchiveOrigin struct {
	HostTxID     string                           `json:"host_txid"`
	WitnessID    string                           `json:"wtxid"`
	Height       uint32                           `json:"height"`
	BlockHash    string                           `json:"block_hash"`
	ParentHash   string                           `json:"parent_hash"`
	TxIndex      uint32                           `json:"tx_index"`
	CarrierIndex uint32                           `json:"carrier_index"`
	XAPTxID      string                           `json:"xap_txid"`
	XAPVout      uint32                           `json:"xap_vout"`
	SourceSpends []DevBTCNativeMRegistrationSpend `json:"source_spends"`
}

type DevBTCNativeMToTArchiveBirth struct {
	TxID       string `json:"txid"`
	Vout       uint32 `json:"vout"`
	Height     int32  `json:"height"`
	BlockHash  string `json:"block_hash"`
	ParentHash string `json:"parent_hash"`
	TxIndex    uint32 `json:"tx_index"`
	ChildHash  string `json:"child_hash"`
}

// A positive read reports only the canonical atomic h35 occurrence. It
// supplies no amount, node head, current Bitcoin ancestry or spend authority.
type DevBTCNativeMToTArchiveRead struct {
	Mode           string                        `json:"mode"`
	Universe       string                        `json:"universe"`
	SourceInstance string                        `json:"source_instance"`
	SourceGenesis  string                        `json:"source_genesis"`
	Height         int32                         `json:"height"`
	BlockHash      string                        `json:"block_hash"`
	ParentHash     string                        `json:"parent_hash"`
	TxIndex        uint32                        `json:"tx_index"`
	TxID           string                        `json:"txid"`
	WitnessID      string                        `json:"wtxid"`
	RawSHA256      string                        `json:"raw_sha256"`
	Origin         DevBTCNativeMToTArchiveOrigin `json:"origin"`
	Birth          DevBTCNativeMToTArchiveBirth  `json:"birth"`
}

func (b *BlockChain) DevBTCNativeMToTArchiveEnabled() bool {
	if b == nil || b.devBTCNativeM == nil || b.chainParams == nil {
		return false
	}
	m, params := b.devBTCNativeM, b.chainParams
	return m.mode == wire.PrivacyModeSemi && m.firstHeight == devBTCNativeStockPOSV2Height &&
		m.version == wire.TxVersion && m.target.ExecChain == ([2]byte{1, 2}) &&
		params.Net == wire.RegNet && params.GenesisHash != nil && chaincfg.RegressionNetParams.GenesisHash != nil &&
		*params.GenesisHash == *chaincfg.RegressionNetParams.GenesisHash && params.POSV2Height == devBTCNativeStockPOSV2Height
}

// ReadDevBTCNativeMToTArchive uses a single locked canonical/DB snapshot.
// The exact h35 record, FF, receipts, spend journal and undo/birth must
// already have committed. Missing provenance is unavailable, not a
// negative finding about an original BTC transaction or either UTXO.
func (b *BlockChain) ReadDevBTCNativeMToTArchive(n chainhash.Hash, universe [32]byte, instance, genesis string) (*DevBTCNativeMToTArchiveRead, error) {
	if !b.DevBTCNativeMToTArchiveEnabled() || n == (chainhash.Hash{}) {
		return nil, errDevBTCNativeMUnavailable
	}
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()
	m, tip := b.devBTCNativeM, b.bestChain.Tip()
	if tip == nil || tip.height < devMToTHeight || m.target.Universe != universe || m.instance != instance || m.btcGenesis != genesis {
		return nil, errDevBTCNativeMUnavailable
	}
	tip, err := b.nativeXAPLiveParentLocked(tip.height, tip.hash)
	if err != nil {
		return nil, err
	}
	node := tip.Ancestor(devMToTHeight)
	if node == nil || node.parent == nil || node.parent.parent == nil {
		return nil, errDevBTCNativeMUnavailable
	}
	var reply *DevBTCNativeMToTArchiveRead
	err = b.db.View(func(dbTx database.Tx) error {
		if err := checkNativeXAPDurableParent(dbTx, tip); err != nil {
			return err
		}
		r, err := dbReadDevMToTRecord(dbTx)
		if err != nil {
			return err
		}
		if r == nil || r.spend != n || r.scope != m.scope || r.block != node.hash || r.parent != node.parent.hash {
			return errDevBTCNativeMUnavailable
		}
		h, err := dbFetchHashByHeight(dbTx, devMToTHeight)
		if err != nil || h == nil || *h != node.hash {
			return errDevBTCNativeMUnavailable
		}
		block, err := dbFetchOwnedDevBTCNativeMBlock(dbTx, &node.hash)
		if err != nil {
			return err
		}
		block.SetHeight(node.height)
		if err := b.dbCheckDevMToTCommit(dbTx, node, block, nil, tip == node); err != nil {
			return err
		}
		// dbCheckDevMToTCommit already matched this exact receipt to
		// the canonical archived FE, reverse owners and h35 STXO. Read
		// the immutable origin fields without repeating block parsing.
		bucket := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
		birth, err := dbReadDevBTCNativeMReceipt(bucket, r.host, wire.PrivacyModeSemi)
		if err != nil {
			return err
		}
		if birth == nil || birth.id != r.registration || birth.origin.host != r.host ||
			birth.height != node.parent.parent.height || birth.block != node.parent.parent.hash ||
			birth.slot != 1 || birth.outpoint().Index != 0 || !birth.onParentBranch(node.parent) {
			return devBTCNativeMCorruption("native M to T archive birth mismatch")
		}
		o := birth.origin
		spends := make([]DevBTCNativeMRegistrationSpend, 0, len(o.spends))
		for _, prev := range o.spends {
			spends = append(spends, DevBTCNativeMRegistrationSpend{TxID: prev.Hash.String(), Vout: prev.Index})
		}
		reply = &DevBTCNativeMToTArchiveRead{
			Mode: DevBTCNativeMToTArchiveMode, Universe: hex.EncodeToString(m.target.Universe[:]),
			SourceInstance: m.instance, SourceGenesis: m.btcGenesis, Height: node.height,
			BlockHash: node.hash.String(), ParentHash: node.parent.hash.String(), TxIndex: 1,
			TxID: r.spend.String(), WitnessID: r.witness.String(), RawSHA256: hex.EncodeToString(r.rawHash[:]),
			Origin: DevBTCNativeMToTArchiveOrigin{HostTxID: o.host.String(), WitnessID: o.witness.String(),
				Height: o.height, BlockHash: o.block.String(), ParentHash: o.parent.String(), TxIndex: o.slot,
				CarrierIndex: o.carrier, XAPTxID: o.point.Hash.String(), XAPVout: o.point.Index, SourceSpends: spends},
			Birth: DevBTCNativeMToTArchiveBirth{TxID: birth.id.String(), Vout: birth.outpoint().Index,
				Height: birth.height, BlockHash: birth.block.String(), ParentHash: birth.parent.String(),
				TxIndex: birth.slot, ChildHash: node.parent.hash.String()},
		}
		return nil
	})
	return reply, err
}
