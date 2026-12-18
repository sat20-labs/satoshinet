package blockchain

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

// DevXAPCombinedRegistrationConfig is explicitly injected by an isolated
// development composition. Neither RegNet nor POS v2 alone enables the rule.
// No regular node startup path supplies it.
type DevXAPCombinedRegistrationConfig struct {
	Socket         string
	Instance       string
	BitcoinGenesis string
	Universe       [32]byte
	// Nil is the existing transparent path, including its 21-byte EOA lock.
	BTCETHFull     *DevBTCETHFullCombinedProfile
}

var (
	ErrDevXAPCombinedUnavailable = errors.New("development XAP registration evidence unavailable; retry with the current parent")
	ErrDevXAPCombinedDisabled    = errors.New("development XAP combined registration is not configured")
)

// DevXAPCombinedEnabled reports only explicit development composition.
func (b *BlockChain) DevXAPCombinedEnabled() bool { return b != nil && b.devXAPCombined != nil }

// IsDevXAPCombinedValidationError identifies local proof failures that must
// not hold up unrelated template work. It does not imply permanent invalidity.
func IsDevXAPCombinedValidationError(err error) bool {
	var rule RuleError
	return errors.Is(err, ErrDevXAPCombinedUnavailable) || errors.Is(err, ErrDevXAPCombinedDisabled) ||
		(errors.As(err, &rule) && rule.ErrorCode == ErrDevXAPCombinedInvalid)
}

// ShouldDiscardDevXAPCombined distinguishes an actual rejection from a
// temporarily unavailable source or a stale parent observation. A retained
// pool candidate must still pass fresh preparation and full block validation.
func ShouldDiscardDevXAPCombined(err error) bool {
	return IsDevXAPCombinedValidationError(err) && !errors.Is(err, ErrDevXAPCombinedUnavailable)
}

const devXAPCombinedPreparationTimeout = 30 * time.Second

type devXAPCombinedSource func(context.Context, []devXAPCombinedCandidate) error

type devXAPCombinedContext struct {
	source     devXAPCombinedSource
	universe   [32]byte
	scope      chainhash.Hash
	btcETHFull *devBTCETHFullCombinedMode
}

func newDevXAPCombinedContext(cfg *DevXAPCombinedRegistrationConfig, params *chaincfg.Params) (*devXAPCombinedContext, error) {
	if cfg == nil {
		return nil, nil
	}
	if params.Net != wire.RegNet || params.GenesisHash == nil ||
		*params.GenesisHash != *chaincfg.RegressionNetParams.GenesisHash || params.POSV2Height < 1 {
		return nil, fmt.Errorf("development XAP combined registration requires the isolated RegNet and POS v2")
	}
	if cfg.BTCETHFull != nil {
		mode, scope, err := newDevBTCETHFullCombinedMode(cfg, params)
		if err != nil {
			return nil, err
		}
		source, err := openDevXAPCombinedSource(*cfg)
		if err != nil {
			return nil, err
		}
		return &devXAPCombinedContext{source: source, scope: scope, universe: cfg.Universe, btcETHFull: mode}, nil
	}
	source, err := openDevXAPCombinedSource(*cfg)
	if err != nil {
		return nil, err
	}
	// The source's validated identity, not its socket inode, is persistent.
	scope := chainhash.HashH([]byte(cfg.Instance + cfg.BitcoinGenesis + string(cfg.Universe[:])))
	return &devXAPCombinedContext{source: source, scope: scope, universe: cfg.Universe}, nil
}

// No external-source decision is entered into the block-hash rejection cache:
// a different Bitcoin witness/canonical cut for the same H can change the
// answer. Unauthenticated/pending source results use a non-RuleError instead.
func rejectDevXAPCombined(why string) RuleError {
	return ruleError(ErrDevXAPCombinedInvalid, "invalid development XAP combined registration: "+why)
}

func (b *BlockChain) interceptDevXAPCombined(block *wire.MsgBlock) bool {
	if b.chainParams.Net != wire.RegNet {
		return false
	}
	for _, tx := range block.Transactions {
		if b.devXAPCombined != nil {
			if sindexer.HasDevXAPCombinedHint(tx) {
				return true
			}
		} else if sindexer.IsDevBTCETHCombinedMetadata(tx) || sindexer.IsDevETHBTCCombinedMetadata(tx) {
			return true
		}
	}
	return false
}

type devXAPCombinedCandidate struct {
	tx      *wire.MsgTx // only during source preparation, never a persistent authority
	parent  chainhash.Hash
	receipt devXAPCombinedReceipt
}

type devXAPCombinedBlock struct {
	planItems
	parent, hash chainhash.Hash
	height       int32
	validUntil   time.Time
	bySlot       map[uint32]devXAPCombinedReceipt
	nativeM      map[uint32]*devBTCNativeMOperation // stateful R:0; never metadata skip-all
	nativeSpends map[uint32]*nativeXAPCheckedSpend // verified ordinary native spends at this parent
 nativeMRaw   *btcutil.Block                     // owned, already signed raw-only POS retry

	// A paired F observation carries the exact source identity only in
	// this temporary plan, never in a receipt or a replay plan.
	nativeFPairedSource *devBTCNativeFPairedSource
}

// Expiry bounds use of a temporary local observation; it is not a lease
// against the source independently reorganizing Bitcoin after its reply.
func (p *devXAPCombinedBlock) fresh() bool {
	return p == nil || time.Now().Before(p.validUntil)
}

func (p *devXAPCombinedBlock) contains(i int) bool {
	if p == nil {
		return false
	}
	_, found := p.bySlot[uint32(i)]
	return found || p.itemAt(i) && p.nativeMAt(i) == nil
}

func (p *devXAPCombinedBlock) hasETHBTC() bool {
	if p != nil {
		for _, r := range p.bySlot {
			if r.ethOrigin {
				return true
			}
		}
	}
	return false
}

// prepareDevXAPCombinedBlock never performs source I/O under a chain,
// mempool, or database lock. The only supported candidates directly extend
// the isolated active POS tip. Neither the hint nor this resulting temporary
// view certifies acceptance.
func (b *BlockChain) prepareDevXAPCombinedBlock(block *btcutil.Block, flags BehaviorFlags) (*devXAPCombinedBlock, error) {
	raw := block.MsgBlock()
	if !b.interceptDevXAPCombined(raw) {
		return nil, nil
	}
	if b.devXAPCombined == nil {
		return nil, ErrDevXAPCombinedDisabled
	}
	b.chainLock.RLock()
	tip := b.bestChain.Tip()
	parent, height := raw.Header.PrevBlock, tip.height+1
	isDirect := tip.hash == parent
	stored := b.index.LookupNode(block.Hash())
	canonical := stored != nil && b.bestChain.Contains(stored)
	b.chainLock.RUnlock()
	if canonical {
		// ApprovePOSBlock already returns the durable copy of a
		// previously canonical proposal; it needs no new source read.
		return nil, nil
	}
	if !isDirect {
		return nil, ErrDevXAPCombinedUnavailable
	}
	if !b.chainParams.POSV2Active(height) {
		return nil, rejectDevXAPCombined("the development rule requires the active POS v2 schedule")
	}

	// Reject cheap structural failures before asking the source to replay.
	// The locked validator still does all normal block and PoS checks.
	slots := make([]devXAPCombinedCandidate, 0, 1)
	seen := make(map[chainhash.Hash]struct{})
	hash := raw.BlockHash()
	for j, tx := range raw.Transactions {
		h, found := sindexer.DevBTCXAPAscendHint(tx)
		if !found {
			if sindexer.HasDevXAPCombinedHint(tx) {
				return nil, ErrDevXAPCombinedUnavailable // unknown/unreadable origin protocol
			}
			continue
		}
		if j == 0 || !sindexer.IsDevBTCETHCombinedMetadata(tx) {
			return nil, rejectDevXAPCombined("expected one stock ASCEND input without extra witness and one zero-value asset-free ETH D3 output")
		}
		if _, duplicate := seen[h]; duplicate {
			return nil, rejectDevXAPCombined("duplicate BTC host in this block")
		}
		seen[h] = struct{}{}
		slots = append(slots, devXAPCombinedCandidate{tx: tx, parent: parent, receipt: devXAPCombinedReceipt{
			originHost: h,
			regID:      tx.TxHash(), regWitness: tx.WitnessHash(), regBlock: hash, regHeight: height, regIndex: uint32(j),
		}})
	}
	if err := checkBlockSanity(block, b.chainParams.PowLimit, b.timeSource, flags&^BFFastAdd); err != nil {
		return nil, err
	}

	// One bounded, current operation; no cache by R or block hash. If the
	// lock/readiness wait outlasts this observation, caller can retry.
	ctx, cancel := context.WithTimeout(context.Background(), devXAPCombinedPreparationTimeout)
	defer cancel()
	if err := b.devXAPCombined.source(ctx, slots); err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, ErrDevXAPCombinedUnavailable
	}
	until, _ := ctx.Deadline()
	prepared := &devXAPCombinedBlock{parent: parent, height: height, hash: hash, validUntil: until,
		bySlot: make(map[uint32]devXAPCombinedReceipt, len(slots))}
	for _, slot := range slots {
		prepared.bySlot[slot.receipt.regIndex] = slot.receipt
	}
	return prepared, nil
}

// checkDevXAPCombinedBinding authenticates the prepared witness, physical
// slot, and exact parent each time a real admission path uses the observation.
// It also rejects an unprepared R, even if BFFastAdd/KnownValid would
// otherwise skip the ordinary input checks. Caller holds chainLock.
func (b *BlockChain) checkDevXAPCombinedBinding(node *blockNode, block *btcutil.Block, p *devXAPCombinedBlock) error {
	if b.DevBTCETHFullCombinedEnabled() {
		if err := b.checkDevBTCETHFullBinding(node, block, p); err != nil {
			return err
		}
	}
	raw := block.MsgBlock()
	if p == nil {
		if !b.interceptDevXAPCombined(raw) {
			return nil
		}
		if b.devXAPCombined == nil {
			return ErrDevXAPCombinedDisabled
		}
		return ErrDevXAPCombinedUnavailable
	}
	if !p.fresh() || b.devXAPCombined == nil || node == nil || node.parent == nil ||
		node.parent != b.bestChain.Tip() || !b.chainParams.POSV2Active(node.height) ||
		node.parent.hash != p.parent || node.hash != p.hash || node.height != p.height ||
		raw.Header.PrevBlock != p.parent || raw.BlockHash() != p.hash || *block.Hash() != p.hash {
		return ErrDevXAPCombinedUnavailable
	}
	wrapped := block.Transactions()
	if len(wrapped) != len(raw.Transactions) {
		return ErrDevXAPCombinedUnavailable
	}
	count := 0
	for i, tx := range raw.Transactions {
		h, found := sindexer.DevBTCXAPAscendHint(tx)
		record, supplied := p.bySlot[uint32(i)]
		if supplied != found || !found && sindexer.HasDevXAPCombinedHint(tx) {
			return ErrDevXAPCombinedUnavailable
		}
		if !found {
			continue
		}
		if i == 0 || (record.full != nil) != b.DevBTCETHFullCombinedEnabled() ||
			wrapped[i].MsgTx() != tx || h != record.originHost ||
			*wrapped[i].Hash() != record.regID || *wrapped[i].WitnessHash() != record.regWitness ||
			!record.matchesTx(tx, uint32(i), p.hash, p.height) {
			return ErrDevXAPCombinedUnavailable
		}
		count++
	}
	if count == 0 || count != len(p.bySlot) {
		return ErrDevXAPCombinedUnavailable
	}
	return nil
}

// CheckDevXAPStoredProposal handles only the same-hash PoS retry fast path.
// The proposed coinbase may lack the subsequently attached approval, but
// the nonce and witnessed non-coinbase slots must equal canonical bytes.
func (b *BlockChain) CheckDevXAPStoredProposal(stored, proposed *wire.MsgBlock) error {
	item := b.plan.itemProposal(stored) || b.plan.itemProposal(proposed)
	if !item && !b.DevXAPCombinedEnabled() && b.devBTCNativeM == nil {
		return nil
	}
	mismatch := rejectDevXAPCombined("proposal does not match the witnessed canonical block")
	if stored == nil || proposed == nil {
		return mismatch
	}
	if !item && !b.interceptDevXAPCombined(stored) && !b.interceptDevXAPCombined(proposed) &&
		!hasNativeXAPBlockTxs(stored) && !hasNativeXAPBlockTxs(proposed) {
		return nil
	}
	if len(stored.Transactions) == 0 || len(stored.Transactions) != len(proposed.Transactions) ||
		stored.BlockHash() != proposed.BlockHash() {
		return mismatch
	}
	for i, s := range stored.Transactions {
		p := proposed.Transactions[i]
		if s == nil || p == nil || p.TxHash() != s.TxHash() {
			return mismatch
		}
		if i == 0 {
			if len(s.TxIn) != 1 || s.TxIn[0] == nil || len(p.TxIn) != 1 || p.TxIn[0] == nil {
				return mismatch
			}
			sw, pw := s.TxIn[0].Witness, p.TxIn[0].Witness
			if len(sw) != 2 || len(pw) < 1 || len(pw) > 2 || !bytes.Equal(sw[0], pw[0]) ||
				len(pw) == 2 && !bytes.Equal(sw[1], pw[1]) {
				return mismatch
			}
		} else if p.WitnessHash() != s.WitnessHash() {
			return mismatch
		}
	}
	return nil
}
