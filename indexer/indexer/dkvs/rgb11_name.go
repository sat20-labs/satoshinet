package dkvs

import (
	"bytes"
	"encoding/hex"
	"strings"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
	"github.com/sat20-labs/satoshinet/wire"
)

const rgb11NamePrefix = "/contract/rgb11-name/"

const (
	RGB11NameClaimSeq = 1
	RGB11NameProofSeq = 2
)

// RGB11NameKey addresses the immutable binding for one complete short ticker.
func RGB11NameKey(ticker string) (string, error) {
	base, suffix, err := splitRGB11Name(ticker)
	if err != nil {
		return "", err
	}
	for i := range len(suffix) {
		if !nativeproof.RGB11NameChar(suffix[i]) {
			return "", ErrInvalidKey
		}
	}
	key := rgb11NamePrefix + base + "/" + hex.EncodeToString([]byte(suffix))
	if _, err := ParseKey(key); err != nil {
		return "", err
	}
	return key, nil
}

func splitRGB11Name(ticker string) (string, string, error) {
	base, suffix, found := strings.Cut(ticker, "@")
	if !found || base == "" || nativeproof.RGB11BaseTicker(base) != base || len(suffix) != nativeproof.RGB11SuffixLen {
		return "", "", ErrInvalidKey
	}
	return base, suffix, nil
}

func RGB11NameTicker(genesisTicker, contractID string) (string, error) {
	name, err := RGB11NameAsset(genesisTicker, contractID, indexer.ASSET_TYPE_FT)
	return name.Ticker, err
}

// RGB11NameAsset returns the shared genesis-derived name after checking that
// its binding can be represented by a registry key.
func RGB11NameAsset(genesisTicker, contractID, assetType string) (indexer.AssetName, error) {
	value, err := RGB11NameValue(contractID)
	if err != nil {
		return indexer.AssetName{}, err
	}
	name := nativeproof.RGB11AssetName(genesisTicker, assetType, [32]byte(value[1:]))
	if _, err := RGB11NameKey(name.Ticker); err != nil {
		return indexer.AssetName{}, err
	}
	return name, nil
}

// The immutable registry value contains only the Contract ID. The ticker and
// its suffix are in the signed key.
func RGB11NameValue(contractID string) ([]byte, error) {
	id, err := hex.DecodeString(contractID)
	if err != nil || len(id) != 32 || contractID != hex.EncodeToString(id) || bytes.Equal(id, make([]byte, 32)) {
		return nil, ErrInvalidRecord
	}
	return append([]byte{1}, id...), nil
}

func VerifyRGB11Name(record *wire.DKVSRecord, ticker string) (string, error) {
	if record == nil || record.Seq != RGB11NameProofSeq {
		return "", ErrInvalidRecord
	}
	return VerifyRGB11NameRecord(record, ticker)
}

// VerifyRGB11NameRecord accepts both phases for registry writes and readback.
func VerifyRGB11NameRecord(record *wire.DKVSRecord, ticker string) (string, error) {
	key, err := RGB11NameKey(ticker)
	if err != nil {
		return "", ErrInvalidRecord
	}
	return verifyRGB11NameKey(record, ticker, key, false)
}

// VerifyStoredRGB11Name verifies proof records under their original signed key.
func VerifyStoredRGB11Name(record *wire.DKVSRecord, ticker string) (string, error) {
	base, suffix, err := splitRGB11Name(ticker)
	if err != nil || record == nil || record.Seq != RGB11NameProofSeq {
		return "", ErrInvalidRecord
	}
	oldKey := rgb11NamePrefix + base + "/" + suffix
	if record.Key == oldKey {
		return verifyRGB11NameKey(record, ticker, oldKey, true)
	}
	return VerifyRGB11Name(record, ticker)
}

func verifyRGB11NameKey(record *wire.DKVSRecord, ticker, key string, legacy bool) (string, error) {
	if record == nil || record.Key != key || len(record.Value) != 33 || record.Value[0] != 1 ||
		hex.EncodeToString(record.PubKey) != indexer.GetCoreNodePubKey() {
		return "", ErrInvalidRecord
	}
	if err := validateContractEnvelope(record); err != nil {
		return "", err
	}
	if err := VerifySignature(record); err != nil {
		return "", err
	}
	id := [32]byte(record.Value[1:])
	if id == ([32]byte{}) {
		return "", ErrInvalidRecord
	}
	base, suffix, _ := strings.Cut(ticker, "@")
	if legacy {
		if suffix != hex.EncodeToString(id[len(id)-nativeproof.RGB11SuffixLen/2:]) {
			return "", ErrInvalidRecord
		}
	} else if nativeproof.RGB11AssetName(base, indexer.ASSET_TYPE_FT, id).Ticker != ticker {
		return "", ErrInvalidRecord
	}
	return hex.EncodeToString(id[:]), nil
}

// RGB11NameFromKey reports the RGB namespace even for an invalid name key.
func RGB11NameFromKey(key string) (string, bool) {
	path, found := strings.CutPrefix(key, rgb11NamePrefix)
	if !found {
		return "", false
	}
	base, suffix, found := strings.Cut(path, "/")
	if !found || len(suffix) != nativeproof.RGB11SuffixLen*2 {
		return "", true
	}
	decoded, err := hex.DecodeString(suffix)
	if err != nil {
		return "", true
	}
	ticker := base + "@" + string(decoded)
	if expected, err := RGB11NameKey(ticker); err != nil || expected != key {
		return "", true
	}
	return ticker, true
}

// StoredRGB11NameFromKey recovers the name of a record already in storage.
// VerifyStoredRGB11Name must still check the original key and signature.
func StoredRGB11NameFromKey(key string) (string, bool) {
	if ticker, reserved := RGB11NameFromKey(key); ticker != "" || !reserved {
		return ticker, ticker != ""
	}
	base, tail, ok := strings.Cut(strings.TrimPrefix(key, rgb11NamePrefix), "/")
	ticker := base + "@" + tail
	if !ok || len(tail) != nativeproof.RGB11SuffixLen {
		return "", false
	}
	decoded, err := hex.DecodeString(tail)
	if err != nil || hex.EncodeToString(decoded) != tail {
		return "", false
	}
	if _, _, err := splitRGB11Name(ticker); err != nil {
		return "", false
	}
	return ticker, true
}
