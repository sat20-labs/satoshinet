package blockchain

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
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

// Receipt discriminator for a source whose signed BTC body is a v2 basket.
// Each actual SatoshiNet output keeps its own T/M/F storage format.
const devBTCBasketMode wire.PrivacyMode = 0x82

// DevBTCNativeMConfig binds one isolated development database to a pure BTC
// arrival profile. The F and T profiles are explicit in-process choices.
type DevBTCNativeMConfig struct {
	Socket                  string
	IndexerEndpoint         string // optional trusted effective indexer for ordinary native spends
	FullExtras              map[string]*txcore.DevNativeFToFParameters
	FullCreate, FullCreateM *txcore.FullNativeCreationProof
	FullConversions         map[txcore.EthereumLocalFullProofKind]*txcore.NativeFConversion
	FullMoveVerifier        *txcore.DevNativeFToFParameters // pinned offline verifier for the supported native F move
	SemiVerifiers           *txcore.SemiVerifiers           // offline provisioned; every key is checked against the instance manifest
	Instance                string
	BitcoinGenesis          string
	// EthereumGenesis opts the stock T fixture into ETH D3 only. An
	// empty pin preserves its existing BTC D3 scope and bytes.
	EthereumGenesis string
	// EthereumSourceGenesis pins the ETH source for native inbound T.
	EthereumSourceGenesis string
	Universe              [32]byte
	TxVersion             int32
	FirstHeight           int32
	ArrivalMode           DevBTCNativeArrivalMode

	// Set only by verifying the pinned F instance manifest. Nil keeps the
	// existing development profile; a verified ChainSlot of zero is valid.
	fManifest *devBTCNativeFVerifiedManifest
	mStorage  *devBTCNativeMStorage // only the explicit rpctest manifest binding sets this
}

// DevETHFullMovePin returns the F2 Move pin already authenticated in the
// configured instance manifest.
func (cfg *DevBTCNativeMConfig) DevETHFullMovePin() (txcore.Budget, [32]byte, error) {
	opt, _ := txcore.EthereumLocalFullMove.Option()
	if cfg == nil || cfg.ArrivalMode != DevETHNativeArrivalT || cfg.fManifest == nil {
		return txcore.Budget{}, [32]byte{}, errDevBTCNativeFManifest
	}
	f := cfg.fManifest
	if f.moveRelation != opt.Relation || f.moveFingerprint == ([32]byte{}) {
		return txcore.Budget{}, [32]byte{}, errDevBTCNativeFManifest
	}
	return txcore.Budget{Bytes: f.budgetBytes, Work: f.budgetWork}, f.moveFingerprint, nil
}

// DevETHSemiMovePin returns the M relation already enrolled for the instance.
func (cfg *DevBTCNativeMConfig) DevETHSemiMovePin() (txcore.Budget, [32]byte, error) {
	if cfg != nil && cfg.ArrivalMode == DevETHNativeArrivalT && cfg.fManifest != nil {
		m := cfg.fManifest
		relation := txcore.EthereumSemiLocalMoveLayout().Relation()
		for _, pin := range m.semiPins {
			if pin.Relation == relation && pin.Fingerprint != ([32]byte{}) {
				return txcore.Budget{Bytes: m.budgetBytes, Work: m.budgetWork}, pin.Fingerprint, nil
			}
		}
	}
	return txcore.Budget{}, [32]byte{}, errDevBTCNativeFManifest
}

// The launcher and context keep only this owned, immutable projection and
// its pin binding, not the manifest bytes or an externally supplied slot.
type devBTCNativeFVerifiedManifest struct {
	policyPin            [32]byte
	instance, btcGenesis string
	universe             [32]byte
	snGenesis            chainhash.Hash
	spendChainSlot       byte
	startHeight          uint64
	budgetBytes          int
	budgetWork           uint64
	moveRelation         string
	moveFingerprint      [32]byte
	namedFullPins        map[string][32]byte
	semiPins             []txcore.SemiVerifierPin
	slots                map[byte]uint32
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
	target                  wire.NativeXAPContext
	version                 int32
	firstHeight             int32
	scope                   chainhash.Hash
	mode                    wire.PrivacyMode
	source                  devBTCNativeMSource
	indexClient             *indexapi.Client
	fullExtras              map[string]*txcore.DevNativeFToFParameters
	fullCreate, fullCreateM *txcore.FullNativeCreationProof
	fullConversions         map[txcore.EthereumLocalFullProofKind]*txcore.NativeFConversion
	fullMoveVerifier        *txcore.DevNativeFToFParameters
	semiVerifiers           *txcore.SemiVerifiers
	instance                string
	btcGenesis              string
	ethGenesis              string
	ethSourceGenesis        string
	fManifest               *devBTCNativeFVerifiedManifest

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
		return nil, fmt.Errorf("native ETH inbound requires an explicit source genesis")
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
		if cfg.mStorage == nil {
			return nil, fmt.Errorf("development BTC native M arrival requires a verified instance slot")
		}
	case DevBTCNativeArrivalF:
		if cfg.fManifest == nil {
			return nil, fmt.Errorf("development BTC native F arrival requires a verified instance slot")
		}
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
			cfg.IndexerEndpoint == "" || cfg.TxVersion != wire.TxVersion {
			return nil, fmt.Errorf("native ETH inbound requires a pinned genesis, native transaction version and XAP Indexer")
		}
		mode, scopeDomain = devETHNativeTMode, "native-eth-t-indexed/v1:"
	default:
		return nil, fmt.Errorf("unsupported development BTC native arrival mode")
	}
	if f := cfg.fManifest; f != nil {
		if (mode != wire.PrivacyModeFull && mode != devETHNativeTMode) || f.instance != cfg.Instance ||
			f.btcGenesis != cfg.BitcoinGenesis || f.universe != cfg.Universe || f.snGenesis != *params.GenesisHash {
			return nil, fmt.Errorf("verified development BTC native F manifest does not match node pins")
		}
		// Instance already commits to the manifest, including its slot.
		// Keep this seal distinct from the legacy F rule.
		if mode == wire.PrivacyModeFull {
			scopeDomain = devBTCNativeFManifestScopeDomain
		}
	}
	var source devBTCNativeMSource
	var err error
	if mode != devETHNativeTMode {
		source, err = openDevBTCNativeMSource(*cfg)
		if err != nil {
			return nil, err
		}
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
	if v := cfg.SemiVerifiers; v != nil {
		if cfg.IndexerEndpoint == "" {
			return nil, fmt.Errorf("native M verifier set requires an authenticated instance and indexer")
		}
		if mode == devETHNativeTMode {
			f := cfg.fManifest
			if f == nil || v.Budget() != (txcore.Budget{Bytes: f.budgetBytes, Work: f.budgetWork}) || !slices.Equal(v.Pins(), f.semiPins) {
				return nil, errDevBTCNativeFManifest
			}
		} else if mode != wire.PrivacyModeSemi || cfg.mStorage == nil {
			return nil, fmt.Errorf("native M verifier set requires an authenticated M instance")
		}
	}
	ctx.semiVerifiers = cfg.SemiVerifiers
	if v := cfg.FullMoveVerifier; v != nil {
		f := cfg.fManifest
		if cfg.IndexerEndpoint == "" || (mode != wire.PrivacyModeFull && mode != devETHNativeTMode) || f == nil || v.Relation() != f.moveRelation ||
			v.Fingerprint() != f.moveFingerprint || v.Budget() != (txcore.Budget{Bytes: f.budgetBytes, Work: f.budgetWork}) {
			return nil, fmt.Errorf("native F verifier requires the pinned instance relation and indexer")
		}
		ctx.fullMoveVerifier = v
		if mode == devETHNativeTMode {
			ctx.fullExtras = make(map[string]*txcore.DevNativeFToFParameters)
			for _, kind := range []txcore.EthereumLocalFullProofKind{
				txcore.EthereumLocalFullSplit, txcore.EthereumLocalFullExit, txcore.SatoshiNetFullSplitExit,
			} {
				opt, _ := kind.Option()
				extra := cfg.FullExtras[opt.Relation]
				if extra == nil || extra.Relation() != opt.Relation || extra.Budget() != v.Budget() || extra.Fingerprint() != f.namedFullPins[opt.Relation] {
					return nil, errDevBTCNativeFManifest
				}
				ctx.fullExtras[opt.Relation] = extra
			}
		}
	}
	for kind, v := range map[txcore.EthereumLocalFullProofKind]*txcore.FullNativeCreationProof{
		txcore.SatoshiNetLocalTToF: cfg.FullCreate, txcore.SatoshiNetLocalMToF: cfg.FullCreateM,
	} {
		if v == nil {
			continue
		}
		opt, _ := kind.Option()
		budget, _, err := cfg.DevETHFullMovePin()
		pin, pinErr := cfg.NativeFExtraPin(opt.Relation)
		fp, fpErr := v.Fingerprint()
		if err != nil || pinErr != nil || fpErr != nil || ctx.fullMoveVerifier == nil ||
			budget != ctx.fullMoveVerifier.Budget() || v.Relation() != opt.Relation || fp != pin {
			return nil, errDevBTCNativeFManifest
		}
	}
	ctx.fullCreate, ctx.fullCreateM = cfg.FullCreate, cfg.FullCreateM
	ctx.fullConversions = make(map[txcore.EthereumLocalFullProofKind]*txcore.NativeFConversion, len(cfg.FullConversions))
	for kind, v := range cfg.FullConversions {
		switch kind {
		case txcore.SatoshiNetLocalFToM, txcore.SatoshiNetLocalFToT, txcore.SatoshiNetLocalFTToMT, txcore.LocalFundedF1, txcore.LocalFundedF2:
		default:
			return nil, errDevBTCNativeFManifest
		}
		if v == nil {
			return nil, errDevBTCNativeFManifest
		}
		opt, _ := kind.Option()
		budget, _, err := cfg.DevETHFullMovePin()
		pin, pinErr := cfg.NativeFExtraPin(opt.Relation)
		fp, fpErr := v.Fingerprint()
		if err != nil || pinErr != nil || fpErr != nil || budget != v.Budget() || v.Relation() != opt.Relation || fp != pin {
			return nil, errDevBTCNativeFManifest
		}
		ctx.fullConversions[kind] = v
	}
	if cfg.IndexerEndpoint != "" {
		ctx.indexClient, err = indexapi.NewClient(cfg.IndexerEndpoint, cfg.Instance, nil)
		if err != nil {
			return nil, err
		}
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
	host, id   chainhash.Hash
	slot       uint32
	mode       wire.PrivacyMode
	raw        []byte        // exact canonical FE; not kept by the operation
	outputs    []*wire.TxOut // owned, never exposed to the source
	btcMixed   bool
	btcIndexed bool
	btcMSlots  map[byte]uint32
	ethParent  devETHNativeTParent // set from local canonical storage before unlocked source reads
}

func (c devBTCNativeMCandidate) receiptMode(o devBTCNativeMOrigin) wire.PrivacyMode {
	if o.basket {
		return devBTCBasketMode
	}
	return c.mode
}

type devBTCNativeMOperation struct {
	receipt devBTCNativeMReceipt
	outputs []*wire.TxOut // cloned and immutable after the whole block is prepared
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
	if slot == 0 || tx == nil || len(tx.TxOut) == 0 || tx.TxOut[0] == nil ||
		len(tx.TxOut) != 1 && !m.indexedETHInbound() {
		return zero, errDevBTCNativeMUnavailable
	}
	var frame *wire.NativeXAPFrame
	var outputs []*wire.TxOut
	var btcMixed bool
	out := tx.TxOut[0]
	mode := m.mode
	host, found := sindexer.DevBTCXAPAscendHint(tx)
	if found && m.indexedBTCInbound() {
		return m.indexedBTCCandidate(tx, slot, host)
	}
	if mode == devETHNativeTMode && (!m.indexedBTCInbound() || !found) {
		host, found = sindexer.DevETHXAPAscendHint(tx)
	} else if mode == devETHNativeTMode && out.SAssets != nil && out.SAssets.Mode == wire.PrivacyModeSemi &&
		m.semiVerifiers != nil && wire.BTCETHD3Start(tx.TxOut) < len(tx.TxOut) {
		mode = wire.PrivacyModeSemi
	} else if mode == devETHNativeTMode && out.SAssets != nil && out.SAssets.Mode == wire.PrivacyModeFull &&
		m.fullMoveVerifier != nil && len(tx.TxOut) == 4 && wire.BTCETHFullD3Start(tx.TxOut) < len(tx.TxOut) {
		mode = wire.PrivacyModeFull
	} else if mode == devETHNativeTMode {
		mode = devBTCNativeTMode
	}
	if !found || host == (chainhash.Hash{}) || !isDevNativeTArrival(mode) && (out.SAssets == nil || out.SAssets.Mode != mode) {
		return zero, errDevBTCNativeMUnavailable
	}
	switch mode {
	case devBTCNativeTMode, devETHNativeTMode:
		if mode == devETHNativeTMode && out.SAssets != nil {
			var f *wire.NativeXAPFrame
			var err error
			switch out.SAssets.Mode {
			case wire.PrivacyModeSemi:
				if m.fManifest == nil {
					return zero, errDevBTCNativeMUnavailable
				}
				f, err = wire.EncodeNativeInboundMBase(tx, m.target, m.version, m.fManifest.spendChainSlot, MaxBlockBaseSize)
			case wire.PrivacyModeFull:
				if m.fManifest == nil || m.fullMoveVerifier == nil {
					return zero, errDevBTCNativeMUnavailable
				}
				var raw bytes.Buffer
				if err := tx.Serialize(&raw); err != nil {
					return zero, errDevBTCNativeMUnavailable
				}
				_, f, err = wire.ParseNativeXAPFullInboundBase(raw.Bytes(), m.target, m.version,
					m.fManifest.spendChainSlot, MaxBlockBaseSize)
			default:
				return zero, errDevBTCNativeMUnavailable
			}
			if err != nil {
				return zero, errDevBTCNativeMUnavailable
			}
			_, btcMixed = nativeAnchorOutputs(tx, mode)
			frame, outputs = f, []*wire.TxOut{cloneNativeXAPPrevious(out)}
			break
		}
		encode := wire.EncodeNativeXAPBTCInboundTBase
		if mode == devETHNativeTMode {
			encode = wire.EncodeNativeXAPETHInboundTBase
		}
		f, err := encode(tx, m.target, m.version, MaxBlockBaseSize)
		if err != nil {
			return zero, errDevBTCNativeMUnavailable
		}
		frame = f
		local, mixed := nativeAnchorOutputs(tx, mode)
		btcMixed = mixed
		outputs = make([]*wire.TxOut, len(local))
		for i, out := range local {
			outputs[i] = cloneNativeXAPPrevious(out)
		}
	case wire.PrivacyModeSemi:
		if m.indexedBTCInbound() && m.mode == devETHNativeTMode {
			if m.fManifest == nil {
				return zero, errDevBTCNativeMUnavailable
			}
			f, err := wire.EncodeNativeInboundMBase(tx, m.target, m.version, m.fManifest.spendChainSlot, MaxBlockBaseSize)
			if err != nil {
				return zero, errDevBTCNativeMUnavailable
			}
			frame = f
			local, _ := nativeAnchorOutputs(tx, mode)
			outputs = make([]*wire.TxOut, len(local))
			for i, out := range local {
				outputs[i] = cloneNativeXAPPrevious(out)
			}
			break
		}
		profile, err := m.nativeMStorageCodec()
		if err != nil {
			return zero, err
		}
		if profile == nil {
			return zero, errDevBTCNativeMUnavailable
		}
		f, err := profile.frames.encode(tx, m.target, m.version, MaxBlockBaseSize)
		if err != nil {
			return zero, errDevBTCNativeMUnavailable
		}
		frame = f
		outputs = []*wire.TxOut{{PkScript: bytes.Clone(out.PkScript), SAssets: out.SAssets.Clone()}}
	case wire.PrivacyModeFull:
		if m.indexedBTCInbound() && m.mode == devETHNativeTMode {
			if m.fManifest == nil {
				return zero, errDevBTCNativeMUnavailable
			}
			f, err := wire.NewNativeBTCMixedFBase(m.target, m.version, tx.TxIn[0].SignatureScript,
				m.fManifest.spendChainSlot, tx.TxOut, MaxBlockBaseSize)
			if err != nil || f.TxID() != tx.TxHash() || f.WitnessID() != tx.WitnessHash() {
				return zero, errDevBTCNativeMUnavailable
			}
			frame = f
			for _, out := range tx.TxOut[:wire.BTCETHFullD3Start(tx.TxOut)] {
				outputs = append(outputs, cloneNativeXAPPrevious(out))
			}
			break
		}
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
		frame, outputs = f, []*wire.TxOut{anchor.Output}
	default:
		return zero, errDevBTCNativeMUnavailable
	}
	r := frame.TxID()
	if r == (chainhash.Hash{}) || r != frame.WitnessID() {
		return zero, errDevBTCNativeMUnavailable
	}
	return devBTCNativeMCandidate{
		host: host, id: r, slot: uint32(slot), mode: mode, raw: frame.FullBytes(), outputs: outputs, btcMixed: btcMixed,
	}, nil
}

func (m *devBTCNativeMContext) indexedBTCCandidate(tx *wire.MsgTx, slot int, host chainhash.Hash) (devBTCNativeMCandidate, error) {
	var zero devBTCNativeMCandidate
	start := wire.BTCAnchorReceiptCount(tx.TxOut)
	var spendSlot byte
	for _, out := range tx.TxOut[:start] {
		if out != nil && out.SAssets != nil {
			if m.fManifest == nil {
				return zero, errDevBTCNativeMUnavailable
			}
			spendSlot = m.fManifest.spendChainSlot
			break
		}
	}
	frame, err := wire.NewNativeBTCBasketAnchor(m.target, m.version, tx.TxIn[0].SignatureScript, spendSlot, tx.TxOut, MaxBlockBaseSize)
	if err != nil || frame.TxID() != tx.TxHash() || frame.TxID() != tx.WitnessHash() || host == (chainhash.Hash{}) {
		return zero, errDevBTCNativeMUnavailable
	}
	// The legacy hint is used only after the accepted origin establishes v1.
	mode := devBTCNativeTMode
	if start > 0 && tx.TxOut[0].SAssets != nil {
		mode = tx.TxOut[0].SAssets.Mode
	}
	outs := make([]*wire.TxOut, start)
	for i, out := range tx.TxOut[:start] {
		outs[i] = cloneNativeXAPPrevious(out)
	}
	return devBTCNativeMCandidate{host: host, id: frame.TxID(), slot: uint32(slot), mode: mode,
		raw: frame.BaseBytes(), outputs: outs, btcIndexed: true}, nil
}

// An authenticated ETH Anchor may end with a BTC marker. Its actual local
// outputs retain their physical indices and the marker has no UTXO effect.
func nativeAnchorOutputs(tx *wire.MsgTx, mode wire.PrivacyMode) ([]*wire.TxOut, bool) {
	outputs := tx.TxOut
	mixed := mode == devETHNativeTMode && len(outputs) > 1 && wire.IsEmptyBTCXAPD3(outputs[len(outputs)-1])
	if mode == devBTCBasketMode {
		outputs = outputs[:wire.BTCAnchorReceiptCount(outputs)]
	} else if mode == devBTCNativeTMode || mode == wire.PrivacyModeSemi {
		outputs = outputs[:wire.BTCETHD3Start(outputs)]
	} else if mode == wire.PrivacyModeFull {
		outputs = outputs[:wire.BTCETHFullD3Start(outputs)]
	} else if mixed {
		outputs = outputs[:len(outputs)-1]
	}
	return outputs, mixed
}

func (m *devBTCNativeMContext) candidates(block *btcutil.Block) ([]devBTCNativeMCandidate, error) {
	raw := block.MsgBlock()
	txs := block.Transactions()
	var result []devBTCNativeMCandidate
	hosts := make(map[[2 + chainhash.HashSize]byte]struct{})
	for i, msg := range raw.Transactions {
		if !msg.IsNativeXAP() {
			if m.indexedETHInbound() && sindexer.IsDevETHBTCCombinedMetadata(msg) {
				continue // independently checked stock receipt
			}
			if sindexer.HasDevXAPCombinedHint(msg) {
				// No legacy ASCEND fallback or mixed development rule.
				return nil, errDevBTCNativeMUnavailable
			}
			continue
		}
		if m.indexedETHInbound() && !IsAnchorTx(msg) {
			continue // ordinary native spends use their own prepared entries
		}
		slot, err := m.candidate(msg, i)
		if err != nil || i >= len(txs) || txs[i].MsgTx() != msg ||
			*txs[i].Hash() != slot.id || *txs[i].WitnessHash() != slot.id {
			return nil, errDevBTCNativeMUnavailable
		}
		key := devNativeArrivalReceiptKey(slot.host, slot.mode)
		if _, duplicate := hosts[key]; duplicate {
			return nil, errDevBTCNativeMUnavailable
		}
		hosts[key] = struct{}{}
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
	// Only ProcessBlock receives a signed block. Templates and local PoS
	// approval must never use incomplete settlement evidence.
	if items, err := b.prepareItems(block.MsgBlock(), !allowUnsigned); items != nil || err != nil {
		return items, err
	}
	m := b.devBTCNativeM
	newNative := hasNativeXAPBlockTxs(block.MsgBlock())
	ethBTC := ethBTCMember(block.MsgBlock())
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
	} else if stored == nil && (newNative || pairedCombined || ethBTC) && block.MsgBlock().Header.PrevBlock == tip.hash && tip.height+1 >= m.firstHeight {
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
	// Ordinary transparent spends use the same block admission and commit
	// entry as other transactions. Do not treat them as synthetic Anchors.
	if m.indexedNativeSpendEnabled() && (m.hasIndexedNativeSpendBlock(raw) || m.indexedETHInbound() && (hasNativeXAPBlockTxs(raw) || ethBTCMember(raw))) {
		if actual != block {
			if err := b.checkDevBTCNativeMStoredProposal(actual, block, allowUnsigned); err != nil {
				return nil, err
			}
		}
		plan, err := b.prepareIndexedNativeTransparentBlock(actual, tip, flags)
		if err != nil {
			return nil, err
		}
		plan.nativeMRaw = rawOnly
		return plan, nil
	}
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
	slottedM, err := m.nativeMStorageCodec()
	if err != nil {
		return nil, err
	}
	hash := raw.BlockHash()
	if !m.btcAnchorHeight(height) ||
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
	ctx, cancel := context.WithTimeout(context.Background(), devXAPCombinedPreparationTimeout)
	defer cancel()
	origins, pairedF, err := m.prepareBTCAnchors(ctx, slots)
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
		result.nativeM[slot.slot] = &devBTCNativeMOperation{receipt: r, outputs: slot.outputs}
	}
	// Set only after every operation has matched the prepared evidence.
	result.nativeFPairedSource = pairedF
	return result, nil
}

func (m *devBTCNativeMContext) btcAnchorHeight(height int32) bool {
	return height >= m.firstHeight && (!m.hasDevBTCNativeMStorage() || height == m.firstHeight+1)
}

// Both the pool and a candidate block authenticate the actual signed BTC
// original with the configured profile. An admission never supplies block evidence.
func (m *devBTCNativeMContext) prepareBTCAnchors(ctx context.Context,
	slots []devBTCNativeMCandidate) ([]devBTCNativeMOrigin, *devBTCNativeFPairedSource, error) {
	source := m.source
	pairedF, err := m.requireDevBTCNativeFPairedSource(source)
	if err != nil || source == nil {
		if err == nil {
			err = errDevBTCNativeMUnavailable
		}
		return nil, nil, err
	}
	storage, err := m.nativeMStorageCodec()
	if err != nil {
		return nil, nil, err
	}
	if storage != nil {
		origins, err := prepareDevBTCNativeMWithProfile(ctx, source, slots, storage)
		return origins, nil, err
	}
	origins, err := source.prepare(ctx, slots)
	return origins, pairedF, err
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
	if p.hasItems() || b.plan.hasPlanMember(block.MsgBlock()) {
		return b.checkItems(node, block, p)
	}
	if p.hasNativeSpends() || p.hasNativeM() && b.devBTCNativeM.indexedETHInbound() || p.hasETHBTC() {
		return b.checkIndexedNativeSpendBinding(node, block, p)
	}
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
	for _, slot := range slots {
		if op := p.nativeM[slot.slot]; op == nil || !op.receipt.matches(slot, p) {
			return errDevBTCNativeMUnavailable
		}
	}
	return nil
}

func (cfg *DevBTCNativeMConfig) NativeFExtraPin(name string) ([32]byte, error) {
	if cfg != nil && cfg.ArrivalMode == DevETHNativeArrivalT && cfg.fManifest != nil {
		if fp, ok := cfg.fManifest.namedFullPins[name]; ok && fp != ([32]byte{}) {
			return fp, nil
		}
	}
	return [32]byte{}, errDevBTCNativeFManifest
}
func (m *devBTCNativeMContext) nativeFVerifier(tx *wire.MsgTx) *txcore.DevNativeFToFParameters {
	if m == nil || tx == nil || !tx.IsNativeXAPFullMove() {
		return nil
	}
	kind := txcore.NativeFMoveKind(len(tx.TxOut), sindexer.HasXAPDescendD3Hint(tx))
	if kind == txcore.EthereumLocalFullMove {
		return m.fullMoveVerifier
	}
	opt, _ := kind.Option()
	return m.fullExtras[opt.Relation]
}
