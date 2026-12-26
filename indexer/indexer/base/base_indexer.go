package base

import (
	"encoding/hex"
	"errors"
	"fmt"
	xwire "github.com/sat20-labs/xaplib/wire"
	"reflect"
	"sync"
	"time"

	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/indexer/indexer/stp"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"

	indexer "github.com/sat20-labs/indexer/common"
	db "github.com/sat20-labs/indexer/indexer/db"
)

type UtxoValue struct {
	Utxo    string
	Address *common.ScriptPubKey
	UtxoId  uint64
	Value   int64
}

type BlockProcCallback func(*common.Block)
type UpdateDBCallback func()

type BaseIndexer struct {
	db    indexer.KVDB
	stats *SyncStats // 数据库状态

	// 需要clone的数据
	blockVector    []*common.BlockValueInDB //
	utxoIndex      *common.UTXOIndex
	delUTXOs       []*UtxoValue                           // utxo->address,utxoid
	tickAddressMap map[string]map[string]*indexer.Decimal // ticker->addressId->amount，在某个更新周期中的缓存数据，非全量

	tickInfoMap        map[string]*common.TickerInfo
	addressValueMap    map[string]*indexer.AddressValueV2 // 每个区块处理之前填充所有需要的地址id
	coreNodeMap        map[string]*common.CoreNodeInfo    // pubkey, 不清空
	coreNodeMapUpdated bool
	channelMap         map[string]*common.ChannelInfo // address, 所有通道

	miningAddress string // 排序器的挖矿地址，可能不是当前区块的地址
	lastHeight    int    // 内存数据同步区块
	lastHash      string

	// 不需要复制的数据
	seqMgr           *common.MiningSequenceMgr // 不需要复制到rpc实例
	prevBlockHashMap map[int]string            // 记录过去6个区块hash，判断哪个区块分叉
	////////////

	blocksChan chan *common.Block

	// 配置参数
	periodFlushToDB  int
	keepBlockHistory int
	chaincfgParam    *chaincfg.Params
	maxIndexHeight   int

	blockprocCB BlockProcCallback
	updateDBCB  UpdateDBCallback

	mutex sync.RWMutex // 仅对需要提供给节点实时访问的数据加锁
}

const BLOCK_PREFETCH = 12

func NewBaseIndexer(
	basicDB indexer.KVDB,
	chaincfgParam *chaincfg.Params,
	maxIndexHeight int,
	periodFlushToDB int,
) *BaseIndexer {
	indexer := &BaseIndexer{
		db:               basicDB,
		stats:            &SyncStats{},
		periodFlushToDB:  periodFlushToDB,
		keepBlockHistory: 20,
		blocksChan:       make(chan *common.Block, BLOCK_PREFETCH),
		chaincfgParam:    chaincfgParam,
		maxIndexHeight:   maxIndexHeight,
	}

	return indexer
}

func (b *BaseIndexer) Init() {
	dbver := b.GetBaseDBVer()
	common.Log.Infof("base db version: %s", b.GetBaseDBVer())
	if dbver != "" && dbver != common.BASE_DB_VERSION {
		common.Log.Panicf("DB version inconsistent. DB ver %s, but code base %s", dbver, common.BASE_DB_VERSION)
	}

	b.reset()

	b.coreNodeMap = stp.GetAllCoreNodeFromDB(b.db, b.chaincfgParam)
	b.channelMap = stp.GetAllChannelFromDB(b.db)
	b.seqMgr = common.NewMiningSequenceMgr(b.chaincfgParam)
	err := b.seqMgr.Init(b.coreNodeMap, b.stats.SyncHeight, b.stats.MiningAddr)
	if err != nil {
		common.Log.Panicf("seqMgr init failed, %v", err)
	}
}

func (b *BaseIndexer) SetUpdateDBCallback(cb2 UpdateDBCallback) {
	b.updateDBCB = cb2
}

func (b *BaseIndexer) SetBlockCallback(cb1 BlockProcCallback) {
	b.blockprocCB = cb1
}

func (b *BaseIndexer) reset() {
	b.loadSyncStatsFromDB()

	b.blocksChan = make(chan *common.Block, BLOCK_PREFETCH)

	b.blockVector = make([]*common.BlockValueInDB, 0)
	b.utxoIndex = common.NewUTXOIndex()
	b.delUTXOs = make([]*UtxoValue, 0)

	b.tickAddressMap = make(map[string]map[string]*indexer.Decimal)
	b.tickInfoMap = make(map[string]*common.TickerInfo)
	b.addressValueMap = make(map[string]*indexer.AddressValueV2)
	b.coreNodeMap = make(map[string]*common.CoreNodeInfo)
	b.channelMap = make(map[string]*common.ChannelInfo)
	b.prevBlockHashMap = make(map[int]string)
}

// 只保存UpdateDB需要用的数据
func (b *BaseIndexer) Clone(setStoredFlag bool) *BaseIndexer {
	startTime := time.Now()
	if setStoredFlag {
		b.mutex.Lock()
		defer b.mutex.Unlock()
	} else {
		b.mutex.RLock()
		defer b.mutex.RUnlock()
	}

	newInst := NewBaseIndexer(b.db, b.chaincfgParam, b.maxIndexHeight, b.periodFlushToDB)

	newInst.utxoIndex = common.NewUTXOIndex()
	for key, value := range b.utxoIndex.Index {
		newInst.utxoIndex.Index[key] = cloneOutput(value)
	}
	newInst.delUTXOs = make([]*UtxoValue, len(b.delUTXOs))
	for i, value := range b.delUTXOs {
		newInst.delUTXOs[i] = cloneUtxoValue(value)
	}

	for key, value := range b.utxoIndex.AscendMap {
		newInst.utxoIndex.AscendMap[key] = cloneAscendData(value)
	}
	for key, value := range b.utxoIndex.DescendMap {
		newInst.utxoIndex.DescendMap[key] = cloneDescendData(value)
	}
	for key, value := range b.utxoIndex.ChannelLedgerMap {
		newInst.utxoIndex.ChannelLedgerMap[key] = cloneChannelLedgerEntry(value)
	}
	for key, value := range b.utxoIndex.ChannelStateEventMap {
		newInst.utxoIndex.ChannelStateEventMap[key] = cloneChannelStateEvent(value)
	}
	for key, value := range b.utxoIndex.ReferrerMap {
		newInst.utxoIndex.ReferrerMap[key] = &common.ReferrerInfo{
			Name:      value.Name,
			BindBlock: value.BindBlock,
		}
	}

	newInst.tickAddressMap = make(map[string]map[string]*indexer.Decimal)
	for k, v := range b.tickAddressMap {
		addrmap := make(map[string]*indexer.Decimal)
		for id, amt := range v {
			addrmap[id] = amt.Clone()
		}
		newInst.tickAddressMap[k] = addrmap
	}

	newInst.tickInfoMap = make(map[string]*common.TickerInfo)
	for k, v := range b.tickInfoMap {
		newInst.tickInfoMap[k] = cloneTickerInfo(v)
	}

	newInst.coreNodeMap = make(map[string]*common.CoreNodeInfo)
	for k, v := range b.coreNodeMap {
		newInst.coreNodeMap[k] = v.Clone()
	}
	newInst.coreNodeMapUpdated = b.coreNodeMapUpdated

	newInst.channelMap = make(map[string]*common.ChannelInfo)
	for k, v := range b.channelMap {
		newInst.channelMap[k] = cloneChannelInfo(v)
	}

	newInst.addressValueMap = make(map[string]*indexer.AddressValueV2)
	for key, value := range b.addressValueMap {
		n := indexer.AddressValueV2{
			AddressType: value.AddressType,
			AddressId:   value.AddressId,
			Op:          value.Op,
			Utxos:       make(map[uint64]int64),
		}
		if setStoredFlag {
			// 本次变化由快照接管；后续 live 变化会重新置脏，供 Subtract 区分。
			value.Op = 0
		}
		for id, v := range value.Utxos {
			n.Utxos[id] = v
		}
		newInst.addressValueMap[key] = &n
	}
	newInst.blockVector = make([]*common.BlockValueInDB, len(b.blockVector))
	for i, value := range b.blockVector {
		if value != nil {
			cloned := *value
			newInst.blockVector[i] = &cloned
		}
	}

	newInst.lastHash = b.lastHash
	newInst.lastHeight = b.lastHeight
	newInst.miningAddress = b.miningAddress

	newInst.stats = b.stats.Clone()
	newInst.blockprocCB = b.blockprocCB
	newInst.updateDBCB = b.updateDBCB

	common.Log.Infof("BaseIndexer->clone takes %v", time.Since(startTime))

	return newInst
}

func cloneScriptPubKey(value *common.ScriptPubKey) *common.ScriptPubKey {
	if value == nil {
		return nil
	}
	cloned := *value
	cloned.Addresses = append([]string(nil), value.Addresses...)
	cloned.PkScript = append([]byte(nil), value.PkScript...)
	return &cloned
}

func cloneOutput(value *common.Output) *common.Output {
	if value == nil {
		return nil
	}
	cloned := *value
	cloned.Address = cloneScriptPubKey(value.Address)
	cloned.Assets = value.Assets.Clone()
	return &cloned
}

func cloneUtxoValue(value *UtxoValue) *UtxoValue {
	if value == nil {
		return nil
	}
	cloned := *value
	cloned.Address = cloneScriptPubKey(value.Address)
	return &cloned
}

func cloneAscendData(value *common.AscendData) *common.AscendData {
	if value == nil {
		return nil
	}
	cloned := *value
	cloned.Assets = value.Assets.Clone()
	cloned.Sig = append([]byte(nil), value.Sig...)
	cloned.PubA = append([]byte(nil), value.PubA...)
	cloned.PubB = append([]byte(nil), value.PubB...)
	if value.BTCLucky != nil {
		metadata := *value.BTCLucky
		cloned.BTCLucky = &metadata
	}
	return &cloned
}

func cloneDescendData(value *common.DescendData) *common.DescendData {
	if value == nil {
		return nil
	}
	cloned := *value
	cloned.Assets = value.Assets.Clone()
	cloned.ReturnedChannelOutputs = append([]string(nil), value.ReturnedChannelOutputs...)
	return &cloned
}

func cloneChannelLedgerEntry(value *common.ChannelLedgerEntry) *common.ChannelLedgerEntry {
	if value == nil {
		return nil
	}
	cloned := *value
	cloned.Assets = value.Assets.Clone()
	cloned.L1Outpoints = append([]string(nil), value.L1Outpoints...)
	cloned.ReturnedChannelOutputs = append([]string(nil), value.ReturnedChannelOutputs...)
	return &cloned
}

func cloneChannelStateEvent(value *common.ChannelStateEvent) *common.ChannelStateEvent {
	if value == nil {
		return nil
	}
	cloned := *value
	cloned.PunishTxIds = append([]string(nil), value.PunishTxIds...)
	return &cloned
}

func cloneTickerInfo(value *common.TickerInfo) *common.TickerInfo {
	if value == nil {
		return nil
	}
	cloned := *value
	if value.MaxSupply != nil {
		cloned.MaxSupply = value.MaxSupply.Clone()
	}
	if value.TotalAscendAmt != nil {
		cloned.TotalAscendAmt = value.TotalAscendAmt.Clone()
	}
	if value.TotalDescendAmt != nil {
		cloned.TotalDescendAmt = value.TotalDescendAmt.Clone()
	}
	return &cloned
}

func cloneChannelInfo(value *common.ChannelInfo) *common.ChannelInfo {
	if value == nil {
		return nil
	}
	cloned := *value
	cloned.PubA = append([]byte(nil), value.PubA...)
	cloned.PubB = append([]byte(nil), value.PubB...)
	return &cloned
}

// 在 UpdateDB 用到的数据，这里需要先剪去，这些剪去的数据，当作已经备份到数据库
func (b *BaseIndexer) Subtract(another *BaseIndexer) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	b.subtractLocked(another)
}

// CommitBackup keeps cache refills out of the interval between trimming live
// data and publishing its durable baseline. Other indexers commit separately.
func (b *BaseIndexer) CommitBackup(backup *BaseIndexer) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	b.subtractLocked(backup)
	backup.UpdateDB()
	b.stats.SyncBase = backup.stats.SyncBase
}

func (b *BaseIndexer) subtractLocked(another *BaseIndexer) {
	// These are incremental records, not a lifetime history. Retain changes
	// made after the snapshot; unchanged entries are owned by the committing
	// snapshot and can subsequently be read from DB. A failed write panics.
	for key, value := range another.utxoIndex.AscendMap {
		if reflect.DeepEqual(cloneAscendData(b.utxoIndex.AscendMap[key]), value) {
			delete(b.utxoIndex.AscendMap, key)
		}
	}
	for key, value := range another.utxoIndex.DescendMap {
		if reflect.DeepEqual(cloneDescendData(b.utxoIndex.DescendMap[key]), value) {
			delete(b.utxoIndex.DescendMap, key)
		}
	}
	for key, value := range another.utxoIndex.ChannelLedgerMap {
		if reflect.DeepEqual(cloneChannelLedgerEntry(b.utxoIndex.ChannelLedgerMap[key]), value) {
			delete(b.utxoIndex.ChannelLedgerMap, key)
		}
	}
	for key, value := range another.utxoIndex.ChannelStateEventMap {
		if reflect.DeepEqual(cloneChannelStateEvent(b.utxoIndex.ChannelStateEventMap[key]), value) {
			delete(b.utxoIndex.ChannelStateEventMap, key)
		}
	}
	for key, value := range another.utxoIndex.ReferrerMap {
		if reflect.DeepEqual(b.utxoIndex.ReferrerMap[key], value) {
			delete(b.utxoIndex.ReferrerMap, key)
		}
	}

	// 将已经备份到数据库的数据删除，防止内存中数据增长过快
	for key := range another.utxoIndex.Index {
		delete(b.utxoIndex.Index, key)
	}

	for k := range another.addressValueMap {
		v, ok := b.addressValueMap[k]
		if ok && v.Op == 0 {
			delete(b.addressValueMap, k)
		}
	}
	// for k := range b.tickInfoMap {
	// 	delete(b.tickInfoMap, k)
	// }
	// for k := range b.tickAddressMap {
	// 	delete(b.tickAddressMap, k)
	// }

	l := len(another.delUTXOs)
	//b.delUTXOs = b.delUTXOs[l:] 不会释放前面的内存
	b.delUTXOs = append([]*UtxoValue(nil), b.delUTXOs[l:]...) // 释放前面删除的切片

	l = len(another.blockVector)
	// b.blockVector = b.blockVector[l:]
	b.blockVector = append([]*common.BlockValueInDB(nil), b.blockVector[l:]...)
}

func (b *BaseIndexer) Repair() {

}

// Only call in historical compiling mode, without a pending delayed snapshot.
// Keep the original L2/L1 order: save Base, then call the other indexers.
// 写盘失败必须 panic；修复根因后丢弃损坏的索引 DB，从头同步，不恢复部分提交。
func (b *BaseIndexer) forceUpdateDB() {
	if b.updateDBCB != nil {
		startTime := time.Now()
		b.UpdateDB()
		common.Log.Infof("BaseIndexer.updateBasicDB: cost: %v", time.Since(startTime))
		b.updateDBCB()
		// common.Log.Infof("BaseIndexer.updateOrdxDB: cost: %v", time.Since(startTime))

		common.Log.Infof("forceUpdateDB sync to height %d", b.stats.SyncHeight)
	} //else {
	// 	common.Log.Infof("don't run forceUpdateDB after entering service mode")
	// }
}

func (b *BaseIndexer) prefechAddress() {

	b.db.View(func(txn indexer.ReadBatch) error {
		for _, v := range b.utxoIndex.Index {
			if v.Address.Type == int(txscript.NullDataTy) {
				// 只有OP_RETURN 才不记录
				if v.Value == 0 && len(v.Assets) == 0 {
					continue
				}
			}
			for _, addr := range v.Address.Addresses {
				_, ok := b.addressValueMap[addr]
				if !ok {
					data, err := db.GetAddressDataFromDBTxnV2(txn, addr)
					if err != nil {
						common.Log.Errorf("failed to get address data by address %s: %v", addr, err)
						continue
					}
					b.addressValueMap[addr] = indexer.ToAddressValueV2(data)
				}
			}
		}

		for _, addrmap := range b.tickAddressMap {
			for addr := range addrmap {
				_, ok := b.addressValueMap[addr]
				if !ok {
					data, err := db.GetAddressDataFromDBTxnV2(txn, addr)
					if err != nil {
						common.Log.Errorf("failed to get address data by address %s: %v", addr, err)
						continue
					}
					b.addressValueMap[addr] = indexer.ToAddressValueV2(data)
				}
			}
		}

		return nil
	})
}

func (b *BaseIndexer) UpdateDB() {
	common.Log.Infof("BaseIndexer->updateBasicDB %d start...", b.lastHeight)

	// 拿到所有的addressId
	b.prefechAddress()

	referrers := make([]string, 0)
	for _, name := range b.utxoIndex.ReferrerMap {
		referrers = append(referrers, name.Name)
	}
	referreesMap, err := stp.GetReferreesFromDB(b.db, referrers)
	if err != nil {
		common.Log.Panicf("GetReferreesFromDB failed, %v", err)
	}

	wb := b.db.NewWriteBatch()
	defer wb.Close()

	totalAscendSats := int64(0) // 穿越到聪网的聪
	AllUtxoAdded := uint64(0)
	for _, value := range b.blockVector {
		key := db.GetBlockDBKey(value.Height)
		err := db.SetDB(key, value, wb)
		if err != nil {
			common.Log.Panicf("Error setting in db %v", err)
		}
		totalAscendSats += value.OutputSats - value.InputSats
		AllUtxoAdded += uint64(value.OutputUtxo)
	}

	// 所有的地址都保存起来，数据太多。只保存nft相关的地址。
	// TODO 需要先询问nft模块有哪些地址需要保存
	// for k, v := range b.addressIdMap {
	// 	if v.Op > 0 {
	// 		err := common.BindAddressDBKeyToId(k, v.AddressId, wb)
	// 		if err != nil {
	// 			common.Log.Panicf("Error setting in db %v", err)
	// 		}
	// 	}
	// }

	//startTime := time.Now()
	// Add the new utxos first
	utxoAdded := 0
	satsAdded := int64(0)
	utxoSkipped := 0
	totalDescendSats := int64(0)
	for k, v := range b.utxoIndex.Index {
		//if len(v.Ordinals) == 0 {
		// 有些没有聪，一样可以花费，比如1025ca72299155eb5c2ef6c1918e7dfbdcffd04b0d13792e9773af72b827d28a:1 （testnet）
		// 这样的utxo需要保存起来
		//}
		// v.Address.Type == (txscript.NonStandardTy) 这样的utxo需要被记录下来，虽然地址是nil，ordinals也是nil
		// 比如：21e48796d17bcab49b1fea7211199c0fa1e296d2ecf4cf2f900cee62153ee331的所有输出 （testnet）
		if v.Address.Type == int(txscript.NullDataTy) || v.Address.Type == int(txscript.NonStandardTy) {
			// 只有无资产才不记录
			if v.Value == 0 && len(v.Assets) == 0 {
				utxoSkipped++
				continue
			} else {
				// e362e21ff1d2ef78379d401d89b42ce3e0ce3e245f74b1f4cb624a8baa5d53ad:0 testnet
				common.Log.Infof("the OP_RETURN has %d sats in %s", v.Value, k)
				totalDescendSats += v.Value
			}
		}
		key := db.GetUTXODBKey(k)
		utxoId := common.GetUtxoId(v)

		addressIds := make([]uint64, 0)
		for _, address := range v.Address.Addresses {
			// addrvalue := addressValueMap[address]
			// addressIds = append(addressIds, addrvalue.AddressId)
			// addrkey := db.GetAddressValueDBKey(addrvalue.AddressId, utxoId, int(v.Address.Type), i)
			// err := db.SetRawDB(addrkey, indexer.Uint64ToBytes(uint64(v.Value)), wb)
			// if err != nil {
			// 	common.Log.Panicf("Error setting in db %v", err)
			// }
			// if addrvalue.Op > 0 {
			// 	err = db.BindAddressDBKeyToId(address, addrvalue.AddressId, wb)
			// 	if err != nil {
			// 		common.Log.Panicf("Error setting in db %v", err)
			// 	}
			// }

			addrvalue := b.addressValueMap[address]
			addressIds = append(addressIds, addrvalue.AddressId)
		}

		saveUTXO := &common.UtxoValueInDB{
			UtxoId:      utxoId,
			Value:       v.Value,
			AddressType: uint16(v.Address.Type),
			ReqSig:      uint16(v.Address.ReqSig),
			AddressIds:  addressIds,
			Assets:      v.Assets,
		}

		err := db.SetDB(key, saveUTXO, wb)
		if err != nil {
			common.Log.Panicf("Error setting in db %v", err)
		}
		err = db.BindUtxoDBKeyToId(key, saveUTXO.UtxoId, wb)
		if err != nil {
			common.Log.Panicf("Error setting in db %v", err)
		}
		utxoAdded++
		satsAdded += v.Value
	}
	//common.Log.Infof("BaseIndexer.updateBasicDB-> add utxos %d (+ %d), cost: %v", utxoAdded, utxoSkipped, time.Since(startTime))

	// 很多要删除的utxo，其实还没有保存到数据库
	//startTime = time.Now()
	utxoDeled := 0
	for _, value := range b.delUTXOs {

		utxoDeled++
		key := db.GetUTXODBKey(value.Utxo)
		err := wb.Delete([]byte(key))
		if err != nil {
			common.Log.Panicf("BaseIndexer.updateBasicDB-> Error deleting db: %v", err)
		}
		err = db.UnBindUtxoId(value.UtxoId, wb)
		if err != nil {
			common.Log.Panicf("BaseIndexer.updateBasicDB-> Error deleting db: %v", err)
		}

		// for i, address := range value.Address.Addresses {
		// 	addrvalue, ok := addressValueMap[address]
		// 	if ok {
		// 		addrkey := db.GetAddressValueDBKey(addrvalue.AddressId, value.UtxoId, int(value.Address.Type), i)
		// 		err := wb.Delete(addrkey)
		// 		if err != nil {
		// 			common.Log.Panicf("BaseIndexer.updateBasicDB-> Error deleting db: %v", err)
		// 		}
		// 	} else {
		// 		// 不存在
		// 		//common.Log.Infof("address %s not exists", value.Address)
		// 	}
		// }

	}
	//common.Log.Infof("BaseIndexer.updateBasicDB-> delete utxos %d, cost: %v", utxoDeled, time.Since(startTime))

	// address -> utxo
	for k, v := range b.addressValueMap {
		if v.AddressType == int(txscript.NullDataTy) ||
			v.AddressType == int(txscript.NonStandardTy) {
			// 这两个地址的数据会越来越大，以后考虑分桶保存，再考虑保存这两个地址的utxo
		}
		key := db.GetAddressDBKeyV2(k)
		value := v.ToAddressValueInDBV2()
		err := db.SetDBWithProto3(key, value, wb)
		if err != nil {
			common.Log.Panicf("Error setting in db %v", err)
		}
		if v.Op == 1 {
			err = db.BindAddressDBKeyToId(k, v.AddressId, wb)
			if err != nil {
				common.Log.Panicf("Error setting in db %v", err)
			}
		}
	}

	for _, ascend := range b.utxoIndex.AscendMap {
		key := stp.GetAscendDBKey(ascend.FundingUtxo)
		err := db.SetDB([]byte(key), ascend, wb)
		if err != nil {
			common.Log.Panicf("Error setting in db %v", err)
		}
	}

	for _, descend := range b.utxoIndex.DescendMap {
		key := stp.GetDescendDBKey(descend.NullDataUtxo)
		err := db.SetDB([]byte(key), descend, wb)
		if err != nil {
			common.Log.Panicf("Error setting in db %v", err)
		}
	}

	for _, entry := range b.utxoIndex.ChannelLedgerMap {
		key := stp.GetChannelLedgerDBKey(entry)
		err := db.SetDB([]byte(key), entry, wb)
		if err != nil {
			common.Log.Panicf("Error setting in db %v", err)
		}
	}

	for _, event := range b.utxoIndex.ChannelStateEventMap {
		key := stp.GetChannelStateEventDBKey(event)
		err := db.SetDB([]byte(key), event, wb)
		if err != nil {
			common.Log.Panicf("Error setting in db %v", err)
		}
	}

	for addr, referrer := range b.utxoIndex.ReferrerMap {
		key := stp.GetReferrerDBKey(addr)
		err := db.SetDB([]byte(key), referrer, wb)
		if err != nil {
			common.Log.Panicf("Error setting in db %v", err)
		}

		addrvalue := b.addressValueMap[addr]
		referrees, ok := referreesMap[referrer.Name]
		if !ok {
			referrees = make(map[uint64]int)
		}
		// 有序插入，避免重复
		referrees[addrvalue.AddressId] = referrer.BindBlock
		referreesMap[referrer.Name] = referrees
	}
	for referrer, referrees := range referreesMap {
		key := stp.GetReferreeDBKey(referrer)
		err = db.SetDB([]byte(key), referrees, wb)
		if err != nil {
			common.Log.Panicf("Error setting in db %v", err)
		}
	}

	if b.coreNodeMapUpdated {
		key := stp.GetAllCoreNodeDBKey()
		err := db.SetDB([]byte(key), b.coreNodeMap, wb)
		if err != nil {
			common.Log.Panicf("Error setting in db %v", err)
		}
		b.coreNodeMapUpdated = false
	}

	for k, v := range b.channelMap {
		if v.IsNew {
			key := stp.GetChannelDBKey(k)
			err := db.SetDB([]byte(key), &v.ChannelInfoInDB, wb)
			if err != nil {
				common.Log.Panicf("Error setting in db %v", err)
			}
			v.IsNew = false
		}
	}

	for k, v := range b.tickInfoMap {
		key := stp.GetTickerInfoDBKey(k)
		err := db.SetDB([]byte(key), v, wb)
		if err != nil {
			common.Log.Panicf("Error setting in db %v", err)
		}
	}
	// ticker -> holders (partially)
	for ticker, addrmap := range b.tickAddressMap {
		for k, v := range addrmap {
			addrStatus, ok := b.addressValueMap[k]
			if !ok {
				common.Log.Panicf("can't find id of address %s", k)
			}
			key := stp.GetHolderInfoDBKey(ticker, addrStatus.AddressId)
			err := db.SetDB(key, v.ToFormatString(), wb)
			if err != nil {
				common.Log.Panicf("Error setting in db %v", err)
			}
		}
	}

	b.stats.AscendCount += len(b.utxoIndex.AscendMap)
	b.stats.DescendCount += len(b.utxoIndex.DescendMap)
	b.stats.UtxoCount += uint64(utxoAdded)
	b.stats.UtxoCount -= uint64(utxoDeled)
	b.stats.AllUtxoCount += AllUtxoAdded
	b.stats.TotalAscendSats += totalAscendSats
	b.stats.TotalDescendSats += totalDescendSats
	b.stats.SyncBlockHash = b.lastHash
	b.stats.SyncHeight = b.lastHeight
	b.stats.MiningAddr = b.miningAddress
	err = db.SetDB([]byte(SyncStatsKey), b.stats, wb)
	if err != nil {
		common.Log.Panicf("BaseIndexer.updateBasicDB-> Error setting in db %v", err)
	}

	//startTime = time.Now()
	err = wb.Flush()
	if err != nil {
		common.Log.Panicf("BaseIndexer.updateBasicDB-> Error satwb flushing writes to db %v", err)
	}
	//common.Log.Infof("BaseIndexer.updateBasicDB-> flush db,  cost: %v", time.Since(startTime))

	// reset memory buffer
	b.blockVector = make([]*common.BlockValueInDB, 0)
	b.utxoIndex = common.NewUTXOIndex()
	b.delUTXOs = make([]*UtxoValue, 0)
	b.addressValueMap = make(map[string]*indexer.AddressValueV2)
	b.tickInfoMap = make(map[string]*common.TickerInfo)
	b.tickAddressMap = make(map[string]map[string]*indexer.Decimal)

	// TODO 临时打开，验证数据
	// if !b.CheckSelf() {
	// 	common.Log.Panicf("BaseIndexer.CheckSelf failed")
	// }
}

func (b *BaseIndexer) handleReorg(currentBlock *common.Block) int {
	common.Log.Warnf("BaseIndexer.handleReorg-> reorg detected at heigh %d", currentBlock.Height)

	// clean memory and reload stats from DB
	// b.reset()
	//b.stats.ReorgsDetected = append(b.stats.ReorgsDetected, currentBlock.Height)
	b.drainBlocksChan()

	reorgHeight := currentBlock.Height
	for i := b.lastHeight - 6; i <= b.lastHeight; i++ {
		blockHash, ok := b.prevBlockHashMap[i]
		if ok {
			hash, err := getBlockHash(uint64(i))
			if err == nil {
				if hash.String() != blockHash {
					common.Log.Warnf("Detected reorg at height %d", i)
					reorgHeight = i
				}
			}
		}
	}
	b.prevBlockHashMap = make(map[int]string)
	return reorgHeight
}

func getMiningAddress(block *common.Block) string {
	if block == nil || len(block.Transactions) == 0 {
		return ""
	}

	coinbaseTx := block.Transactions[0]
	// 聪网的coinbase输出只有一个有效地址
	for _, txOut := range coinbaseTx.Outputs {
		if common.IsOpReturn(txOut.Address.PkScript) {
			continue
		}
		return txOut.Address.Addresses[0]
	}
	return ""
}

// sync
func (b *BaseIndexer) syncBlock(block *common.Block, tip int, updateDB bool) int {
	return b.syncBlockSatsProjection(block, tip, updateDB, false, nil)
}

// The projection is local to one verified block. Unselected transactions
// retain the original index rules, including STP and its anchor checks.
type projectedRows struct{ inputs, outputs []bool }
type projectedBlock map[*common.Transaction]*projectedRows

type publicRows struct {
	plan                                       *projectedRows
	receipts, fullVin                          int
	anchor, export, private, fixed, conversion bool
}

func (b *BaseIndexer) publicRows(block *common.Block, slot int, ordinaryBTCD3 bool, plan projectedBlock) publicRows {
	tx := block.Transactions[slot]
	var r publicRows
	if r.plan = plan[tx]; r.plan == nil {
		r.receipts, r.anchor = b.anchorSatsProjection(tx.MsgTx)
		r.export = b.skipNativeTD3SatsProjection(block, slot, ordinaryBTCD3)
		r.private = b.nativeMLocalProjection(block, slot) || b.nativeFCreateProjection(tx.MsgTx)
		r.fixed = b.nativeMToTSatsProjection(block, slot)
		r.fullVin, r.conversion = tx.MsgTx.NativeXAPFTagVin()
	}
	return r
}

func (r publicRows) skipInput(n int) bool {
	if r.plan != nil {
		return !r.plan.inputs[n]
	}
	return r.fixed && n == 0 || r.conversion && (n == r.fullVin || r.export)
}

func (r publicRows) skipOutput(tx *wire.MsgTx, n int) bool {
	if r.plan != nil {
		return !r.plan.outputs[n]
	}
	return r.anchor && n >= r.receipts || r.export && omitNativeDeparture(tx, n) ||
		(r.anchor || r.private) && tx.TxOut[n].SAssets != nil
}

func (b *BaseIndexer) syncBlockSatsProjection(block *common.Block, tip int, updateDB, ordinaryBTCD3 bool, plan projectedBlock) int {
	common.Log.Infof("BaseIndexer.syncBlock-> currentHeight %d, blockHeight %d", b.lastHeight, block.Height)

	if block.Height != b.lastHeight+1 {
		common.Log.Warningf("BaseIndexer.syncBlock-> expected block height %d, got %d", b.lastHeight+1, block.Height)
		return -1
	}
	for i, tx := range block.Transactions {
		if plan[tx] != nil {
			continue
		}
		// Mixed native wire output support does not authorize projection of
		// private assets into the legacy sats/asset tables. Recognized native
		// XAP transactions keep their private outputs in the XAP index.
		projection := b.nativeFCreateProjection(tx.MsgTx)
		_, nativeAnchor := b.anchorSatsProjection(tx.MsgTx)
		if msg := tx.MsgTx; msg != nil && msg.IsNativeXAP() && !nativeAnchor && !b.omitLegacyXAPProjection(msg) && !projection && !b.nativeMLocalProjection(block, i) {
			for _, out := range msg.TxOut {
				if out != nil && out.SAssets != nil {
					common.Log.Errorf("unsupported native private output legacy projection at %d/%d", block.Height, i)
					return -1
				}
			}
		}
		if tx.MsgTx != nil && tx.MsgTx.IsNativeXAPFullMove() && !b.omitLegacyXAPProjection(tx.MsgTx) && !projection {
			common.Log.Errorf("unsupported native F spend legacy projection at %d/%d", block.Height, i)
			return -1
		}
		if tx.MsgTx != nil && tx.MsgTx.IsNativeXAPSemiSpend() && !b.nativeMToTSatsProjection(block, i) && !b.nativeMLocalProjection(block, i) {
			common.Log.Errorf("unsupported native M to T legacy projection at %d/%d", block.Height, i)
			return -1
		}
		if isNativeTD3Projection(tx.MsgTx) && !b.skipNativeTD3SatsProjection(block, i, ordinaryBTCD3) {
			common.Log.Errorf("unsupported native T D3 legacy projection at %d/%d", block.Height, i)
			return -1
		}
	}

	// detect reorgs
	if b.lastHash != "" && block.PrevBlockHash != b.lastHash {
		common.Log.Warningf("BaseIndexer.syncBlock-> height %d reorg detected", block.Height)
		return b.handleReorg(block)
	}

	func() {
		b.mutex.Lock()
		defer b.mutex.Unlock()

		// localStartTime := time.Now()
		b.prefetchIndexesFromDB(block, ordinaryBTCD3, plan)
		// common.Log.Infof("BaseIndexer.syncBlock-> prefetchIndexesFromDB: cost: %v", time.Since(localStartTime))
		// localStartTime = time.Now()
		b.processBlock(block, ordinaryBTCD3, plan)
		// common.Log.Infof("BaseIndexer.syncBlock-> assignOrdinals: cost: %v", time.Since(localStartTime))

		// Update the sync stats
		b.stats.ChainTip = tip
		b.miningAddress = b.seqMgr.GetCurrentMiningAddr() //getMiningAddress(block)
		if err := b.seqMgr.MoveMiningAddr(block.Height, b.miningAddress); err != nil {
			common.Log.Panicf("mining sequence advance at height %d failed: %v", block.Height, err)
		}
		b.lastHeight = block.Height
		b.lastHash = block.Hash
		b.prevBlockHashMap[b.lastHeight] = b.lastHash
		if len(b.prevBlockHashMap) > b.keepBlockHistory {
			delete(b.prevBlockHashMap, b.lastHeight-b.keepBlockHistory)
		}
	}()

	// localStartTime = time.Now()
	b.blockprocCB(block)
	// common.Log.Infof("BaseIndexer.syncBlock-> blockproc: cost: %v", time.Since(localStartTime))

	if updateDB {
		if (block.Height%b.periodFlushToDB == 0 && tip-block.Height > b.keepBlockHistory) ||
			tip-block.Height == b.keepBlockHistory {
			//localStartTime = time.Now()
			b.forceUpdateDB()
			//common.Log.Infof("BaseIndexer.syncBlock-> forceUpdateDB: cost: %v", time.Since(localStartTime))
		}
	}

	return 0
}

func (b *BaseIndexer) GetTickerInfo(ticker *wire.AssetName) *common.TickerInfo {
	return b.getTickerInfo(ticker)
}

func (b *BaseIndexer) getTickerInfo(ticker *wire.AssetName) *common.TickerInfo {
	ticker = normalizeTickerName(ticker)

	info, ok := b.tickInfoMap[ticker.String()]
	if ok {
		return info
	}

	info, err := stp.GetTickerInfoFromDB(b.db, ticker.String())
	if err != nil {
		if !errors.Is(err, indexer.ErrKeyNotFound) {
			common.Log.Errorf("GetTickerInfoFromDB %s failed, %v", ticker, err)
		}
		return nil
	}

	b.tickInfoMap[ticker.String()] = info

	return info
}

func (b *BaseIndexer) handleStakeAsset(ascend *common.AscendData, data []byte) {
	/*
		质押资产成为挖矿节点的条件：
		1. 通道地址：核心通道地址，或者连接核心节点的通道地址
		2. 足够的资产
		3. 交易中有一个质押的op_return (posv2版本之后)
		目前的限制：现在只会在一个ascending交易中做判断，这不是合理的方式，可能将穿越资产当作质押资产
		TODO：采用合约的方式，将质押资产锁定在合约中，交易也明确必须是STAKE的合约动作
	*/

	if ascend.Height <= int(b.chaincfgParam.Checkpoints[0].Height) {
		// 不需要检查是否有一个stake的op_return
	} else {
		if data == nil {
			return
		}
		assetName, amt, err := common.ParseStakeInvoice(data)
		if err != nil {
			common.Log.Errorf("handleStakeAsset no staking asset info, %v", err)
			return
		}
		if assetName == indexer.ASSET_PLAIN_SAT.String() {
			if len(ascend.Assets) != 0 || fmt.Sprintf("%d", ascend.Value) != amt.String() {
				common.Log.Errorf("handleStakeAsset invalid sats value, %d -> %s", ascend.Value, amt.String())
				return
			}
		} else {
			info, err := ascend.Assets.Find(indexer.NewAssetNameFromString(assetName))
			if err != nil || info == nil {
				common.Log.Errorf("handleStakeAsset missing staking asset %s: %v", assetName, err)
				return
			}
			if info.Amount.Cmp(amt) != 0 {
				common.Log.Errorf("handleStakeAsset invalid asset amt, %s -> %s", info.Amount.String(), amt.String())
				return
			}
		}
	}

	b.addMinerNode(ascend)
}

func (b *BaseIndexer) handleStakeAssetV2(height int, tx *common.Transaction, data []byte) {
	name, amt, err := common.ParseStakeInvoice(data)
	if err != nil {
		common.Log.Errorf("handleStakeAssetV2 no staking asset info, %v", err)
		return
	}
	assetName := indexer.NewAssetNameFromString(name)
	// 检查该tx是否有对应的资产信息
	var stakeAsset *common.Output
	for _, txOut := range tx.Outputs {
		if common.IsOpReturn(txOut.Address.PkScript) {
			continue
		}
		if txOut.Address.Type != int(txscript.WitnessV0ScriptHashTy) {
			continue
		}

		if name == indexer.ASSET_PLAIN_SAT.String() {
			if len(txOut.Assets) != 0 || fmt.Sprintf("%d", txOut.Value) != amt.String() {
				common.Log.Errorf("handleStakeAssetV2 %s invalid sats value, %d -> %s", tx.Txid, txOut.Value, amt.String())
				continue
			}
		} else {
			info, err := txOut.Assets.Find(assetName)
			if err != nil || info == nil {
				common.Log.Errorf("handleStakeAssetV2 %s missing staking asset %s", tx.Txid, assetName.String())
				continue
			}
			if info.Amount.Cmp(amt) != 0 {
				common.Log.Errorf("handleStakeAssetV2 %s invalid asset amt, %s -> %s", tx.Txid, info.Amount.String(), amt.String())
				continue
			}
		}

		stakeAsset = txOut
		break
	}
	if stakeAsset == nil {
		common.Log.Errorf("can't find staking asset output, tx %s", tx.Txid)
		return
	}

	if stakeAsset.Address == nil || len(stakeAsset.Address.Addresses) == 0 {
		common.Log.Errorf("staking asset output has no channel address, tx %s", tx.Txid)
		return
	}
	channelAddress := stakeAsset.Address.Addresses[0]
	channelInfo, ok := b.channelMap[channelAddress]
	if !ok || channelInfo == nil {
		common.Log.Errorf("can't find channel info from %s", channelAddress)
		return
	}
	ascend := &common.AscendData{
		Height:      height,
		FundingUtxo: fmt.Sprintf("%s:%d", tx.Txid, stakeAsset.N),
		AnchorTxId:  "",
		Address:     channelInfo.Address,
		Value:       stakeAsset.Value,
		Assets:      stakeAsset.Assets,
		PubA:        channelInfo.PubA,
		PubB:        channelInfo.PubB,
	}

	b.addMinerNode(ascend)
}

func (b *BaseIndexer) addMinerNode(ascend *common.AscendData) {
	coreNodeKey := hex.EncodeToString(ascend.PubB)
	_, ok := b.coreNodeMap[coreNodeKey]
	if !ok {
		if b.IsCoreNodeAscend(ascend) {
			// 新增加一个core node
			coreNode := common.NewCoreNodeInfo(ascend)
			coreNodeKey = hex.EncodeToString(ascend.PubB)
			serverNodeKey := hex.EncodeToString(ascend.PubA)
			serverNode := b.coreNodeMap[serverNodeKey]
			if serverNode == nil {
				common.Log.Errorf("can't find Bootstrap %s for Core %s", serverNodeKey, coreNodeKey)
				return
			}
			if _, err := b.seqMgr.AddNode(coreNodeKey, serverNodeKey, ascend.Height); err != nil {
				common.Log.Errorf("reject Core registration %s: %v", coreNodeKey, err)
				return
			}
			b.coreNodeMap[coreNodeKey] = coreNode
			serverNode.ChildMiners[coreNodeKey] = &common.MinerAscendInfo{
				AscendHeight: ascend.Height,
				AscendUtxo:   coreNode.AscendUtxo,
			}
			b.coreNodeMapUpdated = true

			common.Log.Infof("add core node %s at height %d", coreNodeKey, ascend.Height)
		} else {
			coreNodeKey := hex.EncodeToString(ascend.PubA)
			coreNode, ok := b.coreNodeMap[coreNodeKey]
			if ok && b.HasMinerEligibility(ascend.Height, ascend.Assets) {
				// 一个连接到corenode的普通miner
				childKey := hex.EncodeToString(ascend.PubB)
				if _, err := b.seqMgr.AddNode(childKey, coreNodeKey, ascend.Height); err != nil {
					common.Log.Errorf("reject Miner registration %s: %v", childKey, err)
					return
				}
				if _, exists := coreNode.ChildMiners[childKey]; exists {
					return // Keep the original stake and JoinHeight on same-parent retries.
				}
				b.coreNodeMapUpdated = true
				coreNode.ChildMiners[childKey] = &common.MinerAscendInfo{
					AscendHeight: ascend.Height,
					AscendUtxo:   ascend.FundingUtxo,
				}
				common.Log.Infof("add miner node %s at height %d", hex.EncodeToString(ascend.PubB), ascend.Height)
			} else {
				// 无效的脚本
				common.Log.Infof("not miner staking tx %s, utxo: %s, %v", ascend.AnchorTxId, ascend.FundingUtxo, ascend.Assets)
			}
		}
	}
}

func (b *BaseIndexer) removeMinerNode(descend *common.DescendData, data []byte) {
	name, amt, err := common.ParseStakeInvoice(data)
	if err != nil {
		common.Log.Errorf("removeMinerNode no unstaking asset info, %v", err)
		return
	}

	info, err := descend.Assets.Find(indexer.NewAssetNameFromString(name))
	if err != nil || info == nil {
		common.Log.Errorf("removeMinerNode %s missing staking asset %s", descend.NullDataUtxo, name)
		return
	}
	if info.Amount.Cmp(amt) != 0 {
		common.Log.Errorf("removeMinerNode %s invalid asset amt, %s -> %s", descend.NullDataUtxo, info.Amount.String(), amt.String())
		return
	}

	channelInfo, ok := b.channelMap[descend.Address]
	if !ok {
		common.Log.Errorf("can't find channel info from %s", descend.Address)
		return
	}

	nodeKey := hex.EncodeToString(channelInfo.PubB)
	parentKey := hex.EncodeToString(channelInfo.PubA)

	if coreNode, ok := b.coreNodeMap[nodeKey]; ok {
		// Exit validates the original registration, not today's L1/L2 stake
		// rule. A member registered before the asset switch can still leave.
		if name != indexer.GetStakeAssetNameWithHeightL2(coreNode.AscendHeight) {
			common.Log.Errorf("removeMinerNode %s invalid registered staking asset %s", descend.NullDataUtxo, name)
			return
		}
		if coreNode.ServerNode != parentKey {
			common.Log.Errorf("channel parent %s is not Core %s's registered parent", parentKey, nodeKey)
			return
		}
		if len(coreNode.ChildMiners) != 0 {
			common.Log.Errorf("core node %s still has child miners", nodeKey)
			return
		}
		if err := b.seqMgr.RemoveNode(nodeKey); err != nil {
			common.Log.Errorf("RemoveNode %s failed, %v", nodeKey, err)
			return
		}
		if parent, ok := b.coreNodeMap[coreNode.ServerNode]; ok {
			delete(parent.ChildMiners, nodeKey)
		}
		delete(b.coreNodeMap, nodeKey)
		b.coreNodeMapUpdated = true
		common.Log.Infof("remove core node %s at tx %s", nodeKey, descend.DescendTxId)
		return
	}

	// miner
	parent, ok := b.coreNodeMap[parentKey]
	if !ok {
		common.Log.Errorf("can't find parent core node %s for miner %s", parentKey, nodeKey)
		return
	}
	miner, ok := parent.ChildMiners[nodeKey]
	if !ok {
		common.Log.Errorf("can't find miner node %s under core node %s", nodeKey, parentKey)
		return
	}
	if name != indexer.GetStakeAssetNameWithHeightL2(miner.AscendHeight) {
		common.Log.Errorf("removeMinerNode %s invalid registered staking asset %s", descend.NullDataUtxo, name)
		return
	}
	if err := b.seqMgr.RemoveNode(nodeKey); err != nil {
		common.Log.Errorf("RemoveNode %s failed, %v", nodeKey, err)
		return
	}
	delete(parent.ChildMiners, nodeKey)
	b.coreNodeMapUpdated = true
	common.Log.Infof("remove miner node %s at tx %s", nodeKey, descend.DescendTxId)
}

// satoshinet 只需要保存utxo即可
// 所有聪都来自锚定交易，也就是闪电网络通道
func (b *BaseIndexer) processBlock(block *common.Block, ordinaryBTCD3 bool, plan projectedBlock) {
	// Extract Anchors against the parent Core set, before a same-block
	// UNSTAKE or STAKE mutates membership. The caller already holds b.mutex.
	anchors := make(map[*common.Input]*common.AscendData)
	for slot, tx := range block.Transactions {
		if plan[tx] != nil {
			continue
		}
		_, nativeAnchor := b.anchorSatsProjection(tx.MsgTx)
		if b.omitLegacyXAPProjection(tx.MsgTx) || nativeAnchor || b.skipNativeTD3SatsProjection(block, slot, ordinaryBTCD3) {
			continue
		}
		for i, input := range tx.Inputs {
			if input.Vout != wire.AnchorTxOutIndex {
				continue
			}
			outputs := make([]*wire.TxOut, len(tx.Outputs))
			for j, output := range tx.Outputs {
				outputs[j] = wire.NewTxOut(output.Value, output.Assets, output.Address.PkScript)
			}
			var ascend *common.AscendData
			var err error
			if tx.MsgTx != nil {
				ascend, err = b.genAscendFromAnchorTx(tx.MsgTx, int32(block.Height))
			} else {
				ascend, err = b.genAscendFromAnchorPkScript(input.SignatureScript, outputs, b.chaincfgParam.POSV2Active(int32(block.Height)))
			}
			if err != nil {
				common.Log.Panicf("GenAscendFromAnchorPkScript %s input %d failed: %v", tx.Txid, i, err)
			}
			anchors[input] = ascend
		}
	}

	blockValue := &common.BlockValueInDB{Height: block.Height,
		Timestamp: block.Timestamp.Unix(),
		TxAmount:  len(block.Transactions),
	}

	addedUtxoCount := 0
	deledUtxoCount := 0

	satsInput := int64(0)
	satsOutput := int64(0)
	for txIndex, tx := range block.Transactions {
		if plan[tx] == nil && b.omitLegacyXAPProjection(tx.MsgTx) {
			continue
		}
		rows := b.publicRows(block, txIndex, ordinaryBTCD3, plan)
		privateDeparture := false

		if !b.IsMainnet() {
			// 聪网测试网处理anchorTx的一个bug导致AnchorTx出现多次
			if block.Height == 1709 && tx.Txid == "2025513a5ad2bdb180bc1d239915fa813237f9c6724acfcaf5ae02971d803215" {
				continue
			}
		}

		var inputAddress string
		var ascend *common.AscendData
		for vin, input := range tx.Inputs {
			if rows.skipInput(vin) {
				continue
			}
			if rows.anchor && input.Vout == wire.AnchorTxOutIndex {
				continue // A verified XAP registration is not a legacy STP ascend.
			}
			if uint32(input.Vout) == wire.MaxTxInSequenceNum { // coinbase
				continue
			}
			if uint32(input.Vout) == wire.AnchorTxOutIndex { // transcend
				ascend = anchors[input]
				ascend.Height = block.Height
				ascend.AnchorTxId = tx.Txid
				b.utxoIndex.AscendMap[ascend.FundingUtxo] = ascend
				entry := NewAscendingLedgerEntry(ascend)
				if entry != nil {
					b.utxoIndex.ChannelLedgerMap[string(stp.GetChannelLedgerDBKey(entry))] = entry
				}

				b.handleStakeAsset(ascend, nil)
				// 仅仅是通道地址，有可能是合约控制
				_, ok := b.channelMap[ascend.Address]
				if !ok {
					b.channelMap[ascend.Address] = &common.ChannelInfo{
						ChannelInfoInDB: common.ChannelInfoInDB{
							Address: ascend.Address,
							PubA:    ascend.PubA,
							PubB:    ascend.PubB,
						},
						IsNew: true,
					}
					common.Log.Infof("BaseIndexer.processBlock-> add channel %s", ascend.Address)
				}

				continue
			}

			// the utxo to be spent in the format txid:vout
			utxoKey := indexer.GetUtxo(block.Height, input.Txid, int(input.Vout))

			// delete the utxo from the utxo index
			inputUtxo, ok := b.utxoIndex.Index[utxoKey]
			if !ok {
				if rows.private && !rows.conversion && (vin == 0 || privateDeparture) {
					// A validated D3 spends one source mode across all inputs.
					privateDeparture = rows.export
					continue // A private predecessor has no legacy index row.
				}
				common.Log.Panicf("%s does not exist in the utxo index", utxoKey)
			}
			deledUtxoCount++
			delete(b.utxoIndex.Index, utxoKey)
			utxoid := common.GetUtxoId(inputUtxo)
			//if inputUtxo.Height < firstblock {
			value := &UtxoValue{Utxo: utxoKey, Address: inputUtxo.Address,
				UtxoId: utxoid, Value: inputUtxo.Value}
			b.delUTXOs = append(b.delUTXOs, value)
			//}
			satsInput += inputUtxo.Value

			input.Address = inputUtxo.Address
			input.Assets = inputUtxo.Assets
			input.UtxoId = utxoid
			input.Value = inputUtxo.Value
			b.inputUtxo(inputUtxo)

			if inputAddress == "" {
				inputAddress = inputUtxo.Address.Addresses[0]
			}
		}

		var descend *common.DescendData
		for i, output := range tx.Outputs {
			if rows.skipOutput(tx.MsgTx, i) {
				continue
			}
			if txIndex != 0 && common.IsOpReturn(output.Address.PkScript) {
				ctype, data, err := common.ReadDataFromNullDataScript(output.Address.PkScript)
				if err == nil {
					switch ctype {
					case common.CONTENT_TYPE_DESCENDING:
						descend, err = GenDescend(tx, i, block.Height, string(data))
						if err == nil {
							b.utxoIndex.DescendMap[descend.NullDataUtxo] = descend
							entry := NewDescendingLedgerEntry(descend)
							if entry != nil {
								b.utxoIndex.ChannelLedgerMap[string(stp.GetChannelLedgerDBKey(entry))] = entry
							}

							if err := b.applyDescendingTicker(descend); err != nil {
								common.Log.Panicf("invalid descending ticker %s:%d: %v", tx.Txid, i, err)
							}

							// miner/core node的descending，如果是unstake，必须包含unstake的资产信息，
							// 才能正确移除miner/core node身份。在下面处理。
						} else {
							common.Log.Errorf("GenDescend %s:%d failed, %v", tx.Txid, i, err)
						}
					case common.CONTENT_TYPE_ASCENDING:
						if ascend == nil {
							common.Log.Errorf("ignore ascending ticker without anchor input %s:%d", tx.Txid, i)
							break
						}
						if err := b.applyAscendingTicker(ascend, data); err != nil {
							common.Log.Panicf("invalid ascending ticker %s:%d: %v", tx.Txid, i, err)
						}

					case common.CONTENT_TYPE_CHANNELID:
						// 如果是通道更新，data中包含通道承诺高度
						// 更新通道的最新高度 TODO

					case common.CONTENT_TYPE_STAKE:
						// 质押资产，成为矿机
						if ascend != nil {
							// 利用ascending质押
							b.handleStakeAsset(ascend, data)
						} else {
							// 直接在聪网上转账并质押，只需要有对应的op_return
							b.handleStakeAssetV2(block.Height, tx, data)
						}

					case common.CONTENT_TYPE_UNSTAKE:
						// 取消质押，移除矿工或核心节点身份
						// 必须包含descending的资产信息，并且放在unstake之前，才能正确移除miner/core node身份
						if descend != nil {
							b.removeMinerNode(descend, data)
						} else {
							common.Log.Errorf("unstake without descend info, tx %s", tx.Txid)
						}

					case common.CONTENT_TYPE_BINDREFERRER:
						if inputAddress == "" {
							common.Log.Errorf("ignore referrer binding without an ordinary input: %s", tx.Txid)
							continue
						}
						// tx的输入和输出都是被推荐人地址，data是推荐人名字，每个地址只能绑定一个推荐人
						_, ok := b.utxoIndex.ReferrerMap[inputAddress]
						if !ok {
							existing, err := b.loadReferrerFromDB(inputAddress)
							if err != nil {
								//
								b.utxoIndex.ReferrerMap[inputAddress] = &common.ReferrerInfo{
									Name:      string(data),
									BindBlock: block.Height,
								}
							} else {
								common.Log.Warningf("%s has binded to referrer %s", inputAddress, existing.Name)
							}
						}
					}
				} else {
					common.Log.Errorf("ReadDataFromNullDataScript %s:%d failed, %v", tx.Txid, i, err)
				}
			}

			u := indexer.GetUtxo(block.Height, tx.Txid, int(output.N))
			b.utxoIndex.Index[u] = output
			addedUtxoCount++
			satsOutput += output.Value // 包括op_return的聪
			b.outputUtxo(output)
		}
	}

	blockValue.InputUtxo = deledUtxoCount
	blockValue.OutputUtxo = addedUtxoCount
	blockValue.InputSats = satsInput
	blockValue.OutputSats = satsOutput

	b.blockVector = append(b.blockVector, blockValue)
}

// Only project accepted transactions here. Combined metadata and private
// anchors remain outside the transparent UTXO/address view. Transparent XAP
// outputs are real native UTXOs and use the existing index, at their actual
// outpoints, rather than disappearing from it at birth and failing at spend.
func (b *BaseIndexer) omitLegacyXAPProjection(tx *wire.MsgTx) bool {
	return b.chaincfgParam.Net == wire.RegNet &&
		(common.IsDevBTCETHCombinedMetadata(tx) || common.IsDevETHBTCCombinedMetadata(tx) || common.IsNativeMAnchorForLegacyIndex(tx) ||
			common.IsNativeFAnchorForLegacyIndex(tx) || nativeFullMoveHasNoLegacySats(tx) && len(tx.TxIn[0].Witness[0]) == 32)
}

// F creation uses P2TR authorization for a T or M input. An existing T
// row must be consumed even though the F output has no legacy index row.
func (b *BaseIndexer) nativeFCreateProjection(tx *wire.MsgTx) bool {
	return b.chaincfgParam.Net == wire.RegNet && nativeFullMoveHasNoLegacySats(tx) &&
		len(tx.TxOut) == 1 && (len(tx.TxIn[0].Witness[0]) == 64 || len(tx.TxIn[0].Witness[0]) == 65)
}

func nativeFullMoveHasNoLegacySats(tx *wire.MsgTx) bool {
	if tx == nil || !tx.IsNativeXAPFullMove() || len(tx.TxIn[0].Witness) != 2 {
		return false
	}
	for _, out := range tx.TxOut {
		if out.Value != 0 || len(out.Assets) != 0 {
			return false
		}
	}
	return tx.TxHash() != (chainhash.Hash{}) && tx.WitnessHash() != (chainhash.Hash{}) && tx.TxHash() != tx.WitnessHash()
}

// This is a passive projection of a verified block, not a consensus admission
// rule. In particular the synthetic input must never enter STP bookkeeping.
func (b *BaseIndexer) anchorSatsProjection(tx *wire.MsgTx) (int, bool) {
	if b.chaincfgParam.Net != wire.RegNet || !tx.IsNativeXAP() {
		return 0, false
	}
	if _, btc := common.DevBTCXAPAscendHint(tx); btc && common.CheckAnchorTxEncoding(tx) == nil && len(tx.TxIn[0].Witness) == 0 {
		if id := tx.TxHash(); id != (chainhash.Hash{}) && id == tx.WitnessHash() {
			return wire.BTCAnchorReceiptCount(tx.TxOut), true
		}
	}
	if common.IsDevETHNativeTAnchorForLegacyIndex(tx) {
		count := len(tx.TxOut)
		if count > 0 && wire.IsEmptyBTCXAPD3(tx.TxOut[count-1]) {
			count--
		}
		return count, true
	}
	return 0, false
}

// Only canonical blocks reach this legacy projection, never a proposed FF
// or an independent source verdict. Keep the original input/output ordinals;
// the controlled M spend's ordinary funding and optional change still count.
func (b *BaseIndexer) nativeMToTSatsProjection(block *common.Block, slot int) bool {
	if b.chaincfgParam.Net != wire.RegNet || b.chaincfgParam.POSV2Height != 32 ||
		block.Height != 35 || slot != 1 || len(block.Transactions) != 2 {
		return false
	}
	tx := block.Transactions[slot]
	msg := tx.MsgTx
	if msg == nil || !msg.IsNativeXAPSemiSpend() || msg.Version != wire.TxVersion ||
		len(msg.TxIn) != 2 || len(tx.Inputs) != 2 || len(msg.TxOut) < 1 || len(msg.TxOut) > 2 ||
		len(msg.TxOut) != len(tx.Outputs) || msg.TxIn[0].PreviousOutPoint.Index != 0 ||
		msg.TxIn[1].PreviousOutPoint.Index >= wire.AnchorTxOutIndex || len(msg.TxOut[0].Assets) != 2 {
		return false
	}
	if _, err := wire.EncodeNativeXAPBTCInboundTOutput(msg.TxOut[0], wire.MaxBlockPayload); err != nil {
		return false
	}
	return len(msg.TxOut) == 1 || msg.TxOut[1].Value > 0 && len(msg.TxOut[1].Assets) == 0 &&
		msg.TxOut[1].SAssets == nil && txscript.IsPayToTaproot(msg.TxOut[1].PkScript)
}

// Accepted local M outputs stay in the XAP index. Any transparent input
// and the optional public GAS change remain in the legacy index.
func (b *BaseIndexer) nativeMLocalProjection(block *common.Block, slot int) bool {
	if b.chaincfgParam.Net != wire.RegNet || slot == 0 {
		return false
	}
	tx := block.Transactions[slot]
	msg := tx.MsgTx
	if msg == nil || !msg.IsNativeXAPSemiSpend() || len(msg.TxIn) != len(tx.Inputs) || len(msg.TxOut) != len(tx.Outputs) {
		return false
	}
	if msg.IsJointFullExit() || txscript.NativeSemiD3(msg) || txscript.NativePrivateToT(msg) {
		return true
	}
	if msg.IsNativeXAPFConversion() {
		return txscript.NativeFConversionKind(msg) != 0
	}
	if len(msg.TxIn) == 1 && len(msg.TxOut) == 1 {
		out := msg.TxOut[0]
		return isLegacyPrivateM(out) || out != nil && out.SAssets == nil &&
			len(out.Assets) != 0 && txscript.IsPayToTaproot(out.PkScript)
	}
	if len(msg.TxIn) != 2 || len(msg.TxOut) < 2 || len(msg.TxOut) > 3 {
		return false
	}
	last := len(msg.TxOut) - 1
	for _, out := range msg.TxOut[:last] {
		if !isLegacyPrivateM(out) {
			return false
		}
	}
	change := msg.TxOut[last]
	return change != nil && change.SAssets == nil && len(change.Assets) == 1 &&
		change.Assets[0].Name == xwire.XAPName(xwire.SatCode)
}

func isLegacyPrivateM(out *wire.TxOut) bool {
	return out != nil && out.SAssets != nil && out.SAssets.Mode == wire.PrivacyModeSemi &&
		out.Value == 0 && len(out.Assets) == 0
}

// The remote payment is never a local UTXO. Prefetch and block
// processing retain each public return at its original position.
func omitNativeDeparture(tx *wire.MsgTx, i int) bool {
	if tx.IsNativeXAPSemiSpend() && tx.IsJointExit() || txscript.NativeTChange(tx) {
		return i <= 0 || i >= len(tx.TxOut) || tx.TxOut[i].SAssets != nil || len(tx.TxOut[i].Assets) == 0
	}
	return i != 1 || !txscript.NativeTPrivateChange(tx)
}

func isNativeTD3Projection(tx *wire.MsgTx) bool {
	if tx == nil || !tx.IsNativeXAP() || tx.IsNativeXAPSemiSpend() || tx.IsNativeXAPFullMove() {
		return false
	}
	for _, in := range tx.TxIn {
		if in != nil && in.PreviousOutPoint.Index == wire.AnchorTxOutIndex {
			return false // existing native FE projection is separate
		}
	}
	outputs, _, err := common.ClassifyNativeXAPDescends(tx, nil)
	return err != nil || len(outputs) != 0
}

// An output may be omitted only when the raw block matched the Node's already
// committed ordinary BTC D3 record or the existing verified BTC/ETH profile.
// Its real transparent inputs must still be removed from the index.
func (b *BaseIndexer) skipNativeTD3SatsProjection(block *common.Block, slot int, ordinaryBTCD3 bool) bool {
	// The node already validated this block. These departures consume local
	// prevouts. The output loops retain a local T return at its real vout.
	if slot > 0 && b.chaincfgParam.Net == wire.RegNet {
		msg := block.Transactions[slot].MsgTx
		semiExit := txscript.NativeSemiD3(msg) || msg.IsJointFullExit()
		if txscript.NativeTransparentD3(msg) || semiExit {
			return true
		}
	}
	return ordinaryBTCD3 && slot == 1 || b.nativeTD3SatsProjection(block, slot)
}

// The approved D3 consumes a real transparent R and creates no spendable
// local output. Preserve its raw slot and consume the indexed predecessor.
func (b *BaseIndexer) nativeTD3SatsProjection(block *common.Block, slot int) bool {
	if b.chaincfgParam.Net != wire.RegNet || b.chaincfgParam.POSV2Height != 32 ||
		block.Height != 35 || slot != 1 || len(block.Transactions) != 2 {
		return false
	}
	tx := block.Transactions[slot]
	msg := tx.MsgTx
	if !isNativeTD3Projection(msg) || msg.Version != wire.TxVersion || len(msg.TxIn) != 1 ||
		len(tx.Inputs) != 1 || msg.TxIn[0] == nil || len(msg.TxOut) != 1 || len(tx.Outputs) != 1 ||
		msg.TxOut[0] == nil || msg.TxIn[0].PreviousOutPoint.Index != 0 ||
		msg.TxOut[0].Value != 0 || msg.TxOut[0].SAssets != nil || len(msg.TxOut[0].Assets) != 1 {
		return false
	}
	outputs, _, err := common.ClassifyNativeXAPDescends(msg, nil)
	if err != nil || len(outputs) != 1 || outputs[0].Vout != 0 || outputs[0].Mode != 0 ||
		msg.TxOut[0].Assets[0].Name.Ticker != "gas" {
		return false
	}
	d := outputs[0].Descend
	if d.Destination == common.DevXAPBTCChain {
		return true // the existing BTC projection is unchanged
	}
	pay := d.PayScript
	return d.Destination == common.DevXAPETHChain && msg.TxOut[0].Assets[0].BindingSat == 0 &&
		len(pay) == 21 && pay[0] == 0x01 && [20]byte(pay[1:]) != ([20]byte{})
}

func (b *BaseIndexer) inputUtxo(input *common.Output) {
	for _, asset := range input.Assets {
		for _, address := range input.Address.Addresses {
			name := asset.Name.String()
			addrmap, ok := b.tickAddressMap[name]
			if !ok {
				// 不可能走到这里
				addrmap = make(map[string]*indexer.Decimal)
				b.tickAddressMap[name] = addrmap
			}
			addrmap[address] = indexer.DecimalSub(addrmap[address], &asset.Amount)
			if addrmap[address].Sign() < 0 {
				common.Log.Panicf("%s asset %s incorrect in %d:%d:%d", address, name, input.Height, input.TxId, input.N)
			}
		}
	}
	plainSats := input.Value
	if len(input.Assets) > 0 {
		plainSats -= input.Assets.GetBindingSatAmout()
	}
	if plainSats > 0 {
		for _, address := range input.Address.Addresses {
			name := indexer.ASSET_PLAIN_SAT.String()
			addrmap, ok := b.tickAddressMap[name]
			if !ok {
				// 不可能走到这里
				addrmap = make(map[string]*indexer.Decimal)
				b.tickAddressMap[name] = addrmap
			}
			addrmap[address] = indexer.DecimalSub(addrmap[address], indexer.NewDefaultDecimal(plainSats))
			if addrmap[address].Sign() < 0 {
				common.Log.Panicf("%s sats incorrect in %d:%d:%d", address, input.Height, input.TxId, input.N)
			}
		}
	}

	utxoId := indexer.ToUtxoId(input.Height, input.TxId, int(input.N))
	for _, address := range input.Address.Addresses {
		utxomap, ok := b.addressValueMap[address]
		if ok {
			utxomap.Op = 1
			delete(utxomap.Utxos, utxoId)
		} else {
			common.Log.Panicf("%s should be loaded before", address)
		}
	}
}

func (b *BaseIndexer) outputUtxo(output *common.Output) {
	for _, asset := range output.Assets {
		for _, address := range output.Address.Addresses {
			addrmap, ok := b.tickAddressMap[asset.Name.String()]
			if !ok {
				addrmap = make(map[string]*indexer.Decimal)
				b.tickAddressMap[asset.Name.String()] = addrmap
			}
			addrmap[address] = indexer.DecimalAdd(addrmap[address], &asset.Amount)
		}
	}
	plainSats := output.Value
	if len(output.Assets) > 0 {
		plainSats -= output.Assets.GetBindingSatAmout()
	}
	if plainSats > 0 {
		for _, address := range output.Address.Addresses {
			addrmap, ok := b.tickAddressMap[indexer.ASSET_PLAIN_SAT.String()]
			if !ok {
				addrmap = make(map[string]*indexer.Decimal)
				b.tickAddressMap[indexer.ASSET_PLAIN_SAT.String()] = addrmap
			}
			addrmap[address] = indexer.DecimalAdd(addrmap[address], indexer.NewDefaultDecimal(plainSats))
		}
	}
	utxoId := indexer.ToUtxoId(output.Height, output.TxId, int(output.N))
	for _, address := range output.Address.Addresses {
		utxomap, ok := b.addressValueMap[address]
		if !ok {
			common.Log.Panicf("%s should be loaded before", address)
			// 前面应该加载过了
			// utxomap = &indexer.AddressValueV2{
			// 	AddressType: uint32(output.Address.Type),
			// 	AddressId: 0,
			// 	Utxos: make(map[uint64]bool),
			// }
			// b.addressIdMap[address] = utxomap
		}
		utxomap.Utxos[utxoId] = output.Value
		utxomap.Op = 1
	}
}

func (b *BaseIndexer) SyncBlockWithHeight(height, tip int, updateDB bool) error {
	block := b.fetchBlock(height)
	if block == nil {
		return fmt.Errorf("can't fetch block %d", height)
	}
	ret := b.syncBlock(block, tip, updateDB)
	if ret != 0 {
		return fmt.Errorf("syncBlock %d failed, %v", height, ret)
	}
	return nil
}

func (b *BaseIndexer) SyncBlock(block *wire.MsgBlock, height, tip int, updateDB bool) error {
	return b.syncWireBlockSatsProjection(block, height, tip, updateDB, false)
}

func (b *BaseIndexer) syncWireBlockSatsProjection(block *wire.MsgBlock, height, tip int, updateDB, ordinaryBTCD3 bool) error {
	bk := ConvertBlock(block, height, b.chaincfgParam)
	ret := b.syncBlockSatsProjection(bk, tip, updateDB, ordinaryBTCD3, nil)
	if ret != 0 {
		return fmt.Errorf("syncBlock %d failed, %v", height, ret)
	}
	return nil
}

func (b *BaseIndexer) loadUtxoFromDB(utxostr string) error {
	return b.db.View(func(txn indexer.ReadBatch) error {
		return b.loadUtxoFromTxn(utxostr, txn)
	})
}

func (b *BaseIndexer) loadUtxoFromTxn(utxostr string, txn indexer.ReadBatch) error {
	utxo := &common.UtxoValueInDB{}
	dbKey := db.GetUTXODBKey(utxostr)
	err := db.GetValueFromTxn(dbKey, utxo, txn)
	if err == indexer.ErrKeyNotFound {
		return err
	}
	if err != nil {
		common.Log.Errorf("failed to get value of utxo: %s, %v", utxostr, err)
		return err
	}

	var addresses common.ScriptPubKey
	for _, addressId := range utxo.AddressIds {
		address, err := db.GetAddressByIDFromTxn(txn, addressId)
		if err != nil {
			common.Log.Errorf("failed to get address by id %d, utxo: %s, utxoId: %d, err: %v", addressId, utxostr, utxo.UtxoId, err)
			return err
		}
		_, ok := b.addressValueMap[address]
		if !ok {
			data, err := db.GetAddressDataFromDBTxnV2(txn, address)
			if err != nil {
				common.Log.Errorf("failed to get address data by address %s, utxo: %s, utxoId: %d, err: %v", address, utxostr, utxo.UtxoId, err)
				return err
			}
			b.addressValueMap[address] = indexer.ToAddressValueV2(data)
		}
		addresses.Addresses = append(addresses.Addresses, address)
	}
	addresses.Type = int(utxo.AddressType)
	addresses.ReqSig = int(utxo.ReqSig)
	if addresses.Type == int(txscript.ContractTy) {
		// Stored contract outputs retain their canonical address, not the
		// script bytes. Restore the script before handing spent inputs to
		// contract history indexing, just as for an in-memory output.
		if len(addresses.Addresses) != 1 || b.chaincfgParam == nil {
			return fmt.Errorf("invalid stored contract address for UTXO %s", utxostr)
		}
		script, err := addressToPkScript(addresses.Addresses[0], b.chaincfgParam.Name)
		if err != nil {
			return fmt.Errorf("restore contract script for UTXO %s: %w", utxostr, err)
		}
		if txscript.GetScriptClass(script) != txscript.ContractTy {
			return fmt.Errorf("stored address for contract UTXO %s is not a contract", utxostr)
		}
		addresses.PkScript = script
	}

	// TODO 对于多签的utxo，目前相当于把这个utxo给第一个地址
	height, txid, vout := indexer.FromUtxoId(utxo.UtxoId)
	b.utxoIndex.Index[utxostr] = &common.Output{Height: height, TxId: txid,
		Value:   utxo.Value,
		Address: &addresses,
		N:       uint32(vout),
		Assets:  utxo.Assets}
	return nil
}

func (b *BaseIndexer) loadReferrerFromDB(address string) (*common.ReferrerInfo, error) {
	referrer, ok := b.utxoIndex.ReferrerMap[address]
	if ok {
		return referrer, nil
	}

	referrer, err := stp.GetReferrerFromDB(b.db, address)
	if err != nil {
		return nil, err
	}
	b.utxoIndex.ReferrerMap[address] = referrer
	return referrer, nil
}

func (b *BaseIndexer) prefetchTickerInfoFromDB(name string, divisibility int, addresses []string, txn indexer.ReadBatch) {
	addrmap, ok := b.tickAddressMap[name]
	if !ok {
		addrmap = make(map[string]*indexer.Decimal)
		b.tickAddressMap[name] = addrmap
	}
	for _, addr := range addresses {
		_, ok := addrmap[addr]
		if !ok {
			addrValue, ok := b.addressValueMap[addr]
			if !ok {
				data, err := db.GetAddressDataFromDBTxnV2(txn, addr)
				if err != nil {
					common.Log.Errorf("failed to get address data by address %s: %v", addr, err)
					continue
				}
				b.addressValueMap[addr] = indexer.ToAddressValueV2(data)
			}
			amt, err := stp.GetTickerHolderInfoFromDBTxn(txn, name, addrValue.AddressId)
			if err != nil {
				amt = indexer.NewDecimal(0, divisibility)
			}
			addrmap[addr] = amt
		}
	}
}

func (b *BaseIndexer) prefetchIndexesFromDB(block *common.Block, ordinaryBTCD3 bool, plan projectedBlock) {
	//startTime := time.Now()

	// TODO 跑数据性能下降时，需要优化这个函数。参考indexer的同名函数。
	b.db.View(func(txn indexer.ReadBatch) error {
		for slot, tx := range block.Transactions {
			if plan[tx] == nil && b.omitLegacyXAPProjection(tx.MsgTx) {
				continue
			}
			rows := b.publicRows(block, slot, ordinaryBTCD3, plan)
			for vin, input := range tx.Inputs {
				if rows.skipInput(vin) {
					continue
				}
				if input.Vout >= wire.AnchorTxOutIndex {
					continue
				}

				utxo := indexer.GetUtxo(block.Height, input.Txid, int(input.Vout))
				output, ok := b.utxoIndex.Index[utxo]
				if !ok {
					err := b.loadUtxoFromTxn(utxo, txn)
					if err == indexer.ErrKeyNotFound {
						// 该区块生成的utxo，还没有进入b.utxoIndex.Index
						continue
					} else if err != nil {
						common.Log.Panicf("failed to get value of utxo: %s, %v", utxo, err)
					}
					output = b.utxoIndex.Index[utxo]
				}

				for _, asset := range output.Assets {
					name := asset.Name.String()
					b.prefetchTickerInfoFromDB(name, asset.Amount.Precision, output.Address.Addresses, txn)
				}
				b.prefetchTickerInfoFromDB(indexer.ASSET_PLAIN_SAT.String(), 0, output.Address.Addresses, txn)
			}

			for i, output := range tx.Outputs {
				if rows.skipOutput(tx.MsgTx, i) {
					continue
				}
				// 包括op_return 和unknown这两种地址
				for _, address := range output.Address.Addresses {
					_, ok := b.addressValueMap[address]
					if !ok {
						data, err := db.GetAddressDataFromDBTxnV2(txn, address)
						if err != nil {
							addressId := b.generateAddressId()
							common.Log.Debugf("generateAddressId %d %s", addressId, address)
							b.addressValueMap[address] = &indexer.AddressValueV2{
								AddressType: (output.Address.Type),
								AddressId:   addressId,
								Op:          1,
								Utxos:       make(map[uint64]int64),
							}
						} else {
							b.addressValueMap[address] = indexer.ToAddressValueV2(data)
						}
					}
				}

				for _, asset := range output.Assets {
					name := asset.Name.String()
					b.prefetchTickerInfoFromDB(name, asset.Amount.Precision, output.Address.Addresses, txn)
				}
				b.prefetchTickerInfoFromDB(indexer.ASSET_PLAIN_SAT.String(), 0, output.Address.Addresses, txn)
			}
		}

		return nil
	})

	//common.Log.Infof("BaseIndexer.prefetchIndexesFromDB-> prefetched in %v\n", time.Since(startTime))
}

func (b *BaseIndexer) loadSyncStatsFromDB() {

	syncStats := &SyncStats{}
	err := db.GetValueFromDB([]byte(SyncStatsKey), syncStats, b.db)
	if err == indexer.ErrKeyNotFound {
		common.Log.Info("BaseIndexer.LoadSyncStatsFromDB-> No sync stats found in db")
		syncStats.SyncHeight = -1
	} else if err != nil {
		common.Log.Panicf("BaseIndexer.LoadSyncStatsFromDB failed, %v", err)
	}
	common.Log.Infof("stats: %v", syncStats)
	common.Log.Infof("Code Ver: %s", common.SATOSHINET_INDEXER_VERSION)
	common.Log.Infof("DB Ver: %s", b.GetBaseDBVer())

	if syncStats.ReorgsDetected == nil {
		syncStats.ReorgsDetected = make([]int, 0)
	}

	b.stats = syncStats
	b.lastHash = b.stats.SyncBlockHash
	b.lastHeight = b.stats.SyncHeight
}

// triggerReorg is meant to be used for debugging and tests only
// I used it to simulate a reorg
// func (b *BaseIndexer) triggerReorg() {
// 	common.Log.Errorf("set reorg flag when test")
// 	b.lastHash = "wrong"
// }

func (b *BaseIndexer) generateAddressId() uint64 {
	id := b.stats.AddressCount
	b.stats.AddressCount++
	return id
}

// 耗时很长。仅用于在数据编译完成时验证数据，或者测试时验证数据。
func (b *BaseIndexer) CheckSelf() bool {

	common.Log.Info("BaseIndexer->checkSelf ... ")
	// for height, leak := range b.leakBlocks.SatsLeakBlocks {
	// 	common.Log.Infof("block %d leak %d", height, leak)
	// }
	// common.Log.Infof("Total leaks %d", b.leakBlocks.TotalLeakSats)

	startTime := time.Now()

	// 当前instance中的stats，其addressCounnt跟数据库不一致，需要从数据库中读取
	syncStats := &SyncStats{}
	err := db.GetValueFromDB([]byte(SyncStatsKey), syncStats, b.db)
	if err == indexer.ErrKeyNotFound {
		common.Log.Info("no db")
		return true
	} else if err != nil {
		common.Log.Panicf("BaseIndexer.LoadSyncStatsFromDB failed, %v", err)
	}

	common.Log.Infof("stats: %v", b.stats)
	common.Log.Infof("Code Ver: %s", common.SATOSHINET_INDEXER_VERSION)
	common.Log.Infof("DB Ver: %s", b.GetBaseDBVer())
	// totalSats := common.FirstOrdinalInTheory(b.stats.SyncHeight + 1)
	// common.Log.Infof("expected total sats %d", totalSats)
	// common.Log.Infof("total leak sats %d", totalSats-b.stats.TotalSats)

	ascendSats1 := int64(0)

	startTime2 := time.Now()
	common.Log.Infof("calculating in %s table ...", common.DB_KEY_BLOCK)

	for i := 0; i <= b.stats.SyncHeight; i++ {
		key := db.GetBlockDBKey(i)
		value := common.BlockValueInDB{}
		err := db.GetValueFromDB(key, &value, b.db)
		if err != nil {
			common.Log.Panicf("GetValueFromDB %s error: %v", key, err)
		}
		if value.Height != i {
			common.Log.Panicf("block %d invalid value %d", i, value.Height)
		}

		ascendSats1 += value.OutputSats - value.InputSats
	}

	common.Log.Infof("total address %d", syncStats.AddressCount)
	for i := uint64(0); i < (syncStats.AddressCount); i++ {
		addr, err := db.GetAddressByIDFromDB(b.db, i)
		if err != nil {
			common.Log.Panicf("GetAddressByIDFromDB %d error: %v", i, err)
		}
		id, err := db.GetAddressIdFromDB(b.db, addr)
		if err != nil {
			common.Log.Panicf("GetAddressIdFromDB %d error: %v", i, err)
		}
		if id != i {
			common.Log.Panicf("address id different %d %d", i, id)
		}
	}

	// 计算下聪网上有多少聪，是否跟状态一致
	if ascendSats1 != b.stats.TotalAscendSats {
		common.Log.Panicf("sats amount different. %d %d", ascendSats1, b.stats.TotalAscendSats)
	}

	common.Log.Infof("%s table takes %v", common.DB_KEY_BLOCK, time.Since(startTime2))

	descendSats := int64(0)
	satsInUtxo := int64(0)
	utxoCount := 0
	nonZeroUtxo := 0
	addressInUtxo := 0
	addressesInT1 := make(map[uint64]bool, 0)
	utxosInT1 := make(map[uint64]bool, 0)
	startTime2 = time.Now()
	common.Log.Infof("calculating in %s table ...", common.DB_KEY_UTXO)

	b.db.BatchRead([]byte(common.DB_KEY_UTXO), false, func(k, v []byte) error {

		var value common.UtxoValueInDB

		err := db.DecodeBytes(v, &value)
		if err != nil {
			common.Log.Panicf("item.Value error: %v", err)
		}
		utxoCount++
		if value.AddressType == uint16(txscript.NullDataTy) ||
			value.AddressType == uint16(txscript.NonStandardTy) {
			descendSats += value.Value
		} else {
			// 用于打印不存在table2中的utxo
			// if value.UtxoId == 0x17453400960000 {
			// 	key := item.Key()
			// 	str, _ := db.GetUtxoByDBKey(key)
			// 	common.Log.Infof("%x %s", value.UtxoId, str)
			// }

			sats := value.Value
			// if sats > 0 {
			nonZeroUtxo++
			//}

			satsInUtxo += sats
			utxosInT1[value.UtxoId] = true

			for _, addressId := range value.AddressIds {
				addressesInT1[addressId] = true
			}
		}

		return nil
	})
	addressInUtxo = len(addressesInT1)

	common.Log.Infof("%s table takes %v", common.DB_KEY_UTXO, time.Since(startTime2))
	common.Log.Infof("1. utxo: %d(%d), sats %d, descend %d, address %d", utxoCount, nonZeroUtxo, satsInUtxo, descendSats, addressInUtxo)

	satsInAddress := int64(0)
	allAddressCount := 0
	allutxoInAddress := 0
	nonZeroUtxoInAddress := 0
	addressesInT2 := make(map[uint64]bool, 0)
	utxosInT2 := make(map[uint64]bool, 0)
	startTime2 = time.Now()
	common.Log.Infof("calculating in %s table ...", indexer.DB_KEY_ADDRESSV2)
	b.db.BatchRead([]byte(indexer.DB_KEY_ADDRESSV2), false, func(k, v []byte) error {

		var value indexer.AddressValueInDBV2
		err := db.DecodeBytesWithProto3(v, &value)
		if err != nil {
			common.Log.Panicf("item.Value error: %v", err)
		}

		validUtxo := false
		for _, utxoId := range value.Utxos {
			allutxoInAddress++

			if value.AddressType == int32(txscript.NullDataTy) ||
				value.AddressType == int32(txscript.NonStandardTy) {
				continue
			}
			utxosInT2[utxoId.UtxoId] = true
			validUtxo = true
		}
		if validUtxo {
			addressesInT2[value.AddressId] = true
		}

		return nil
	})
	allAddressCount = len(addressesInT2)
	nonZeroUtxoInAddress = len(utxosInT2)

	common.Log.Infof("%s table takes %v", common.DB_KEY_ADDRESSVALUE, time.Since(startTime2))
	common.Log.Infof("2. utxo: %d(%d), sats %d, address %d", allutxoInAddress, nonZeroUtxoInAddress, satsInAddress, allAddressCount)

	common.Log.Infof("utxos not in table %s", common.DB_KEY_ADDRESSVALUE)
	utxos1 := findDifferentItems(utxosInT1, utxosInT2)
	if len(utxos1) > 0 {
		b.printfUtxos(utxos1)
		common.Log.Panic("different utxos1")
	}

	common.Log.Infof("utxos not in table %s", common.DB_KEY_UTXO)
	utxos2 := findDifferentItems(utxosInT2, utxosInT1)
	if len(utxos2) > 0 {
		b.printfUtxos(utxos2)
		common.Log.Panicf("different utxos2 %v", utxos2)
	}

	common.Log.Infof("address not in table %s", common.DB_KEY_ADDRESSVALUE)
	utxos3 := findDifferentItems(addressesInT1, addressesInT2)
	for uid := range utxos3 {
		str, _ := db.GetAddressByIDFromDB(b.db, uid)
		common.Log.Infof("%s", str)
	}

	common.Log.Infof("address not in table %s", common.DB_KEY_UTXO)
	utxos4 := findDifferentItems(addressesInT2, addressesInT1)
	for uid := range utxos4 {
		str, _ := db.GetAddressByIDFromDB(b.db, uid)
		common.Log.Infof("%s", str)
	}

	if len(utxos1) > 0 || len(utxos2) > 0 || len(utxos3) > 0 || len(utxos4) > 0 {
		common.Log.Panic("utxos or address differents")
	}

	if addressInUtxo != allAddressCount {
		common.Log.Panicf("address count different %d %d", addressInUtxo, allAddressCount)
	}

	if nonZeroUtxo != nonZeroUtxoInAddress {
		common.Log.Panicf("utxo different %d %d", nonZeroUtxo, nonZeroUtxoInAddress)
	}

	// testnet: block 26432 多奖励了0.001btc，2642多奖励了0.0015，所以测试网络对比数据会有异常，只在主网上验证
	// mainnet: 早期软件原因有些块没有拿到足够的奖励，比如124724
	// if b.stats.TotalSats != satsInAddress {
	// 	common.Log.Panicf("sats wrong %d %d", satsInAddress, b.stats.TotalSats)
	// }

	b.setDBVersion()

	common.Log.Infof("DB checked successfully, %v", time.Since(startTime))
	return true
}

// map1不存在map2的key
func findDifferentItems(map1, map2 map[uint64]bool) map[uint64]bool {
	differentItems := make(map[uint64]bool)
	for key := range map1 {
		if _, exists := map2[key]; !exists {
			differentItems[key] = true
		}
	}

	return differentItems
}

// only for test
func (b *BaseIndexer) printfUtxos(utxos map[uint64]bool) map[uint64]string {
	result := make(map[uint64]string)
	b.db.BatchRead([]byte(common.DB_KEY_UTXO), false, func(k, v []byte) error {

		var value common.UtxoValueInDB
		err := db.DecodeBytes(v, &value)
		if err != nil {
			common.Log.Errorf("item.Value error: %v", err)
			return err
		}

		// 用于打印不存在table2中的utxo
		if _, ok := utxos[value.UtxoId]; ok {
			str, err := db.GetUtxoByDBKey(k)
			if err == nil {
				common.Log.Infof("%x %s %d", value.UtxoId, str, value.Value)
				result[value.UtxoId] = str
				if len(result) >= 10 {
					common.Log.Infof("too many utxo to print")
					return fmt.Errorf("too many utxo...")
				}
			}

			// delete(utxos, value.UtxoId)
			// if len(utxos) == 0 {
			// 	return nil
			// }
		}

		return nil
	})

	return result
}

func (b *BaseIndexer) setDBVersion() {
	err := db.SetRawValueToDB([]byte(BaseDBVerKey), []byte(common.BASE_DB_VERSION), b.db)
	if err != nil {
		common.Log.Panicf("Error setting in db %v", err)
	}
}

func (b *BaseIndexer) GetBaseDBVer() string {
	value, err := db.GetRawValueFromDB([]byte(BaseDBVerKey), b.db)
	if err != nil {
		common.Log.Errorf("GetRawValueFromDB failed %v", err)
		return ""
	}

	return string(value)
}

func (b *BaseIndexer) GetBaseDB() indexer.KVDB {
	return b.db
}

func (b *BaseIndexer) GetSyncHeight() int {
	b.mutex.RLock()
	defer b.mutex.RUnlock()
	return b.stats.SyncHeight
}

func (b *BaseIndexer) GetSyncBase() *SyncBase {
	b.mutex.RLock()
	defer b.mutex.RUnlock()
	syncBase := b.stats.SyncBase
	return &syncBase
}

func (b *BaseIndexer) SetSyncBase(sync *SyncBase) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	b.stats.SyncBase = *sync
}

func (b *BaseIndexer) GetHeight() int {
	b.mutex.RLock()
	defer b.mutex.RUnlock()
	return b.lastHeight
}

// GetInternalTip returns the height and hash from the same in-memory snapshot.
// Node consensus code must compare both fields before consulting index state.
func (b *BaseIndexer) GetInternalTip() (int, string) {
	b.mutex.RLock()
	defer b.mutex.RUnlock()
	return b.lastHeight, b.lastHash
}

func (b *BaseIndexer) GetChainTip() int {
	b.mutex.RLock()
	defer b.mutex.RUnlock()
	return b.stats.ChainTip
}

func (b *BaseIndexer) SetReorgHeight(height int) {
	b.stats.ReorgsDetected = append(b.stats.ReorgsDetected, height)
	err := db.GobSetDB([]byte(SyncStatsKey), b.stats, b.db)
	if err != nil {
		common.Log.Panicf("Error setting in db %v", err)
	}
}

func (b *BaseIndexer) GetBlockHistory() int {
	return b.keepBlockHistory
}

func (p *BaseIndexer) GetBlockInBuffer(height int) *common.BlockValueInDB {
	for _, block := range p.blockVector {
		if block.Height == height {
			return block
		}
	}

	return nil
}

func (p *BaseIndexer) getAddressId(address string) (uint64, int) {
	value, ok := p.addressValueMap[address]
	if !ok {
		common.Log.Errorf("can't find addressId %s", address)
		return indexer.INVALID_ID, -1
	}
	return value.AddressId, value.Op
}

// 服务节点是引导节点，并且有足够资产才算是
func (p *BaseIndexer) IsCoreNodeAscend(ascend *common.AscendData) bool {
	if hex.EncodeToString(ascend.PubA) == indexer.GetBootstrapPubKey() {
		return p.HasCoreNodeEligibility(ascend.Height, ascend.Assets)
	}
	return false
	// 连接core node的都只是普通miner
}

func (p *BaseIndexer) HasCoreNodeEligibility(height int, assets wire.TxAssets) bool {
	coreAssetName := indexer.GetStakeAssetNameWithHeightL2(height)
	coreAssetAmount := indexer.GetStakeAssetAmtWithHeightL2(height)
	for _, asset := range assets {
		if asset.Name.String() == coreAssetName {
			return asset.Amount.Int64() >= coreAssetAmount
		}
	}
	return false
}

// 暂时等于corenode
func (p *BaseIndexer) HasMinerEligibility(height int, assets wire.TxAssets) bool {
	return p.HasCoreNodeEligibility(height, assets)
}
