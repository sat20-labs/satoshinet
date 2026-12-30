//go:build xap_plan_chain

package template

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"math/big"

	common "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/contract"
	fw "github.com/sat20-labs/satoshinet/contract/framework"
	idx "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/amount"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// MarketBook is a replay view of the existing two template runtimes. It
// owns no database. Discarding the view discards every provisional effect.
type MarketBook struct {
	// Calls and States only cover this block and its open orders.
	// Read them after matching the observed RESULT transactions.
	Settlements []*SettlementPlan
	Calls       map[string]string
	States      map[string]string
	Store       *RuntimeStore
	custody     map[wire.OutPoint]UTXO
}

func (b *MarketBook) Holds(id wire.OutPoint) bool {
	if b == nil {
		return false
	}
	_, ok := b.custody[id]
	return ok
}

func (b *MarketBook) funding(addr ContractAddress) ([]UTXO, error) {
	var rows []UTXO
	for _, u := range b.custody {
		if u.Contract.EncodeAddress() == addr.EncodeAddress() {
			rows = append(rows, u.Clone())
		}
	}
	fw.SortUTXOsForCanonicalSelection(rows)
	return rows, nil
}

func (b *MarketBook) record(tx *wire.MsgTx, height int64) error {
	rows, err := fw.ContractUTXOsFromTx(tx, TestnetContractPrefix, ContractTypeTemplate, height)
	if err != nil {
		return err
	}
	for _, in := range tx.TxIn {
		delete(b.custody, in.PreviousOutPoint)
	}
	for _, u := range rows {
		id, err := fw.ResultWireOutPoint(u.OutPoint)
		if err != nil {
			return err
		}
		if b.Holds(*id) {
			return fmt.Errorf("duplicate market funding %s", id)
		}
		b.custody[*id] = u
	}
	return nil
}

func marketScript(o ResultOutput) ([]byte, error) {
	if a, err := contract.DecodeContractAddress(o.To); err == nil {
		return contract.ContractPkScript(a)
	}
	a, err := btcutil.DecodeAddress(o.To, chaincfg.XAPParams())
	if err != nil {
		return nil, err
	}
	return txscript.PayToAddrScript(a)
}

// MarketStep only receives work already authenticated by the XAP native
// path. Resolve the actor from the signed final input, not a caller field.
type MarketStep struct {
	Height    int64
	Calls     []*wire.MsgTx
	Previous  PreviousOutputScriptResolver
	Precision fw.AssetPrecisionResolver
	Gas       GasConfig
}

func (b *MarketBook) Next(q MarketStep) (*MarketBook, []*wire.MsgTx, error) {
	if q.Height <= 0 || q.Precision == nil {
		return nil, nil, wire.ErrMarketRoute
	}
	next := &MarketBook{Store: NewRuntimeStore(), custody: make(map[wire.OutPoint]UTXO)}
	if b != nil {
		next.Store = b.Store.Clone()
		for id, row := range b.custody {
			next.custody[id] = row
		}
	}
	for _, tx := range q.Calls {
		if tx == nil || !tx.IsNativeXAP() || xwire.MarketCall(tx.TxOut) == 0 {
			return nil, nil, wire.ErrMarketRoute
		}
	}
	key, err := hex.DecodeString(common.GetBootstrapPubKeyForChain("testnet"))
	if err != nil {
		return nil, nil, err
	}
	q.Gas.BootstrapAddress, err = idx.PubKeyBytesToP2TRAddress(key, chaincfg.XAPParams())
	if err != nil {
		return nil, nil, err
	}
	next.States = make(map[string]string)
	exec, err := executeBlock(BlockExecutionRequest{Txs: q.Calls, Store: next.Store, GasConfig: q.Gas, ContractPrefix: TestnetContractPrefix,
		BlockHeight: q.Height, ContractUTXOs: next.funding, AssetPrecision: q.Precision,
		ResolveInvoker: LastInputPreviousOutputInvokerResolver(chaincfg.XAPParams(), q.Previous), ResolveScript: marketScript}, next.States)
	if err != nil {
		return nil, nil, err
	}
	next.Settlements = exec.SettlementPlans
	next.Calls = make(map[string]string)
	for _, r := range exec.Records {
		if r.TxID == "" || r.CallID == "" {
			continue
		}
		next.Calls[r.TxID] = r.CallID
		if r.Status != ResultStatusSuccess {
			next.States[r.CallID] = "marketFailed"
		} else if next.States[r.CallID] == "" {
			next.States[r.CallID] = "marketDone"
		}
	}
	for _, r := range next.Store.runtimes {
		switch r.Contract().(type) {
		case *AMMContract, *LimitOrderContract:
		default:
			return nil, nil, wire.ErrMarketRoute
		}
		if !wire.MarketAsset(contractAssetName(r.Contract())) {
			return nil, nil, wire.ErrMarketRoute
		}
	}
	for _, tx := range q.Calls {
		if err := next.record(tx, q.Height); err != nil {
			return nil, nil, err
		}
	}
	if len(exec.ResultPlans) == 0 {
		return next, nil, nil
	}
	results, err := fw.BuildContractResultTxs(fw.ResultTxBuildRequest{Status: ResultStatusSuccess, Plans: exec.ResultPlans, ResolveScript: marketScript},
		fw.ResultTxBuildOptions{UseInputUTXOs: true, PlanCount: resultPlanCount})
	if err != nil {
		return nil, nil, err
	}
	for _, tx := range results {
		for _, in := range tx.TxIn {
			if !next.Holds(in.PreviousOutPoint) {
				return nil, nil, fmt.Errorf("unknown template result funding %s", in.PreviousOutPoint)
			}
		}
		if err := next.record(tx, q.Height); err != nil {
			return nil, nil, err
		}
	}
	return next, results, nil
}

// Byte comparison includes the result code, full funding list, ordered
// outputs, the payout mode, contract carry and any gas refunds.
func MatchMarketResults(want, got []*wire.MsgTx) error {
	if len(want) != len(got) {
		return fmt.Errorf("market result count %d, expected %d", len(got), len(want))
	}
	for i, tx := range want {
		var a, b bytes.Buffer
		if got[i] == nil || tx.Serialize(&a) != nil || got[i].Serialize(&b) != nil || !bytes.Equal(a.Bytes(), b.Bytes()) {
			return fmt.Errorf("market result %d differs from template execution", i)
		}
	}
	return nil
}

// MarketFees prices both the call and its separately funded RESULT at
// inclusion height. Each charge rounds up once to the actual GAS unit.
func MarketFees(deploy bool, height uint64, precision uint8) (base, result *big.Int, err error) {
	if precision > 38 || height>>63 != 0 {
		return nil, nil, wire.ErrMarketRoute
	}
	limit := contract.InvokeBaseGas
	if deploy {
		limit = contract.DeployBaseGas
	}
	p := fw.AssetPrecisionPolicy{Fallback: int(precision), Resolve: func(string) (int, bool) { return int(precision), true }}
	a, e := contract.GasFeeDecimalAtHeight(limit, height)
	if e != nil {
		return nil, nil, e
	}
	b, e := contract.GasFeeDecimalAtHeight(contract.ResultBaseGas, height)
	if e != nil {
		return nil, nil, e
	}
	return p.NormalizeUp(contract.MainnetGasAssetName, a).Value, p.NormalizeUp(contract.MainnetGasAssetName, b).Value, nil
}

// A bid tracks remaining sats. Show the unfilled quantity at the signed
// limit, even when it was partially executed at a better price.
func OpenMarketQuantity(item *InvokeItem) (string, error) {
	if item.OrderType == OrderTypeSell && item.RemainingAmt != nil {
		return item.RemainingAmt.String(), nil
	}
	if item.OrderType != OrderTypeBuy {
		return "", wire.ErrMarketRoute
	}
	amount, err := limitOrderItemExpectedAmount(item)
	if err != nil {
		return "", err
	}
	if item.OutAmt != nil {
		amount = common.DecimalSub(amount, item.OutAmt)
	}
	if amount == nil || amount.Sign() <= 0 {
		return "", wire.ErrMarketRoute
	}
	return amount.String(), nil
}

// LimitBidFunding shares the trading and service fee rounding with execution.
func LimitBidFunding(quantity, price string) (int64, int64, error) {
	value, err := calcLimitOrderTradingValue(quantity, price)
	if err != nil || value <= 0 {
		return 0, 0, wire.ErrMarketRoute
	}
	fee := calcSwapServiceFee(value)
	total, overflow := fw.AddInt64(value, fee)
	if overflow {
		return 0, 0, wire.ErrMarketRoute
	}
	return total, fee, nil
}

// CheckMarketFees runs after ordinary conservation and proof verification.
// Execution GAS is not available to pay the network tariff. The RESULT
// deposit remains in CT custody until execution, including on rejection.
func CheckMarketFees(tx *wire.MsgTx, previous []*wire.TxOut, sats int64, gas *big.Int, height uint64, precision uint8) error {
	if tx == nil || xwire.MarketCall(tx.TxOut) == 0 {
		return nil
	}
	if !wire.MarketGasEnabled() || gas == nil || tx.IsNativeXAPFullMove() || tx.IsJointFullExit() {
		return wire.ErrMarketRoute
	}
	parsed, err := ParseTx(tx, StandardContractScriptResolver(TestnetContractPrefix))
	if err != nil {
		return err
	}
	if len(previous) == 0 || len(previous) != len(tx.TxIn) || previous[len(previous)-1] == nil || (parsed.Deploy == nil) == (parsed.Invoke == nil) {
		return wire.ErrMarketRoute
	}
	if d := parsed.Deploy; d != nil {
		// The parser has no actor for DEPLOY. Resolve its new contract
		// from the signed last input, exactly as the template executor does.
		actor, e := fw.PreviousOutputAddress(previous[len(previous)-1].PkScript, chaincfg.XAPParams())
		if e != nil || actor == "" || d.GasLimit != contract.DeployBaseGas || len(tx.TxOut[0].Assets) != 1 || tx.TxOut[0].Value != 0 {
			return wire.ErrMarketRoute
		}
		deploy, e := ValidateDeployTxBasicWithActor(tx, TestnetContractPrefix, nil, GasConfig{}, actor)
		runtime, ok := deploy.Runtime.(*ContractRuntime)
		if e != nil || !ok || deploy.FundingOutput == nil || deploy.FundingOutput.Vout != 0 || checkMarketTarget(tx, runtime) != nil {
			return wire.ErrMarketRoute
		}
	} else if parsed.Invoke.GasLimit != contract.InvokeBaseGas || len(parsed.ContractOutputs) != 1 || parsed.ContractOutputs[0].Vout != 0 {
		return wire.ErrMarketRoute
	}
	base, deposit, err := MarketFees(parsed.Deploy != nil, height, precision)
	if err != nil {
		return err
	}
	funds := tx.TxOut[0].Assets
	if parsed.Invoke != nil {
		funds = parsed.ContractOutputs[0].TxAssets()
	}
	row, err := funds.Find(wire.NewAssetNameFromString(contract.MainnetGasAssetName))
	if err != nil || row == nil || row.Amount.Precision != int(precision) || row.Amount.Value == nil || row.Amount.Value.Cmp(deposit) < 0 || parsed.Deploy != nil && row.Amount.Value.Cmp(deposit) != 0 {
		return wire.ErrMarketRoute
	}
	rates, err := txscript.NativeXAPNetworkTariff(tx, previous, height)
	if err != nil {
		return err
	}
	network, err := rates.Quote(0, 0, new(big.Int))
	if err != nil {
		return err
	}
	return amount.CheckNetworkFee(network, sats, new(big.Int).Sub(gas, base), precision)
}
