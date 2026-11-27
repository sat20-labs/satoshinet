package blockchain

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	chainidentity "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

const (
	devBTCETHFullParentHeight = devBTCNativeStockPOSV2Height + 2
	devBTCETHFullRegHeight    = devBTCETHFullParentHeight + 1
	devBTCETHFullChildHeight  = devBTCETHFullRegHeight + 1
)

// DevBTCETHFullCombinedProfile selects the distinct, controlled external-to-
// external F fixture. An empty D3 is never a profile selector.
type DevBTCETHFullCombinedProfile struct {
	EthereumGenesis string
	BootstrapPubKey string
}

type devBTCETHFullCombinedMode struct {
	instance, bitcoin, ethereum, satoshinet string
	bootstrap                             *secp256k1.PublicKey
}

func devBTCETHFullID(s string) bool {
	h, err := chainhash.NewHashFromStr(s)
	return err == nil && len(s) == 2*chainhash.HashSize && *h != (chainhash.Hash{}) && h.String() == s
}

func newDevBTCETHFullCombinedMode(cfg *DevXAPCombinedRegistrationConfig,
	params *chaincfg.Params) (*devBTCETHFullCombinedMode, chainhash.Hash, error) {
	var zero chainhash.Hash
	if cfg == nil || cfg.BTCETHFull == nil || params == nil || params.Net != wire.RegNet ||
		params.GenesisHash == nil || *params.GenesisHash != *chaincfg.RegressionNetParams.GenesisHash ||
		params.POSV2Height != devBTCNativeStockPOSV2Height || !devBTCETHFullID(cfg.Instance) ||
		!devBTCETHFullID(cfg.BitcoinGenesis) || !devBTCETHFullID(cfg.BTCETHFull.EthereumGenesis) ||
		cfg.Universe == ([32]byte{}) {
		return nil, zero, fmt.Errorf("combined BTC to ETH F requires a pinned three-chain stock RegNet profile")
	}
	bootstrapText := cfg.BTCETHFull.BootstrapPubKey
	key, err := hex.DecodeString(bootstrapText)
	if err != nil || len(key) != 33 || (key[0] != 2 && key[0] != 3) ||
		hex.EncodeToString(key) != bootstrapText || bootstrapText != chainidentity.GetBootstrapPubKey() {
		return nil, zero, fmt.Errorf("combined BTC to ETH F requires a pinned stock Bootstrap public key")
	}
	bootstrap, err := secp256k1.ParsePubKey(key)
	if err != nil {
		return nil, zero, err
	}
	m := &devBTCETHFullCombinedMode{instance: cfg.Instance, bitcoin: cfg.BitcoinGenesis,
		ethereum: cfg.BTCETHFull.EthereumGenesis, satoshinet: params.GenesisHash.String(), bootstrap: bootstrap}
	// The IDs and compressed public key have fixed-width canonical encodings.
	// Old T, ETH inbound and native F cannot share this seal.
	h := chainhash.HashH([]byte("native-btc-eth-combined-f/h35/v1:" +
		m.instance + m.bitcoin + m.satoshinet + m.ethereum + string(cfg.Universe[:]) + bootstrapText))
	return m, h, nil
}

func (b *BlockChain) DevBTCETHFullCombinedEnabled() bool {
	return b != nil && b.devXAPCombined != nil && b.devXAPCombined.btcETHFull != nil
}

// MatchDevBTCETHFullCombined binds an already enrolled local controller to
// the actual chain. It confers no proposal or source authority.
func (b *BlockChain) MatchDevBTCETHFullCombined(cfg *DevXAPCombinedRegistrationConfig) bool {
	if !b.DevBTCETHFullCombinedEnabled() {
		return false
	}
	_, scope, err := newDevBTCETHFullCombinedMode(cfg, b.chainParams)
	return err == nil && scope == b.devXAPCombined.scope
}

// DevBTCETHFullStockMember checks the physical stock metadata grammar only.
// The source proof, not this predicate, proves F and the entitlement P:1.
func DevBTCETHFullStockMember(tx *wire.MsgTx) (chainhash.Hash, bool) {
	var zero chainhash.Hash
	if !sindexer.IsDevBTCETHCombinedMetadata(tx) || tx.Version != wire.TxVersion || tx.LockTime != 0 {
		return zero, false
	}
	h, ok := sindexer.DevBTCXAPAscendHint(tx)
	if !ok || h == zero {
		return zero, false
	}
	want, err := sindexer.DescendD3Script(sindexer.DescendD3Payload{
		Kind: sindexer.DescendD3XAP, Destination: sindexer.DevXAPETHChain,
	})
	if err != nil || !bytes.Equal(tx.TxOut[0].PkScript, want) {
		return zero, false
	}
	return h, true
}

func checkDevBTCETHFullBlockPhase(block *wire.MsgBlock, height int32) error {
	if block == nil {
		return ErrDevXAPCombinedUnavailable
	}
	if height >= devBTCNativeStockPOSV2Height && height <= devBTCETHFullChildHeight {
		want := 1
		if height == devBTCETHFullRegHeight {
			want = 2
		}
		if len(block.Transactions) != want || block.Transactions[0] == nil ||
			!IsCoinBaseTx(block.Transactions[0]) {
			return ErrDevXAPCombinedUnavailable
		}
		if want == 2 {
			if _, ok := DevBTCETHFullStockMember(block.Transactions[1]); !ok {
				return ErrDevXAPCombinedUnavailable
			}
			return nil
		}
	}
	for _, tx := range block.Transactions {
		if tx.IsNativeXAP() || sindexer.HasDevXAPCombinedHint(tx) {
			return ErrDevXAPCombinedUnavailable
		}
	}
	return nil
}

// Caller holds the chain lock and closes this DB view before source I/O.
func (b *BlockChain) dbDevBTCETHFullParent(dbTx database.Tx, p *blockNode) error {
	if p == nil || p != b.bestChain.Tip() || p.height != devBTCETHFullParentHeight {
		return ErrDevXAPCombinedUnavailable
	}
	if _, err := b.requireDevBTCETHFullScope(dbTx); err != nil {
		return err
	}
	best, err := deserializeBestChainState(dbTx.Metadata().Get(chainStateKeyName))
	if err != nil {
		return err
	}
	if best.hash != p.hash || best.height != uint32(p.height) ||
		!bytes.Equal(dbFetchUtxoStateConsistency(dbTx), p.hash[:]) {
		return ErrDevXAPCombinedUnavailable
	}
	return nil
}

func (b *BlockChain) prepareDevBTCETHFullBlock(block *btcutil.Block, flags BehaviorFlags,
	allowUnsigned bool) (*devXAPCombinedBlock, error) {
	if !b.DevBTCETHFullCombinedEnabled() {
		return nil, ErrDevXAPCombinedDisabled
	}

	b.chainLock.RLock()
	tip, durableErr := b.bestChain.Tip(), b.posDurabilityErr
	stored := b.index.LookupNode(block.Hash())
	if durableErr != nil || tip == nil {
		b.chainLock.RUnlock()
		if durableErr != nil {
			return nil, durableErr
		}
		return nil, ErrDevXAPCombinedUnavailable
	}
	if stored != nil && b.bestChain.Contains(stored) {
		b.chainLock.RUnlock()
		return nil, nil
	}
	height := tip.height + 1
	if block.MsgBlock().Header.PrevBlock != tip.hash {
		b.chainLock.RUnlock()
		return nil, ErrDevXAPCombinedUnavailable
	}
	if err := checkDevBTCETHFullBlockPhase(block.MsgBlock(), height); err != nil {
		b.chainLock.RUnlock()
		return nil, err
	}
	if height != devBTCETHFullRegHeight {
		b.chainLock.RUnlock()
		return nil, nil
	}

	var archived *btcutil.Block
	err := b.db.View(func(dbTx database.Tx) error {
		if err := b.dbDevBTCETHFullParent(dbTx, tip); err != nil {
			return err
		}
		has, err := dbTx.HasBlock(block.Hash())
		if err != nil {
			return err
		}
		if !has {
			return nil // a fresh block acquires raw bytes only after real approval
		}
		archived, err = dbFetchOwnedDevBTCNativeMBlock(dbTx, block.Hash())
		return err
	})
	b.chainLock.RUnlock()
	if err != nil {
		return nil, err
	}

	actual := block
	if archived != nil {
		if err := b.checkDevBTCNativeMStoredProposal(archived, block, allowUnsigned); err != nil {
			return nil, ErrDevXAPCombinedUnavailable
		}
		actual = archived
	}
	msg := actual.MsgBlock()
	hash := msg.BlockHash()
	if *block.Hash() != hash || msg.Header.PrevBlock != tip.hash ||
		checkDevBTCETHFullBlockPhase(msg, height) != nil {
		return nil, ErrDevXAPCombinedUnavailable
	}
	if err := checkBlockSanity(actual, b.chainParams.PowLimit, b.timeSource, flags&^BFFastAdd); err != nil {
		return nil, err
	}
	tx := msg.Transactions[1].Copy()
	h, _ := DevBTCETHFullStockMember(tx)
	slot := devXAPCombinedCandidate{tx: tx, receipt: devXAPCombinedReceipt{
		originHost: h, regID: tx.TxHash(), regWitness: tx.WitnessHash(), regBlock: hash, regHeight: height, regIndex: 1,
		full: &devBTCETHFullCert{registrationParent: tip.hash},
	}}
	slots := []devXAPCombinedCandidate{slot}
	ctx, cancel := context.WithTimeout(context.Background(), devXAPCombinedPreparationTimeout)
	defer cancel()
	if err := b.devXAPCombined.source(ctx, slots); err != nil {
		return nil, err
	}
	r := slots[0].receipt
	if ctx.Err() != nil || !r.validBTCETHFull() || r.originHost != h ||
		!r.matchesTx(tx, 1, hash, height) || r.full.registrationParent != tip.hash {
		return nil, ErrDevXAPCombinedUnavailable
	}
	deadline, _ := ctx.Deadline()
	return &devXAPCombinedBlock{parent: tip.hash, hash: hash, height: height, validUntil: deadline,
		bySlot: map[uint32]devXAPCombinedReceipt{1: r}, nativeMRaw: archived}, nil
}

// After the unlocked proof read, bind it to the genuine local durable
// parent and actual slot again. Generic reorg attach calls this without a plan
// and cannot replay a known-valid F member as a legacy Anchor.
func (b *BlockChain) checkDevBTCETHFullBinding(node *blockNode, block *btcutil.Block, p *devXAPCombinedBlock) error {
	tip := b.bestChain.Tip()
	if tip == nil {
		return ErrDevXAPCombinedUnavailable
	}
	height, parent := tip.height+1, tip
	if node != nil {
		height, parent = node.height, node.parent
	}
	if err := checkDevBTCETHFullBlockPhase(block.MsgBlock(), height); err != nil {
		return err
	}
	if height != devBTCETHFullRegHeight && height != devBTCETHFullChildHeight {
		if p != nil {
			return ErrDevXAPCombinedUnavailable
		}
		return nil
	}
	if parent == nil || parent != tip || block.MsgBlock().Header.PrevBlock != parent.hash {
		return ErrDevXAPCombinedUnavailable
	}
	// A template has only the PoS nonce. Actual acceptance still requires
	// stock POS validation and, for its final approval witness, the same
	// immutable fixture key that cold readback uses. A fully signed block
	// from another otherwise eligible sorter cannot make the scope reopen fail.
	switch len(block.MsgBlock().Transactions[0].TxIn[0].Witness) {
	case 1:
	case 2:
		if err := b.checkDevBTCETHFullApproval(block, height); err != nil {
			return ErrDevXAPCombinedUnavailable
		}
	default:
		return ErrDevXAPCombinedUnavailable
	}
	if height == devBTCETHFullChildHeight {
		if p != nil {
			return ErrDevXAPCombinedUnavailable
		}
		return b.db.View(func(dbTx database.Tx) error {
			prev, err := dbFetchBlockByNode(dbTx, parent)
			if err != nil {
				return err
			}
			_, err = b.dbCanonicalDevBTCETHFull(dbTx, parent, prev)
			return err
		})
	}
	if node == nil || p == nil || len(p.bySlot) != 1 || p.hasNativeM() || !p.fresh() ||
		node.height != p.height || node.hash != p.hash || p.parent != parent.hash {
		return ErrDevXAPCombinedUnavailable
	}
	r, found := p.bySlot[1]
	if !found || !r.validBTCETHFull() || r.full.registrationParent != parent.hash ||
		!r.matchesTx(block.MsgBlock().Transactions[1], 1, *block.Hash(), height) {
		return ErrDevXAPCombinedUnavailable
	}
	return b.db.View(func(dbTx database.Tx) error {
		if err := b.dbDevBTCETHFullParent(dbTx, parent); err != nil {
			return err
		}
		have, err := dbTx.HasBlock(block.Hash())
		if err != nil {
			return err
		}
		preparedRaw := p.nativeMRawRetry()
		if !have {
			if preparedRaw != nil {
				return ErrDevXAPCombinedUnavailable // a verified archival approval cannot disappear
			}
			return nil // normal unsigned template/pre-write validation
		}
		saved, err := dbFetchOwnedDevBTCNativeMBlock(dbTx, block.Hash())
		if err != nil {
			return err
		}
		if preparedRaw != nil {
			before, firstErr := preparedRaw.Bytes()
			after, secondErr := saved.Bytes()
			if firstErr != nil || secondErr != nil || !bytes.Equal(before, after) {
				return ErrDevXAPCombinedUnavailable
			}
		}
		if err := b.checkDevBTCNativeMStoredProposal(saved, block, true); err != nil {
			return ErrDevXAPCombinedUnavailable
		}
		return nil
	})
}

