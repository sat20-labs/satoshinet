package blockchain

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

var (
	devXAPCombinedBucket = []byte("devxapcombined")
	devXAPCombinedScope  = []byte("scope")
)

type devXAPCombinedReceipt struct {
	ethOrigin                              bool // encoded by the existing source chain prefix of the key
	originHost, originBlock, originWitness chainhash.Hash
	originHeight, originIndex              uint32
	xap                                    wire.OutPoint
	payScript                              [21]byte // 0x01 + 20-byte EOA, or zero for pure F metadata
	regID, regWitness, regBlock            chainhash.Hash
	regHeight                              int32
	regIndex                               uint32
	full                                   *devBTCETHFullCert // nil in old T receipt bytes and semantics
}

func (r devXAPCombinedReceipt) matchesTx(tx *wire.MsgTx, slot uint32, hash chainhash.Hash, height int32) bool {
	if r.ethOrigin {
		h, ok := sindexer.DevETHBTCCombinedHost(tx)
		return ok && h == r.originHost && r.originWitness == h && r.full == nil && r.payScript == ([21]byte{}) &&
			r.regIndex == slot && r.regBlock == hash && r.regHeight == height && tx.TxHash() == r.regID && tx.WitnessHash() == r.regWitness
	}
	if r.full != nil {
		h, ok := DevBTCETHFullStockMember(tx)
		return ok && h == r.originHost && r.validBTCETHFull() && r.regIndex == slot &&
			r.regBlock == hash && r.regHeight == height && tx.TxHash() == r.regID && tx.WitnessHash() == r.regWitness
	}
	if r.payScript == ([21]byte{}) {
		if h, ok := DevBTCETHFullStockMember(tx); !ok || h != r.originHost {
			return false
		}
	}
	return r.regIndex == slot && r.regBlock == hash && r.regHeight == height &&
		sindexer.IsDevBTCETHCombinedMetadata(tx) && tx.TxHash() == r.regID && tx.WitnessHash() == r.regWitness
}

// The bucket's scope pins the development instance. Each receipt key is
// (source ChainTag, authenticated host H).
func devXAPCombinedKey(host chainhash.Hash) [2 + chainhash.HashSize]byte {
	return stockCombinedKey(host, false)
}

func stockCombinedKey(host chainhash.Hash, eth bool) [2 + chainhash.HashSize]byte {
	var key [2 + chainhash.HashSize]byte
	chain := sindexer.DevXAPBTCChain
	if eth {
		chain = sindexer.DevXAPETHChain
	}
	binary.BigEndian.PutUint16(key[:2], chain)
	copy(key[2:], host[:])
	return key
}

const devXAPReceiptSize = 6*chainhash.HashSize + 5*4 + 21

func (r devXAPCombinedReceipt) encode() []byte {
	v := make([]byte, 0, devXAPReceiptSize)
	for _, h := range [...]chainhash.Hash{r.originBlock, r.originWitness, r.xap.Hash, r.regID, r.regWitness, r.regBlock} {
		v = append(v, h[:]...)
	}
	for _, n := range [...]uint32{r.originHeight, r.originIndex, r.xap.Index, uint32(r.regHeight), r.regIndex} {
		v = binary.LittleEndian.AppendUint32(v, n)
	}
	return append(v, r.payScript[:]...)
}

func dbDevXAPCombinedReceipt(dbTx database.Tx, h chainhash.Hash) (*devXAPCombinedReceipt, error) {
	return dbStockCombinedReceipt(dbTx, h, false)
}

func dbStockCombinedReceipt(dbTx database.Tx, h chainhash.Hash, eth bool) (*devXAPCombinedReceipt, error) {
	bucket := dbTx.Metadata().Bucket(devXAPCombinedBucket)
	if bucket == nil {
		return nil, nil
	}
	key := stockCombinedKey(h, eth)
	v := bucket.Get(key[:])
	if v == nil {
		return nil, nil
	}
	if len(v) != devXAPReceiptSize {
		return nil, AssertError("invalid development XAP combined receipt size")
	}
	r := &devXAPCombinedReceipt{originHost: h, ethOrigin: eth}
	for _, hash := range [...]*chainhash.Hash{&r.originBlock, &r.originWitness, &r.xap.Hash, &r.regID, &r.regWitness, &r.regBlock} {
		copy(hash[:], v[:chainhash.HashSize])
		if *hash == (chainhash.Hash{}) {
			return nil, AssertError("empty hash in development XAP combined receipt")
		}
		v = v[chainhash.HashSize:]
	}
	r.originHeight = binary.LittleEndian.Uint32(v)
	r.originIndex = binary.LittleEndian.Uint32(v[4:])
	r.xap.Index = binary.LittleEndian.Uint32(v[8:])
	r.regHeight = int32(binary.LittleEndian.Uint32(v[12:]))
	r.regIndex = binary.LittleEndian.Uint32(v[16:])
	copy(r.payScript[:], v[20:])
	badRoute := r.originIndex == 0 || r.payScript[0] != 1 && (r.payScript != ([21]byte{}) || r.xap.Index != 0)
	if eth {
		badRoute = r.payScript != ([21]byte{}) || r.originWitness != h || r.regID != r.regWitness
	}
	if r.originHeight == 0 || r.regHeight < 1 || r.regIndex == 0 || badRoute {
		return nil, AssertError("invalid development XAP combined receipt position or route")
	}
	return r, nil
}

func (b *BlockChain) checkDevXAPCombinedDBScope() error {
	return b.db.View(func(dbTx database.Tx) error {
		bucket := dbTx.Metadata().Bucket(devXAPCombinedBucket)
		if bucket == nil {
			return nil
		}
		if b.devXAPCombined == nil || !bytes.Equal(bucket.Get(devXAPCombinedScope), b.devXAPCombined.scope[:]) {
			return fmt.Errorf("restart the development XAP database with its pinned source and universe")
		}
		return nil
	})
}

func (b *BlockChain) checkDevXAPCombinedUniqueness(parent *blockNode, p *devXAPCombinedBlock) error {
	if p == nil || len(p.bySlot) == 0 {
		return nil
	}
	return b.db.View(func(dbTx database.Tx) error {
		for _, slot := range p.bySlot {
			if b.DevBTCETHFullCombinedEnabled() {
				if err := b.devBTCETHFullUnused(dbTx, slot); err != nil {
					return err
				}
				continue
			}
			if slot.ethOrigin {
				if err := checkETHStockUnique(dbTx, parent, slot.originHost); err != nil {
					return err
				}
				continue
			}
			if err := checkStockCombinedHostUnique(dbTx, parent, slot.originHost, slot.ethOrigin); err != nil {
				return err
			}
		}
		return nil
	})
}

func (b *BlockChain) checkDevXAPCombinedHostUnique(parent *blockNode, h chainhash.Hash) error {
	return b.db.View(func(dbTx database.Tx) error {
		return checkDevXAPCombinedHostUnique(dbTx, parent, h)
	})
}

func checkDevXAPCombinedHostUnique(dbTx database.Tx, parent *blockNode, h chainhash.Hash) error {
	return checkStockCombinedHostUnique(dbTx, parent, h, false)
}

func checkStockCombinedHostUnique(dbTx database.Tx, parent *blockNode, h chainhash.Hash, eth bool) error {
	r, err := dbStockCombinedReceipt(dbTx, h, eth)
	if err != nil || r == nil {
		return err
	}
	if nativeXAPParentContains(parent, r.regHeight, r.regBlock) {
		return rejectDevXAPCombined("source host is already registered on this parent branch")
	}
	// We only validate direct extensions. An off-branch row is not
	// authoritative absence and must not be overwritten.
	return AssertError("development XAP receipt is not on the current parent branch")
}

func checkETHStockUnique(dbTx database.Tx, parent *blockNode, h chainhash.Hash) error {
	if err := checkStockCombinedHostUnique(dbTx, parent, h, true); err != nil {
		return err
	}
	r, err := dbReadDevBTCNativeMReceipt(dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket), h, devETHNativeTMode)
	if err != nil || r == nil {
		return err
	}
	if !r.onParentBranch(parent) {
		return devBTCNativeMCorruption("existing Ethereum receipt is not on the candidate parent branch")
	}
	return rejectDevXAPCombined("source host is already registered on this parent branch")
}

func (b *BlockChain) dbConnectDevXAPCombined(dbTx database.Tx, p *devXAPCombinedBlock) error {
	if p == nil || len(p.bySlot) == 0 {
		return nil
	}
	if b.DevBTCETHFullCombinedEnabled() {
		return b.dbConnectDevBTCETHFull(dbTx, p)
	}
	bucket, err := dbTx.Metadata().CreateBucketIfNotExists(devXAPCombinedBucket)
	if err != nil {
		return err
	}
	if pinned := bucket.Get(devXAPCombinedScope); pinned == nil {
		if err := bucket.Put(devXAPCombinedScope, b.devXAPCombined.scope[:]); err != nil {
			return err
		}
	} else if !bytes.Equal(pinned, b.devXAPCombined.scope[:]) {
		return AssertError("development XAP receipt scope mismatch")
	}
	for _, r := range p.bySlot {
		if r.ethOrigin {
			native, err := dbReadDevBTCNativeMReceipt(dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket), r.originHost, devETHNativeTMode)
			if err != nil {
				return err
			}
			if native != nil {
				return AssertError("refusing existing Ethereum native receipt")
			}
		}
		key := stockCombinedKey(r.originHost, r.ethOrigin)
		if bucket.Get(key[:]) != nil {
			return AssertError("attempt to overwrite a development XAP combined receipt")
		}
		if err := bucket.Put(key[:], r.encode()); err != nil {
			return err
		}
	}
	return nil
}

// dbDisconnectDevXAPCombined undoes only the canonical row written by this
// exact witnessed R. It doesn't require the external source to be online.
func dbDisconnectDevXAPCombined(dbTx database.Tx, block *btcutil.Block, slot int, h chainhash.Hash) error {
	return dbDisconnectStockCombined(dbTx, block, slot, h, false)
}

func dbDisconnectStockCombined(dbTx database.Tx, block *btcutil.Block, slot int, h chainhash.Hash, eth bool) error {
	r, err := dbStockCombinedReceipt(dbTx, h, eth)
	if err != nil {
		return err
	}
	if r == nil || !r.matchesTx(block.MsgBlock().Transactions[slot], uint32(slot), *block.Hash(), block.Height()) {
		return AssertError("missing or mismatched development XAP combined receipt at disconnect")
	}
	key := stockCombinedKey(h, eth)
	return dbTx.Metadata().Bucket(devXAPCombinedBucket).Delete(key[:])
}

// Reattach only metadata already committed with this exact canonical block.
// The source is reauthenticated only when admitting a new canonical R.
func (b *BlockChain) dbCommittedETHBTC(dbTx database.Tx, node *blockNode, block *btcutil.Block,
	p *devXAPCombinedBlock) (*devXAPCombinedBlock, error) {
	if !ethBTCMember(block.MsgBlock()) {
		return p, nil
	}
	if !b.indexedETHBTCEnabled() || node.parent == nil || !b.bestChain.Contains(node) ||
		node.hash != *block.Hash() || node.height != block.Height() || node.parent.hash != block.MsgBlock().Header.PrevBlock ||
		!b.chainParams.POSV2Active(node.height) || node.height < b.devBTCNativeM.firstHeight ||
		CalcMerkleRoot(block.Transactions(), false) != block.MsgBlock().Header.MerkleRoot || ValidatePOSWitnessCommitment(block, false) != nil {
		return nil, AssertError("invalid canonical ETH to BTC registration block")
	}
	if p == nil {
		p = &devXAPCombinedBlock{parent: node.parent.hash, hash: node.hash, height: node.height}
	}
	if p.bySlot == nil {
		p.bySlot = make(map[uint32]devXAPCombinedReceipt)
	}
	for i, tx := range block.Transactions() {
		h, ok := sindexer.DevETHBTCCombinedHost(tx.MsgTx())
		if !ok {
			continue
		}
		r, err := dbStockCombinedReceipt(dbTx, h, true)
		if err != nil {
			return nil, err
		}
		if i == 0 || r == nil || !r.matchesTx(tx.MsgTx(), uint32(i), node.hash, node.height) || p.contains(i) {
			return nil, AssertError("missing or mismatched canonical ETH to BTC receipt")
		}
		p.bySlot[uint32(i)] = *r
	}
	return p, nil
}

// DevXAPCombinedRegistrationRead is a single SatoshiNet canonical snapshot.
// A nil Registration with nil error means absent. Neither it nor a receipt
// asserts current Bitcoin maturity or authorizes an Ethereum spend.
type DevXAPCombinedRegistrationRead struct {
	TipHeight    int32                             `json:"tip_height"`
	TipHash      string                            `json:"tip_hash"`
	Registration *DevXAPCombinedRegistrationRecord `json:"registration"`
}

type DevXAPCombinedRegistrationRecord struct {
	Universe              string `json:"universe"`
	OriginChain           uint16 `json:"origin_chain"`
	OriginHostTxID        string `json:"origin_host_txid"`
	OriginWTxID           string `json:"origin_wtxid"`
	OriginBlockHash       string `json:"origin_block_hash"`
	OriginHeight          uint32 `json:"origin_height"`
	OriginTxIndex         uint32 `json:"origin_tx_index"`
	XAPTxID               string `json:"xap_txid"`
	XAPVout               uint32 `json:"xap_vout"`
	DestinationChain      uint16 `json:"destination_chain"`
	PayScript             string `json:"pay_script"`
	RegistrationTxID      string `json:"registration_txid"`
	RegistrationWTxID     string `json:"registration_wtxid"`
	RegistrationBlockHash string `json:"registration_block_hash"`
	RegistrationHeight    int32  `json:"registration_height"`
	RegistrationTxIndex   uint32 `json:"registration_tx_index"`
	ConfirmationBlockHash string `json:"confirmation_block_hash"`
}

func (b *BlockChain) ReadDevXAPCombinedRegistration(host chainhash.Hash) (*DevXAPCombinedRegistrationRead, error) {
	if b.devXAPCombined == nil || b.DevBTCETHFullCombinedEnabled() {
		return nil, ErrDevXAPCombinedDisabled
	}
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()
	if b.posDurabilityErr != nil {
		return nil, b.posDurabilityErr
	}
	tip := b.bestChain.Tip()
	result := &DevXAPCombinedRegistrationRead{TipHeight: tip.height, TipHash: tip.hash.String()}
	err := b.db.View(func(dbTx database.Tx) error {
		r, err := dbDevXAPCombinedReceipt(dbTx, host)
		if err != nil || r == nil {
			return err
		}
		if !nativeXAPParentContains(tip, r.regHeight, r.regBlock) {
			return AssertError("development XAP receipt is not canonical")
		}
		var pay string
		if r.payScript != ([21]byte{}) {
			pay = hex.EncodeToString(r.payScript[:])
		}
		result.Registration = &DevXAPCombinedRegistrationRecord{
			Universe:    hex.EncodeToString(b.devXAPCombined.universe[:]),
			OriginChain: sindexer.DevXAPBTCChain, OriginHostTxID: r.originHost.String(),
			OriginWTxID: r.originWitness.String(), OriginBlockHash: r.originBlock.String(),
			OriginHeight: r.originHeight, OriginTxIndex: r.originIndex,
			XAPTxID: r.xap.Hash.String(), XAPVout: r.xap.Index,
			DestinationChain: sindexer.DevXAPETHChain, PayScript: pay,
			RegistrationTxID: r.regID.String(), RegistrationWTxID: r.regWitness.String(),
			RegistrationBlockHash: r.regBlock.String(), RegistrationHeight: r.regHeight, RegistrationTxIndex: r.regIndex,
		}
		if tip.height > r.regHeight {
			result.Registration.ConfirmationBlockHash = tip.Ancestor(r.regHeight + 1).hash.String()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
