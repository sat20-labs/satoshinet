//go:build xap_plan_chain

package blockchain

import (
	"crypto/sha256"
	"encoding/binary"
	"maps"
	"slices"

	assetcommon "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

const planMTag byte = 0x4d

func (b *BlockChain) PlanMProfile() *txscript.PlanM {
	if b.plan.XAPPlan == nil || b.plan.XAPPlan.M == nil {
		return nil
	}
	profile := *b.plan.XAPPlan.M
	return &profile
}

// The only persistent profile data are a tag, the local slot and a
// deterministic commitment in the existing instance seal. No wallet data.
func (s *PlanSource) semiScope(u [32]byte) []byte {
	p := s.M
	h := sha256.New()
	h.Write([]byte("xap/" + envelope.PlanName + "/account/native-m/"))
	h.Write(u[:])
	h.Write(chaincfg.XAPParams().GenesisHash[:])
	h.Write(s.PoolOwner[:])
	if domain := p.AccountDomain(); domain != ([32]byte{}) {
		h.Write(domain[:])
	}
	num := func(v uint64) { h.Write(binary.BigEndian.AppendUint64(nil, v)) }
	num(uint64(wire.TxVersion))
	num(uint64(p.Tickers().Version))
	num(p.Tickers().Height)
	gas := p.Gas()
	h.Write(gas.Deployment.Chain[:])
	h.Write([]byte(gas.Deployment.HostTxID))
	h.Write([]byte{gas.Precision})
	num(uint64(len(s.Chains)))
	for _, a := range s.Chains {
		num(uint64(a.Chain))
		num(a.Start)
	}
	slots := p.Slots()
	num(uint64(len(slots)))
	for _, k := range slices.Sorted(maps.Keys(slots)) {
		h.Write([]byte{k})
		num(uint64(slots[k]))
	}
	v := p.Verifiers()
	num(uint64(v.Budget().Bytes))
	num(v.Budget().Work)
	for _, pin := range v.Pins() {
		num(uint64(len(pin.Relation)))
		h.Write([]byte(pin.Relation))
		h.Write(pin.Fingerprint[:])
	}
	if f := p.Full(); f != nil {
		pin := f.Pin()
		h.Write(pin[:])
	}
	return h.Sum([]byte{planMTag, p.Slot()})
}

func (b *BlockChain) pinPlanM() error {
	if b.plan.XAPPlan == nil || b.plan.XAPPlan.Export == nil {
		return nil
	}
	if b.devBTCNativeM != nil || b.devXAPCombined != nil {
		return ErrDevXAPCombinedDisabled
	}
	if b.assetIndexerMgr != nil {
		b.assetIndexerMgr.SetPlanInputs(b.PlanPrivateInputs)
	}
	return b.db.Update(func(tx database.Tx) error {
		meta := tx.Metadata()
		if bucket := meta.Bucket(devBTCNativeMReceiptBucket); bucket != nil {
			if b.plan.matchesScope(bucket.Get(devBTCNativeMScopeKey)) {
				return nil
			}
			return ErrDevXAPCombinedDisabled
		}
		if meta.Get(chainStateKeyName) != nil {
			return ErrDevXAPCombinedDisabled
		}
		bucket, err := meta.CreateBucketIfNotExists(devBTCNativeMReceiptBucket)
		if err != nil {
			return err
		}
		return bucket.Put(devBTCNativeMScopeKey, b.plan.itemScope())
	})
}

// Startup authenticates the entire seal before any UTXO or undo read.
func planMSlot(tx database.Tx) (byte, bool) {
	if tx != nil {
		if b := tx.Metadata().Bucket(devBTCNativeMReceiptBucket); b != nil {
			raw := b.Get(devBTCNativeMScopeKey)
			if len(raw) == 34 && raw[0] == planMTag {
				return raw[1], true
			}
		}
	}
	return 0, false
}

var planGasName = wire.AssetName{Protocol: "xap", Type: "f", Ticker: "gas"}

// A private input need not expose the name of any asset. Authenticate
// newly visible T outputs against registrations at this exact parent.
func (s *PlanSource) semiView(tx *wire.MsgTx, point chainview.Point, head indexapi.Frontier, registry map[wire.AssetName]nativeXAPDeploymentRef) (txcore.View, *nativeXAPDeploymentRef, error) {
	var z txcore.View
	facts := make(map[wire.AssetName]txscript.NativeXAPRegisteredAsset)
	for name, d := range registry {
		facts[name] = txscript.NativeXAPRegisteredAsset{Precision: d.precision, Deployment: txscript.NativeXAPDeployment{Chain: d.hostChain, HostTxID: d.hostTxID.String()}}
	}
	for _, out := range tx.TxOut {
		for _, a := range out.Assets {
			if _, ok := facts[a.Name]; ok {
				continue
			}
			f, err := s.Registered(point, head, a.Name)
			if err != nil {
				return z, nil, err
			}
			facts[a.Name] = f
		}
	}
	if txscript.NativeCD3(tx) {
		name := wire.AssetName{Protocol: "xap", Type: "f", Ticker: tx.TxOut[0].SAssets.NativeTicker()}
		f, err := s.Registered(point, head, name)
		if err != nil {
			return z, nil, err
		}
		if old, found := facts[name]; found && old != f {
			return z, nil, chainview.ErrHistory
		}
		facts[name] = f
	}
	v, err := s.M.View(point.Height+1, facts)
	if err != nil {
		return z, nil, err
	}
	f := s.M.Gas()
	hash, err := chainhash.NewHashFromStr(f.Deployment.HostTxID)
	if err != nil {
		return z, nil, err
	}
	gas := &nativeXAPDeploymentRef{name: planGasName, precision: f.Precision, hostChain: f.Deployment.Chain, hostTxID: *hash}
	return v, gas, nil
}

// Reprice the actual journal inputs and public fee proved at acceptance.
// Hidden principal is never reconstructed from the miner's reward.
func (b *BlockChain) addSemiGas(tx *wire.MsgTx, rows []SpentTxOut, height uint64, fees *wire.TxAssets, reward *int64) error {
	p := b.PlanMProfile()
	if p == nil || len(rows) != len(tx.TxIn) {
		return chainview.ErrHistory
	}
	prev := nativeXAPJournalPrevouts(rows)
	for i, r := range rows {
		if !r.NativeT && txscript.PlanSat(prev[i]) {
			continue
		}
		if r.IsCoinBase || r.Amount != 0 || r.NativeT == (r.SAssets != nil) ||
			r.SAssets != nil && (r.SAssets.Mode != wire.PrivacyModeSemi && (!p.LocalF(tx) || r.SAssets.Mode != wire.PrivacyModeFull) || r.SAssets.SpendChain != uint32(p.Slot())) {
			return chainview.ErrHistory
		}
	}
	debit, sats, err := p.LocalFee(tx, prev, height)
	if err != nil {
		return chainview.ErrHistory
	}
	total, ok := addNativeXAPSatValue(*reward, sats)
	if !ok {
		return chainview.ErrHistory
	}
	*reward = total
	if debit.Sign() == 0 {
		return nil
	}
	precision := p.Gas().Precision
	return fees.Merge(wire.TxAssets{{Name: planGasName, Amount: assetcommon.Decimal{Precision: int(precision), Value: debit}}})
}
