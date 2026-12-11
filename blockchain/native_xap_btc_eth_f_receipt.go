package blockchain

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"

	"github.com/sat20-labs/satoshinet/btcec/ecdsa"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

const (
	devBTCETHFullReceiptVersion = byte(2) // separate local schema, no on-chain marker
	devBTCETHFullReceiptSize    = 1 + 13*chainhash.HashSize + 8*4
	DevBTCETHFullArchiveMode    = "btc-eth-combined-f/h35/v1"
)

// No asset, recipient or SN outpoint is projected from this certificate.
// The sidecar retains/authenticates the pre-existing witnessed raw H.
type devBTCETHFullCert struct {
	originParent, registrationParent chainhash.Hash
	rawTxSHA, proofCarrierSHA        [32]byte
	sourceSpend                      wire.OutPoint
	sourceEpoch, sourceTip           chainhash.Hash
	sourceTipHeight, carrier         uint32
}

func (r devXAPCombinedReceipt) validBTCETHFullOrigin() bool {
	c, z := r.full, (chainhash.Hash{})
	return c != nil && r.originHost != z && r.originWitness != z && r.originWitness != r.originHost &&
		r.originBlock != z && c.originParent != z && c.originParent != r.originBlock &&
		r.originHeight > 0 && r.originIndex > 0 && r.originIndex < 1<<16-1 && c.carrier == 1 &&
		r.xap.Hash != z && r.xap.Hash != r.originHost && r.xap.Hash != r.originWitness && r.xap.Index == 1 &&
		c.sourceSpend.Hash != z && c.sourceSpend.Hash != r.originHost && c.sourceSpend.Index < 256 &&
		c.rawTxSHA != ([32]byte{}) && c.proofCarrierSHA != ([32]byte{}) && c.sourceEpoch != z &&
		c.sourceTip != z && c.sourceTipHeight >= r.originHeight &&
		(c.sourceTipHeight != r.originHeight || c.sourceTip == r.originBlock) &&
		r.payScript == ([21]byte{}) && r.regID != z && r.regWitness == r.regID &&
		c.registrationParent != z
}

func (r devXAPCombinedReceipt) validBTCETHFull() bool {
	return r.validBTCETHFullOrigin() && r.regBlock != (chainhash.Hash{}) && r.full.registrationParent != r.regBlock &&
		r.regHeight >= devBTCNativeStockPOSV2Height && r.regHeight < 1<<31-1 && r.regIndex > 0 && r.regIndex < 1<<16-1
}

func (r devXAPCombinedReceipt) encodeBTCETHFull() []byte {
	c := r.full
	out := make([]byte, 1, devBTCETHFullReceiptSize)
	out[0] = devBTCETHFullReceiptVersion
	for _, h := range [...][32]byte{r.originBlock, r.originWitness, r.xap.Hash, r.regID, r.regWitness, r.regBlock,
		c.originParent, c.registrationParent, c.rawTxSHA, c.proofCarrierSHA, c.sourceSpend.Hash, c.sourceEpoch, c.sourceTip} {
		out = append(out, h[:]...)
	}
	for _, v := range [...]uint32{r.originHeight, r.originIndex, r.xap.Index, uint32(r.regHeight),
		r.regIndex, c.sourceSpend.Index, c.sourceTipHeight, c.carrier} {
		out = binary.LittleEndian.AppendUint32(out, v)
	}
	return out
}

func decodeDevBTCETHFullReceipt(h chainhash.Hash, raw []byte) (*devXAPCombinedReceipt, error) {
	if len(raw) != devBTCETHFullReceiptSize || raw[0] != devBTCETHFullReceiptVersion {
		return nil, AssertError("invalid typed BTC to ETH F receipt bytes")
	}
	r := &devXAPCombinedReceipt{originHost: h, full: new(devBTCETHFullCert)}
	c, raw := r.full, raw[1:]
	for _, p := range [][]byte{r.originBlock[:], r.originWitness[:], r.xap.Hash[:], r.regID[:], r.regWitness[:], r.regBlock[:],
		c.originParent[:], c.registrationParent[:], c.rawTxSHA[:], c.proofCarrierSHA[:], c.sourceSpend.Hash[:], c.sourceEpoch[:], c.sourceTip[:]} {
		copy(p, raw[:chainhash.HashSize])
		raw = raw[chainhash.HashSize:]
	}
	r.originHeight = binary.LittleEndian.Uint32(raw)
	r.originIndex = binary.LittleEndian.Uint32(raw[4:])
	r.xap.Index = binary.LittleEndian.Uint32(raw[8:])
	r.regHeight = int32(binary.LittleEndian.Uint32(raw[12:]))
	r.regIndex = binary.LittleEndian.Uint32(raw[16:])
	c.sourceSpend.Index = binary.LittleEndian.Uint32(raw[20:])
	c.sourceTipHeight = binary.LittleEndian.Uint32(raw[24:])
	c.carrier = binary.LittleEndian.Uint32(raw[28:])
	if !r.validBTCETHFull() {
		return nil, AssertError("invalid BTC to ETH F certified positions")
	}
	return r, nil
}

func (b *BlockChain) requireDevBTCETHFullScope(dbTx database.Tx) (database.Bucket, error) {
	k := dbTx.Metadata().Bucket(devXAPCombinedBucket)
	if !b.DevBTCETHFullCombinedEnabled() || k == nil || !bytes.Equal(k.Get(devXAPCombinedScope), b.devXAPCombined.scope[:]) {
		return nil, AssertError("missing or mismatched BTC to ETH F combined scope")
	}
	return k, nil
}

func (b *BlockChain) sealDevBTCETHFullScope() error {
	if !b.DevBTCETHFullCombinedEnabled() {
		return nil
	}
	tip := b.bestChain.Tip()
	return b.db.Update(func(dbTx database.Tx) error {
		meta := dbTx.Metadata()
		if meta.Bucket(devXAPCombinedBucket) != nil {
			_, err := b.requireDevBTCETHFullScope(dbTx)
			return err
		}
		if tip == nil || tip.height != 0 || tip.hash != *b.chainParams.GenesisHash ||
			!bytes.Equal(dbFetchUtxoStateConsistency(dbTx), tip.hash[:]) {
			return AssertError("refusing to seal a nonfresh BTC to ETH F combined database")
		}
		k, err := meta.CreateBucket(devXAPCombinedBucket)
		if err != nil {
			return err
		}
		return k.Put(devXAPCombinedScope, b.devXAPCombined.scope[:])
	})
}

func readDevBTCETHFullReceipt(k database.Bucket, h chainhash.Hash) (*devXAPCombinedReceipt, error) {
	key := devXAPCombinedKey(h)
	raw := k.Get(key[:])
	if raw == nil {
		return nil, nil
	}
	return decodeDevBTCETHFullReceipt(h, raw)
}

func (b *BlockChain) devBTCETHFullUnused(dbTx database.Tx, r devXAPCombinedReceipt) error {
	if !r.validBTCETHFullOrigin() {
		return ErrDevXAPCombinedUnavailable
	}
	k, err := b.requireDevBTCETHFullScope(dbTx)
	if err != nil {
		return err
	}
	rkey := devXAPCombinedKey(r.originHost)
	owner := devBTCNativeMSpendKey(b.devXAPCombined.universe, r.full.sourceSpend)
	if k.Get(rkey[:]) != nil || k.Get(owner[:]) != nil {
		// Canonical ownership is independent of current BTC availability.
		// A conflict can change only with the actual SatoshiNet branch.
		return ErrDevXAPCombinedUnavailable
	}
	return nil
}

func (b *BlockChain) dbConnectDevBTCETHFull(dbTx database.Tx, p *devXAPCombinedBlock) error {
	if p.hasNativeM() {
		return AssertError("mismatched BTC to ETH F certificate at commit")
	}
	k, err := b.requireDevBTCETHFullScope(dbTx)
	if err != nil {
		return err
	}
	for slot, r := range p.bySlot {
		if !r.validBTCETHFull() || r.regIndex != slot || r.regBlock != p.hash ||
			r.full.registrationParent != p.parent || r.regHeight != p.height {
			return AssertError("mismatched BTC to ETH F certificate at commit")
		}
		if err := b.devBTCETHFullUnused(dbTx, r); err != nil {
			return err
		}
		rkey := devXAPCombinedKey(r.originHost)
		owner := devBTCNativeMSpendKey(b.devXAPCombined.universe, r.full.sourceSpend)
		if err := k.Put(rkey[:], r.encodeBTCETHFull()); err != nil {
			return err
		}
		if err := k.Put(owner[:], r.originHost[:]); err != nil {
			return err
		}
	}
	return nil
}

// The approval signature is deliberately omitted by the witness commitment.
// Verify the literal approval witness against the enrolled stock key with
// the same canonical DER, size and approval message as checkPOSBlockLocked.
// This local read neither consults the unlocked source nor re-runs consensus.
func (b *BlockChain) checkDevBTCETHFullApproval(block *btcutil.Block, height int32) error {
	if !b.DevBTCETHFullCombinedEnabled() || block == nil {
		return ErrDevXAPCombinedUnavailable
	}
	m := b.devXAPCombined.btcETHFull
	if m.bootstrap == nil || CalcMerkleRoot(block.Transactions(), false) != block.MsgBlock().Header.MerkleRoot {
		return AssertError("BTC to ETH F stored transaction merkle or Bootstrap is unavailable")
	}
	if err := ValidatePOSWitnessCommitment(block, false); err != nil {
		return err
	}
	w := block.MsgBlock().Transactions[0].TxIn[0].Witness
	if len(w) != 2 || len(w[1]) == 0 || len(w[1]) > sindexer.MaxPOSApprovalSignatureSize {
		return AssertError("malformed stored BTC to ETH F Bootstrap approval")
	}
	sig, err := ecdsa.ParseDERSignature(w[1])
	if err != nil || !bytes.Equal(sig.Serialize(), w[1]) ||
		!sindexer.VerifyMessage(m.bootstrap, sindexer.POSApprovalMessage(b.chainParams.Net, height, *block.Hash()), sig) {
		return AssertError("invalid stored BTC to ETH F Bootstrap approval")
	}
	return nil
}

// The same exact local verifier is used for reopening, the protected read
// and pre-detach. No external network call or cold proof lookup is needed
// to undo a certified canonical occurrence.
func (b *BlockChain) dbCanonicalDevBTCETHFull(dbTx database.Tx, node *blockNode,
	block *btcutil.Block, slot uint32, h chainhash.Hash) (*devXAPCombinedReceipt, error) {
	if node == nil || block == nil || !b.chainParams.POSV2Active(node.height) || node.parent == nil ||
		!b.bestChain.Contains(node) || *block.Hash() != node.hash || block.Height() != node.height ||
		block.MsgBlock().Header.PrevBlock != node.parent.hash || slot == 0 || uint64(slot) >= uint64(len(block.MsgBlock().Transactions)) {
		return nil, AssertError("missing exact canonical BTC to ETH F metadata member")
	}
	k, err := b.requireDevBTCETHFullScope(dbTx)
	if err != nil {
		return nil, err
	}
	tx := block.MsgBlock().Transactions[slot]
	r, err := readDevBTCETHFullReceipt(k, h)
	if err != nil {
		return nil, err
	}
	if r == nil || !r.matchesTx(tx, slot, node.hash, node.height) || r.full.registrationParent != node.parent.hash {
		return nil, AssertError("BTC to ETH F receipt differs from the canonical occurrence")
	}
	if err := b.checkDevBTCETHFullApproval(block, node.height); err != nil {
		return nil, err
	}
	owner := devBTCNativeMSpendKey(b.devXAPCombined.universe, r.full.sourceSpend)
	if !bytes.Equal(k.Get(owner[:]), h[:]) {
		return nil, AssertError("missing exact BTC to ETH F bond ownership")
	}
	utxos := dbTx.Metadata().Bucket(utxoSetBucketName)
	if utxos == nil {
		return nil, AssertError("missing UTXO bucket for BTC to ETH F no-output check")
	}
	out, err := dbFetchUtxoEntry(dbTx, utxos, wire.OutPoint{Hash: r.regID, Index: 0})
	if err != nil {
		return nil, err
	}
	if out != nil {
		return nil, AssertError("unexpected live UTXO for BTC to ETH F metadata")
	}
	return r, nil
}

func (b *BlockChain) dbDisconnectDevBTCETHFull(dbTx database.Tx, node *blockNode,
	block *btcutil.Block, slot int, h chainhash.Hash) error {
	r, err := b.dbCanonicalDevBTCETHFull(dbTx, node, block, uint32(slot), h)
	if err != nil {
		return err
	}
	if slot != int(r.regIndex) || h != r.originHost {
		return AssertError("wrong BTC to ETH F undo member")
	}
	k, err := b.requireDevBTCETHFullScope(dbTx)
	if err != nil {
		return err
	}
	rkey := devXAPCombinedKey(h)
	owner := devBTCNativeMSpendKey(b.devXAPCombined.universe, r.full.sourceSpend)
	if err := k.Delete(owner[:]); err != nil {
		return err
	}
	return k.Delete(rkey[:])
}

func (b *BlockChain) checkDevBTCETHFullHistory(dbTx database.Tx, tip *blockNode) error {
	if tip == nil {
		return ErrDevXAPCombinedUnavailable
	}
	if dbTx.Metadata().Bucket(devXAPCombinedBucket) == nil && tip.height == 0 && tip.hash == *b.chainParams.GenesisHash {
		return nil // a fresh genesis will be sealed before serving
	}
	k, err := b.requireDevBTCETHFullScope(dbTx)
	if err != nil {
		return err
	}
	var receipts, owners int
	key := devXAPCombinedKey(chainhash.Hash{})
	owner := devBTCNativeMSpendKey(b.devXAPCombined.universe, wire.OutPoint{})
	c := k.Cursor()
	for ok := c.First(); ok; ok = c.Next() {
		switch v := c.Key(); {
		case bytes.Equal(v, devXAPCombinedScope):
		case len(v) == len(key) && bytes.Equal(v[:2], key[:2]):
			h := chainhash.Hash(v[2:])
			r, _, err := b.dbDevBTCETHFullLocation(dbTx, tip, k, h)
			if err != nil {
				return err
			}
			if r == nil {
				return AssertError("missing BTC to ETH F canonical receipt")
			}
			receipts++
		case len(v) == len(owner) && bytes.Equal(v[:len(owner)-devBTCNativeMPrevoutSize], owner[:len(owner)-devBTCNativeMPrevoutSize]) &&
			len(c.Value()) == chainhash.HashSize:
			owners++
		default:
			return AssertError("invalid BTC to ETH F receipt bucket row")
		}
	}
	if receipts != owners {
		return AssertError("BTC to ETH F history has missing or orphaned rows")
	}
	return nil
}

func (b *BlockChain) dbDevBTCETHFullLocation(dbTx database.Tx, tip *blockNode,
	k database.Bucket, h chainhash.Hash) (*devXAPCombinedReceipt, chainhash.Hash, error) {
	var zero chainhash.Hash
	r, err := readDevBTCETHFullReceipt(k, h)
	if err != nil || r == nil {
		return nil, zero, err
	}
	if !bytes.Equal(dbFetchUtxoStateConsistency(dbTx), tip.hash[:]) {
		return nil, zero, AssertError("BTC to ETH F history is not at its atomic UTXO cut")
	}
	birth := tip.Ancestor(r.regHeight)
	if birth == nil || birth.hash != r.regBlock {
		return nil, zero, AssertError("BTC to ETH F canonical registration node missing")
	}
	block, err := dbFetchBlockByNode(dbTx, birth)
	if err != nil {
		return nil, zero, err
	}
	r, err = b.dbCanonicalDevBTCETHFull(dbTx, birth, block, r.regIndex, h)
	if err != nil || tip.height == r.regHeight {
		return r, zero, err
	}
	next := tip.Ancestor(r.regHeight + 1)
	if next == nil || next.parent != birth {
		return nil, zero, AssertError("missing exact BTC to ETH F canonical successor")
	}
	child, err := dbFetchBlockByNode(dbTx, next)
	if err != nil {
		return nil, zero, err
	}
	if *child.Hash() != next.hash || child.MsgBlock().Header.PrevBlock != birth.hash {
		return nil, zero, AssertError("BTC to ETH F successor is not its actual canonical child")
	}
	if err := b.checkDevBTCETHFullApproval(child, next.height); err != nil {
		return nil, zero, err
	}
	return r, next.hash, nil
}

type DevBTCETHFullArchiveRead struct {
	Mode              string                      `json:"mode"`
	TipHeight         int32                       `json:"tip_height"`
	TipHash           string                      `json:"tip_hash"`
	Universe          string                      `json:"universe"`
	SourceInstance    string                      `json:"source_instance"`
	SourceGenesis     string                      `json:"source_genesis"`
	SatoshiNetGenesis string                      `json:"satoshinet_genesis"`
	EthereumGenesis   string                      `json:"ethereum_genesis"`
	Registration      *DevBTCETHFullArchiveRecord `json:"registration"`
}

type DevBTCETHFullArchiveRecord struct {
	OriginChain            uint16                         `json:"origin_chain"`
	OriginHostTxID         string                         `json:"origin_host_txid"`
	OriginWTxID            string                         `json:"origin_wtxid"`
	OriginBlockHash        string                         `json:"origin_block_hash"`
	OriginParentHash       string                         `json:"origin_parent_hash"`
	OriginHeight           uint32                         `json:"origin_height"`
	OriginTxIndex          uint32                         `json:"origin_tx_index"`
	OriginCarrierIndex     uint32                         `json:"origin_carrier_index"`
	OriginRawTxSHA256      string                         `json:"origin_raw_tx_sha256"`
	ProofCarrierSHA256     string                         `json:"proof_carrier_sha256"`
	XAPTxID                string                         `json:"xap_txid"`
	XAPVout                uint32                         `json:"xap_vout"`
	DestinationChain       uint16                         `json:"destination_chain"`
	SourceSpend            DevBTCNativeMRegistrationSpend `json:"source_spend"`
	SourceReplayEpoch      string                         `json:"source_replay_epoch"`
	SourceTipHeight        uint32                         `json:"source_tip_height"`
	SourceTipHash          string                         `json:"source_tip_hash"`
	RegistrationTxID       string                         `json:"registration_txid"`
	RegistrationWTxID      string                         `json:"registration_wtxid"`
	RegistrationBlockHash  string                         `json:"registration_block_hash"`
	RegistrationParentHash string                         `json:"registration_parent_hash"`
	RegistrationHeight     int32                          `json:"registration_height"`
	RegistrationTxIndex    uint32                         `json:"registration_tx_index"`
	ConfirmationBlockHash  string                         `json:"confirmation_block_hash"`
}

// ReadDevBTCETHFullArchive is canonical registration evidence only. A
// positive result carries no recipient, fee, SN balance or consumption right.
func (b *BlockChain) ReadDevBTCETHFullArchive(host chainhash.Hash, universe [32]byte,
	instance, bitcoin string) (*DevBTCETHFullArchiveRead, error) {
	if !b.DevBTCETHFullCombinedEnabled() || host == (chainhash.Hash{}) {
		return nil, ErrDevXAPCombinedDisabled
	}
	cfg := b.devXAPCombined
	m := cfg.btcETHFull
	if cfg.universe != universe || m.instance != instance || m.bitcoin != bitcoin {
		return nil, ErrDevXAPCombinedUnavailable
	}
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()
	if b.posDurabilityErr != nil {
		return nil, b.posDurabilityErr
	}
	tip := b.bestChain.Tip()
	if tip == nil {
		return nil, ErrDevXAPCombinedUnavailable
	}
	result := &DevBTCETHFullArchiveRead{Mode: DevBTCETHFullArchiveMode,
		TipHeight: tip.height, TipHash: tip.hash.String(), Universe: hex.EncodeToString(universe[:]),
		SourceInstance: m.instance, SourceGenesis: m.bitcoin, SatoshiNetGenesis: m.satoshinet, EthereumGenesis: m.ethereum}
	err := b.db.View(func(dbTx database.Tx) error {
		k, err := b.requireDevBTCETHFullScope(dbTx)
		if err != nil {
			return err
		}
		best, err := deserializeBestChainState(dbTx.Metadata().Get(chainStateKeyName))
		if err != nil {
			return err
		}
		if best.hash != tip.hash || best.height != uint32(tip.height) {
			return ErrDevXAPCombinedUnavailable
		}
		r, child, err := b.dbDevBTCETHFullLocation(dbTx, tip, k, host)
		if err != nil || r == nil {
			return err
		}
		c := r.full
		out := &DevBTCETHFullArchiveRecord{OriginChain: sindexer.DevXAPBTCChain, OriginHostTxID: host.String(),
			OriginWTxID: r.originWitness.String(), OriginBlockHash: r.originBlock.String(),
			OriginParentHash: c.originParent.String(), OriginHeight: r.originHeight, OriginTxIndex: r.originIndex,
			OriginCarrierIndex: c.carrier, OriginRawTxSHA256: hex.EncodeToString(c.rawTxSHA[:]),
			ProofCarrierSHA256: hex.EncodeToString(c.proofCarrierSHA[:]), XAPTxID: r.xap.Hash.String(), XAPVout: r.xap.Index,
			DestinationChain:  sindexer.DevXAPETHChain,
			SourceSpend:       DevBTCNativeMRegistrationSpend{TxID: c.sourceSpend.Hash.String(), Vout: c.sourceSpend.Index},
			SourceReplayEpoch: c.sourceEpoch.String(), SourceTipHeight: c.sourceTipHeight, SourceTipHash: c.sourceTip.String(),
			RegistrationTxID: r.regID.String(), RegistrationWTxID: r.regWitness.String(), RegistrationBlockHash: r.regBlock.String(),
			RegistrationParentHash: c.registrationParent.String(), RegistrationHeight: r.regHeight, RegistrationTxIndex: r.regIndex}
		if child != (chainhash.Hash{}) {
			out.ConfirmationBlockHash = child.String()
		}
		result.Registration = out
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
