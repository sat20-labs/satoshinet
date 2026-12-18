package dkvs

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/sat20-labs/rgb11/baid64"
	"github.com/sat20-labs/rgb11/consensus"
	"github.com/stretchr/testify/require"
)

func TestRGB11NameUsesOfficialContractTail(t *testing.T) {
	cases := []struct {
		genesis string
		tail    [3]byte
		suffix  string
		base    string
		keyTail string
	}{
		{"QAN17T9", [3]byte{0x31, 0x0e, 0x53}, "xDlM", "qan17t9", "78446c4d"},
	}
	for _, c := range cases {
		t.Run(c.genesis, func(t *testing.T) {
			var id consensus.ContractID
			copy(id[len(id)-len(c.tail):], c.tail[:])
			official := id.String()
			if got := official[len(official)-4:]; got != c.suffix {
				t.Fatalf("fixture official tail = %q, want %q", got, c.suffix)
			}
			name, err := RGB11NameAsset(c.genesis, consensus.ID(id).Hex(), "f")
			require.NoError(t, err)
			require.Equal(t, "rgb11:f:"+c.base+"@"+c.suffix, name.String())
			ticker := name.Ticker
			key, err := RGB11NameKey(ticker)
			if err != nil || key != rgb11NamePrefix+c.base+"/"+c.keyTail {
				t.Fatalf("name key = %q, want %q, err = %v", key, rgb11NamePrefix+c.base+"/"+c.keyTail, err)
			}
			if decoded, ok := RGB11NameFromKey(key); !ok || decoded != ticker {
				t.Fatalf("key readback = %q, want %q", decoded, ticker)
			}
		})
	}
}

func fixtureContractTail(t *testing.T, fill, tail string) consensus.ContractID {
	t.Helper()
	codec := base64.NewEncoding(baid64.Alphabet).WithPadding(base64.NoPadding)
	text := strings.Repeat(fill, 43-len(tail)) + tail
	raw, err := codec.Strict().DecodeString(text)
	require.NoError(t, err)
	require.Len(t, raw, 32)
	id := consensus.ContractID(raw)
	require.Equal(t, text, strings.ReplaceAll(strings.TrimPrefix(id.String(), "rgb:"), "-", ""))
	return id
}

func TestRGB11NameFiltersOfficialTail(t *testing.T) {
	for _, tc := range []struct{ tail, name, hexTail string }{
		{"A1_~bE", "pad@A1bE", "41316245"},
		{"WZA1bE", "pad@A1bE", "41316245"},
		{"WZa1bE", "pad@a1bE", "61316245"},
	} {
		t.Run(tc.tail, func(t *testing.T) {
			id := fixtureContractTail(t, "Z", tc.tail)
			name, err := RGB11NameTicker("PAD", consensus.ID(id).Hex())
			require.NoError(t, err)
			require.Equal(t, tc.name, name)
			key, err := RGB11NameKey(name)
			require.NoError(t, err)
			require.Equal(t, rgb11NamePrefix+"pad/"+tc.hexTail, key)
			read, ok := RGB11NameFromKey(key)
			require.True(t, ok)
			require.Equal(t, name, read)
		})
	}
	for _, name := range []string{"pad@_~AE", "pad@bE", "pad@a1bÉ"} {
		_, err := RGB11NameKey(name)
		require.ErrorIs(t, err, ErrInvalidKey)
	}
	sparse := fixtureContractTail(t, "~", "8")
	parsed, err := consensus.ParseContractID(sparse.String())
	require.NoError(t, err)
	require.Equal(t, sparse, parsed)
	_, err = RGB11NameTicker("PAD", consensus.ID(sparse).Hex())
	require.ErrorIs(t, err, ErrInvalidKey)
}
