package anchortx

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"math"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	btcwire "github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/rgb11/consignment"
	"github.com/sat20-labs/rgb11/strict_types"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
	"github.com/sat20-labs/satoshinet/httpclient"
)

type indexerBitcoinResolver struct{ client *httpclient.IndexerClient }

// nativeAnchorSourceResolver retains the exact mined transaction used by
// nativeproof.Validate. Only this validation's public funding is captured.
type nativeAnchorSourceResolver struct {
	consignment.BitcoinResolver
	source [32]byte
	raw    []byte
}

func captureNativeAnchorSource(resolver consignment.BitcoinResolver, funding string) (*nativeAnchorSourceResolver, error) {
	point, err := btcwire.NewOutPointFromString(funding)
	if err != nil || point.String() != funding {
		return nil, fmt.Errorf("noncanonical native source outpoint")
	}
	return &nativeAnchorSourceResolver{BitcoinResolver: resolver, source: [32]byte(point.Hash)}, nil
}

func (r *nativeAnchorSourceResolver) CheckRGB11ChainNet(value strict_types.Value) error {
	checker, ok := r.BitcoinResolver.(consignment.ChainNetResolver)
	if !ok {
		return consignment.ErrChainNetUnverified
	}
	return checker.CheckRGB11ChainNet(value)
}

func (r *nativeAnchorSourceResolver) ResolveRGB11Witness(txid [32]byte) (consignment.WitnessEvidence, error) {
	evidence, err := r.BitcoinResolver.ResolveRGB11Witness(txid)
	if err == nil && txid == r.source && evidence.State == consignment.WitnessMined {
		// Use the same immutable bytes for the RGB proof and Lucky check.
		evidence.RawTx = bytes.Clone(evidence.RawTx)
		r.raw = evidence.RawTx
	}
	return evidence, err
}

func (r *nativeAnchorSourceResolver) rejectLuckyFunding(pkScript []byte) error {
	if len(r.raw) == 0 {
		return fmt.Errorf("missing verified native Bitcoin funding")
	}
	miner, _, err := btcLuckySourceRewardBytes(chainhash.Hash(r.source).String(), r.raw, pkScript)
	if err != nil {
		return err
	}
	if miner != nil {
		return fmt.Errorf("BTC lucky reward must use the public settlement Anchor")
	}
	return nil
}

func (r *indexerBitcoinResolver) CheckRGB11ChainNet(value strict_types.Value) error {
	if r == nil || r.client == nil {
		return consignment.ErrChainNetUnverified
	}
	header, err := r.client.GetBitcoinBlockHeader(0)
	if err != nil {
		return err
	}
	return nativeproof.CheckBitcoinChainNet(value, header.Hash)
}

func (r *indexerBitcoinResolver) ResolveRGB11Witness(txid [32]byte) (consignment.WitnessEvidence, error) {
	id := chainhash.Hash(txid).String()
	status, err := r.client.GetBitcoinTxStatus(id)
	if err != nil {
		return consignment.WitnessEvidence{}, err
	}
	if !status.Exists {
		return consignment.WitnessEvidence{}, consignment.ErrWitnessUnresolved
	}
	if !status.Confirmed || status.InMempool || status.Confirmations <= 0 || status.BlockHeight <= 0 || status.BlockHeight > math.MaxUint32 {
		return consignment.WitnessEvidence{}, fmt.Errorf("native Bitcoin witness is not mined")
	}
	header, err := r.client.GetBitcoinBlockHeader(uint32(status.BlockHeight))
	if err != nil {
		return consignment.WitnessEvidence{}, err
	}
	if header.Confirmations <= 0 || header.Hash != status.BlockHash {
		return consignment.WitnessEvidence{State: consignment.WitnessArchived}, nil
	}
	result, err := r.client.GetBitcoinRawTx(id)
	if err != nil {
		return consignment.WitnessEvidence{}, err
	}
	raw, err := hex.DecodeString(result.RawTx)
	if err != nil {
		return consignment.WitnessEvidence{}, err
	}
	tx := new(btcwire.MsgTx)
	reader := bytes.NewReader(raw)
	if err := tx.Deserialize(reader); err != nil || reader.Len() != 0 || [32]byte(tx.TxHash()) != txid {
		return consignment.WitnessEvidence{}, consignment.ErrWitnessMismatch
	}
	return consignment.WitnessEvidence{RawTx: raw, State: consignment.WitnessMined,
		BlockHeight: uint32(status.BlockHeight), BlockHash: status.BlockHash}, nil
}

func (r *indexerBitcoinResolver) ResolveRGB11Outpoint(point consignment.Outpoint) (consignment.OutpointEvidence, error) {
	outpoint := btcwire.OutPoint{Hash: chainhash.Hash(point.TxID), Index: point.Vout}
	status, err := r.client.GetBitcoinOutspend(outpoint.String())
	if err != nil {
		return consignment.OutpointEvidence{}, err
	}
	result := consignment.OutpointEvidence{Known: true, Exists: status.Exists, Spent: status.Spent}
	if status.SpendingTx != "" {
		hash, err := chainhash.NewHashFromStr(status.SpendingTx)
		if err != nil || hash.String() != status.SpendingTx || !status.Spent {
			return consignment.OutpointEvidence{}, fmt.Errorf("invalid Bitcoin spending transaction")
		}
		id := [32]byte(*hash)
		result.SpendingTxID = &id
	}
	return result, nil
}
