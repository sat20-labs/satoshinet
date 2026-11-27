package blockchain

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

// DevBTCNativeArrivalMode selects one isolated development profile, not a
// wire tag. The existing zero value continues to select M alone.
type DevBTCNativeArrivalMode uint8

const (
	DevBTCNativeArrivalM DevBTCNativeArrivalMode = iota
	DevBTCNativeArrivalF
	DevBTCNativeArrivalT
	DevETHNativeArrivalT // only the named same-history pair
)

const devBTCNativeStockPOSV2Height = 32

const devBTCNativeFManifestScopeDomain = "native-btc-f-creation-bonded-manifest/v1:"

// devBTCNativeTMode is an internal arrival/receipt discriminator. It is
// never a wire SAssets mode; the actual T output uses public TxAssets.
const devBTCNativeTMode wire.PrivacyMode = 0x80

// DevBTCNativeMConfig binds one isolated development database to a pure BTC
// arrival profile. The F and T profiles are explicit in-process choices.
type DevBTCNativeMConfig struct {
	Socket         string
	Instance       string
	BitcoinGenesis string
	// EthereumGenesis opts the stock T fixture into ETH D3 only. An
	// empty pin preserves its existing BTC D3 scope and bytes.
	EthereumGenesis string
	// EthereumSourceGenesis is required only by the independent ETH
	// inbound fixture. It cannot configure the BTC-origin ETH D3 route.
	EthereumSourceGenesis string
	Universe       [32]byte
	TxVersion      int32
	FirstHeight    int32
	ArrivalMode    DevBTCNativeArrivalMode

	// Set only by verifying the pinned F instance manifest. Nil keeps the
	// existing development profile; a verified ChainSlot of zero is valid.
	fManifest *devBTCNativeFVerifiedManifest
	mStorage  *devBTCNativeMStorage // only the explicit rpctest manifest binding sets this
}

// The launcher and context keep only this owned, immutable projection and
// its pin binding, not the manifest bytes or an externally supplied slot.
type devBTCNativeFVerifiedManifest struct {
	instance, btcGenesis string
	universe             [32]byte
	snGenesis            chainhash.Hash
	spendChainSlot       byte
	startHeight          uint64
}

var (
	errDevBTCNativeMDisabled    = errors.New("development BTC native M admission is disabled")
	errDevBTCNativeMUnavailable = errors.New("development BTC native M evidence unavailable; retry with the current parent")
)

var errDevBTCNativeFManifestLiveUnavailable = errors.New("development BTC native F manifest-bound admission requires paired source evidence")

type devBTCNativeMSource interface {
	prepare(context.Context, []devBTCNativeMCandidate) ([]devBTCNativeMOrigin, error)
}

type devBTCNativeMContext struct {
	target      wire.NativeXAPContext
	version     int32
	firstHeight int32
	scope       chainhash.Hash
	mode        wire.PrivacyMode
	source      devBTCNativeMSource
	instance    string
	btcGenesis  string
	ethGenesis  string
	ethSourceGenesis string
	fManifest       *devBTCNativeFVerifiedManifest

	// Nil unless explicitly bound by a verified development profile.
	mStorage *devBTCNativeMStorage
}

func (m *devBTCNativeMContext) requireDevBTCNativeFPairedSource(source devBTCNativeMSource) (*devBTCNativeFPairedSource, error) {
	paired, isPaired := source.(*devBTCNativeFPairedSource)
	if m.fManifest == nil && !isPaired {
		return nil, nil
	}
	if m.mode != wire.PrivacyModeFull || m.fManifest == nil || paired == nil ||
		paired.verifiedManifest() != m.fManifest {
		return nil, errDevBTCNativeFManifestLiveUnavailable
	}
	return paired, nil
}

func newDevBTCNativeMContext(cfg *DevBTCNativeMConfig, params *chaincfg.Params) (*devBTCNativeMContext, error) {
	if cfg == nil {
		return nil, nil
	}
	if s := cfg.mStorage; s != nil && (!s.matchesConfig(cfg) || !s.matchesStockChain(params)) {
		return nil, fmt.Errorf("verified development BTC native M manifest does not match the actual stock node")
	}
	if params.Net != wire.RegNet || params.GenesisHash == nil ||
		*params.GenesisHash != *chaincfg.RegressionNetParams.GenesisHash ||
		params.POSV2Height < 1 || cfg.FirstHeight < params.POSV2Height || cfg.TxVersion < 1 {
		return nil, fmt.Errorf("development BTC native M admission requires isolated RegNet and active PoS v2")
	}
	mode := wire.PrivacyModeSemi
	scopeDomain := "native-btc-m-bonded/v2:"
	if (cfg.ArrivalMode == DevETHNativeArrivalT) != (cfg.EthereumSourceGenesis != "") {
		return nil, fmt.Errorf("development ETH inbound requires an explicit source genesis only in the named pair")
	}
	if cfg.EthereumGenesis != "" {
		e, err := chainhash.NewHashFromStr(cfg.EthereumGenesis)
		if cfg.ArrivalMode != DevBTCNativeArrivalT || err != nil ||
			*e == (chainhash.Hash{}) || e.String() != cfg.EthereumGenesis {
			return nil, fmt.Errorf("development ETH D3 requires an exact Ethereum genesis in the stock T profile")
		}
	}
	switch cfg.ArrivalMode {
	case DevBTCNativeArrivalM:
	case DevBTCNativeArrivalF:
		if params.POSV2Height != devBTCNativeStockPOSV2Height || cfg.FirstHeight != devBTCNativeStockPOSV2Height ||
			cfg.TxVersion != wire.TxVersion {
			return nil, fmt.Errorf("development BTC native F arrival requires the stock RegNet PoS schedule and transaction version")
		}
		mode = wire.PrivacyModeFull
		scopeDomain = "native-btc-f-creation-bonded/v1:"
	case DevBTCNativeArrivalT:
		if params.POSV2Height != devBTCNativeStockPOSV2Height || cfg.FirstHeight != devBTCNativeStockPOSV2Height ||
			cfg.TxVersion != wire.TxVersion {
			return nil, fmt.Errorf("development BTC native T arrival requires the stock RegNet PoS schedule and transaction version")
		}
		mode = devBTCNativeTMode
		scopeDomain = "native-btc-t-bonded/v1:"
		if cfg.EthereumGenesis != "" {
			scopeDomain = "native-btc-t-bonded-eth-d3/v1:"
		}
	case DevETHNativeArrivalT:
		genesis, err := chainhash.NewHashFromStr(cfg.EthereumSourceGenesis)
		if err != nil || *genesis == (chainhash.Hash{}) || genesis.String() != cfg.EthereumSourceGenesis ||
			params.POSV2Height != devBTCNativeStockPOSV2Height || cfg.FirstHeight != devBTCNativeStockPOSV2Height ||
			cfg.TxVersion != wire.TxVersion {
			return nil, fmt.Errorf("development ETH inbound requires a pinned genesis and the stock RegNet schedule and version")
		}
		mode, scopeDomain = devETHNativeTMode, "native-eth-t-pair/v1:"
	default:
		return nil, fmt.Errorf("unsupported development BTC native arrival mode")
	}
	if f := cfg.fManifest; f != nil {
		if mode != wire.PrivacyModeFull || f.instance != cfg.Instance ||
			f.btcGenesis != cfg.BitcoinGenesis || f.universe != cfg.Universe || f.snGenesis != *params.GenesisHash {
			return nil, fmt.Errorf("verified development BTC native F manifest does not match node pins")
		}
		// Instance already commits to the manifest, including its slot.
		// Keep this seal distinct from the legacy F rule.
		scopeDomain = devBTCNativeFManifestScopeDomain
	}
	source, err := openDevBTCNativeMSource(*cfg)
	if err != nil {
		return nil, err
	}
	// Instance and genesis are fixed-width canonical identities validated by
	// the source constructor. The authenticated F instance includes its
	// Creation verifier pin. A replacement socket does not change the scope.
	scope := []byte(scopeDomain + cfg.Instance + cfg.BitcoinGenesis + string(cfg.Universe[:]))
	if cfg.EthereumGenesis != "" {
		// Fixed-width canonical identities, in addition to the old
		// instance/BTC/universe and version/activation binding.
		scope = append(scope, params.GenesisHash.String()...)
		scope = append(scope, cfg.EthereumGenesis...)
	}
	if mode == devETHNativeTMode {
		scope = append(scope, params.GenesisHash.String()...)
		scope = append(scope, cfg.EthereumSourceGenesis...)
	}
	scope = binary.LittleEndian.AppendUint32(scope, uint32(cfg.TxVersion))
	scope = binary.LittleEndian.AppendUint32(scope, uint32(cfg.FirstHeight))
	scope = binary.LittleEndian.AppendUint32(scope, uint32(params.POSV2Height))
	ctx := &devBTCNativeMContext{
		target:  wire.NativeXAPContext{Universe: cfg.Universe, ExecChain: [2]byte{1, 2}},
		version: cfg.TxVersion, firstHeight: cfg.FirstHeight, scope: chainhash.HashH(scope), mode: mode, source: source,
		instance: cfg.Instance, btcGenesis: cfg.BitcoinGenesis, ethGenesis: cfg.EthereumGenesis,
		ethSourceGenesis: cfg.EthereumSourceGenesis, fManifest: cfg.fManifest,
	}
	if cfg.mStorage != nil {
		ctx.scope, ctx.mStorage = cfg.mStorage.scope, cfg.mStorage
		if _, err := ctx.nativeMStorageCodec(); err != nil {
			return nil, err
		}
	}
	return ctx, nil
}

type devBTCNativeMCandidate struct {
	host, id chainhash.Hash
	slot     uint32
	mode     wire.PrivacyMode
	raw      []byte      // exact canonical FE; not kept by the operation
	output   *wire.TxOut // owned, never exposed to the source
	ethParent devETHNativeTParent // set from local canonical storage before unlocked source reads
}

type devBTCNativeMOperation struct {
	receipt devBTCNativeMReceipt
	output  *wire.TxOut // cloned and immutable after the whole block is prepared
}

func (p *devXAPCombinedBlock) nativeMAt(slot int) *devBTCNativeMOperation {
	if p == nil {
		return nil
	}
	return p.nativeM[uint32(slot)]
}

func (p *devXAPCombinedBlock) hasNativeM() bool { return p != nil && len(p.nativeM) != 0 }

func (p *devXAPCombinedBlock) nativeMRawRetry() *btcutil.Block {
	if p == nil {
		return nil
	}
	return p.nativeMRaw
}

func hasNativeXAPBlockTxs(block *wire.MsgBlock) bool {
	for _, tx := range block.Transactions {
		if tx.IsNativeXAP() {
			return true
		}
	}
	return false
}

func (m *devBTCNativeMContext) candidate(tx *wire.MsgTx, slot int) (devBTCNativeMCandidate, error) {
	var zero devBTCNativeMCandidate
	if slot == 0 || tx == nil || len(tx.TxOut) != 1 || tx.TxOut[0] == nil {
		return zero, errDevBTCNativeMUnavailable
	}
	var frame *wire.NativeXAPFrame
	var output *wire.TxOut
	out := tx.TxOut[0]
	if !isDevNativeTArrival(m.mode) && (out.SAssets == nil || out.SAssets.Mode != m.mode) {
		return zero, errDevBTCNativeMUnavailable
	}
	switch m.mode {
	case devBTCNativeTMode, devETHNativeTMode:
		encode := wire.EncodeNativeXAPBTCInboundTBase
		if m.mode == devETHNativeTMode {
			encode = wire.EncodeNativeXAPETHInboundTBase
			if len(out.Assets) != 2 || (out.Assets[0].Name.Ticker == "gas") == (out.Assets[1].Name.Ticker == "gas") {
				return zero, errDevBTCNativeMUnavailable
			}
		}
		f, err := encode(tx, m.target, m.version, MaxBlockBaseSize)
		if err != nil {
			return zero, errDevBTCNativeMUnavailable
		}
		frame = f
		output = &wire.TxOut{Value: out.Value, Assets: out.Assets.Clone(), PkScript: bytes.Clone(out.PkScript)}
	case wire.PrivacyModeSemi:
		profile, err := m.nativeMStorageCodec()
		if err != nil {
			return zero, err
		}
		encode := wire.EncodeNativeXAPBTCInboundMBase
		if profile != nil {
			encode = profile.frames.encode
		}
		f, err := encode(tx, m.target, m.version, MaxBlockBaseSize)
		if err != nil {
			return zero, errDevBTCNativeMUnavailable
		}
		frame = f
		output = &wire.TxOut{PkScript: bytes.Clone(out.PkScript), SAssets: out.SAssets.Clone()}
	case wire.PrivacyModeFull:
		if !tx.IsNativeXAP() || len(out.SAssets.Recovery) > MaxBlockBaseSize {
			return zero, errDevBTCNativeMUnavailable
		}
		var raw bytes.Buffer
		if err := tx.Serialize(&raw); err != nil || raw.Len() > MaxBlockBaseSize {
			return zero, errDevBTCNativeMUnavailable
		}
		anchor, f, err := parseDevBTCNativeFBase(raw.Bytes(), m.target, m.version, m.fManifest, MaxBlockBaseSize)
		if err != nil {
			return zero, errDevBTCNativeMUnavailable
		}
		frame, output = f, anchor.Output
	default:
		return zero, errDevBTCNativeMUnavailable
	}
	host, ok := sindexer.DevBTCXAPAscendHint(tx)
	if m.mode == devETHNativeTMode {
		host, ok = sindexer.DevETHXAPAscendHint(tx)
	}
	if !ok || host == (chainhash.Hash{}) {
		return zero, errDevBTCNativeMUnavailable
	}
	r := frame.TxID()
	if r == (chainhash.Hash{}) || r != frame.WitnessID() {
		return zero, errDevBTCNativeMUnavailable
	}
	return devBTCNativeMCandidate{
		host: host, id: r, slot: uint32(slot), mode: m.mode, raw: frame.FullBytes(), output: output,
	}, nil
}

func (m *devBTCNativeMContext) candidates(block *btcutil.Block) ([]devBTCNativeMCandidate, error) {
	raw := block.MsgBlock()
	txs := block.Transactions()
	var result []devBTCNativeMCandidate
	hosts := make(map[chainhash.Hash]struct{})
	for i, msg := range raw.Transactions {
		if !msg.IsNativeXAP() {
			if sindexer.HasDevXAPCombinedHint(msg) {
				// No legacy ASCEND fallback or mixed development rule.
				return nil, errDevBTCNativeMUnavailable
			}
			continue
		}
		slot, err := m.candidate(msg, i)
		if err != nil || i >= len(txs) || txs[i].MsgTx() != msg ||
			*txs[i].Hash() != slot.id || *txs[i].WitnessHash() != slot.id {
			return nil, errDevBTCNativeMUnavailable
		}
		if _, duplicate := hosts[slot.host]; duplicate {
			return nil, errDevBTCNativeMUnavailable
		}
		hosts[slot.host] = struct{}{}
		result = append(result, slot)
	}
	if len(result) == 0 || len(txs) != len(raw.Transactions) {
		return nil, errDevBTCNativeMUnavailable
	}
	return result, nil
}

// Prepare at the unlocked entry. An incomplete POS commit must authenticate
// the exact approved raw block saved in ffldb, not another proposal sharing
// its header or a KnownValid flag. Canonical retries never call the source.
func (b *BlockChain) prepareDevXAPBlock(block *btcutil.Block, flags BehaviorFlags, allowUnsigned bool) (*devXAPCombinedBlock, error) {
	m := b.devBTCNativeM
	newNative := hasNativeXAPBlockTxs(block.MsgBlock())
	if m == nil {
		if newNative {
			return nil, errDevBTCNativeMDisabled
		}
		if b.DevBTCETHFullCombinedEnabled() {
			return b.prepareDevBTCETHFullBlock(block, flags, allowUnsigned)
		}
		return b.prepareDevXAPCombinedBlock(block, flags)
	}
	actual := block
	var rawOnly *btcutil.Block
	b.chainLock.RLock()
	tip := b.bestChain.Tip()
	pairedCombined := b.DevETHNativeTRegistrationEnabled() && tip.height+1 == devETHPairCombinedHeight
	stored := b.index.LookupNode(block.Hash())
	if stored != nil && b.bestChain.Contains(stored) {
		if m.pinsDevBTCNativeRawScope() && newNative {
			err := b.db.View(func(dbTx database.Tx) error { return m.requireDevBTCNativeRawScope(dbTx) })
			if err != nil {
				b.chainLock.RUnlock()
				return nil, err
			}
		}
		b.chainLock.RUnlock()
		return nil, nil
	}
	if b.recoverablePOSNodeLocked(stored) {
		err := b.db.View(func(dbTx database.Tx) error {
			var err error
			actual, err = dbFetchOwnedDevBTCNativeMBlock(dbTx, &stored.hash)
			if err == nil && m.pinsDevBTCNativeRawScope() && hasNativeXAPBlockTxs(actual.MsgBlock()) {
				return m.requireDevBTCNativeRawScope(dbTx)
			}
			return err
		})
		if err != nil {
			b.chainLock.RUnlock()
			return nil, err
		}
	} else if stored == nil && (newNative || pairedCombined) && block.MsgBlock().Header.PrevBlock == tip.hash && tip.height+1 >= m.firstHeight {
		// A crash between raw storage and the separate header-index flush
		// leaves no node to recover. The same hash must still be retried
		// using its exact previously stored approval witness.
		err := b.db.View(func(dbTx database.Tx) error {
			have, err := dbTx.HasBlock(block.Hash())
			if err != nil || !have {
				return err
			}
			if m.pinsDevBTCNativeRawScope() {
				if err := m.requireDevBTCNativeRawScope(dbTx); err != nil {
					return err
				}
			}
			rawOnly, err = dbFetchOwnedDevBTCNativeMBlock(dbTx, block.Hash())
			return err
		})
		if err != nil {
			b.chainLock.RUnlock()
			return nil, err
		}
		if rawOnly != nil {
			actual = rawOnly
		}
	}
	b.chainLock.RUnlock()

	raw := actual.MsgBlock()
	height := tip.height + 1
	if err := b.checkDevETHNativeTPhase(raw, height); err != nil {
		return nil, err
	}
	if (newNative || pairedCombined) && actual != block {
		if err := b.checkDevBTCNativeMStoredProposal(actual, block, allowUnsigned); err != nil {
			return nil, err
		}
	}
	if !hasNativeXAPBlockTxs(raw) {
		if newNative {
			return nil, errDevBTCNativeMUnavailable
		}
		if !pairedCombined {
			return b.prepareDevXAPCombinedBlock(block, flags)
		}
		// A raw-only h33 retry has an approval already. Never re-sign it or
		// let prepared source evidence attach to a different stored frame.
		plan, err := b.prepareDevXAPCombinedBlock(actual, flags)
		if err != nil || plan == nil {
			return nil, errDevBTCNativeMUnavailable
		}
		plan.nativeMRaw = rawOnly
		return plan, nil
	}
	// Only the concrete, same-manifest F adapter may prepare a bound
	// proposal. Pending raw retries need this fresh observation as well.
	source := m.source
	pairedF, err := m.requireDevBTCNativeFPairedSource(source)
	if err != nil {
		return nil, err
	}
	slottedM, err := m.nativeMStorageCodec()
	if err != nil {
		return nil, err
	}
	hash := raw.BlockHash()
	if height < m.firstHeight || (slottedM != nil && height != m.firstHeight+1) ||
		!b.chainParams.POSV2Active(height) ||
		raw.Header.PrevBlock != tip.hash || *actual.Hash() != hash {
		return nil, errDevBTCNativeMUnavailable
	}
	if !newNative && actual != block {
		if err := b.checkDevBTCNativeMStoredProposal(actual, block, allowUnsigned); err != nil {
			return nil, err
		}
	}
	if err := checkBlockSanityForNativeM(actual, b.chainParams.PowLimit, b.timeSource, flags&^BFFastAdd, m); err != nil {
		return nil, err
	}
	slots, err := m.candidates(actual)
	if err != nil || (slottedM != nil && len(slots) != 1) {
		if err == nil {
			err = errDevBTCNativeMUnavailable
		}
		return nil, err
	}
	if m.mode == devETHNativeTMode {
		if len(slots) != 1 {
			return nil, errDevBTCNativeMUnavailable
		}
		b.chainLock.RLock()
		parent, err := b.devETHNativeTCurrentParentLocked(tip)
		b.chainLock.RUnlock()
		if err != nil {
			return nil, err
		}
		slots[0].ethParent = parent
	}
	ctx, cancel := context.WithTimeout(context.Background(), devXAPCombinedPreparationTimeout)
	defer cancel()
	var origins []devBTCNativeMOrigin
	if slottedM != nil {
		origins, err = prepareDevBTCNativeMWithProfile(ctx, source, slots, slottedM)
	} else if pairedF != nil {
		origins, err = pairedF.prepare(ctx, slots)
	} else {
		origins, err = source.prepare(ctx, slots)
	}
	if err != nil || ctx.Err() != nil || len(origins) != len(slots) {
		return nil, errDevBTCNativeMUnavailable
	}
	until, _ := ctx.Deadline()
	result := &devXAPCombinedBlock{
		parent: tip.hash, height: height, hash: hash, validUntil: until,
		nativeM: make(map[uint32]*devBTCNativeMOperation, len(slots)), nativeMRaw: rawOnly,
	}
	for i, slot := range slots {
		r := devBTCNativeMReceipt{origin: origins[i], id: slot.id, block: hash, parent: tip.hash, height: height,
			slot: slot.slot, mode: slot.mode}
		if !r.matches(slot, result) {
			return nil, errDevBTCNativeMUnavailable
		}
		result.nativeM[slot.slot] = &devBTCNativeMOperation{receipt: r, output: slot.output}
	}
	// Set only after every operation has matched the prepared evidence.
	result.nativeFPairedSource = pairedF
	return result, nil
}

func dbFetchOwnedDevBTCNativeMBlock(dbTx database.Tx, hash *chainhash.Hash) (*btcutil.Block, error) {
	raw, err := dbTx.FetchBlock(hash)
	if err != nil {
		return nil, err
	}
	return btcutil.NewBlockFromBytes(bytes.Clone(raw))
}

// Only the local template or Bootstrap approval entry can omit the stored
// Bootstrap witness. Network reception must submit the identical full block.
// This is a local comparison only; it is safe to repeat under chainLock.
func (b *BlockChain) checkDevBTCNativeMStoredProposal(stored, proposal *btcutil.Block, allowUnsigned bool) error {
	txs := proposal.MsgBlock().Transactions
	if allowUnsigned && len(txs) != 0 && txs[0] != nil && len(txs[0].TxIn) == 1 &&
		txs[0].TxIn[0] != nil && len(txs[0].TxIn[0].Witness) == 1 {
		if err := b.CheckDevXAPStoredProposal(stored.MsgBlock(), proposal.MsgBlock()); err != nil {
			return errDevBTCNativeMUnavailable
		}
		return nil
	}
	want, wantErr := stored.Bytes()
	got, gotErr := proposal.Bytes()
	if wantErr != nil || gotErr != nil || !bytes.Equal(want, got) {
		return errDevBTCNativeMUnavailable
	}
	return nil
}

// Fence the unlocked source read with the exact raw bytes in the same write
// transaction. If raw-only data appeared after preparation began, never
// silently validate one approval and then leave another in storage.
func dbStoreDevBTCNativeMBlock(dbTx database.Tx, block *btcutil.Block) error {
	have, err := dbTx.HasBlock(block.Hash())
	if err != nil {
		return err
	}
	if !have {
		return dbTx.StoreBlock(block)
	}
	existing, err := dbTx.FetchBlock(block.Hash())
	if err != nil {
		return err
	}
	incoming, err := block.Bytes()
	if err != nil {
		return err
	}
	if !bytes.Equal(existing, incoming) {
		return errDevBTCNativeMUnavailable
	}
	return nil
}

// Live admission always rebinds private evidence under chainLock to the exact
// parent and still-current operation. Cold replay uses a separate reader and
// can never use this as admission authority.
func (b *BlockChain) checkDevXAPPlanBinding(node *blockNode, block *btcutil.Block, p *devXAPCombinedBlock) error {
	if b.DevETHNativeTRegistrationEnabled() {
		if err := b.checkDevETHNativeTPlanPhaseLocked(node, block, p); err != nil {
			return err
		}
	}
	if !p.hasNativeM() {
		if p != nil && p.nativeFPairedSource != nil {
			return errDevBTCNativeFManifestLiveUnavailable
		}
		if hasNativeXAPBlockTxs(block.MsgBlock()) {
			if b.devBTCNativeM == nil {
				return errDevBTCNativeMDisabled
			}
			return errDevBTCNativeMUnavailable
		}
		return b.checkDevXAPCombinedBinding(node, block, p)
	}
	m := b.devBTCNativeM
	var pairedF *devBTCNativeFPairedSource
	if m != nil {
		var err error
		pairedF, err = m.requireDevBTCNativeFPairedSource(m.source)
		if err != nil {
			return err
		}
	}
	if p.nativeFPairedSource != pairedF {
		return errDevBTCNativeFManifestLiveUnavailable
	}
	raw := block.MsgBlock()
	if m == nil || len(p.bySlot) != 0 || !p.fresh() || node == nil || node.parent == nil ||
		node.parent != b.bestChain.Tip() || node.parent.hash != p.parent ||
		node.hash != p.hash || node.height != p.height || block.Height() != p.height ||
		p.height < m.firstHeight || !b.chainParams.POSV2Active(p.height) ||
		raw.Header.PrevBlock != p.parent || raw.BlockHash() != p.hash || *block.Hash() != p.hash {
		return errDevBTCNativeMUnavailable
	}
	if retry := p.nativeMRawRetry(); retry != nil && retry != block {
		// A raw-only retry can acquire its index node while source work is
		// in flight. The indexed path may reload a new Block wrapper, but
		// it must be for the same already approved bytes.
		want, wantErr := retry.Bytes()
		got, gotErr := block.Bytes()
		if wantErr != nil || gotErr != nil || !bytes.Equal(want, got) {
			return errDevBTCNativeMUnavailable
		}
	}
	slots, err := m.candidates(block)
	if err != nil || len(slots) != len(p.nativeM) {
		return errDevBTCNativeMUnavailable
	}
	if m.mode == devETHNativeTMode {
		if len(slots) != 1 {
			return errDevBTCNativeMUnavailable
		}
		parent, err := b.devETHNativeTCurrentParentLocked(node.parent)
		op := p.nativeMAt(int(slots[0].slot))
		if err != nil || op == nil || op.receipt.origin.eth == nil || op.receipt.origin.eth.upstream != parent {
			return errDevBTCNativeMUnavailable
		}
	}
	for _, slot := range slots {
		if op := p.nativeM[slot.slot]; op == nil || !op.receipt.matches(slot, p) {
			return errDevBTCNativeMUnavailable
		}
	}
	return nil
}
