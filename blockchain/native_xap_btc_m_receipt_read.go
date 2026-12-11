package blockchain

import (
	"bytes"
	"encoding/hex"
	"errors"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

// ErrDevBTCNativeMRegistrationDisabled means no private read profile was
// configured. It is deliberately distinct from an authoritative empty result.
var ErrDevBTCNativeMRegistrationDisabled = errors.New("development native M registration read is disabled")

var ErrDevBTCNativeFRegistrationDisabled = errors.New("development native F registration read is disabled")

var ErrDevBTCNativeTRegistrationDisabled = errors.New("development native T registration read is disabled")

const (
	DevBTCNativeFRegistrationMode = "btc-inbound-f/v1"
	DevBTCNativeTRegistrationMode = "btc-inbound-t/v1"
)

// DevBTCNativeMRegistrationRead is one canonical SatoshiNet snapshot, even
// when Registration is nil. Its source identity pins the private BTC profile
// used at admission, not a current Bitcoin maturity observation.
type DevBTCNativeMRegistrationRead struct {
	TipHeight      int32                            `json:"tip_height"`
	TipHash        string                           `json:"tip_hash"`
	Universe       string                           `json:"universe"`
	SourceInstance string                           `json:"source_instance"`
	SourceGenesis  string                           `json:"source_genesis"`
	Registration   *DevBTCNativeMRegistrationRecord `json:"registration"`
}

// DevBTCNativeFRegistrationRead reuses the provenance fields, but is only
// issued by the F creation-only scope. It is never a response to the M RPC.
type DevBTCNativeFRegistrationRead struct {
	Mode string `json:"mode"`
	DevBTCNativeMRegistrationRead
}

// DevBTCNativeTRegistrationRead holds the archived T birth and its one
// bonded Bitcoin input. It is only issued by the scoped T reader.
type DevBTCNativeTRegistrationRead struct {
	Mode string `json:"mode"`
	DevBTCNativeMRegistrationRead
}

type DevBTCNativeMRegistrationSpend struct {
	TxID string `json:"txid"`
	Vout uint32 `json:"vout"`
}

type DevBTCNativeMRegistrationRecord struct {
	Basket                 bool                             `json:"basket,omitempty"`
	OriginChain            uint16                           `json:"origin_chain"`
	OriginHostTxID         string                           `json:"origin_host_txid"`
	OriginWTxID            string                           `json:"origin_wtxid"`
	OriginBlockHash        string                           `json:"origin_block_hash"`
	OriginParentHash       string                           `json:"origin_parent_hash"`
	OriginHeight           uint32                           `json:"origin_height"`
	OriginTxIndex          uint32                           `json:"origin_tx_index"`
	OriginCarrierIndex     uint32                           `json:"origin_carrier_index"`
	XAPTxID                string                           `json:"xap_txid"`
	XAPVout                uint32                           `json:"xap_vout"`
	DestinationChain       uint16                           `json:"destination_chain"`
	RegistrationTxID       string                           `json:"registration_txid"`
	RegistrationWTxID      string                           `json:"registration_wtxid"`
	RegistrationVout       *uint32                          `json:"registration_vout,omitempty"`
	RegistrationBlockHash  string                           `json:"registration_block_hash"`
	RegistrationParentHash string                           `json:"registration_parent_hash"`
	RegistrationHeight     int32                            `json:"registration_height"`
	RegistrationTxIndex    uint32                           `json:"registration_tx_index"`
	ConfirmationBlockHash  string                           `json:"confirmation_block_hash"`
	SourceSpends           []DevBTCNativeMRegistrationSpend `json:"source_spends"`
	SourceReplayEpoch      string                           `json:"source_replay_epoch"`
	SourceTipHash          string                           `json:"source_tip_hash"`
	SourceTipHeight        uint32                           `json:"source_tip_height"`
}

// ReadDevBTCNativeMRegistration looks up the canonical receipt by the actual
// Bitcoin host H, not by P:n or by a transaction-index/mempool observation.
// It performs no source I/O or mutation and deliberately does not require
// R:0 to be currently unspent. Its output is provenance, not spend authority.
func (b *BlockChain) ReadDevBTCNativeMRegistration(host chainhash.Hash) (*DevBTCNativeMRegistrationRead, error) {
	if b == nil || b.devBTCNativeM == nil ||
		!b.devBTCNativeM.supportsArrival(wire.PrivacyModeSemi) && !b.devBTCNativeM.supportsArrival(devBTCBasketMode) {
		return nil, ErrDevBTCNativeMRegistrationDisabled
	}
	var expected *devBTCNativeArchiveScope
	if m := b.devBTCNativeM; m.pinsDevBTCNativeRawScope() {
		expected = &devBTCNativeArchiveScope{universe: m.target.Universe, instance: m.instance, bitcoinGenesis: m.btcGenesis}
	}
	return b.readDevBTCNativeRegistration(host, wire.PrivacyModeSemi, expected)
}

type devBTCNativeArchiveScope struct {
	universe                 [32]byte
	instance, bitcoinGenesis string
}

func (b *BlockChain) DevBTCNativeFRegistrationEnabled() bool {
	return b != nil && b.devBTCNativeM != nil && b.devBTCNativeM.mode == wire.PrivacyModeFull
}

func (b *BlockChain) DevBTCNativeFArchiveEnabled() bool {
	return b != nil && b.devBTCNativeM != nil && b.devBTCNativeM.supportsArrival(wire.PrivacyModeFull)
}

// ReadDevBTCNativeFRegistration supplies only canonical archived provenance
// for the exact configured BTC F source. It does not check current Bitcoin
// maturity, read the live source or imply that R:0 can be spent.
func (b *BlockChain) ReadDevBTCNativeFRegistration(host chainhash.Hash, universe [32]byte,
	instance, bitcoinGenesis string) (*DevBTCNativeFRegistrationRead, error) {
	if !b.DevBTCNativeFArchiveEnabled() {
		return nil, ErrDevBTCNativeFRegistrationDisabled
	}
	read, err := b.readDevBTCNativeRegistration(host, wire.PrivacyModeFull,
		&devBTCNativeArchiveScope{universe: universe, instance: instance, bitcoinGenesis: bitcoinGenesis})
	if err != nil {
		return nil, err
	}
	return &DevBTCNativeFRegistrationRead{Mode: DevBTCNativeFRegistrationMode, DevBTCNativeMRegistrationRead: *read}, nil
}

func (b *BlockChain) DevBTCNativeTRegistrationEnabled() bool {
	return b != nil && b.devBTCNativeM != nil && b.devBTCNativeM.mode == devBTCNativeTMode
}

func (b *BlockChain) DevBTCNativeTArchiveEnabled() bool {
	return b != nil && b.devBTCNativeM != nil && b.devBTCNativeM.supportsArrival(devBTCNativeTMode)
}

// ReadDevBTCNativeTRegistration reads the exact canonical T v4 birth for the
// configured Bitcoin source. It does not evaluate current maturity, unspent
// state or source fees.
func (b *BlockChain) ReadDevBTCNativeTRegistration(host chainhash.Hash, universe [32]byte,
	instance, bitcoinGenesis string) (*DevBTCNativeTRegistrationRead, error) {
	if !b.DevBTCNativeTArchiveEnabled() {
		return nil, ErrDevBTCNativeTRegistrationDisabled
	}
	read, err := b.readDevBTCNativeRegistration(host, devBTCNativeTMode,
		&devBTCNativeArchiveScope{universe: universe, instance: instance, bitcoinGenesis: bitcoinGenesis})
	if err != nil {
		return nil, err
	}
	return &DevBTCNativeTRegistrationRead{Mode: DevBTCNativeTRegistrationMode, DevBTCNativeMRegistrationRead: *read}, nil
}

func (b *BlockChain) readDevBTCNativeRegistration(host chainhash.Hash, mode wire.PrivacyMode,
	expected *devBTCNativeArchiveScope) (*DevBTCNativeMRegistrationRead, error) {
	if host == (chainhash.Hash{}) {
		return nil, errDevBTCNativeMUnavailable
	}
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()
	if b.posDurabilityErr != nil {
		return nil, b.posDurabilityErr
	}
	m, tip := b.devBTCNativeM, b.bestChain.Tip()
	wantBasket := mode == wire.PrivacyModeSemi && m != nil && m.supportsArrival(devBTCBasketMode)
	if tip == nil || m == nil || (!m.supportsArrival(mode) && !wantBasket) || (m.pinsDevBTCNativeRawScope() && (expected == nil ||
		expected.universe != m.target.Universe || expected.instance != m.instance || expected.bitcoinGenesis != m.btcGenesis)) {
		return nil, errDevBTCNativeMUnavailable
	}
	out := &DevBTCNativeMRegistrationRead{
		TipHeight: tip.height, TipHash: tip.hash.String(),
		Universe: hex.EncodeToString(m.target.Universe[:]), SourceInstance: m.instance, SourceGenesis: m.btcGenesis,
	}
	err := b.db.View(func(dbTx database.Tx) error {
		bucket := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
		if bucket == nil {
			return nil // the first canonical native receipt has not been committed
		}
		if !bytes.Equal(bucket.Get(devBTCNativeMScopeKey), m.dbScope()) {
			return devBTCNativeMCorruption("native receipt read scope is absent or mismatched")
		}
		r, err := dbReadDevBTCNativeMReceipt(bucket, host, mode)
		if err != nil || r == nil {
			return err
		}
		if r.mode != mode && !(wantBasket && r.mode == devBTCBasketMode) {
			return nil
		}
		if !r.onParentBranch(tip) {
			return devBTCNativeMCorruption("native receipt is not on the canonical read branch")
		}
		node := tip.Ancestor(r.height)
		block, err := dbFetchOwnedDevBTCNativeMBlock(dbTx, &node.hash)
		if err != nil {
			return err
		}
		block.SetHeight(node.height)
		plan, err := b.dbCommittedDevBTCNativeM(dbTx, node, block, false)
		if err != nil {
			return err
		}
		// Bind the lookup row to the actual FE slot and its checked reverse
		// owners. Use archived output provenance, not the current UTXO set.
		op := plan.nativeMAt(int(r.slot))
		if op == nil || op.receipt.mode != r.mode || op.receipt.origin.host != host || op.receipt.id != r.id {
			return devBTCNativeMCorruption("native receipt does not match its canonical block slot")
		}
		o := op.receipt.origin
		reg := DevBTCNativeMRegistrationRecord{
			Basket:      r.mode == devBTCBasketMode,
			OriginChain: sindexer.DevXAPBTCChain, OriginHostTxID: host.String(), OriginWTxID: o.witness.String(),
			OriginBlockHash: o.block.String(), OriginParentHash: o.parent.String(),
			OriginHeight: o.height, OriginTxIndex: o.slot, OriginCarrierIndex: o.carrier,
			XAPTxID: o.point.Hash.String(), XAPVout: o.point.Index,
			DestinationChain: sindexer.DevXAPSNChain,
			RegistrationTxID: r.id.String(), RegistrationWTxID: r.id.String(),
			RegistrationBlockHash: r.block.String(), RegistrationParentHash: r.parent.String(),
			RegistrationHeight: r.height, RegistrationTxIndex: r.slot,
			SourceSpends:      make([]DevBTCNativeMRegistrationSpend, 0, len(o.spends)),
			SourceReplayEpoch: o.cut.epoch.String(), SourceTipHeight: o.cut.height, SourceTipHash: o.cut.tip.String(),
		}
		if !reg.Basket {
			vout := r.outpoint().Index
			reg.RegistrationVout = &vout
		}
		for _, prev := range o.spends {
			reg.SourceSpends = append(reg.SourceSpends, DevBTCNativeMRegistrationSpend{TxID: prev.Hash.String(), Vout: prev.Index})
		}
		if tip.height > r.height {
			next := tip.Ancestor(r.height + 1)
			if next == nil || next.parent != node {
				return devBTCNativeMCorruption("missing canonical successor for native receipt")
			}
			reg.ConfirmationBlockHash = next.hash.String()
		}
		out.Registration = &reg
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
