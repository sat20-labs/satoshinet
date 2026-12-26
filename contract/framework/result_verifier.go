package framework

import (
	"bytes"
	"fmt"
	"math"

	scommon "github.com/sat20-labs/indexer/common"
	contract "github.com/sat20-labs/satoshinet/contract"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

type ResultVerifyRequest struct {
	ResultTxs []*wire.MsgTx
	Prefix    string
}

type ResultVerifier func(resultTx *wire.MsgTx, settled []ExecutionRecord) error

type PendingResultVerifyRequest struct {
	Label    string
	ResultTx *wire.MsgTx
	Payload  contract.ResultPayload
	Pending  []ExecutionRecord
	Verify   ResultVerifier
}

func ResultPayloadFromTx(tx *wire.MsgTx, label string) (contract.ResultPayload, error) {
	if tx == nil {
		return contract.ResultPayload{}, fmt.Errorf("missing result transaction")
	}
	var payload *contract.ResultPayload
	for i, txOut := range tx.TxOut {
		if txOut == nil {
			return contract.ResultPayload{}, fmt.Errorf("nil output %d", i)
		}
		if !txscript.IsUnspendable(txOut.PkScript) {
			continue
		}
		p, err := contract.ReadResultNullDataScript(txOut.PkScript)
		if err != nil {
			continue
		}
		if payload != nil {
			return contract.ResultPayload{}, fmt.Errorf("multiple %s RESULT payloads", label)
		}
		payload = &p
	}
	if payload == nil {
		return contract.ResultPayload{}, fmt.Errorf("missing %s RESULT payload", label)
	}
	return *payload, nil
}

func VerifyResultAgainstPending(req PendingResultVerifyRequest) ([]ExecutionRecord, error) {
	count := int(req.Payload.ResultCount)
	if count == 0 {
		return req.Pending, fmt.Errorf("result count is zero")
	}
	if count > len(req.Pending) {
		return req.Pending, fmt.Errorf("result count %d exceeds pending executions %d", count, len(req.Pending))
	}
	settled := req.Pending[:count]
	if err := ValidateResultStatus(req.Payload, settled); err != nil {
		return req.Pending, err
	}
	if err := ValidateResultFundingInputs(req.ResultTx, settled, req.Label); err != nil {
		return req.Pending, err
	}
	if req.Verify != nil {
		if err := req.Verify(req.ResultTx, CloneExecutionRecords(settled)); err != nil {
			return req.Pending, err
		}
	}
	return req.Pending[count:], nil
}

func ValidateResultStatus(result contract.ResultPayload, settled []ExecutionRecord) error {
	expected := AggregateResultStatus(settled)
	if result.Status != expected {
		return fmt.Errorf("result status %d does not match aggregate execution status %d",
			result.Status, expected)
	}
	if result.HasErrorInfo || result.ErrorDigest != ([32]byte{}) {
		return fmt.Errorf("non-canonical result error digest")
	}
	return nil
}

func AggregateResultStatus(records []ExecutionRecord) contract.ResultStatus {
	status := contract.ResultStatusSuccess
	for _, record := range records {
		switch record.Status {
		case contract.ResultStatusInvalid:
			return contract.ResultStatusInvalid
		case contract.ResultStatusOutOfGas:
			status = contract.ResultStatusOutOfGas
		case contract.ResultStatusRevert:
			if status == contract.ResultStatusSuccess {
				status = contract.ResultStatusRevert
			}
		}
	}
	return status
}

func ValidateResultFundingInputs(tx *wire.MsgTx, settled []ExecutionRecord, label string) error {
	if tx == nil {
		return fmt.Errorf("missing result transaction")
	}
	inputs := make(map[OutPoint]struct{}, len(tx.TxIn))
	for _, txIn := range tx.TxIn {
		if txIn == nil {
			continue
		}
		inputs[WireOutPointToFramework(txIn.PreviousOutPoint)] = struct{}{}
	}
	if label == "" {
		label = "CONTRACT_RESULT"
	}
	for _, record := range settled {
		for _, funding := range record.FundingInputs {
			if _, ok := inputs[funding]; !ok {
				return fmt.Errorf("%s missing execution funding input %s", label, funding)
			}
		}
	}
	return nil
}

type SingleResultTxVerifyRequest struct {
	Label        string
	ResultTxs    []*wire.MsgTx
	Expectations []ResultPlan
	Verify       func(*wire.MsgTx, []ResultPlan) error
}

type CanonicalResultVerifyRequest struct {
	Label         string
	ResultTx      *wire.MsgTx
	Status        contract.ResultStatus
	Plans         []ResultPlan
	GasAssetName  string
	Resolve       ResultOutputResolver
	ResolveScript ResultRecipientScriptResolver
	PlanCount     func(ResultPlan) int
	ResultCount   int
	UseInputUTXO  bool
	CheckPayload  bool
}

func VerifySingleResultTx(req SingleResultTxVerifyRequest) error {
	plans := CloneResultPlans(req.Expectations)
	if len(plans) == 0 {
		if len(req.ResultTxs) != 0 {
			return fmt.Errorf("unexpected %s RESULT transactions", req.Label)
		}
		return nil
	}
	if len(req.ResultTxs) != 1 {
		return fmt.Errorf("%s result transaction count mismatch: got %d want 1", req.Label, len(req.ResultTxs))
	}
	if req.Verify == nil {
		return fmt.Errorf("missing %s result verifier", req.Label)
	}
	return req.Verify(req.ResultTxs[0], plans)
}

func VerifyCanonicalResultTx(req CanonicalResultVerifyRequest) error {
	if req.ResultTx == nil {
		return fmt.Errorf("missing result transaction")
	}
	if len(req.ResultTx.TxOut) > ResultOutputLimit() {
		return fmt.Errorf("too many contract result outputs: %d", len(req.ResultTx.TxOut))
	}
	if req.ResultTx.Version != 2 {
		return fmt.Errorf("non-canonical result version %d", req.ResultTx.Version)
	}
	if req.ResultTx.LockTime != 0 {
		return fmt.Errorf("non-canonical result locktime %d", req.ResultTx.LockTime)
	}
	req.Plans = MergeResultPlansByContract(req.Plans)
	if req.CheckPayload {
		payload, err := ResultPayloadFromTx(req.ResultTx, req.Label)
		if err != nil {
			return err
		}
		if payload.Status != req.Status {
			return fmt.Errorf("result status mismatch: got %d want %d", payload.Status, req.Status)
		}
		if payload.HasErrorInfo || payload.ErrorDigest != ([32]byte{}) {
			return fmt.Errorf("non-canonical result error digest")
		}
		expectedCount := canonicalResultExpectedCount(req)
		if expectedCount > math.MaxUint16 || payload.ResultCount != uint16(expectedCount) {
			return fmt.Errorf("result count mismatch: got %d want %d", payload.ResultCount, expectedCount)
		}
	}

	expectedInputs := make([]OutPoint, 0)
	expectedUTXOs := make([]UTXO, 0)
	expectedOutputs := make([]ResultOutput, 0)
	for _, plan := range req.Plans {
		if req.UseInputUTXO {
			for _, input := range plan.InputUTXOs {
				expectedInputs = append(expectedInputs, input.OutPoint)
				expectedUTXOs = append(expectedUTXOs, input.Clone())
			}
		} else {
			expectedInputs = append(expectedInputs, plan.Inputs...)
			expectedUTXOs = append(expectedUTXOs, resultPlanInputUTXOs(plan)...)
		}
		expectedOutputs = append(expectedOutputs, plan.Outputs...)
	}
	if err := VerifyResultInputsExact(req.ResultTx, expectedInputs); err != nil {
		return err
	}
	if len(expectedUTXOs) != 0 {
		gasName := req.GasAssetName
		if wire.MarketGasEnabled() {
			for _, u := range expectedUTXOs {
				if u.HasAsset(contract.MainnetGasAssetName) {
					gasName = contract.MainnetGasAssetName
					break
				}
			}
		}
		if err := VerifyResultInputCoverage(expectedUTXOs, expectedOutputs,
			resultPlansGasFee(req.Plans), gasName); err != nil {
			return err
		}
	}
	if len(expectedOutputs) != 0 && req.Resolve == nil && req.ResolveScript == nil {
		return fmt.Errorf("missing %s result output resolver", req.Label)
	}
	if req.Resolve != nil {
		actualOutputs, err := req.Resolve(req.ResultTx)
		if err != nil {
			return err
		}
		if err := VerifyResultOutputs(actualOutputs, expectedOutputs); err != nil {
			return err
		}
	}
	if resultTxHasPayload(req.ResultTx) {
		if err := verifyCanonicalResultPayloadPosition(req.ResultTx, len(expectedOutputs)); err != nil {
			return err
		}
	}
	if req.ResolveScript != nil {
		expectedCount := canonicalResultExpectedCount(req)
		if expectedCount <= 0 || expectedCount > math.MaxUint16 {
			return fmt.Errorf("invalid result count %d", expectedCount)
		}
		expected, err := BuildResultTx(ResultTxBuildRequest{
			Status:        req.Status,
			ResultCount:   uint16(expectedCount),
			Plans:         req.Plans,
			ResolveScript: req.ResolveScript,
		}, ResultTxBuildOptions{UseInputUTXOs: req.UseInputUTXO, PlanCount: req.PlanCount})
		if err != nil {
			return err
		}
		actualBytes, err := serializeResultTx(req.ResultTx)
		if err != nil {
			return err
		}
		expectedBytes, err := serializeResultTx(expected)
		if err != nil {
			return err
		}
		if !bytes.Equal(actualBytes, expectedBytes) {
			return fmt.Errorf("non-canonical %s result transaction", req.Label)
		}
	}
	return nil
}

func canonicalResultExpectedCount(req CanonicalResultVerifyRequest) int {
	if req.ResultCount > 0 {
		return req.ResultCount
	}
	count := 0
	for _, plan := range req.Plans {
		count += canonicalResultPlanCount(plan, req.PlanCount)
	}
	return count
}

func serializeResultTx(tx *wire.MsgTx) ([]byte, error) {
	var buf bytes.Buffer
	if err := tx.Serialize(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func resultTxHasPayload(tx *wire.MsgTx) bool {
	if tx == nil {
		return false
	}
	for _, output := range tx.TxOut {
		if output == nil {
			continue
		}
		if _, err := contract.ReadResultNullDataScript(output.PkScript); err == nil {
			return true
		}
	}
	return false
}

func canonicalResultPlanCount(plan ResultPlan, count func(ResultPlan) int) int {
	if count != nil {
		return count(plan)
	}
	if plan.ResultCount > 0 {
		return plan.ResultCount
	}
	return 1
}

func resultPlanInputUTXOs(plan ResultPlan) []UTXO {
	if len(plan.InputUTXOs) == 0 || len(plan.Inputs) == 0 {
		return nil
	}
	want := make(map[OutPoint]struct{}, len(plan.Inputs))
	for _, input := range plan.Inputs {
		want[input] = struct{}{}
	}
	out := make([]UTXO, 0, len(plan.InputUTXOs))
	seen := make(map[OutPoint]struct{}, len(plan.InputUTXOs))
	for _, utxo := range plan.InputUTXOs {
		if _, ok := want[utxo.OutPoint]; !ok {
			continue
		}
		if _, ok := seen[utxo.OutPoint]; ok {
			continue
		}
		seen[utxo.OutPoint] = struct{}{}
		out = append(out, utxo.Clone())
	}
	return out
}

func resultPlansGasFee(plans []ResultPlan) *scommon.Decimal {
	total := ZeroDecimal()
	for _, plan := range plans {
		if plan.GasFee == nil || plan.GasFee.Sign() == 0 {
			continue
		}
		total = total.AddAlignPrecision(plan.GasFee)
	}
	return total
}

// VerifyResultInputsExact checks the complete canonical input sequence. Result
// inputs are VM-authorized spends, so an extra or reordered input changes both
// the authorization set and the resulting txid.
func VerifyResultInputsExact(tx *wire.MsgTx, expected []OutPoint) error {
	if tx == nil {
		return fmt.Errorf("missing result transaction")
	}
	if len(tx.TxIn) != len(expected) {
		return fmt.Errorf("result input count mismatch: got %d want %d", len(tx.TxIn), len(expected))
	}
	seen := make(map[OutPoint]struct{}, len(tx.TxIn))
	for i, txIn := range tx.TxIn {
		if txIn == nil {
			return fmt.Errorf("nil result input %d", i)
		}
		actual := WireOutPointToFramework(txIn.PreviousOutPoint)
		if _, ok := seen[actual]; ok {
			return fmt.Errorf("duplicate result input %s", actual)
		}
		seen[actual] = struct{}{}
		if actual != expected[i] {
			return fmt.Errorf("result input %d mismatch: got %s want %s", i, actual, expected[i])
		}
		if txIn.Sequence != wire.MaxTxInSequenceNum {
			return fmt.Errorf("non-canonical result input %d sequence %d", i, txIn.Sequence)
		}
		if len(txIn.SignatureScript) != 0 {
			return fmt.Errorf("non-canonical result input %d signature script", i)
		}
		if len(txIn.Witness) != 0 {
			return fmt.Errorf("non-canonical result input %d witness", i)
		}
	}
	return nil
}

func verifyCanonicalResultPayloadPosition(tx *wire.MsgTx, semanticOutputCount int) error {
	if len(tx.TxOut) != semanticOutputCount+1 {
		return fmt.Errorf("result output count mismatch: got %d want %d", len(tx.TxOut), semanticOutputCount+1)
	}
	last := len(tx.TxOut) - 1
	for i, output := range tx.TxOut {
		if output == nil {
			return fmt.Errorf("nil result output %d", i)
		}
		if i != last {
			if txscript.IsUnspendable(output.PkScript) {
				return fmt.Errorf("non-canonical unspendable result output %d", i)
			}
			continue
		}
		if output.Value != 0 || len(output.Assets) != 0 {
			return fmt.Errorf("non-canonical result payload value or assets")
		}
		if _, err := contract.ReadResultNullDataScript(output.PkScript); err != nil {
			return fmt.Errorf("result payload must be the final output: %w", err)
		}
	}
	return nil
}

func VerifyResultInputCoverage(inputs []UTXO, outputs []ResultOutput, gasFee *scommon.Decimal,
	gasAssetName string) error {

	var inputValue int64
	var inputAssets wire.TxAssets
	seen := make(map[OutPoint]struct{}, len(inputs))
	for _, input := range inputs {
		if _, ok := seen[input.OutPoint]; ok {
			continue
		}
		seen[input.OutPoint] = struct{}{}
		nextValue, overflow := AddInt64(inputValue, input.PhysicalValue())
		if overflow {
			return fmt.Errorf("result input value overflows int64")
		}
		inputValue = nextValue
		assets := input.TxAssets()
		if len(assets) != 0 {
			if err := inputAssets.Merge(assets); err != nil {
				return err
			}
		}
	}

	requiredValue, err := resultOutputsValue(outputs)
	if err != nil {
		return err
	}
	requiredAssets, err := resultOutputsAssets(outputs)
	if err != nil {
		return err
	}
	if gasFee != nil && gasFee.Sign() > 0 && gasAssetName != "" {
		if gasAssetName == contract.SatoshiAssetName {
			feeValue, err := DecimalToInt64(*gasFee)
			if err != nil {
				return err
			}
			nextValue, overflow := AddInt64(requiredValue, feeValue)
			if overflow {
				return fmt.Errorf("result required value overflows int64")
			}
			requiredValue = nextValue
		} else {
			gasAssets, err := NewAssetSet(gasAssetName, gasFee)
			if err != nil {
				return err
			}
			if len(gasAssets) != 0 {
				if err := requiredAssets.Merge(gasAssets); err != nil {
					return err
				}
			}
		}
	}

	if inputValue < requiredValue {
		return fmt.Errorf("result inputs spend %d sats but %d sats are required", inputValue, requiredValue)
	}
	if len(requiredAssets) != 0 {
		availableAssets := inputAssets.Clone()
		if err := availableAssets.Split(requiredAssets); err != nil {
			return fmt.Errorf("result inputs do not cover required assets: %w", err)
		}
	}
	return nil
}

func VerifyResultOutputs(actual, expected []ResultOutput) error {
	if len(actual) != len(expected) {
		return fmt.Errorf("result output count mismatch: got %d want %d", len(actual), len(expected))
	}
	for i := range expected {
		got := NormalizeResultOutput(actual[i])
		want := NormalizeResultOutput(expected[i])
		if got.To != want.To || got.Value != want.Value || !bytes.Equal(got.ExtraData, want.ExtraData) {
			return fmt.Errorf("result output %d mismatch: got %+v want %+v", i, got, want)
		}
		if !got.Assets.Equal(want.Assets) {
			return fmt.Errorf("result output %d assets mismatch: got %+v want %+v", i, got.Assets, want.Assets)
		}
	}
	return nil
}
