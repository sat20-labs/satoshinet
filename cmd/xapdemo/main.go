//go:build xap_demo && xap_plan_chain && xap_account_regtest && !xap_testnet

// An isolated, non-peering regtest chain. Reuse the SDK regtest miner's
// single scheduled Bootstrap and the node's normal approval and block checks.
package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	l1 "github.com/sat20-labs/indexer/common"
	indexdb "github.com/sat20-labs/indexer/indexer/db"
	"github.com/sat20-labs/satoshinet/anchortx"
	sn "github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/btcec/ecdsa"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	_ "github.com/sat20-labs/satoshinet/database/ffldb"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/indexer/indexer/base"
	history "github.com/sat20-labs/satoshinet/indexer/indexer/contract"
	"github.com/sat20-labs/satoshinet/mempool"
	"github.com/sat20-labs/satoshinet/mining"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/satoshinet/xaplocal"
	"github.com/sat20-labs/xaplib/chainview"
)

type miner struct {
	mu     sync.RWMutex
	seq    *sncommon.MiningSequenceMgr
	index  *base.BaseIndexer
	key    *btcec.PrivateKey
	pub    string
	height int
	hash   chainhash.Hash
}

func (p *miner) GetSeqMgr() *sncommon.MiningSequenceMgr { return p.seq }
func (p *miner) GetInternalTip() (int, chainhash.Hash, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.height, p.hash, true
}
func (p *miner) InternalTipReady(h int, hash *chainhash.Hash) bool {
	n, id, _ := p.GetInternalTip()
	return hash != nil && h == n && id == *hash
}
func (p *miner) EnsureInternalTip(h int, hash *chainhash.Hash, _ int) error {
	if !p.InternalTipReady(h, hash) {
		return chainview.ErrNotReady
	}
	return nil
}
func (p *miner) WaitForInternalTip(h int, hash *chainhash.Hash, _ <-chan struct{}) error {
	return p.EnsureInternalTip(h, hash, h)
}
func (p *miner) sign(b []byte) ([]byte, error) {
	return ecdsa.Sign(p.key, chainhash.HashB(b)).Serialize(), nil
}
func (p *miner) follow(node *sn.BlockChain, h int32) error {
	b, err := node.BlockByHeight(h)
	if err != nil {
		return err
	}
	params := node.ChainParams()
	msg := b.MsgBlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.height+1 != int(h) || msg.Header.PrevBlock != p.hash {
		return chainview.ErrHistory
	}
	if params.POSV2Active(h) {
		if err := sn.ValidatePOSWitnessCommitment(b, false); err != nil {
			return err
		}
		who, approver, _, err := p.seq.POSMiningInfo(msg.Transactions[0], int(h))
		if err != nil || who != p.pub || approver != p.pub {
			return errors.New("wrong regtest signer")
		}
	}
	if err := p.seq.MoveMiningAddr(int(h), sncommon.GetMiningAddress(msg, params)); err != nil {
		return err
	}
	if err := p.index.SyncPlanBlock(msg, int(h), int(h), node.PlanPrivateInputs); err != nil {
		return err
	}
	p.height, p.hash = int(h), *b.Hash()
	return nil
}

func run(ctx context.Context) error {
	l1.CHAIN = l1.ChainRegtest
	link, err := xaplocal.Open("plan")
	if err != nil {
		return err
	}
	params := chaincfg.RegressionNetParams
	if !anchortx.StartAnchorManager(&anchortx.AnchorConfig{IndexerScheme: "http", IndexerHost: "127.0.0.1:30143", IndexerProxy: "btc/regtest", ChainParams: &params}) {
		return errors.New("L1 not ready")
	}
	defer anchortx.Stop()
	key, err := os.ReadFile("miner.key")
	if err != nil || len(key) != 32 {
		return errors.New("missing regtest key")
	}
	priv, pub := btcec.PrivKeyFromBytes(key)
	clear(key)
	defer priv.Zero()
	p := miner{key: priv, pub: hex.EncodeToString(pub.SerializeCompressed()), seq: sncommon.NewMiningSequenceMgr(&params), hash: *params.GenesisHash}
	if err := p.seq.Init(map[string]*sncommon.CoreNodeInfo{p.pub: sncommon.NewCoreNodeInfo(nil)}, 0, ""); err != nil {
		return err
	}
	open := database.Open
	if _, err := os.Stat("blocks"); os.IsNotExist(err) {
		open = database.Create
	}
	db, err := open("ffldb", "blocks", params.Net)
	if err != nil {
		return err
	}
	defer db.Close()
	reader := link.Reader()
	source := reader.Source(link)
	cfg := &sn.Config{DB: db, ChainParams: &params, TimeSource: sn.NewMedianTime(), SigCache: txscript.NewSigCache(64), AssetIndexReadiness: &p}
	cfg.XAPPlan = source
	// The accepted chain and its spend journal are authoritative. Rebuild
	// the template custody index on every isolated demo startup.
	dir, err := os.MkdirTemp(".", "market-index-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	kv := indexdb.NewKVDBWithCache(dir, 32)
	defer kv.Close()
	p.index = base.NewBaseIndexer(kv, &params, 0, 100)
	p.index.Init()
	p.index.SetBlockCallback(history.NewIndexer(kv, &params).ProcessBlock)
	if err = p.index.SyncBlock(params.GenesisBlock, 0, 0, false); err != nil {
		return err
	}
	// Settlement uses the same regtest recipient as MarketBook.Next.
	// The ephemeral block signing key is independent of that address.
	keyBytes, err := hex.DecodeString(l1.GetBootstrapPubKeyForChain(l1.ChainRegtest))
	if err != nil {
		return err
	}
	bootstrap, err := sncommon.PubKeyBytesToP2TRAddress(keyBytes, &params)
	if err != nil {
		return err
	}
	services, err := demoContracts(cfg, p.index, bootstrap)
	if err != nil {
		return err
	}
	cfg.ContractBlockValidator = services.BlockValidator
	cfg.ContractStateManager = services.ContractStateManager
	node, err := sn.New(cfg)
	if err != nil {
		return err
	}
	defer node.FlushUtxoCache(sn.FlushRequired)
	for h := int32(1); h <= node.BestSnapshot().Height; h++ {
		if err := p.follow(node, h); err != nil {
			return err
		}
	}
	pool := planSatPool(node)
	srv, err := link.Serve(xaplocal.Archive, xaplocal.NativeHandler(node, pool))
	if err != nil {
		return err
	}
	defer srv.Close()
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	go reader.Run(work)
	reward, err := btcutil.DecodeAddress(p.seq.GetCurrentMiningAddr(), &params)
	if err != nil {
		return err
	}
	gen, err := mining.NewPlanTestGenerator(node, pool, p.sign, services.ResultBuilder)
	if err != nil {
		return err
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	log.Print("regtest archive ready at ", p.height)
	for {
		select {
		case <-ctx.Done():
			return nil
		case e := <-srv.Done:
			return e
		case <-tick.C:
		}
		parent := node.BestSnapshot()
		h := parent.Height + 1
		raw, _ := os.ReadFile("native.until")
		want, _ := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 32)
		if pool.Count() == 0 && int64(h) > want {
			continue
		}
		v, err := source.Current()
		if err != nil || v.Parent.Hash != parent.Hash {
			if h <= 2 && time.Now().Unix()%15 == 0 {
				log.Printf("waiting for external view at %d: %v", h, err)
			}
			continue
		}
		if h < 3 && pool.Count() == 0 {
			// One real L1 lock and its native spend, placed before the faucet opens.
			data, err := os.ReadFile(fmt.Sprintf("initial-%d.tx", h))
			if err != nil {
				continue
			}
			var tx wire.MsgTx
			if err := tx.DeserializeBytes(data); err != nil {
				return err
			}
			if h == 1 {
				if _, err := anchortx.CheckAnchorTxValid(&tx, true, false); err != nil {
					return err
				}
			}
			if _, err := pool.ProcessTransaction(btcutil.NewTx(&tx), false, false, 0); err != nil {
				return fmt.Errorf("initial block %d: %w", h, err)
			}
		}
		tmpl, err := gen.NewBlockTemplate(reward)
		if err != nil {
			log.Print("template: ", err)
			continue
		}
		msg := tmpl.Block
		if tmpl.Height != h || h < 3 && len(msg.Transactions) != 2 {
			return errors.New("unexpected bootstrap template")
		}
		if err = node.CheckPlanCandidate(msg); err != nil {
			log.Print("check: ", err)
			continue
		}
		if params.POSV2Active(h) {
			expected := sncommon.POSApprovalMessage(params.Net, h, msg.BlockHash())
			_, err = node.ApprovePOSBlock(msg, p.pub, func(b []byte) ([]byte, error) {
				if !bytes.Equal(expected, b) {
					return nil, chainview.ErrHistory
				}
				return p.sign(b)
			})
		} else {
			var main, orphan bool
			block := btcutil.NewBlock(msg)
			block.SetHeight(h)
			main, orphan, err = node.ProcessBlock(block, sn.BFNone)
			if err == nil && (!main || orphan) {
				return chainview.ErrHistory
			}
		}
		if err != nil {
			if errors.Is(err, chainview.ErrNotReady) {
				continue
			}
			return fmt.Errorf("connect %d: %w", h, err)
		}
		if node.BestSnapshot().Hash != msg.BlockHash() {
			return chainview.ErrHistory
		}
		if err = p.follow(node, h); err != nil {
			return err
		}
		for _, tx := range msg.Transactions[1:] {
			b := btcutil.NewTx(tx)
			pool.RemoveTransaction(b, false)
			pool.RemoveDoubleSpends(b)
		}
		log.Printf("S=%d calls=%d", h, len(msg.Transactions)-1)
	}
}
func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

func planSatPool(node *sn.BlockChain) *mempool.TxPool {
	return mempool.New(&mempool.Config{
		Policy: mempool.Policy{AcceptNonStd: true, MaxTxVersion: 2, DisableRelayPriority: true,
			MaxSigOpCostPerTx: sn.MaxBlockSigOpsCost / 5},
		ChainParams: node.ChainParams(), FetchUtxoView: node.FetchUtxoView, FetchAnchorTx: node.FetchAnchorTx,
		PrepareDevXAPCombined: node.PrepareDevXAPCombinedRelay, PrepareNativeSpend: node.PrepareIndexedNativeSpend,
		BestHeight:     func() int32 { return node.BestSnapshot().Height },
		MedianTimePast: func() time.Time { return node.BestSnapshot().MedianTime },
		CalcSequenceLock: func(tx *btcutil.Tx, view *sn.UtxoViewpoint) (*sn.SequenceLock, error) {
			return node.CalcSequenceLock(tx, view, true)
		},
		IsDeploymentActive: node.IsDeploymentActive, SigCache: txscript.NewSigCache(64), HashCache: txscript.NewHashCache(64),
	})
}
