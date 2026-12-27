package wire

import (
	"bytes"
	"errors"
	"strings"

	"github.com/sat20-labs/xaplib/encryption"
	"github.com/sat20-labs/xaplib/envelope"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// XAP markets share the ordinary template book. The auth frame is part
// of the invoker's signed Param and survives partial fills verbatim.
// Empty means the existing transparent payment to the invoker.
const marketPrefix byte = 0xff

var ErrMarketRoute = errors.New("invalid XAP market payment condition")

func MarketAsset(name string) bool {
	return xwire.NativeCEnabled && (name == xwire.SatName || strings.HasPrefix(name, "xap:f:") && name[6:] != xwire.SatCode && xwire.NativeXAPTickerValid(name[6:]))
}

func ValidMarketRoute(route []byte) bool {
	if !xwire.NativeCEnabled || len(route) != 33 || (route[0] != 'M' && route[0] != 'C') {
		return false
	}
	_, err := encryption.ParsePublicKey(encryption.EdwardsPoseidon2V0, [32]byte(route[1:]))
	return err == nil
}

func PackMarketParam(body, route []byte) ([]byte, error) {
	if len(body) == 0 || body[0] == marketPrefix {
		return nil, ErrMarketRoute
	}
	if len(route) == 0 {
		return bytes.Clone(body), nil
	}
	if !ValidMarketRoute(route) {
		return nil, ErrMarketRoute
	}
	return append(append([]byte{marketPrefix}, route...), body...), nil
}

func SplitMarketParam(param []byte) (body, route []byte, err error) {
	if !xwire.NativeCEnabled || len(param) == 0 || param[0] != marketPrefix {
		return param, nil, nil
	}
	if len(param) <= 34 || param[34] == marketPrefix || !ValidMarketRoute(param[1:34]) {
		return nil, nil, ErrMarketRoute
	}
	return param[34:], param[1:34], nil
}

// A contract result amount is already public. The lock only identifies
// the payout mode, owner and view key. It is never an ordinary spend path.
// The accepted result and its physical vout determine the private coin.
func MarketLock(lock, route []byte) ([]byte, error) {
	if !xwire.IsNativeXAPP2TRScript(lock) || !ValidMarketRoute(route) {
		return nil, ErrMarketRoute
	}
	s := append([]byte{0, 0x63, 67, 'X', 'A'}, route...)
	s = append(s, lock[2:]...)
	return append(s, 0x68, 0), nil
}

func MarketRecipient(script []byte) (lock, route []byte, err error) {
	if !xwire.NativeCEnabled || len(script) < 5 || !bytes.Equal(script[:5], []byte{0, 0x63, 67, 'X', 'A'}) {
		return script, nil, nil
	}
	if len(script) != 72 || script[70] != 0x68 || script[71] != 0 || !ValidMarketRoute(script[5:38]) {
		return nil, nil, ErrMarketRoute
	}
	return append([]byte{0x51, 0x20}, script[38:70]...), script[5:38], nil
}

// Only XAP-enabled development networks use the built-in sat for market fees.
func MarketGasEnabled() bool {
	return xwire.NativeCEnabled && (envelope.PlanNetwork == envelope.Regtest || envelope.PlanNetwork == envelope.Testnet)
}
