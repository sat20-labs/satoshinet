package blockchain

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/wire"
)

const (
	devETHNativeTReceiptVersion   = 5 // different local layout; never an on-chain tag
	devETHNativeTReceiptSize      = 1 + 13*chainhash.HashSize + 6*4 + 2*devBTCNativeMPrevoutSize
	DevETHNativeTRegistrationMode = "eth-inbound-t/v1"
)

type devETHNativeTOrigin struct {
	receiptSHA [sha256.Size]byte
	upstream   devETHNativeTParent
}

func (o devBTCNativeMOrigin) validETH() bool {
	z := chainhash.Hash{}
	if o.eth == nil || o.eth.receiptSHA == ([sha256.Size]byte{}) || !o.eth.upstream.valid() ||
		o.host == z || o.witness != z || o.block == z || o.parent == z || o.parent == o.block ||
		o.point.Hash == z || o.point.Hash == o.host || o.point.Index != 0 || o.height == 0 ||
		o.slot >= 1<<16-1 || o.carrier != 0 ||
		o.cut.epoch == z || o.cut.tip == z || o.cut.height < o.height ||
		o.cut.height == o.height && o.cut.tip != o.block || len(o.spends) != 2 {
		return false
	}
	a, c := o.spends[0], o.spends[1]
	return a.Hash != z && a.Hash == c.Hash && a.Hash != o.host && a.Hash != o.point.Hash &&
		a.Index <= 1 && c.Index <= 1 && a.Index != c.Index
}

func devNativeArrivalReceiptKey(host chainhash.Hash, mode wire.PrivacyMode) [2 + chainhash.HashSize]byte {
	key := devBTCNativeMReceiptKey(host)
	if mode == devETHNativeTMode {
		key[0] = 2 // Ethereum/regtest, same two-byte ChainTag syntax
	}
	return key
}

func devNativeArrivalSpendKey(universe [32]byte, mode wire.PrivacyMode, prev wire.OutPoint) [1 + 32 + 2 + 1 + devBTCNativeMPrevoutSize]byte {
	key := devBTCNativeMSpendKey(universe, prev)
	if mode == devETHNativeTMode {
		key[33], key[35] = 2, 2 // Ethereum/regtest, distinct virtual-source kind
	}
	return key
}

func (r devBTCNativeMReceipt) encodeETH() []byte {
	o, p := r.origin, r.origin.eth.upstream
	buf := make([]byte, 1, devETHNativeTReceiptSize)
	buf[0] = devETHNativeTReceiptVersion
	for _, h := range [...]chainhash.Hash{o.block, o.parent, o.point.Hash, r.id, r.block, r.parent,
		o.cut.epoch, o.cut.tip, p.bitcoinHost, p.registration, p.block, p.virtual.Hash} {
		buf = append(buf, h[:]...)
	}
	buf = append(buf, o.eth.receiptSHA[:]...)
	for _, v := range [...]uint32{o.height, o.slot, uint32(r.height), r.slot, o.cut.height, p.virtual.Index} {
		buf = binary.LittleEndian.AppendUint32(buf, v)
	}
	for _, prev := range o.spends {
		buf = append(buf, prev.Hash[:]...)
		buf = binary.LittleEndian.AppendUint32(buf, prev.Index)
	}
	return buf
}

func decodeDevETHNativeTReceipt(raw []byte, host chainhash.Hash) (*devBTCNativeMReceipt, error) {
	if len(raw) != devETHNativeTReceiptSize || raw[0] != devETHNativeTReceiptVersion {
		return nil, devBTCNativeMCorruption("missing or malformed typed Ethereum T receipt")
	}
	r := devBTCNativeMReceipt{mode: devETHNativeTMode, origin: devBTCNativeMOrigin{host: host, eth: &devETHNativeTOrigin{}}}
	o, p := &r.origin, &r.origin.eth.upstream
	raw = raw[1:]
	for _, h := range [...]*chainhash.Hash{&o.block, &o.parent, &o.point.Hash, &r.id, &r.block, &r.parent,
		&o.cut.epoch, &o.cut.tip, &p.bitcoinHost, &p.registration, &p.block, &p.virtual.Hash} {
		copy(h[:], raw[:chainhash.HashSize])
		raw = raw[chainhash.HashSize:]
	}
	copy(o.eth.receiptSHA[:], raw[:sha256.Size])
	raw = raw[sha256.Size:]
	o.height = binary.LittleEndian.Uint32(raw)
	o.slot = binary.LittleEndian.Uint32(raw[4:])
	r.height = int32(binary.LittleEndian.Uint32(raw[8:]))
	r.slot = binary.LittleEndian.Uint32(raw[12:])
	o.cut.height = binary.LittleEndian.Uint32(raw[16:])
	p.virtual.Index = binary.LittleEndian.Uint32(raw[20:])
	p.hash = r.parent // the bound h34 child, not a second independent value
	raw = raw[24:]
	o.spends = make([]wire.OutPoint, 2)
	for i := range o.spends {
		copy(o.spends[i].Hash[:], raw[:chainhash.HashSize])
		o.spends[i].Index = binary.LittleEndian.Uint32(raw[chainhash.HashSize:])
		raw = raw[devBTCNativeMPrevoutSize:]
	}
	if !r.validOrigin() || r.id == (chainhash.Hash{}) || r.block == (chainhash.Hash{}) || r.block == r.parent {
		return nil, devBTCNativeMCorruption("invalid typed Ethereum T provenance")
	}
	return &r, nil
}

// The JSON spelling is shared with the scoped source response, not replay
// authority. Node admission always obtains the corresponding h33 and h34
// from its own canonical DB first.
type devETHNativeTAntecedent struct {
	BitcoinHostTxID       string `json:"bitcoin_host_txid"`
	BitcoinXAPTxID        string `json:"bitcoin_xap_txid"`
	BitcoinXAPVout        uint32 `json:"bitcoin_xap_vout"`
	RegistrationTxID      string `json:"registration_txid"`
	RegistrationBlockHash string `json:"registration_block_hash"`
	RegistrationHeight    int32  `json:"registration_height"`
	RegistrationTxIndex   uint32 `json:"registration_tx_index"`
	ConfirmationBlockHash string `json:"confirmation_block_hash"`
}

func (p devETHNativeTParent) ancestryJSON() devETHNativeTAntecedent {
	return devETHNativeTAntecedent{
		BitcoinHostTxID: p.bitcoinHost.String(), BitcoinXAPTxID: p.virtual.Hash.String(), BitcoinXAPVout: p.virtual.Index,
		RegistrationTxID: p.registration.String(), RegistrationBlockHash: p.block.String(),
		RegistrationHeight: devETHPairCombinedHeight, RegistrationTxIndex: 1, ConfirmationBlockHash: p.hash.String(),
	}
}

type DevETHNativeTRegistrationRead struct {
	Mode              string                           `json:"mode"`
	TipHeight         int32                            `json:"tip_height"`
	TipHash           string                           `json:"tip_hash"`
	Universe          string                           `json:"universe"`
	SourceInstance    string                           `json:"source_instance"`
	SourceGenesis     string                           `json:"source_genesis"`
	BitcoinGenesis    string                           `json:"bitcoin_genesis"`
	SatoshiNetGenesis string                           `json:"satoshinet_genesis"`
	Registration      *DevETHNativeTRegistrationRecord `json:"registration"`
}

type DevETHNativeTRegistrationRecord struct {
	OriginChain            uint16                             `json:"origin_chain"`
	OriginHostTxID         string                             `json:"origin_host_txid"`
	OriginReceiptSHA256    string                             `json:"origin_receipt_sha256"`
	OriginBlockHash        string                             `json:"origin_block_hash"`
	OriginParentHash       string                             `json:"origin_parent_hash"`
	OriginHeight           uint32                             `json:"origin_height"`
	OriginTxIndex          uint32                             `json:"origin_tx_index"`
	OriginCarrierIndex     uint32                             `json:"origin_carrier_index"`
	XAPTxID                string                             `json:"xap_txid"`
	XAPVout                uint32                             `json:"xap_vout"`
	DestinationChain       uint16                             `json:"destination_chain"`
	RegistrationTxID       string                             `json:"registration_txid"`
	RegistrationWTxID      string                             `json:"registration_wtxid"`
	RegistrationVout       uint32                             `json:"registration_vout"`
	RegistrationBlockHash  string                             `json:"registration_block_hash"`
	RegistrationParentHash string                             `json:"registration_parent_hash"`
	RegistrationHeight     int32                              `json:"registration_height"`
	RegistrationTxIndex    uint32                             `json:"registration_tx_index"`
	ConfirmationBlockHash  string                             `json:"confirmation_block_hash"`
	SourceSpends           [2]DevBTCNativeMRegistrationSpend `json:"source_spends"`
	SourceReplayEpoch      string                             `json:"source_replay_epoch"`
	SourceTipHeight        uint32                             `json:"source_tip_height"`
	SourceTipHash          string                             `json:"source_tip_hash"`
	Antecedent             devETHNativeTAntecedent             `json:"antecedent"`
}

// ReadDevETHNativeTRegistration observes canonical provenance and custody at
// one durable cut. An absent R requires proof of the exact named local spend.
// This does not attest source maturity or authorize spending. The signed
// Ethereum H commits its contents, so there is no separate Ethereum W.
func (b *BlockChain) ReadDevETHNativeTRegistration(host chainhash.Hash, universe [32]byte,
	instance, ethGenesis string) (*DevETHNativeTRegistrationRead, error) {
	if !b.DevETHNativeTRegistrationEnabled() || host == (chainhash.Hash{}) {
		return nil, errDevBTCNativeMDisabled
	}
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()
	m, tip := b.devBTCNativeM, b.bestChain.Tip()
	if b.posDurabilityErr != nil {
		return nil, b.posDurabilityErr
	}
	if tip == nil || m.target.Universe != universe || m.instance != instance || m.ethSourceGenesis != ethGenesis {
		return nil, errDevBTCNativeMUnavailable
	}
	out := &DevETHNativeTRegistrationRead{
		Mode: DevETHNativeTRegistrationMode, TipHeight: tip.height, TipHash: tip.hash.String(),
		Universe: hex.EncodeToString(universe[:]), SourceInstance: instance, SourceGenesis: ethGenesis,
		BitcoinGenesis: m.btcGenesis, SatoshiNetGenesis: b.chainParams.GenesisHash.String(),
	}
	err := b.db.View(func(dbTx database.Tx) error {
		if err := b.checkDevETHNativeTPairSeal(dbTx, false); err != nil {
			return err
		}
		durable, err := deserializeBestChainState(dbTx.Metadata().Get(chainStateKeyName))
		if err != nil {
			return err
		}
		if durable.hash != tip.hash || durable.height != uint32(tip.height) {
			return errDevBTCNativeMUnavailable
		}
		bucket := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
		r, err := dbReadDevBTCNativeMReceipt(bucket, host, m.mode)
		if err != nil || r == nil {
			return err
		}
		if !r.onParentBranch(tip) {
			return devBTCNativeMCorruption("Ethereum T receipt is not on the canonical branch")
		}
		node := tip.Ancestor(r.height)
		block, err := dbFetchBlockByNode(dbTx, node)
		if err != nil {
			return err
		}
		if !bytes.Equal(dbFetchUtxoStateConsistency(dbTx), tip.hash[:]) {
			return devBTCNativeMCorruption("Ethereum T archive is not at its atomic UTXO cut")
		}
		spend, err := dbReadDevETHNativeTLocalRecord(dbTx)
		if err != nil {
			return err
		}
		var spent bool
		if tip.height >= devETHNativeTLocalHeight {
			spendNode := tip.Ancestor(devETHNativeTLocalHeight)
			spendBlock, err := dbFetchBlockByNode(dbTx, spendNode)
			if err != nil {
				return err
			}
			if *spendBlock.Hash() != spendNode.hash || spendBlock.MsgBlock().Header.PrevBlock != spendNode.parent.hash {
				return devBTCNativeMCorruption("Ethereum T archive has a mismatched canonical h37")
			}
			if b.isDevETHNativeTLocalBlock(spendBlock) {
				if spend == nil || spend.host != host || spend.registration != r.id {
					return devBTCNativeMCorruption("Ethereum T archive has no matching local spend record")
				}
				if _, err := b.dbCheckDevETHNativeTLocalCommit(dbTx, spendNode, spendBlock); err != nil {
					return err
				}
				if err := dbCheckDevETHNativeTLocalOutputs(dbTx, spendBlock, spendNode == tip); err != nil {
					return err
				}
				spent = true
			}
		}
		if (spend != nil) != spent {
			return devBTCNativeMCorruption("Ethereum T archive has a local marker without its canonical spend")
		}
		plan, err := b.dbCommittedDevBTCNativeM(dbTx, node, block, !spent)
		if err != nil {
			return err
		}
		op := plan.nativeMAt(int(r.slot))
		if op == nil || op.receipt.mode != m.mode || op.receipt.origin.host != host || op.receipt.id != r.id {
			return devBTCNativeMCorruption("Ethereum T archive member differs from canonical FE")
		}
		o := op.receipt.origin
		reg := &DevETHNativeTRegistrationRecord{
			OriginChain: 514, OriginHostTxID: host.String(), OriginReceiptSHA256: hex.EncodeToString(o.eth.receiptSHA[:]),
			OriginBlockHash: o.block.String(), OriginParentHash: o.parent.String(), OriginHeight: o.height,
			OriginTxIndex: o.slot, OriginCarrierIndex: o.carrier, XAPTxID: o.point.Hash.String(), XAPVout: 0,
			DestinationChain: 258, RegistrationTxID: r.id.String(), RegistrationWTxID: r.id.String(),
			RegistrationVout: 0, RegistrationBlockHash: r.block.String(), RegistrationParentHash: r.parent.String(),
			RegistrationHeight: r.height, RegistrationTxIndex: r.slot, SourceReplayEpoch: o.cut.epoch.String(),
			SourceTipHeight: o.cut.height, SourceTipHash: o.cut.tip.String(), Antecedent: o.eth.upstream.ancestryJSON(),
		}
		for i, prev := range o.spends {
			reg.SourceSpends[i] = DevBTCNativeMRegistrationSpend{TxID: prev.Hash.String(), Vout: prev.Index}
		}
		if tip.height > r.height {
			next := tip.Ancestor(r.height + 1)
			if err := b.dbCheckDevETHNativeTSuccessor(dbTx, node, next); err != nil {
				return err
			}
			reg.ConfirmationBlockHash = next.hash.String()
		}
		out.Registration = reg
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
