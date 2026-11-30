package httpclient

import (
	"encoding/json"
	"fmt"

	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
)

// These helpers consume the existing v3 Bitcoin fact APIs. They deliberately
// do not use indexer asset projections for client-side validated protocols.
func (p *IndexerClient) GetBitcoinRawTx(txid string) (*indexerwire.BitcoinRawTx, error) {
	var response indexerwire.BitcoinRawTxResp
	if err := p.bitcoinEvidencePost("/v3/bitcoin/rawtx/batch", indexerwire.BitcoinTxIDsReq{TxIDs: []string{txid}}, &response); err != nil {
		return nil, err
	}
	if response.Code != 0 || len(response.Data) != 1 || response.Data[0] == nil || response.Data[0].TxID != txid || response.Data[0].Error != "" {
		return nil, fmt.Errorf("invalid Bitcoin raw transaction response")
	}
	return response.Data[0], nil
}

func (p *IndexerClient) GetBitcoinTxEvidence(txid string) (*indexerwire.BitcoinTxEvidence, error) {
	var response indexerwire.BitcoinTxEvidenceResp
	if err := p.bitcoinEvidencePost("/v3/bitcoin/tx/evidence/batch", indexerwire.BitcoinTxIDsReq{TxIDs: []string{txid}}, &response); err != nil {
		return nil, err
	}
	if response.Code != 0 || len(response.Data) != 1 || response.Data[0] == nil || response.Data[0].TxID != txid || response.Data[0].Error != "" {
		return nil, fmt.Errorf("invalid Bitcoin transaction evidence response")
	}
	return response.Data[0], nil
}

// GetBTCLuckyMaturity reads the configured threshold without the mining
// template client's display fallback for a missing or zero threshold.
func (p *IndexerClient) GetBTCLuckyMaturity() (uint64, string, error) {
	if p == nil || p.RESTClient == nil || p.Http == nil {
		return 0, "", fmt.Errorf("Bitcoin evidence client is missing")
	}
	raw, err := p.Http.SendGetRequest(p.GetUrl("/btc/lucky/info"))
	if err != nil {
		return 0, "", err
	}
	var response struct {
		indexerwire.BaseResp
		Data struct {
			Service struct {
				CoinbaseMaturity uint64 `json:"coinbaseMaturity"`
				BTCNetwork       string `json:"btcNetwork"`
			} `json:"service"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return 0, "", err
	}
	service := response.Data.Service
	if response.Code != 0 || service.CoinbaseMaturity == 0 || service.BTCNetwork == "" {
		return 0, "", fmt.Errorf("Bitcoin indexer did not supply its network and a positive Lucky maturity")
	}
	return service.CoinbaseMaturity, service.BTCNetwork, nil
}

func (p *IndexerClient) GetBitcoinTxStatus(txid string) (*indexerwire.BitcoinTxStatus, error) {
	var response indexerwire.BitcoinTxStatusResp
	if err := p.bitcoinEvidencePost("/v3/bitcoin/tx/status/batch", indexerwire.BitcoinTxIDsReq{TxIDs: []string{txid}}, &response); err != nil {
		return nil, err
	}
	if response.Code != 0 || len(response.Data) != 1 || response.Data[0] == nil || response.Data[0].TxID != txid || response.Data[0].Error != "" {
		return nil, fmt.Errorf("invalid Bitcoin transaction status response")
	}
	return response.Data[0], nil
}

func (p *IndexerClient) GetBitcoinOutspend(outpoint string) (*indexerwire.BitcoinOutspend, error) {
	var response indexerwire.BitcoinOutspendsResp
	if err := p.bitcoinEvidencePost("/v3/bitcoin/outspends/batch", indexerwire.BitcoinOutpointsReq{Outpoints: []string{outpoint}}, &response); err != nil {
		return nil, err
	}
	if response.Code != 0 || len(response.Data) != 1 || response.Data[0] == nil || response.Data[0].Outpoint != outpoint || response.Data[0].Error != "" {
		return nil, fmt.Errorf("invalid Bitcoin outspend response")
	}
	return response.Data[0], nil
}

func (p *IndexerClient) GetBitcoinBlockHeader(height uint32) (*indexerwire.BitcoinBlockHeader, error) {
	if p == nil || p.RESTClient == nil || p.Http == nil {
		return nil, fmt.Errorf("Bitcoin evidence client is missing")
	}
	raw, err := p.Http.SendGetRequest(p.GetUrl(fmt.Sprintf("/v3/bitcoin/block-header/%d", height)))
	if err != nil {
		return nil, err
	}
	var response indexerwire.BitcoinBlockHeaderResp
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, err
	}
	if response.Code != 0 || response.Data == nil || response.Data.Height != int64(height) {
		return nil, fmt.Errorf("invalid Bitcoin block header response")
	}
	return response.Data, nil
}

func (p *IndexerClient) bitcoinEvidencePost(path string, request, response any) error {
	if p == nil || p.RESTClient == nil || p.Http == nil {
		return fmt.Errorf("Bitcoin evidence client is missing")
	}
	body, err := json.Marshal(request)
	if err != nil {
		return err
	}
	raw, err := p.Http.SendPostRequest(p.GetUrl(path), body)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, response)
}
