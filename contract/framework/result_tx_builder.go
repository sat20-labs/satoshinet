package framework

import (
	"fmt"
	"math"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	contract "github.com/sat20-labs/satoshinet/contract"
	"github.com/sat20-labs/satoshinet/wire"
)

// MaxContractResultOutputs counts every physical TxOut, including metadata and carry.
const MaxContractResultOutputs = 1000

type ResultTxBuildOptions struct {
	UseInputUTXOs bool
	PlanCount     func(ResultPlan) int
}

type CanonicalResultTxRequest struct {
	Status        contract.ResultStatus
	Records       []ExecutionRecord
	GasConfig     GasConfig
	UTXOs         ContractUTXOProvider
	Precision     AssetPrecisionPolicy
	ResolveScript ResultRecipientScriptResolver
}

func BuildCanonicalResultTx(req CanonicalResultTxRequest) (*wire.MsgTx, error) {
	if len(req.Records) == 0 {
		return nil, fmt.Errorf("missing execution records")
	}
	if len(req.Records) > math.MaxUint16 {
		return nil, fmt.Errorf("too many execution records: %d", len(req.Records))
	}
	plans, err := (CanonicalResultPlanner{
		GasConfig: req.GasConfig,
		UTXOs:     req.UTXOs,
		Precision: req.Precision,
	}).BuildPlans(req.Records)
	if err != nil {
		return nil, err
	}
	return BuildResultTx(ResultTxBuildRequest{
		Status:        req.Status,
		ResultCount:   uint16(len(req.Records)),
		Plans:         plans,
		ResolveScript: req.ResolveScript,
	}, ResultTxBuildOptions{UseInputUTXOs: true})
}

func BuildResultTx(req ResultTxBuildRequest, opts ResultTxBuildOptions) (*wire.MsgTx, error) {
	outputLimit := ResultOutputLimit()
	if len(req.Plans) == 0 && req.ResultCount == 0 {
		return nil, fmt.Errorf("missing result plans")
	}
	resultCount := 0
	if req.ResultCount == 0 {
		for _, plan := range req.Plans {
			resultCount += resultPlanCount(plan, opts.PlanCount)
		}
	}
	req.Plans = MergeResultPlansByContract(req.Plans)
	tx := wire.NewMsgTx(2)
	seenInputs := make(map[OutPoint]bool)
	addInput := func(input OutPoint) error {
		if seenInputs[input] {
			return fmt.Errorf("duplicate contract Result input %s", input)
		}
		outpoint, err := ResultWireOutPoint(input)
		if err != nil {
			return err
		}
		seenInputs[input] = true
		tx.AddTxIn(wire.NewTxIn(outpoint, nil, nil))
		return nil
	}
	outputCount := 0
	for _, plan := range req.Plans {
		if opts.UseInputUTXOs {
			for _, input := range plan.InputUTXOs {
				if err := addInput(input.OutPoint); err != nil {
					return nil, err
				}
			}
		} else {
			for _, input := range plan.Inputs {
				if err := addInput(input); err != nil {
					return nil, err
				}
			}
		}
		for _, output := range plan.Outputs {
			if outputCount >= outputLimit-1 {
				return nil, fmt.Errorf("too many contract result outputs: %d", outputCount+2)
			}
			txOut, err := ResultTxOut(output, req.ResolveScript)
			if err != nil {
				return nil, err
			}
			tx.AddTxOut(txOut)
			outputCount++
		}
	}
	if req.ResultCount != 0 {
		resultCount = int(req.ResultCount)
	}
	if resultCount == 0 || resultCount > math.MaxUint16 {
		return nil, fmt.Errorf("invalid result count %d", resultCount)
	}
	script, err := contract.ResultNullDataScript(contract.ResultPayload{
		Status: req.Status, ResultCount: uint16(resultCount),
	})
	if err != nil {
		return nil, err
	}
	tx.AddTxOut(wire.NewTxOut(0, nil, script))
	if len(tx.TxOut) > outputLimit {
		return nil, fmt.Errorf("too many contract result outputs: %d", len(tx.TxOut))
	}
	if tx.SerializeSize() > wire.MaxBlockPayload {
		return nil, fmt.Errorf("contract result transaction is too large: %d", tx.SerializeSize())
	}
	return tx, nil
}

func resultPlanCount(plan ResultPlan, count func(ResultPlan) int) int {
	if count != nil {
		return count(plan)
	}
	if plan.ResultCount > 0 {
		return plan.ResultCount
	}
	return 1
}

func ResultWireOutPoint(outpoint OutPoint) (*wire.OutPoint, error) {
	hash, err := chainhash.NewHashFromStr(outpoint.TxID)
	if err != nil {
		return nil, err
	}
	return wire.NewOutPoint(hash, outpoint.Vout), nil
}

func ResultTxOut(output ResultOutput, resolve ResultRecipientScriptResolver) (*wire.TxOut, error) {

	if resolve == nil {
		return nil, fmt.Errorf("missing result output script resolver")
	}
	pkScript, err := resolve(output)
	if err != nil {
		return nil, err
	}
	if output.Value < 0 {
		return nil, fmt.Errorf("satoshi output amount is negative")
	}
	assets := output.Assets.Clone()
	for _, asset := range assets {
		if err := ValidateAssetDecimal(asset.Amount); err != nil {
			return nil, fmt.Errorf("asset %s amount: %w", asset.Name.String(), err)
		}
	}
	carrier, err := resultAssetCarrierSats(assets)
	if err != nil {
		return nil, err
	}
	if output.Value < carrier {
		return nil, fmt.Errorf("result output has insufficient carrier sats: need %d, have %d", carrier, output.Value)
	}
	if len(output.ExtraData) != 0 {
		if output.Value != 0 || len(assets) != 1 || assets[0].BindingSat != 0 || !wire.MarketAsset(assets[0].Name.String()) {
			return nil, wire.ErrMarketRoute
		}
		pkScript, err = wire.MarketLock(pkScript, output.ExtraData)
		if err != nil {
			return nil, err
		}
	}
	return wire.NewTxOut(output.Value, assets, pkScript), nil
}
