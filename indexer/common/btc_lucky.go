package common

import (
	"bytes"
	"encoding/binary"
	"fmt"

	btcwire "github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/indexer/share/btclucky"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

const BTCLuckyVersion = 1

// The marker commits only the Bitcoin block identity. The indexed payment
// fields are derived from the signed payouts and never serialized in Script.
type BTCLuckyMetadata struct {
	Version         uint8          `json:"version"`
	BlockHeight     uint32         `json:"btcHeight"`
	BlockHash       chainhash.Hash `json:"btcBlockHash"`
	RewardAddress   string         `json:"rewardAddress,omitempty"`
	MinerRewardSats int64          `json:"minerRewardSats,omitempty"`
}

func (m BTCLuckyMetadata) Script() ([]byte, error) {
	if m.Version != BTCLuckyVersion || m.BlockHeight == 0 || m.BlockHash == (chainhash.Hash{}) {
		return nil, fmt.Errorf("invalid BTC lucky metadata")
	}
	payload := make([]byte, 37)
	payload[0] = m.Version
	binary.LittleEndian.PutUint32(payload[1:5], m.BlockHeight)
	copy(payload[5:], m.BlockHash[:])
	return NullDataScript(CONTENT_TYPE_BTC_LUCKY, payload)
}

// BTCLuckyMetadataFromOutputs recognizes malformed framing as well as valid
// markers. Callers must authenticate the outputs through the anchor invoice.
// Ordinary anchors have no marker; there is no legacy Lucky format.
func BTCLuckyMetadataFromOutputs(outputs []*wire.TxOut) (*BTCLuckyMetadata, error) {
	var result *BTCLuckyMetadata
	for _, out := range outputs {
		if out == nil {
			return nil, fmt.Errorf("nil anchor output")
		}
		tokenizer := txscript.MakeScriptTokenizer(0, out.PkScript)
		if !tokenizer.Next() || tokenizer.Opcode() != txscript.OP_RETURN || !tokenizer.Next() || tokenizer.Opcode() != SAT20_MAGIC_NUMBER ||
			!tokenizer.Next() || len(tokenizer.Data()) > 8 || tokenizer.ExtractInt64() != CONTENT_TYPE_BTC_LUCKY {
			continue
		}
		if result != nil {
			return nil, fmt.Errorf("duplicate BTC lucky marker")
		}
		_, payload, err := ReadDataFromNullDataScript(out.PkScript)
		if err != nil || len(payload) != 37 {
			return nil, fmt.Errorf("malformed BTC lucky marker")
		}
		m := &BTCLuckyMetadata{Version: payload[0], BlockHeight: binary.LittleEndian.Uint32(payload[1:5])}
		copy(m.BlockHash[:], payload[5:])
		canonical, err := m.Script()
		if err != nil || out.Value != 0 || len(out.Assets) != 0 || !bytes.Equal(canonical, out.PkScript) {
			return nil, fmt.Errorf("noncanonical BTC lucky marker")
		}
		result = m
	}
	return result, nil
}

// BTCLuckyPaymentScript decodes a supported receiving address for this SatoshiNet
// network. Mining configuration and history lookup use the same address rules.
func BTCLuckyPaymentScript(address string, params *chaincfg.Params) ([]byte, error) {
	if params == nil {
		return nil, fmt.Errorf("BTC lucky payment network is unavailable")
	}
	addr, err := btcutil.DecodeAddress(address, params)
	if err != nil || !addr.IsForNet(params) {
		return nil, fmt.Errorf("invalid BTC lucky SatoshiNet receiving address")
	}
	script, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return nil, err
	}
	if err := btclucky.ValidateRewardScript(script); err != nil {
		return nil, err
	}
	return script, nil
}

// BTCLuckyPaymentAddress returns the receiving address encoded for this
// SatoshiNet network, even when the same script exists on Bitcoin.
func BTCLuckyPaymentAddress(script []byte, params *chaincfg.Params) (string, error) {
	if params == nil {
		return "", fmt.Errorf("BTC lucky payment network is unavailable")
	}
	if err := btclucky.ValidateRewardScript(script); err != nil {
		return "", err
	}
	_, addresses, _, err := txscript.ExtractPkScriptAddrs(script, params)
	if err != nil || len(addresses) != 1 {
		return "", fmt.Errorf("invalid BTC lucky SatoshiNet payment script")
	}
	return addresses[0].EncodeAddress(), nil
}

// BTCLuckyPayoutOutputs is used by the Core and the receiving node to agree on
// the precise distribution. Calculate and round service shares individually;
// give the miner the remainder and merge equal scripts in first-appearance order.
func BTCLuckyPayoutOutputs(total int64, minerScript, corePubKey, bootstrapPubKey []byte, params *chaincfg.Params) ([]*wire.TxOut, error) {
	if total <= 0 || total > btcutil.MaxSatoshi {
		return nil, fmt.Errorf("invalid BTC lucky reward amount")
	}
	if err := btclucky.ValidateRewardScript(minerScript); err != nil {
		return nil, err
	}
	if params == nil || len(corePubKey) != 33 || len(bootstrapPubKey) != 33 || bytes.Equal(corePubKey, bootstrapPubKey) {
		return nil, fmt.Errorf("invalid BTC lucky Core/Bootstrap payout identities")
	}
	core, err := PubKeyBytesToP2TRAddress(corePubKey, params)
	if err != nil {
		return nil, err
	}
	bootstrap, err := PubKeyBytesToP2TRAddress(bootstrapPubKey, params)
	if err != nil {
		return nil, err
	}
	coreScript, err := BTCLuckyPaymentScript(core, params)
	if err != nil {
		return nil, err
	}
	bootstrapScript, err := BTCLuckyPaymentScript(bootstrap, params)
	if err != nil {
		return nil, err
	}
	coreValue, bootstrapValue := total/10, total/20
	outputs := make([]*wire.TxOut, 0, 3)
	add := func(value int64, script []byte) {
		if value == 0 {
			return
		}
		for _, out := range outputs {
			if bytes.Equal(out.PkScript, script) {
				out.Value += value
				return
			}
		}
		outputs = append(outputs, wire.NewTxOut(value, nil, bytes.Clone(script)))
	}
	add(total-coreValue-bootstrapValue, minerScript)
	add(coreValue, coreScript)
	add(bootstrapValue, bootstrapScript)
	return outputs, nil
}

// BTCLuckyCoinbaseReward checks that a structurally valid Lucky coinbase pays
// the expected Core/Bootstrap public channel. An unrelated transaction returns
// no payout; malformed or misdirected Lucky payments are rejected.
func BTCLuckyCoinbaseReward(tx *btcwire.MsgTx, pkScript []byte) ([]byte, int64, error) {
	minerScript, amount, err := btclucky.VerifyCoinbaseFormat(tx)
	if err != nil || minerScript == nil {
		return nil, 0, err
	}
	if !bytes.Equal(tx.TxOut[0].PkScript, pkScript) {
		return nil, 0, fmt.Errorf("BTC lucky coinbase does not pay the expected public channel at vout zero")
	}
	return minerScript, amount, nil
}

type BTCLuckyBlock struct {
	BTCHeight       uint32 `json:"btcHeight"`
	BTCBlockHash    string `json:"btcBlockHash"`
	FundingUtxo     string `json:"fundingUtxo"`
	RewardSats      int64  `json:"rewardSats"`
	MinerRewardSats int64  `json:"minerRewardSats"`
	ServicePubKey   string `json:"servicePubKey"`
	RewardAddress   string `json:"rewardAddress"`
	L2Height        int    `json:"l2Height"`
	AnchorTxID      string `json:"anchorTxId"`
}

type BTCLuckyBlocks struct {
	IndexedHeight        int             `json:"indexedHeight"`
	Total                int             `json:"total"`
	MinedBlockCount      int             `json:"minedBlockCount"`
	TotalRewardSats      int64           `json:"totalRewardSats"`
	TotalMinerRewardSats int64           `json:"totalMinerRewardSats"`
	Start                int             `json:"start"`
	Limit                int             `json:"limit"`
	Items                []BTCLuckyBlock `json:"items"`
}
