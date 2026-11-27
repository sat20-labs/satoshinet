package indexer

import (
	"fmt"
	"strconv"

	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/indexer/indexer"
	"github.com/sat20-labs/satoshinet/indexer/rpcserver"
	shareIndexer "github.com/sat20-labs/satoshinet/indexer/share/indexer"
)

func NewIndexerMgr(dbPath, host, port, user, ps string, enableTls bool, params *chaincfg.Params, interrupt <-chan struct{}) (*indexer.IndexerMgr, error) {
	return newIndexerMgr(dbPath, host, port, user, ps, enableTls, params, interrupt, nil, 0, false)
}

func NewIndexerMgrWithDKVS(dbPath, host, port, user, ps string, enableTls bool, params *chaincfg.Params,
	interrupt <-chan struct{}, dkvs *indexer.DKVSIntegrationConfig, selfCheckHeight int32) (*indexer.IndexerMgr, error) {

	return newIndexerMgr(dbPath, host, port, user, ps, enableTls, params, interrupt, dkvs, selfCheckHeight, false)
}

// NewLoopbackIndexerMgrWithDKVS uses the same asset data path and node RPC
// client settings. Only this indexer's own HTTP listener is confined to the
// local machine.
func NewLoopbackIndexerMgrWithDKVS(dbPath, host, port, user, ps string, enableTls bool, params *chaincfg.Params,
	interrupt <-chan struct{}, dkvs *indexer.DKVSIntegrationConfig, selfCheckHeight int32) (*indexer.IndexerMgr, error) {

	return newIndexerMgr(dbPath, host, port, user, ps, enableTls, params, interrupt, dkvs, selfCheckHeight, true)
}

func newIndexerMgr(dbPath, host, port, user, ps string, enableTls bool, params *chaincfg.Params,
	interrupt <-chan struct{}, dkvs *indexer.DKVSIntegrationConfig, selfCheckHeight int32, loopbackAPI bool) (*indexer.IndexerMgr, error) {

	p, err := strconv.Atoi(port)
	if err != nil {
		return nil, err
	}
	if host == "" {
		host = "127.0.0.1"
	}

	cfg := indexer.Config{
		DataPath:        dbPath,
		SelfCheckHeight: selfCheckHeight,
		RPCCfg: &indexer.RPCConfig{
			Host:      host,
			Port:      p,
			User:      user,
			Password:  ps,
			EnableTls: enableTls,
		},
		DKVS: dkvs,
	}

	indexerMgr := indexer.NewIndexerMgr(&cfg, params, interrupt)
	shareIndexer.InitIndexer(indexerMgr)
	indexerMgr.Init()

	rpc, err := initRpcService(dbPath, p+1, indexerMgr, loopbackAPI)
	if err != nil {
		common.Log.Error(err)
		if closeErr := indexerMgr.Close(); closeErr != nil {
			common.Log.Error(closeErr)
		}
		return nil, err
	}
	indexerMgr.SetRPCShutdown(rpc.Stop)
	return indexerMgr, nil
}

func initRpcService(dbPath string, port int, indexerMgr *indexer.IndexerMgr, loopback bool) (*rpcserver.Rpc, error) {

	host := "0.0.0.0"
	if loopback {
		host = "127.0.0.1"
	}
	addr := fmt.Sprintf("%s:%d", host, port)
	proxy := indexerMgr.GetChainParam().Name

	rpc := rpcserver.NewRpc(indexerMgr)
	err := rpc.Start(addr, proxy, dbPath+"/logs/"+indexerMgr.GetChainParam().Name)
	if err != nil {
		return rpc, err
	}
	common.Log.Info("indexer rpc service started")

	return rpc, nil
}
