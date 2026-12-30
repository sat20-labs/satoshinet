//go:build xap_demo && xap_plan_chain && xap_account_regtest && !xap_testnet

package main

import (
	l1 "github.com/sat20-labs/indexer/common"
	sn "github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/contract"
	fw "github.com/sat20-labs/satoshinet/contract/framework"
	"github.com/sat20-labs/satoshinet/contract/node"
	"github.com/sat20-labs/satoshinet/indexer/indexer/base"
	"github.com/sat20-labs/satoshinet/wire"
)

func demoContracts(cfg *sn.Config, idx *base.BaseIndexer, bootstrap string) (*node.Services, error) {
	funds := func(a contract.ContractAddress) ([]node.ContractUTXO, error) {
		ids, err := idx.GetUTXOs(a.EncodeAddress())
		if err != nil && err.Error() != "not found" {
			return nil, err
		}
		rows := make([]node.ContractUTXO, 0, len(ids))
		for uid := range ids {
			point, err := idx.GetUtxoByID(uid)
			if err != nil {
				return nil, err
			}
			op, err := wire.NewOutPointFromString(point)
			if err != nil {
				return nil, err
			}
			info, err := idx.GetUtxoInfo(point)
			if err != nil {
				return nil, err
			}
			height, _, _ := l1.FromUtxoId(uid)
			rows = append(rows, node.ContractUTXO{OutPoint: *op, Value: info.Value, Assets: info.Assets.Clone(), Height: int64(height)})
		}
		return rows, nil
	}
	resolve := func(script []byte) (string, bool, error) {
		a, err := fw.PreviousOutputAddress(script, cfg.ChainParams)
		return a, err == nil && a != "", err
	}
	return node.NewServices(node.Config{DB: cfg.DB, ChainParams: cfg.ChainParams, GasConfig: node.DefaultGasConfig(), BootstrapAddress: bootstrap,
		TemplateContractUTXOs: funds, EVMContractUTXOs: funds, AgentContractUTXOs: funds,
		TemplateResolveRecipient: resolve, EVMResolveRecipient: resolve, AgentResolveRecipient: resolve,
		AssetPrecision: func(name string) (int, bool) {
			a := wire.NewAssetNameFromString(name)
			if a == nil {
				return 0, false
			}
			v := idx.GetInternalTickerInfo(a)
			if v == nil {
				return 0, false
			}
			return v.Divisibility, true
		}})
}
