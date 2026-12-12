package anchortx

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	btcchainhash "github.com/btcsuite/btcd/chaincfg/chainhash"
	btcwire "github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/indexer/share/btclucky"
	"github.com/sat20-labs/satoshinet/httpclient"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

// Each Anchor manager lifetime gets one threshold read. Until the configured
// service returns positive maturity for the same BTC network, Lucky admission
// is unavailable; ordinary Anchor admission and historical replay are not.
type btcLuckyMaturityState struct {
	once  sync.Once
	value atomic.Uint64
	done  chan struct{}
}

// StartBTCLuckyMaturityLookup starts the node's one-time request without
// blocking normal startup. Offline replay only starts the Anchor manager.
func StartBTCLuckyMaturityLookup() <-chan struct{} {
	config, state := anchorManager.anchorConfig, anchorManager.luckyMaturity
	if config == nil || config.ChainParams == nil || state == nil {
		return nil
	}
	state.once.Do(func() {
		client := httpclient.NewIndexerClient(config.IndexerScheme, config.IndexerHost, config.IndexerProxy)
		client.Http = &httpclient.NetClient{Client: &http.Client{Timeout: 10 * time.Second}}
		network := config.ChainParams.Name
		go func() {
			defer close(state.done)
			maturity, sourceNetwork, err := client.GetBTCLuckyMaturity()
			if err != nil {
				log.Warnf("BTC lucky maturity unavailable until restart: %v", err)
				return
			}
			want, wantErr := btclucky.BTCChainParams(network)
			got, gotErr := btclucky.BTCChainParams(sourceNetwork)
			if strings.TrimSpace(sourceNetwork) == "" || wantErr != nil || gotErr != nil || want.Net != got.Net {
				log.Warnf("BTC lucky maturity unavailable until restart: indexer network %q does not match %q", sourceNetwork, network)
				return
			}
			state.value.Store(maturity)
		}()
	})
	return state.done
}

// The verified invoice signer is signer, not necessarily the first key in the
// multisig script. Only a canonical Core/Bootstrap channel owns Lucky funding.
func btcLuckyCore(witness, signer, peer []byte, isCoreNode func([]byte) bool) []byte {
	bootstrap := GetBootstrapPubKey()
	if len(bootstrap) == 0 {
		return nil
	}
	var core []byte
	switch {
	case bytes.Equal(peer, bootstrap) && !bytes.Equal(signer, bootstrap):
		core = signer // The caller already verified Core membership.
	case bytes.Equal(signer, bootstrap) && !bytes.Equal(peer, bootstrap) && isCoreNode(peer):
		core = peer
	default:
		return nil
	}
	canonical, err := GenMultiSigScript(core, bootstrap)
	if err != nil || !bytes.Equal(canonical, witness) {
		return nil
	}
	return core
}

func parseBTCLuckyFunding(outpoint string) (string, int, error) {
	id, vout, err := indexer.ParseUtxo(outpoint)
	if err != nil {
		return "", 0, err
	}
	hash, err := btcchainhash.NewHashFromStr(id)
	if err != nil || id != hash.String() || vout < 0 || uint64(vout) > uint64(^uint32(0)) ||
		id+":"+strconv.Itoa(vout) != outpoint {
		return "", 0, fmt.Errorf("invalid BTC lucky funding outpoint")
	}
	return id, vout, nil
}

// checkBTCLuckyAnchor validates the deterministic settlement shape even when
// replaying an old SatoshiNet block. At live admission, the configured Bitcoin
// fact provider additionally verifies the signed Core's assertions before a
// reward (or any ordinary public Anchor) can enter the mempool.
func checkBTCLuckyAnchor(locked *AnchorInfo, pkScript, signer, peer []byte,
	outputs []*wire.TxOut, marker *sindexer.BTCLuckyMetadata, current, native, knownNonCoinbase bool,
	isCoreNode func([]byte) bool) error {
	// An unmarked native Anchor checks the same public funding after its
	// native proof authenticates the source, without a second remote read.
	if marker == nil && (!current || knownNonCoinbase || native) {
		return nil
	}
	core := btcLuckyCore(locked.WitnessScript, signer, peer, isCoreNode)
	if marker == nil && core == nil {
		return nil
	}
	if marker != nil {
		if core == nil || !bytes.Equal(core, signer) || native || len(locked.TxAssets) != 0 {
			return fmt.Errorf("BTC lucky Anchor requires the public channel's Core signature and plain sats")
		}
		if err := checkBTCLuckyPayouts(locked.Value, core, outputs); err != nil {
			return err
		}
	}
	id, vout, err := parseBTCLuckyFunding(locked.Utxo)
	if err != nil {
		return err
	}
	if marker != nil && vout != 0 {
		return fmt.Errorf("BTC lucky Anchor must bind reward vout zero")
	}
	if !current {
		// A confirmed payout is Core-attested just like other historical
		// Anchors. Neither present-day Bitcoin spend state nor its tip is
		// a valid input to deterministic SatoshiNet replay.
		return nil
	}

	config := anchorManager.anchorConfig
	client := httpclient.NewIndexerClient(config.IndexerScheme, config.IndexerHost, config.IndexerProxy)
	if marker == nil {
		result, err := client.GetBitcoinRawTx(id)
		if err != nil {
			return fmt.Errorf("read BTC public channel Anchor source: %w", err)
		}
		miner, _, err := btcLuckySourceReward(id, result.RawTx, pkScript)
		if err != nil {
			return err
		}
		if miner != nil {
			return fmt.Errorf("BTC lucky reward must use the public settlement Anchor")
		}
		return nil
	}
	return checkBTCLuckySettlementEvidence(client, locked, pkScript, outputs[0].PkScript, id, marker)
}

func btcLuckySourceReward(id, rawHex string, pkScript []byte) ([]byte, int64, error) {
	raw, err := hex.DecodeString(rawHex)
	if err != nil {
		return nil, 0, fmt.Errorf("invalid BTC public channel Anchor source: %w", err)
	}
	return btcLuckySourceRewardBytes(id, raw, pkScript)
}

func btcLuckySourceRewardBytes(id string, raw, pkScript []byte) ([]byte, int64, error) {
	reader := bytes.NewReader(raw)
	tx := new(btcwire.MsgTx)
	if err := tx.Deserialize(reader); err != nil || reader.Len() != 0 || tx.TxID() != id {
		return nil, 0, fmt.Errorf("BTC public channel Anchor source transaction does not match its outpoint")
	}
	return sindexer.BTCLuckyCoinbaseReward(tx, pkScript)
}

func checkBTCLuckySettlementEvidence(client *httpclient.IndexerClient, locked *AnchorInfo, pkScript, payTo []byte,
	id string, marker *sindexer.BTCLuckyMetadata) error {
	state := anchorManager.luckyMaturity
	if state == nil {
		return fmt.Errorf("BTC lucky maturity is unavailable")
	}
	maturity := state.value.Load()
	if maturity == 0 {
		return fmt.Errorf("BTC lucky maturity is unavailable")
	}
	// The existing indexer endpoint checks spent state before returning a
	// known output. A confirmed block position also excludes unindexed and
	// mempool-only entries. Overlay assets stay on the BTC collateral.
	out, err := client.GetTxUtxoAssets(locked.Utxo)
	if err != nil {
		return fmt.Errorf("read BTC lucky unspent funding: %w", err)
	}
	if out == nil || out.OutPoint != locked.Utxo || out.UtxoId == ^uint64(0) ||
		out.Value != locked.Value || !bytes.Equal(out.PkScript, pkScript) {
		return fmt.Errorf("BTC lucky indexed funding output does not match its outpoint, amount or script")
	}
	indexedHeight, txIndex, vout := indexer.FromUtxoId(out.UtxoId)
	if indexedHeight <= 0 || int64(indexedHeight) != int64(marker.BlockHeight) || txIndex != 0 || vout != 0 {
		return fmt.Errorf("BTC lucky indexed funding is not coinbase vout zero at the expected block height")
	}
	// Read the confirmed origin from bitcoind last. Its verbose transaction
	// reports positive confirmations only on the active Bitcoin chain;
	// the response also contains the actual raw transaction, hash and height.
	source, err := client.GetBitcoinTxEvidence(id)
	if err != nil {
		return fmt.Errorf("read BTC lucky source transaction and status: %w", err)
	}
	wantHash := marker.BlockHash.String()
	if !source.Exists || source.InMempool || !source.Confirmed || source.Confirmations <= 0 ||
		source.BlockHeight != int64(marker.BlockHeight) || source.BlockHash != wantHash {
		return fmt.Errorf("BTC lucky Anchor source does not match its Bitcoin block")
	}
	miner, value, err := btcLuckySourceReward(id, source.RawTx, pkScript)
	if err != nil {
		return err
	}
	if miner == nil || value != locked.Value || !bytes.Equal(miner, payTo) {
		return fmt.Errorf("BTC lucky Anchor does not match the coinbase commitment or amount")
	}
	if uint64(source.Confirmations) < maturity {
		return fmt.Errorf("BTC lucky source is not mature")
	}
	return nil
}

func checkBTCLuckyPayouts(total int64, core []byte, outputs []*wire.TxOut) error {
	if len(outputs) == 0 || outputs[0] == nil {
		return fmt.Errorf("BTC lucky Anchor has no miner payout")
	}
	want, err := sindexer.BTCLuckyPayoutOutputs(total, outputs[0].PkScript, core, GetBootstrapPubKey(), anchorManager.anchorConfig.ChainParams)
	if err != nil {
		return err
	}
	if len(outputs) != len(want)+2 {
		return fmt.Errorf("incorrect BTC lucky Anchor payout or metadata count")
	}
	for i, expected := range want {
		got := outputs[i]
		if got == nil || got.Value != expected.Value || len(got.Assets) != 0 || !bytes.Equal(got.PkScript, expected.PkScript) {
			return fmt.Errorf("incorrect BTC lucky payout at output %d", i)
		}
	}
	hasAscending := false
	for _, output := range outputs[len(want):] {
		op, payload, err := sindexer.ReadDataFromNullDataScript(output.PkScript)
		if err != nil || output.Value != 0 || len(output.Assets) != 0 {
			return fmt.Errorf("invalid BTC lucky Anchor metadata output")
		}
		if op == sindexer.CONTENT_TYPE_BTC_LUCKY {
			// The caller already validated its unique canonical marker.
			continue
		}
		if op != sindexer.CONTENT_TYPE_ASCENDING || hasAscending {
			return fmt.Errorf("unexpected BTC lucky Anchor operation")
		}
		if _, err := sindexer.ValidateAscendingTicker(payload, nil); err != nil {
			return err
		}
		hasAscending = true
	}
	if !hasAscending {
		return fmt.Errorf("BTC lucky Anchor is missing ascending metadata")
	}
	return nil
}
