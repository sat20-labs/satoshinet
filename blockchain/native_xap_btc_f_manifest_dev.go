//go:build darwin || linux

package blockchain

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"

	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

const (
	// These are the existing Manifest and CompactBinding v2 domains, including
	// both NUL separators. The projected format has no additional header.
	devBTCNativeManifestPrefix         = "XAP-effective-ledger/noteid-v2\x00" + "noteid-instance/v2\x00"
	devBTCNativeManifestMaxSize        = 24 << 10
	devBTCNativeManifestMaxActionBytes = 16 << 20 // indexapi.MaxBytes
	devBTCNativeManifestMaxHosts       = 9
	devBTCNativeManifestMaxRelations   = 128
)

var errDevBTCNativeFManifest = errors.New("invalid or unpinned development BTC native F manifest")

type devBTCNativeManifestProjection struct {
	policyPin       [32]byte
	spendChainSlot  byte
	budgetBytes     int
	budgetWork      uint64
	startHeight     uint64 // SatoshiNet's configured registry start, not PoS activation
	moveRelation    string
	moveFingerprint [32]byte
	namedFullPins   map[string][32]byte
	semiPins        []txcore.SemiVerifierPin
	slots           map[byte]uint32
}

// projectDevBTCNativeFManifest retains the existing F-only role check
// and error contract. The binary Manifest itself has no arrival-mode flag.
func projectDevBTCNativeFManifest(raw []byte, cfg *DevBTCNativeMConfig,
	params *chaincfg.Params) (devBTCNativeManifestProjection, error) {

	if cfg == nil || cfg.EthereumGenesis != "" ||
		cfg.ArrivalMode != DevBTCNativeArrivalF && cfg.ArrivalMode != DevETHNativeArrivalT ||
		(cfg.ArrivalMode == DevETHNativeArrivalT) != (cfg.EthereumSourceGenesis != "") {
		return devBTCNativeManifestProjection{}, errDevBTCNativeFManifest
	}
	projected, ok := projectDevBTCNativeManifest(raw, cfg, params)
	if !ok {
		return devBTCNativeManifestProjection{}, errDevBTCNativeFManifest
	}
	return projected, nil
}

// projectDevBTCNativeManifest verifies and projects the one canonical
// binary Manifest against independent pins. Callers select and enforce their
// arrival profile separately. A successful projection includes real slot
// zero; no value is inferred by narrowing the host's two-byte chain tag.
func projectDevBTCNativeManifest(raw []byte, cfg *DevBTCNativeMConfig,
	params *chaincfg.Params) (devBTCNativeManifestProjection, bool) {

	var zero devBTCNativeManifestProjection
	stockGenesis := chaincfg.RegressionNetParams.GenesisHash
	if len(raw) == 0 || len(raw) > devBTCNativeManifestMaxSize ||
		cfg == nil || !devASCENDID(cfg.Instance) || !devASCENDID(cfg.BitcoinGenesis) ||
		cfg.Universe == ([32]byte{}) || params == nil || params.Net != wire.RegNet ||
		params.GenesisHash == nil || stockGenesis == nil || *params.GenesisHash != *stockGenesis {
		return zero, false
	}
	digest := sha256.Sum256(raw)
	// Instance is raw SHA-256 in lowerhex, never chainhash display order.
	if hex.EncodeToString(digest[:]) != cfg.Instance || !bytes.HasPrefix(raw, []byte(devBTCNativeManifestPrefix)) {
		return zero, false
	}

	r := devBTCNativeManifestReader(raw[len(devBTCNativeManifestPrefix):])
	policy := r.take(32)
	if policy == nil || [32]byte(policy) == ([32]byte{}) {
		return zero, false
	}
	budget, okBudget := r.uvarint()
	work, okWork := r.uvarint()
	version, okVersion := r.uvarint()
	height, okHeight := r.uvarint()
	count, okCount := r.uvarint()
	// Exact indexapi.Binding and asset.TickerRule bounds. These limits also
	// fit the emitter's 256-byte decoded CompactBinding limit.
	if !okBudget || budget < 128 || budget > devBTCNativeManifestMaxActionBytes ||
		!okWork || work == 0 || !okVersion || version != 1 || !okHeight || height > devASCENDMaxHeight ||
		!okCount || count == 0 || count > devBTCNativeManifestMaxHosts {
		return zero, false
	}

	slots := make(map[uint64]byte, int(count))
	var prevSlot byte
	for i := uint64(0); i < count; i++ {
		pair := r.take(3)
		if pair == nil || i != 0 && pair[0] <= prevSlot || pair[1] > 2 || pair[2] > 2 {
			return zero, false
		}
		tag := uint64(binary.BigEndian.Uint16(pair[1:]))
		if _, exists := slots[tag]; exists {
			return zero, false
		}
		slots[tag], prevSlot = pair[0], pair[0]
	}

	if !bytes.Equal(r.take(32), cfg.Universe[:]) {
		return zero, false
	}
	issuer, okIssuer := r.uvarint()
	actionBytes, okActionBytes := r.uvarint()
	hosts, okHosts := r.uvarint()
	if !okIssuer || (issuer != 0 && issuer != devASCENDBTC) || // asset.ValidDeployChain
		!okActionBytes || actionBytes != budget || !okHosts || hosts != count {
		return zero, false
	}

	var result devBTCNativeManifestProjection
	var hasIssuer, hasBTC, hasSN, hasETH bool
	var prevHost uint64
	snGenesis := params.GenesisHash.String()
	for i := uint64(0); i < hosts; i++ {
		tag, okTag := r.uvarint()
		start, okStart := r.uvarint()
		networkLen, okNetworkLen := r.uvarint()
		slot, assigned := slots[tag]
		// Equal counts, assigned tags and strict tag order give a 1:1 binding.
		if !okTag || !assigned || (i != 0 && tag <= prevHost) ||
			!okStart || start > devASCENDMaxHeight || !okNetworkLen || networkLen == 0 || networkLen > 32 {
			return zero, false
		}
		network := r.take(int(networkLen))
		genesis := r.take(64)
		if network == nil || !devBTCNativeManifestLowerHex32(genesis) {
			return zero, false
		}
		// The two selected host rows must match this development network.
		if (tag == devASCENDBTC || tag == devASCENDSN) && string(network) != "regtest" {
			return zero, false
		}
		switch tag {
		case devASCENDBTC:
			if string(genesis) != cfg.BitcoinGenesis {
				return zero, false
			}
			hasBTC = true
		case devASCENDETH:
			if cfg.EthereumSourceGenesis != "" && (string(genesis) != cfg.EthereumSourceGenesis || string(network) != "regtest") {
				return zero, false
			}
			hasETH = true
		case devASCENDSN:
			if string(genesis) != snGenesis {
				return zero, false
			}
			hasSN = true
			result = devBTCNativeManifestProjection{policyPin: [32]byte(policy), spendChainSlot: slot, startHeight: start, budgetBytes: int(budget), budgetWork: work}
		}
		hasIssuer = hasIssuer || tag == issuer
		prevHost = tag
	}
	if !hasIssuer || !hasBTC || !hasSN || cfg.EthereumSourceGenesis != "" && !hasETH || !r.relations(&result) || len(r) != 0 {
		return zero, false
	}
	result.slots = make(map[byte]uint32, len(slots))
	for chain, slot := range slots {
		result.slots[slot] = uint32(chain)
	}
	return result, true
}

type devBTCNativeManifestReader []byte

func (r *devBTCNativeManifestReader) take(n int) []byte {
	if n < 0 || n > len(*r) {
		return nil
	}
	out := (*r)[:n]
	*r = (*r)[n:]
	return out
}

func (r *devBTCNativeManifestReader) uvarint() (uint64, bool) {
	v, n := binary.Uvarint(*r)
	var canonical [binary.MaxVarintLen64]byte
	if n <= 0 || n != binary.PutUvarint(canonical[:], v) {
		return 0, false
	}
	*r = (*r)[n:]
	return v, true
}

func (r *devBTCNativeManifestReader) relations(projected *devBTCNativeManifestProjection) bool {
	count, ok := r.uvarint()
	if !ok || count == 0 || count > devBTCNativeManifestMaxRelations {
		return false
	}
	var prevName []byte
	moves := 0
	split, _ := txcore.EthereumLocalFullSplit.Option()
	exit, _ := txcore.EthereumLocalFullExit.Option()
	splitExit, _ := txcore.SatoshiNetFullSplitExit.Option()
	mixed, _ := txcore.EthereumLocalFullMixed.Option()
	btcMixed, _ := txcore.BitcoinMixedFullExport.Option()
	create, _ := txcore.SatoshiNetLocalTToF.Option()
	createM, _ := txcore.SatoshiNetLocalMToF.Option()
	toM, _ := txcore.SatoshiNetLocalFToM.Option()
	toT, _ := txcore.SatoshiNetLocalFToT.Option()
	mixedConversion, _ := txcore.SatoshiNetLocalFTToMT.Option()
	fundedOne, _ := txcore.LocalFundedF1.Option()
	fundedTwo, _ := txcore.LocalFundedF2.Option()
	projected.namedFullPins = make(map[string][32]byte)
	for i := uint64(0); i < count; i++ {
		n, ok := r.uvarint()
		if !ok || n == 0 || n > 128 {
			return false
		}
		name := r.take(int(n))
		fp := r.take(32)
		if !devBTCNativeManifestRelation(name) || (i != 0 && bytes.Compare(prevName, name) >= 0) ||
			fp == nil { // fingerprint is raw bytes, not display hex
			return false
		}
		if string(name) == split.Relation || string(name) == exit.Relation || string(name) == splitExit.Relation ||
			string(name) == mixed.Relation || string(name) == btcMixed.Relation ||
			string(name) == create.Relation || string(name) == createM.Relation ||
			string(name) == toM.Relation || string(name) == toT.Relation || string(name) == mixedConversion.Relation ||
			string(name) == fundedOne.Relation || string(name) == fundedTwo.Relation {
			projected.namedFullPins[string(name)] = [32]byte(fp)
		} else if bytes.HasPrefix(name, []byte("xap-native-full-move-v1-")) {
			moves++
			if moves == 1 {
				projected.moveRelation, projected.moveFingerprint = string(name), [32]byte(fp)
			} else {
				// The isolated first F sweep has one exact enrolled relation.
				// Do not select arbitrarily if a broader manifest has several.
				projected.moveRelation, projected.moveFingerprint = "", [32]byte{}
			}
		}
		if bytes.HasPrefix(name, []byte(txcore.SemiRelationPrefix)) {
			projected.semiPins = append(projected.semiPins, txcore.SemiVerifierPin{Relation: string(name), Fingerprint: [32]byte(fp)})
		}
		prevName = name
	}
	return true
}

func devBTCNativeManifestRelation(name []byte) bool {
	return indexapi.ValidRelationName(string(name))
}

func devBTCNativeManifestLowerHex32(raw []byte) bool {
	if len(raw) != 64 {
		return false
	}
	for _, c := range raw {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
