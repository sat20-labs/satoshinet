//go:build rpctest

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/stp"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/txcore"
)

const rpctestNativeMEnv = "SATOSHINET_RPCTEST_XAP_NATIVE_M"
const rpctestNativeFEnv = "SATOSHINET_RPCTEST_XAP_NATIVE_F"
const rpctestNativeTEnv = "SATOSHINET_RPCTEST_XAP_NATIVE_T"
const rpctestNativeManifestMaxBytes = 24 << 10

// T may never attach to an M, F or combined controller. An empty knob is
// still an explicit attempt, including one that forgot its paired FD.
func selectRPCTestNativeT() (string, bool, error) {
	raw, config := os.LookupEnv(rpctestNativeTEnv)
	fd, control := os.LookupEnv(nativeTControlEnv)
	if !config && !control {
		return "", false, nil
	}
	if raw == "" || fd != "3" {
		return "", true, fmt.Errorf("%s and %s=3 are required together", rpctestNativeTEnv, nativeTControlEnv)
	}
	for _, other := range [...]string{rpctestNativeMEnv, nativeMControlEnv, rpctestNativeFEnv, nativeFControlEnv, "SATOSHINET_RPCTEST_XAP_COMBINED"} {
		if _, set := os.LookupEnv(other); set {
			return "", true, fmt.Errorf("%s cannot be combined with %s", rpctestNativeTEnv, other)
		}
	}
	return raw, true, nil
}

// Either F knob is an explicit attempt, even with an empty value. Check the
// pair and all competing enrollments before any control FD can be adopted.
func selectRPCTestNativeF() (string, bool, error) {
	raw, config := os.LookupEnv(rpctestNativeFEnv)
	fd, control := os.LookupEnv(nativeFControlEnv)
	if !config && !control {
		return "", false, nil
	}
	if raw == "" || fd != "3" {
		return "", true, fmt.Errorf("%s and %s=3 are required together", rpctestNativeFEnv, nativeFControlEnv)
	}
	for _, other := range [...]string{rpctestNativeMEnv, nativeMControlEnv, "SATOSHINET_RPCTEST_XAP_COMBINED"} {
		if _, set := os.LookupEnv(other); set {
			return "", true, fmt.Errorf("%s cannot be combined with %s", rpctestNativeFEnv, other)
		}
	}
	return raw, true, nil
}

// The local harness can exercise activation without assigning a production
// height or exposing a per-node consensus override in release binaries.
func configurePOSV2TestNetwork(params *chaincfg.Params) error {
	raw := os.Getenv("SATOSHINET_RPCTEST_POS_V2_HEIGHT")
	if raw == "" {
		return nil
	}
	if _, combinedF, _ := selectRPCTestBTCETHFull(params); combinedF {
		return fmt.Errorf("%s requires the stock PoS v2 schedule, not a harness override", rpctestBTCETHFullEnv)
	}
	if _, ethPair, _ := selectRPCTestETHNativeT(); ethPair {
		return fmt.Errorf("%s requires the stock PoS v2 schedule, not a harness override", rpctestETHNativeTEnv)
	}
	if _, transparent, _ := selectRPCTestNativeT(); transparent {
		return fmt.Errorf("%s requires the stock PoS v2 schedule, not a harness override", rpctestNativeTEnv)
	}
	if _, full, _ := selectRPCTestNativeF(); full {
		return fmt.Errorf("%s requires the stock PoS v2 schedule, not a harness override", rpctestNativeFEnv)
	}
	if os.Getenv(rpctestNativeMEnv) != "" {
		return fmt.Errorf("%s requires the stock PoS v2 schedule, not a harness override", rpctestNativeMEnv)
	}
	if params.Name != "testnet" && params.Name != "regtest" {
		return fmt.Errorf("POS v2 harness requires testnet or regtest")
	}
	height, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || height <= 0 {
		return fmt.Errorf("invalid POS v2 harness activation height %q", raw)
	}
	params.POSV2Height = int32(height)
	if params.Name == "testnet" {
		chaincfg.TestNetParams.POSV2Height = int32(height)
	} else {
		chaincfg.RegressionNetParams.POSV2Height = int32(height)
	}
	return nil
}

// Restarted local harness nodes have a wallet already; no terminal is attached.
// This hook exists only in rpctest binaries and never in release builds.
func unlockRPCTestWallet() (bool, error) {
	password := os.Getenv("SATOSHINET_RPCTEST_STP_PASSWORD")
	if password == "" {
		return false, nil
	}
	if (activeNetParams.Name != "testnet" && activeNetParams.Name != "regtest") || os.Getenv("SATOSHINET_RPCTEST_STP_MNEMONIC") == "" {
		return true, fmt.Errorf("test wallet unlock requires local testnet or regtest harness")
	}
	return true, stp.UnlockWallet(password)
}

// This is the existing rpctest child-process environment, not a node setting.
// Normal binaries do not read this value at all.
func devXAPCombinedRPCTestConfig(params *chaincfg.Params) (*blockchain.DevXAPCombinedRegistrationConfig, error) {
	if f, requested, err := selectRPCTestBTCETHFull(params); requested || err != nil {
		return f, err
	}
	const envKey = "SATOSHINET_RPCTEST_XAP_COMBINED"
	raw := os.Getenv(envKey)
	if raw == "" {
		return nil, nil
	}
	if params == nil || params.Net != wire.RegNet {
		return nil, fmt.Errorf("%s requires the isolated RegNet harness", envKey)
	}
	var data struct {
		Socket         string `json:"socket"`
		Instance       string `json:"instance"`
		BitcoinGenesis string `json:"bitcoin_genesis"`
		Universe       string `json:"universe"`
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&data); err != nil || d.Decode(new(any)) != io.EOF {
		return nil, fmt.Errorf("invalid %s fixture configuration", envKey)
	}
	universe, err := hex.DecodeString(data.Universe)
	if err != nil || len(universe) != 32 || hex.EncodeToString(universe) != data.Universe {
		return nil, fmt.Errorf("invalid %s universe", envKey)
	}
	return &blockchain.DevXAPCombinedRegistrationConfig{
		Socket: data.Socket, Instance: data.Instance, BitcoinGenesis: data.BitcoinGenesis,
		Universe: [32]byte(universe),
	}, nil
}

// Authenticate the existing F and M development fixtures before startup
// can adopt a control descriptor or touch chain database state. For M the
// instance manifest identifies the default output slot, not a mode switch.
func devBTCNativeEarlyRPCTestConfig(params *chaincfg.Params, pruned bool) (*blockchain.DevBTCNativeMConfig, error) {
	_, full, err := selectRPCTestNativeF()
	if err != nil {
		return nil, err
	}
	_, nativeM := os.LookupEnv(rpctestNativeMEnv)
	_, controlM := os.LookupEnv(nativeMControlEnv)
	if !full && !nativeM && !controlM {
		return nil, nil
	}
	if params != nil {
		common.CHAIN = params.Name // the existing bootstrap key check uses CHAIN
	}
	return devBTCNativeMRPCTestConfig(params, pruned)
}

// This only provides the private development chain configuration. It does
// not expose an ingress or require a live source during cold startup.
func devBTCNativeMRPCTestConfig(params *chaincfg.Params, pruned bool) (*blockchain.DevBTCNativeMConfig, error) {
	ethRaw, ethPair, err := selectRPCTestETHNativeT()
	if err != nil {
		return nil, err
	}
	transparentRaw, transparent, err := selectRPCTestNativeT()
	if err != nil {
		return nil, err
	}
	fullRaw, full, err := selectRPCTestNativeF()
	if err != nil {
		return nil, err
	}
	envKey, mode := rpctestNativeMEnv, blockchain.DevBTCNativeArrivalM
	raw, nativeM := os.LookupEnv(envKey)
	if full {
		if os.Getenv("SATOSHINET_RPCTEST_POS_V2_HEIGHT") != "" {
			return nil, fmt.Errorf("%s requires the stock PoS v2 schedule, not a harness override", rpctestNativeFEnv)
		}
		envKey, mode, raw = rpctestNativeFEnv, blockchain.DevBTCNativeArrivalF, fullRaw
	}
	if transparent {
		if os.Getenv("SATOSHINET_RPCTEST_POS_V2_HEIGHT") != "" {
			return nil, fmt.Errorf("%s requires the stock PoS v2 schedule, not a harness override", rpctestNativeTEnv)
		}
		envKey, mode, raw = rpctestNativeTEnv, blockchain.DevBTCNativeArrivalT, transparentRaw
	}
	if ethPair {
		if os.Getenv("SATOSHINET_RPCTEST_POS_V2_HEIGHT") != "" {
			return nil, fmt.Errorf("%s requires the stock PoS v2 schedule", rpctestETHNativeTEnv)
		}
		envKey, mode, raw = rpctestETHNativeTEnv, blockchain.DevETHNativeArrivalT, ethRaw
	}
	if envKey == rpctestNativeMEnv {
		_, controlM := os.LookupEnv(nativeMControlEnv)
		if !nativeM && !controlM {
			return nil, nil
		}
		_, combined := os.LookupEnv("SATOSHINET_RPCTEST_XAP_COMBINED")
		if raw == "" || os.Getenv(nativeMControlEnv) != "3" || os.Getenv("SATOSHINET_RPCTEST_POS_V2_HEIGHT") != "" || combined {
			return nil, fmt.Errorf("%s requires the paired FD 3 and unmodified stock PoS v2", envKey)
		}
	} else if raw == "" {
		return nil, nil
	}
	const stockPOSV2Height = 32
	if params == nil || params.Net != wire.RegNet || params.GenesisHash == nil ||
		chaincfg.RegressionNetParams.GenesisHash == nil || *params.GenesisHash != *chaincfg.RegressionNetParams.GenesisHash ||
		params.POSV2Height != stockPOSV2Height || pruned {
		return nil, fmt.Errorf("%s requires unpruned stock RegNet", envKey)
	}
	if !ethPair && os.Getenv("SATOSHINET_RPCTEST_XAP_COMBINED") != "" {
		return nil, fmt.Errorf("%s cannot be combined with SATOSHINET_RPCTEST_XAP_COMBINED", envKey)
	}
	bad := func() (*blockchain.DevBTCNativeMConfig, error) {
		return nil, fmt.Errorf("invalid %s fixture configuration", envKey)
	}
	manifestAllowed := envKey == rpctestNativeFEnv || envKey == rpctestNativeMEnv || ethPair
	manifestEncodedLimit := 0
	if manifestAllowed {
		manifestEncodedLimit = base64.StdEncoding.EncodedLen(rpctestNativeManifestMaxBytes)
	}
	if len(raw) > (4<<10)+manifestEncodedLimit {
		return bad()
	}
	var data struct {
		Socket                string  `json:"socket"`
		Instance              string  `json:"instance"`
		BitcoinGenesis        string  `json:"bitcoin_genesis"`
		Universe              string  `json:"universe"`
		BootstrapPubKey       string  `json:"bootstrap_pubkey"`
		EthereumGenesis       string  `json:"ethereum_genesis,omitempty"`
		EthereumSourceGenesis string  `json:"ethereum_source_genesis,omitempty"`
		InstanceManifest      *string `json:"instance_manifest,omitempty"`
		IndexerEndpoint       string  `json:"indexer_endpoint,omitempty"`
		SemiParameters        string  `json:"semi_parameters,omitempty"`
		FullParameters        string  `json:"full_parameters,omitempty"`
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&data); err != nil || d.Decode(new(any)) != io.EOF {
		return bad()
	}
	canonical, err := json.Marshal(data)
	if err != nil || string(canonical) != raw {
		return bad() // no duplicate, reordered or differently spelled fields
	}
	validID := func(text string) bool {
		h, err := chainhash.NewHashFromStr(text)
		return err == nil && *h != (chainhash.Hash{}) && h.String() == text
	}
	validSocket := filepath.IsAbs(data.Socket) && filepath.Clean(data.Socket) == data.Socket && filepath.Dir(data.Socket) != data.Socket
	if !ethPair && !validSocket || ethPair && (data.Socket != "" || data.IndexerEndpoint == "") ||
		!validID(data.Instance) || !validID(data.BitcoinGenesis) || !validID(data.Universe) ||
		data.EthereumGenesis != "" && (!transparent || !validID(data.EthereumGenesis)) ||
		ethPair && !validID(data.EthereumSourceGenesis) || !ethPair && data.EthereumSourceGenesis != "" {
		return bad()
	}
	universe, err := hex.DecodeString(data.Universe)
	if err != nil || len(universe) != 32 {
		return bad()
	}
	public, err := hex.DecodeString(data.BootstrapPubKey)
	var bootstrap btcec.SerializedKey
	if err != nil || len(public) != len(bootstrap) || (public[0] != 2 && public[0] != 3) ||
		hex.EncodeToString(public) != data.BootstrapPubKey || data.BootstrapPubKey != common.GetBootstrapPubKey() {
		return bad()
	}
	copy(bootstrap[:], public)
	if _, err := bootstrap.ToPubKey(); err != nil {
		return bad()
	}
	profile := &blockchain.DevBTCNativeMConfig{
		Socket: data.Socket, Instance: data.Instance, BitcoinGenesis: data.BitcoinGenesis, IndexerEndpoint: data.IndexerEndpoint,
		EthereumGenesis: data.EthereumGenesis, EthereumSourceGenesis: data.EthereumSourceGenesis,
		Universe: [32]byte(universe), TxVersion: wire.TxVersion, FirstHeight: stockPOSV2Height, ArrivalMode: mode,
	}
	if data.SemiParameters != "" && (envKey != rpctestNativeMEnv && !ethPair || data.IndexerEndpoint == "" ||
		!filepath.IsAbs(data.SemiParameters) || filepath.Clean(data.SemiParameters) != data.SemiParameters) {
		return bad()
	}
	if data.FullParameters != "" && (envKey != rpctestNativeFEnv && !ethPair || data.IndexerEndpoint == "" || !filepath.IsAbs(data.FullParameters) || filepath.Clean(data.FullParameters) != data.FullParameters) {
		return bad()
	}
	if data.InstanceManifest == nil {
		if manifestAllowed && (!ethPair || data.SemiParameters != "" || data.FullParameters != "") {
			return nil, fmt.Errorf("%s is missing the XAP instance manifest needed to authenticate the ChainSlot", envKey)
		}
		if len(raw) > 4<<10 {
			return bad()
		}
		return profile, nil
	}
	encoded := *data.InstanceManifest
	if !manifestAllowed || len(encoded) == 0 || len(encoded) > manifestEncodedLimit {
		return bad()
	}
	manifest, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(manifest) == 0 || len(manifest) > rpctestNativeManifestMaxBytes ||
		base64.StdEncoding.EncodeToString(manifest) != encoded {
		return bad()
	}
	if envKey == rpctestNativeMEnv {
		profile, err = profile.WithVerifiedRPCTestNativeMRuntimeManifest(manifest, params)
	} else {
		profile, err = profile.WithVerifiedRPCTestNativeFManifest(manifest, params)
	}
	if err != nil {
		return nil, fmt.Errorf("invalid %s instance_manifest: %w", envKey, err)
	}
	if data.SemiParameters != "" {
		if _, _, pinErr := profile.DevETHSemiMovePin(); ethPair && pinErr == nil {
			profile.SemiVerifiers, err = loadRPCTestETHSemiMove(data.SemiParameters, profile)
		} else {
			profile.SemiVerifiers, err = loadRPCTestNativeSemiVerifiers(data.SemiParameters)
		}
		if err != nil {
			return nil, fmt.Errorf("load native M parameters: %w", err)
		}
	}
	if data.FullParameters != "" {
		if ethPair {
			profile.FullMoveVerifier, err = loadRPCTestETHFullMove(data.FullParameters, profile, txcore.EthereumLocalFullMove)
			profile.FullExtras = make(map[string]*txcore.DevNativeFToFParameters)
			for _, kind := range []txcore.EthereumLocalFullProofKind{
				txcore.EthereumLocalFullSplit, txcore.EthereumLocalFullExit, txcore.SatoshiNetFullSplitExit,
			} {
				if err != nil {
					break
				}
				opt, _ := kind.Option()
				profile.FullExtras[opt.Relation], err = loadRPCTestETHFullMove(data.FullParameters, profile, kind)
			}
			if err == nil {
				profile.FullCreate, err = loadRPCTestNativeCreate(data.FullParameters, profile, txcore.SatoshiNetLocalTToF)
			}
			if err == nil {
				profile.FullCreateM, err = loadRPCTestNativeCreate(data.FullParameters, profile, txcore.SatoshiNetLocalMToF)
			}
			profile.FullConversions = make(map[txcore.EthereumLocalFullProofKind]*txcore.NativeFConversion)
			for _, kind := range []txcore.EthereumLocalFullProofKind{txcore.SatoshiNetLocalFToM, txcore.SatoshiNetLocalFToT, txcore.SatoshiNetLocalFTToMT, txcore.LocalFundedF1, txcore.LocalFundedF2} {
				if err != nil {
					break
				}
				profile.FullConversions[kind], err = loadRPCTestFConversion(data.FullParameters, profile, kind)
			}
		} else {
			profile.FullMoveVerifier, err = loadRPCTestNativeFullVerifier(data.FullParameters)
		}
		if err != nil {
			return nil, fmt.Errorf("load native F parameters: %w", err)
		}
	}
	return profile, nil
}

// Load the existing offline compact parameter manifest, not a second proof
// configuration format. Only its M profiles are needed by this node.
// Their key fingerprints are rebound to the authenticated instance identity
// before the normal admission path can verify any transaction.
func loadRPCTestNativeSemiVerifiers(directory string, baseline ...*txcore.SemiVerifier) (*txcore.SemiVerifiers, error) {
	var manifest struct {
		Version      uint32
		Budget       txcore.Budget
		SemiProfiles []struct {
			Layout txcore.SemiLayout
			Digest [32]byte
		}
	}
	read := func(file string, limit int64) ([]byte, error) {
		f, err := os.Open(filepath.Join(directory, file))
		if err != nil {
			return nil, err
		}
		defer f.Close()
		raw, err := io.ReadAll(io.LimitReader(f, limit+1))
		if err != nil {
			return nil, err
		}
		if len(raw) == 0 || int64(len(raw)) > limit {
			return nil, fmt.Errorf("invalid native proof parameter size")
		}
		return raw, nil
	}
	raw, err := read("compact.gob", 65536)
	if err != nil {
		return nil, err
	}
	d := gob.NewDecoder(bytes.NewReader(raw))
	if err := d.Decode(&manifest); err != nil {
		return nil, err
	}
	if d.Decode(new(any)) != io.EOF || manifest.Version != 2 || len(manifest.SemiProfiles)+len(baseline) == 0 || len(manifest.SemiProfiles) > 128 || manifest.Budget.Bytes > 16<<20 {
		return nil, fmt.Errorf("invalid compact M parameter manifest")
	}
	verifiers := baseline
	for _, p := range manifest.SemiProfiles {
		if err := p.Layout.Validate(manifest.Budget); err != nil {
			return nil, err
		}
		relation := p.Layout.Relation()
		if relation == "" {
			return nil, fmt.Errorf("invalid M relation")
		}
		bundle, err := read(relation+".bin", 64<<20)
		if err != nil {
			return nil, err
		}
		v, err := txcore.LoadSemiDevelopment(p.Layout, manifest.Budget, bundle, p.Digest)
		if err != nil {
			return nil, err
		}
		verifiers = append(verifiers, v)
	}
	return txcore.NewSemiVerifiers(verifiers...)
}

// Reuse the existing compact parameter manifest. Only the enrolled F move
// relation is loaded at startup; the blockchain constructor checks its
// verification fingerprint against the authenticated instance manifest.
func loadRPCTestNativeFullVerifier(directory string) (*txcore.DevNativeFToFParameters, error) {
	var manifest struct {
		Version            uint32
		Budget             txcore.Budget
		FullNativeProfiles []struct {
			Relation  string
			Shape     txcore.Shape
			FullIndex int
			Digest    [32]byte
		}
	}
	read := func(file string, limit int64) ([]byte, error) {
		f, err := os.Open(filepath.Join(directory, file))
		if err != nil {
			return nil, err
		}
		defer f.Close()
		raw, err := io.ReadAll(io.LimitReader(f, limit+1))
		if err != nil {
			return nil, err
		}
		if len(raw) == 0 || int64(len(raw)) > limit {
			return nil, fmt.Errorf("invalid native F parameter size")
		}
		return raw, nil
	}
	raw, err := read("compact.gob", 65536)
	if err != nil {
		return nil, err
	}
	d := gob.NewDecoder(bytes.NewReader(raw))
	if err := d.Decode(&manifest); err != nil {
		return nil, err
	}
	if d.Decode(new(any)) != io.EOF || manifest.Version != 2 || len(manifest.FullNativeProfiles) == 0 || len(manifest.FullNativeProfiles) > 128 || manifest.Budget.Bytes > 16<<20 {
		return nil, fmt.Errorf("invalid compact F parameter manifest")
	}
	var result *txcore.DevNativeFToFParameters
	for _, p := range manifest.FullNativeProfiles {
		if !strings.HasPrefix(p.Relation, txcore.FullNativeMoveRelationPrefix) {
			continue
		}
		if result != nil || filepath.Base(p.Relation) != p.Relation {
			return nil, fmt.Errorf("ambiguous native F move relation")
		}
		bundle, err := read(p.Relation+".bin", 64<<20)
		if err != nil {
			return nil, err
		}
		proof, err := txcore.LoadFullNativeMoveProof(p.Shape, manifest.Budget, bundle, p.Digest)
		if err != nil {
			return nil, err
		}
		if proof.Relation() != p.Relation {
			return nil, fmt.Errorf("native F move relation mismatch")
		}
		pin, err := proof.Fingerprint()
		if err != nil {
			return nil, err
		}
		result, err = txcore.BindDevNativeFToFParameters(proof, pin)
		if err != nil {
			return nil, err
		}
	}
	if result == nil {
		return nil, fmt.Errorf("missing native F move relation")
	}
	return result, nil
}

// Load the relation named by the authenticated instance manifest.
func loadRPCTestETHFullMove(directory string, profile *blockchain.DevBTCNativeMConfig, kind txcore.EthereumLocalFullProofKind) (*txcore.DevNativeFToFParameters, error) {
	opt, _ := kind.Option()
	budget, fingerprint, err := profile.DevETHFullMovePin()
	if err == nil && kind != txcore.EthereumLocalFullMove {
		fingerprint, err = profile.NativeFExtraPin(opt.Relation)
	}
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(directory, opt.Relation+".bin"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	const limit = 64 << 20
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(raw) == 0 || len(raw) > limit {
		return nil, fmt.Errorf("invalid Ethereum F Move parameter size")
	}
	return txcore.NativeFVerifierFromBundle(kind, budget, fingerprint, raw)
}

func loadRPCTestETHSemiMove(directory string, profile *blockchain.DevBTCNativeMConfig) (*txcore.SemiVerifiers, error) {
	budget, pin, err := profile.DevETHSemiMovePin()
	if err != nil {
		return nil, err
	}
	layout := txcore.EthereumSemiLocalMoveLayout()
	f, err := os.Open(filepath.Join(directory, layout.Relation()+".bin"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	const limit = 64 << 20
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(raw) == 0 || len(raw) > limit {
		return nil, fmt.Errorf("invalid Ethereum M Move parameter size")
	}
	v, err := txcore.LoadSemiDevelopment(layout, budget, raw, sha256.Sum256(raw))
	if err != nil {
		return nil, err
	}
	fingerprint, err := v.Fingerprint()
	if err != nil || fingerprint != pin {
		return nil, fmt.Errorf("Ethereum M Move verification key differs from instance")
	}
	return loadRPCTestNativeSemiVerifiers(directory, v)
}

func loadRPCTestNativeCreate(directory string, profile *blockchain.DevBTCNativeMConfig, kind txcore.EthereumLocalFullProofKind) (*txcore.FullNativeCreationProof, error) {
	opt, _ := kind.Option()
	budget, _, err := profile.DevETHFullMovePin()
	if err != nil {
		return nil, err
	}
	pin, err := profile.NativeFExtraPin(opt.Relation)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(directory, opt.Relation+".bin"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	const limit = 64 << 20
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(raw) == 0 || len(raw) > limit {
		return nil, fmt.Errorf("invalid native F creation parameter size")
	}
	var v *txcore.FullNativeCreationProof
	if kind == txcore.SatoshiNetLocalMToF {
		v, err = txcore.LoadNativeMToFProof(budget, raw, sha256.Sum256(raw))
	} else {
		v, err = txcore.LoadFullNativeCreationProof(opt.Shape, 0, budget, raw, sha256.Sum256(raw))
	}
	if err != nil {
		return nil, err
	}
	fp, err := v.Fingerprint()
	if err != nil || fp != pin {
		return nil, fmt.Errorf("native F creation verification key differs from instance")
	}
	return v, nil
}

func loadRPCTestFConversion(directory string, profile *blockchain.DevBTCNativeMConfig, kind txcore.EthereumLocalFullProofKind) (*txcore.NativeFConversion, error) {
	opt, _ := kind.Option()
	budget, _, err := profile.DevETHFullMovePin()
	if err != nil {
		return nil, err
	}
	pin, err := profile.NativeFExtraPin(opt.Relation)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(directory, opt.Relation+".bin"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	const limit = 64 << 20
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(raw) == 0 || len(raw) > limit {
		return nil, fmt.Errorf("invalid native F conversion parameter size")
	}
	v, err := txcore.LoadNativeFConversion(kind, budget, raw, sha256.Sum256(raw))
	if err != nil {
		return nil, err
	}
	fp, err := v.Fingerprint()
	if err != nil || fp != pin {
		return nil, fmt.Errorf("native F conversion verification key differs from instance")
	}
	return v, nil
}
