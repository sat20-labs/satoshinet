//go:build xapnative

package blockchain

import (
	"bytes"
	"math/big"
	"testing"

	"github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/amount"
)

func TestNativeXAPTransparentNetworkFee(t *testing.T) {
	ctx := wire.NativeXAPContext{Universe: [32]byte{1}, ExecChain: [2]byte{1, 2}}
	gas := nativeXAPDeploymentRef{
		name: wire.AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: "gas"},
		precision: 2, hostChain: [2]byte{0, 2}, hostTxID: chainhash.Hash{1},
	}
	assetID := wire.OutPoint{Hash: chainhash.Hash{2}, Index: 1}
	satID := wire.OutPoint{Hash: chainhash.Hash{3}, Index: 2}
	pkScript := append([]byte{0x51, 0x20}, make([]byte, 32)...)
	asset := func(q int64) wire.TxAssets {
		return wire.TxAssets{{Name: gas.name, Amount: common.Decimal{Precision: 2, Value: big.NewInt(q)}}}
	}
	prepared := &nativeXAPPreparedInputs{
		ordered: []nativeXAPPreparedInput{
			{id: assetID, previous: wire.NewTxOut(0, asset(5000), pkScript),
				original: &nativeXAPOriginal{outpoint: assetID, birth: ctx, spendChain: ctx.ExecChain, hostTxID: assetID.Hash},
				deployments: []nativeXAPDeploymentRef{gas}},
			{id: satID, previous: wire.NewTxOut(100, nil, pkScript)},
		},
		byID: map[wire.OutPoint]int{assetID: 0, satID: 1},
	}
	// Two actual inputs (one ordinary sats input) and one actual output
	// require 25 whole GAS/sats, independent of basket entry count.
	for _, tc := range []struct {
		name          string
		sats, delta   int64
		declared      int64
		extra         int64
		badTail       bool
		authenticated bool
		wantOK        bool
	}{
		{"sats", 25, 0, 0, 0, false, false, true},
		{"gas", 0, 2500, 2500, 0, false, true, true},
		{"mixed", 10, 1500, 1500, 0, false, true, true},
		{"mixed-extra", 10, 1500, 1500, 100, false, true, true},
		{"fractional-short", 10, 1499, 1499, 0, false, true, false},
		{"unauthenticated", 10, 1500, 1500, 0, false, false, false},
		{"other-asset-loss", 25, 1, 1, 0, false, false, false},
		{"wrong-signed-fee", 10, 1500, 2500, 0, false, true, false},
		{"omitted-signed-fee", 10, 1500, 0, 0, false, true, false},
		{"extra-exceeds-debit", 10, 1500, 1500, 1501, false, true, false},
		{"unexpected-recovery", 10, 1500, 1500, 0, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := amount.AppendU128(nil, big.NewInt(tc.declared))
			if err != nil {
				t.Fatal(err)
			}
			data, err = amount.AppendU128(data, big.NewInt(tc.extra))
			if err != nil {
				t.Fatal(err)
			}
			data = append(data, 0)
			if tc.badTail {
				data = append(data, 0)
			}
			frame, err := wire.NewNativeXAPTransparentSpendBase(ctx, wire.TxVersion,
				[]*wire.TxIn{wire.NewTxIn(&assetID, nil, nil), wire.NewTxIn(&satID, nil, nil)},
				[]*wire.TxOut{wire.NewTxOut(100-tc.sats, asset(5000-tc.delta), pkScript)},
				data, 0, 10000)
			if err != nil {
				t.Fatal(err)
			}
			tx, _, err := wire.ParseNativeXAPTransparentBase(frame.BaseBytes(), ctx, wire.TxVersion, 10000)
			if err != nil {
				t.Fatal(err)
			}
			baskets := nativeXAPTransparentBaskets{
				inputs: []nativeXAPTransparentInputBasket{
					{previous: assetID, entries: []nativeXAPTransparentBasketEntry{{deployment: gas, amount: big.NewInt(5000)}}},
					{previous: satID},
				},
				outputs: [][]nativeXAPTransparentBasketEntry{{{deployment: gas, amount: big.NewInt(5000-tc.delta)}}},
			}
			var fixedGas *nativeXAPDeploymentRef
			if tc.authenticated {
				fixedGas = &gas
			}
			sats, delta, err := checkNativeXAPTransparentNetworkFee(tx, prepared, baskets, fixedGas, 100)
			if (err == nil) != tc.wantOK {
				t.Fatalf("want success %v, got %v", tc.wantOK, err)
			}
			if tc.wantOK && (sats != tc.sats || delta.Cmp(big.NewInt(tc.delta)) != 0) {
				t.Fatalf("wrong fee deltas: sats=%d GAS=%v", sats, delta)
			}
			if tc.wantOK && tc.authenticated {
				wrong := gas
				wrong.hostTxID[0] ^= 0xff
				if _, _, err := checkNativeXAPTransparentNetworkFee(tx, prepared, baskets, &wrong, 100); tc.delta > 0 && err == nil {
					t.Fatal("accepted a GAS debit for the wrong deployment")
				}
				wrong = gas
				wrong.name.Ticker = "token"
				if _, _, err := checkNativeXAPTransparentNetworkFee(tx, prepared, baskets, &wrong, 100); err == nil {
					t.Fatal("accepted a non-GAS deployment as GAS")
				}
			}
		})
	}
}


func TestNativeXAPTransparentAllSatsWithChange(t *testing.T) {
	ctx := wire.NativeXAPContext{Universe: [32]byte{1}, ExecChain: [2]byte{1, 2}}
	gas := nativeXAPDeploymentRef{name: wire.AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: "gas"},
		precision: 2, hostChain: [2]byte{0, 2}, hostTxID: chainhash.Hash{1}}
	business := nativeXAPDeploymentRef{name: wire.AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: "token"},
		precision: 2, hostChain: [2]byte{0, 2}, hostTxID: chainhash.Hash{4}}
	assetID := wire.OutPoint{Hash: chainhash.Hash{2}}
	satID := wire.OutPoint{Hash: chainhash.Hash{3}, Index: 1}
	script := append([]byte{0x51, 0x20}, make([]byte, 32)...)
	assets := func(g, b int64) wire.TxAssets {
		return wire.TxAssets{
			{Name: gas.name, Amount: common.Decimal{Precision: 2, Value: big.NewInt(g)}},
			{Name: business.name, Amount: common.Decimal{Precision: 2, Value: big.NewInt(b)}},
		}
	}
	entries := func(g, b int64) []nativeXAPTransparentBasketEntry {
		return []nativeXAPTransparentBasketEntry{
			{deployment: gas, amount: big.NewInt(g)}, {deployment: business, amount: big.NewInt(b)},
		}
	}
	prepared := &nativeXAPPreparedInputs{
		ordered: []nativeXAPPreparedInput{
			{id: assetID, previous: wire.NewTxOut(0, assets(5000, 125), script),
				original: &nativeXAPOriginal{outpoint: assetID, birth: ctx, spendChain: ctx.ExecChain, hostTxID: assetID.Hash},
				deployments: []nativeXAPDeploymentRef{gas, business}},
			{id: satID, previous: wire.NewTxOut(100, nil, script)},
		},
		byID: map[wire.OutPoint]int{assetID: 0, satID: 1},
	}
	for _, tc := range []struct {
		name string
		sats, gas, business int64
		ok bool
	}{
		{"exact", 30, 5000, 125, true},
		{"short", 29, 5000, 125, false},
		{"overpay", 31, 5000, 125, true},
		{"gas-loss", 30, 4999, 125, false},
		{"business-loss", 30, 5000, 124, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame, err := wire.NewNativeXAPTransparentSpendBase(ctx, wire.TxVersion,
				[]*wire.TxIn{wire.NewTxIn(&assetID, nil, nil), wire.NewTxIn(&satID, nil, nil)},
				[]*wire.TxOut{wire.NewTxOut(0, assets(tc.gas, tc.business), script), wire.NewTxOut(100-tc.sats, nil, script)},
				[]byte{0, 0, 0}, 0, 10000)
			if err != nil {
				t.Fatal(err)
			}
			tx, _, err := wire.ParseNativeXAPTransparentBase(frame.BaseBytes(), ctx, wire.TxVersion, 10000)
			if err != nil {
				t.Fatal(err)
			}
			baskets := nativeXAPTransparentBaskets{
				inputs: []nativeXAPTransparentInputBasket{
					{previous: assetID, entries: entries(5000, 125)}, {previous: satID},
				},
				outputs: [][]nativeXAPTransparentBasketEntry{entries(tc.gas, tc.business), nil},
			}
			sats, delta, err := checkNativeXAPTransparentNetworkFee(tx, prepared, baskets, nil, 37)
			if (err == nil) != tc.ok {
				t.Fatalf("want success %v, got %v", tc.ok, err)
			}
			if tc.ok && (sats != tc.sats || delta.Sign() != 0) {
				t.Fatalf("wrong actual fees: sats=%d GAS=%v", sats, delta)
			}
		})
	}
}

func TestNativeXAPTransparentConservationByDeployment(t *testing.T) {
	chain := [2]byte{0, 2}
	a := nativeXAPDeploymentRef{hostChain: chain, hostTxID: chainhash.Hash{1}}
	// Native deployments must all be on BTC, but distinct deployment
	// transactions remain distinct assets regardless of spend domain.
	b := nativeXAPDeploymentRef{hostChain: chain, hostTxID: chainhash.Hash{2}}
	c := nativeXAPDeploymentRef{hostChain: chain, hostTxID: chainhash.Hash{3}}
	entry := func(d nativeXAPDeploymentRef, n int64) nativeXAPTransparentBasketEntry {
		return nativeXAPTransparentBasketEntry{deployment: d, amount: big.NewInt(n)}
	}
	baskets := nativeXAPTransparentBaskets{
		inputs: []nativeXAPTransparentInputBasket{
			{entries: []nativeXAPTransparentBasketEntry{entry(a, 11), entry(b, 7)}},
			{entries: []nativeXAPTransparentBasketEntry{entry(a, 9), entry(c, 3)}},
		},
		outputs: [][]nativeXAPTransparentBasketEntry{
			{entry(a, 5), entry(b, 7)}, {entry(a, 15), entry(c, 3)},
		},
	}
	if err := checkNativeXAPTransparentConservation(baskets, chain[1]); err != nil {
		t.Fatal(err)
	}
	for _, invalidChain := range [][2]byte{{0, 1}, {1, 2}, {2, 2}, {3, 2}} {
		bad := nativeXAPDeploymentRef{hostChain: invalidChain, hostTxID: c.hostTxID}
		baskets.inputs[1].entries[1].deployment = bad
		baskets.outputs[1][1].deployment = bad
		if err := checkNativeXAPTransparentConservation(baskets, chain[1]); err == nil {
			t.Fatal("accepted a native deployment outside the instance Bitcoin network")
		}
	}
	baskets.inputs[1].entries[1].deployment = c
	baskets.outputs[1][1].deployment = c
	baskets.outputs[1][0].amount.SetInt64(14)
	if err := checkNativeXAPTransparentConservation(baskets, chain[1]); err == nil {
		t.Fatal("free DeAnchor accepted an asset deficit")
	}
	baskets.outputs[0][1].amount.SetInt64(8)
	if err := checkNativeXAPTransparentConservation(baskets, chain[1]); err == nil {
		t.Fatal("one deployment subsidized another")
	}
}

type testNativeTParent struct {
	parent     *blockNode
	universe   [32]byte
	record     *nativeXAPAcceptedPrevious
	deployment nativeXAPDeploymentRef
}

func (v *testNativeTParent) GetInternalTip() (int, chainhash.Hash, bool) {
	return int(v.parent.height), v.parent.hash, true
}

func (v *testNativeTParent) lookupNativeXAPPrevious(universe [32]byte, id wire.OutPoint) (*nativeXAPAcceptedPrevious, error) {
	if v.universe != universe || v.record == nil || v.record.original.outpoint != id {
		return nil, nil
	}
	return v.record, nil
}

func (v *testNativeTParent) lookupNativeXAPDeployment(universe [32]byte, name wire.AssetName) (nativeXAPDeploymentRef, error) {
	if universe != v.universe || name != v.deployment.name {
		return nativeXAPDeploymentRef{}, nil
	}
	return v.deployment, nil
}

func TestNativeXAPTransparentParentCustody(t *testing.T) {
	ctx := wire.NativeXAPContext{Universe: [32]byte{1}, ExecChain: [2]byte{1, 2}}
	birth := &blockNode{height: 7, hash: chainhash.Hash{7}}
	parent := &blockNode{height: 8, hash: chainhash.Hash{8}, parent: birth}
	id := wire.OutPoint{Hash: chainhash.Hash{12}, Index: 3}
	gas := nativeXAPDeploymentRef{name: wire.AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: "gas"},
		precision: 2, hostChain: [2]byte{0, 2}, hostTxID: chainhash.Hash{1}}
	script := append([]byte{0x51, 0x20}, make([]byte, 32)...)
	assets := wire.TxAssets{{Name: gas.name, Amount: common.Decimal{Precision: 2, Value: big.NewInt(1000)}}}
	out := wire.NewTxOut(0, assets, script)

	for _, tc := range []string{"valid", "missing-view", "wrong-tip", "missing-record", "wrong-deployment",
		"wrong-birth", "wrong-vout", "wrong-value", "wrong-lock", "wrong-assets", "spent", "typed-empty",
		"missing-local", "foreign-birth", "wrong-host"} {
		t.Run(tc, func(t *testing.T) {
			view := NewUtxoViewpoint()
			view.SetBestHash(&parent.hash)
			view.addTxOut(id, cloneNativeXAPPrevious(out), false, birth.height)
			local := view.LookupEntry(id)
			local.markNativeXAPTransparent()
			record := &nativeXAPAcceptedPrevious{
				original: nativeXAPOriginal{outpoint: id, birth: ctx, spendChain: ctx.ExecChain,
					hostTxID: id.Hash, height: uint32(birth.height), blockHash: birth.hash},
				output:      *cloneNativeXAPPrevious(out),
				deployments: []nativeXAPDeploymentRef{gas},
			}
			reader := &testNativeTParent{parent: parent, universe: ctx.Universe, record: record, deployment: gas}
			var accepted nativeXAPParentReader = reader
			switch tc {
			case "missing-view":
				accepted = nil
			case "wrong-tip":
				reader.parent = birth
			case "missing-record":
				reader.record = nil
			case "wrong-deployment":
				reader.deployment.hostTxID[0] ^= 0xff
			case "wrong-birth":
				record.original.blockHash[0] ^= 0xff
			case "wrong-vout":
				record.original.outpoint.Index++
			case "wrong-value":
				record.output.Value++
			case "wrong-lock":
				record.output.PkScript[2] ^= 0xff
			case "wrong-assets":
				record.output.Assets[0].Amount.Value.Add(record.output.Assets[0].Amount.Value, big.NewInt(1))
			case "spent":
				local.Spend()
			case "typed-empty":
				local.txAssets = nil
			case "missing-local":
				delete(view.entries, id)
			case "foreign-birth":
				record.original.birth.ExecChain = [2]byte{0, 2}
			case "wrong-host":
				record.original.hostTxID[0] ^= 0xff
			}
			got, err := prepareNativeXAPTransparentInputs(parent, view, ctx, []*wire.TxIn{wire.NewTxIn(&id, nil, nil)}, accepted, &chaincfg.RegressionNetParams)
			if tc != "valid" {
				if err == nil {
					t.Fatal("accepted predecessor without matching custody, parent, and deployment")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.ordered[0].original == nil || got.ordered[0].deployments[0] != gas ||
				!equalNativeXAPParentAssets(got.FetchPrevOutput(id).Assets, out.Assets) {
				t.Fatal("lost authenticated birth or deployment")
			}
			copy := got.FetchPrevOutput(id)
			copy.Assets[0].Amount.Value.SetInt64(1)
			if got.FetchPrevOutput(id).Assets[0].Amount.Value.Int64() != 1000 ||
				local.TxAssets()[0].Amount.Value.Int64() != 1000 {
				t.Fatal("prepared output aliases caller or original UTXO")
			}
			frame, err := wire.NewNativeXAPTransparentSpendBase(ctx, wire.TxVersion,
				[]*wire.TxIn{wire.NewTxIn(&id, nil, nil)},
				[]*wire.TxOut{cloneNativeXAPPrevious(out)}, []byte{0, 0, 0}, 0, 10000)
			if err != nil {
				t.Fatal(err)
			}
			tx, _, err := wire.ParseNativeXAPTransparentBase(frame.BaseBytes(), ctx, wire.TxVersion, 10000)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := projectNativeXAPTransparentBaskets(parent, ctx, tx, got, accepted); err != nil {
				t.Fatal(err)
			}
			sibling := &blockNode{height: parent.height, hash: chainhash.Hash{99}, parent: birth}
			other := &testNativeTParent{parent: sibling, universe: ctx.Universe, record: record, deployment: gas}
			if _, err := projectNativeXAPTransparentBaskets(sibling, ctx, tx, got, other); err == nil {
				t.Fatal("basket projection reused prepared inputs from a different branch")
			}
			record.spent = true
			if _, err := projectNativeXAPTransparentBaskets(parent, ctx, tx, got, accepted); err == nil {
				t.Fatal("basket projection reused a consumed predecessor at the same parent")
			}
			record.spent = false
			record.output.Value++
			if _, err := projectNativeXAPTransparentBaskets(parent, ctx, tx, got, accepted); err == nil {
				t.Fatal("basket projection reused a changed predecessor at the same parent")
			}
			record.output.Value--
			reader.deployment.hostTxID[0] ^= 0xff
			if _, err := projectNativeXAPTransparentBaskets(parent, ctx, tx, got, accepted); err == nil {
				t.Fatal("basket projection reused a prepared deployment after registry identity changed")
			}
		})
	}
}

func TestNativeXAPTransparentSpendBaseVectors(t *testing.T) {
	ctx := wire.NativeXAPContext{Universe: [32]byte{1}, ExecChain: [2]byte{1, 2}}
	pkScript := append([]byte{0x51, 0x20}, make([]byte, 32)...)
	var inputs []*wire.TxIn
	var outputs []*wire.TxOut
	for i := byte(1); i <= 4; i++ {
		id := wire.OutPoint{Hash: chainhash.Hash{i}, Index: uint32(i)}
		inputs = append(inputs, wire.NewTxIn(&id, nil, nil))
		var assets wire.TxAssets
		if i == 1 {
			assets = wire.TxAssets{{Name: wire.AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: "gas"},
				Amount: common.Decimal{Value: big.NewInt(100)}}}
		}
		outputs = append(outputs, wire.NewTxOut(int64(i), assets, pkScript))
	}
	body := []byte{0, 0, 0}
	base, err := wire.NewNativeXAPTransparentSpendBase(ctx, wire.TxVersion, inputs, outputs, body, 0, 10000)
	if err != nil {
		t.Fatal(err)
	}
	tx, decoded, err := wire.ParseNativeXAPTransparentBase(base.BaseBytes(), ctx, wire.TxVersion, 10000)
	if err != nil {
		t.Fatal(err)
	}
	if base.TxID() != decoded.TxID() || len(tx.TxIn) != len(inputs) || len(tx.TxOut) != len(outputs) {
		t.Fatal("generic T constructor lost transaction identity or vector positions")
	}
	for i := range inputs {
		if tx.TxIn[i].PreviousOutPoint != inputs[i].PreviousOutPoint || tx.TxOut[i].Value != outputs[i].Value {
			t.Fatal("generic T constructor reordered inputs or outputs")
		}
	}
	inputs[3] = inputs[0]
	if _, err := wire.NewNativeXAPTransparentSpendBase(ctx, wire.TxVersion, inputs, outputs, body, 0, 10000); err == nil {
		t.Fatal("generic T constructor accepted duplicate inputs")
	}
}

func TestNativeXAPTransparentCoinbaseMaturity(t *testing.T) {
	ctx := wire.NativeXAPContext{Universe: [32]byte{1}, ExecChain: [2]byte{1, 2}}
	params := chaincfg.RegressionNetParams
	params.CoinbaseMaturity = 3
	parent := &blockNode{height: 10, hash: chainhash.Hash{10}}
	id := wire.OutPoint{Hash: chainhash.Hash{5}, Index: 1}
	pkScript := append([]byte{0x51, 0x20}, make([]byte, 32)...)
	for _, height := range []int32{8, 9} {
		view := NewUtxoViewpoint()
		view.SetBestHash(&parent.hash)
		view.addTxOut(id, wire.NewTxOut(100, nil, pkScript), true, height)
		_, err := prepareNativeXAPTransparentInputs(parent, view, ctx,
			[]*wire.TxIn{wire.NewTxIn(&id, nil, nil)}, nil, &params)
		if height == 8 && err != nil || height == 9 && err == nil {
			t.Fatalf("coinbase at %d, candidate 11, maturity 3: %v", height, err)
		}
	}
}

func TestNativeXAPFullMoveNetworkFee(t *testing.T) {
	ctx := wire.NativeXAPContext{Universe: [32]byte{1}, ExecChain: [2]byte{1, 2}}
	gas := nativeXAPDeploymentRef{
		name: wire.AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: "gas"},
		precision: 2, hostChain: [2]byte{0, 2}, hostTxID: chainhash.Hash{1},
	}
	const height = uint64(123)
	const slot = uint8(1)
	rates, err := amount.FeeRatesAt(258, height)
	if err != nil { t.Fatal(err) }
	q := rates.NewFee()
	if err := q.Add(amount.FeeFullyHidden, true); err != nil { t.Fatal(err) }
	if err := q.Add(amount.FeeFullyHidden, false); err != nil { t.Fatal(err) }
	want, err := q.Quote(gas.precision, 0, new(big.Int))
	if err != nil { t.Fatal(err) }
	data, err := amount.AppendU128(nil, want)
	if err != nil { t.Fatal(err) }
	data = append(data, 0, 0)
	prior, err := wire.NewNativeXAPFullLocalOutput([32]byte{3}, slot, bytes.Repeat([]byte{4}, 6*32))
	if err != nil { t.Fatal(err) }
	next, err := wire.NewNativeXAPFullLocalOutput([32]byte{5}, slot, bytes.Repeat([]byte{6}, 6*32))
	if err != nil { t.Fatal(err) }
	in := wire.OutPoint{Hash: chainhash.Hash{7}, Index: 1}
	base, err := wire.NewDevNativeXAPFullMoveBase(ctx, in, slot, next, data, wire.MaxBlockPayload)
	if err != nil { t.Fatal(err) }
	full, err := wire.BuildDevNativeXAPFullMove(base.BaseBytes(), ctx, in, slot,
		wire.DevNativeXAPFullMoveWitness{AuthTag: [32]byte{9}, Proof: [128]byte{10}}, wire.MaxBlockPayload)
	if err != nil { t.Fatal(err) }
	var tx wire.MsgTx
	if err := tx.DeserializeBytes(full.FullBytes()); err != nil { t.Fatal(err) }
	debit := new(big.Int).Set(want)
	assets, err := checkNativeXAPFullMoveNetworkFee(&tx, []*wire.TxOut{prior}, height, gas, debit)
	if err != nil || len(assets) != 1 || assets[0].Name != gas.name ||
		assets[0].Amount.Precision != int(gas.precision) || assets[0].Amount.Value.Cmp(want) != 0 {
		t.Fatalf("fee projection: %v %v", assets, err)
	}
	debit.SetInt64(0)
	if assets[0].Amount.Value.Cmp(want) != 0 { t.Fatal("fee aliases proof debit") }
	badGas := gas
	badGas.hostTxID = chainhash.Hash{}
	wrongChain := gas
	wrongChain.hostChain = [2]byte{1, 2}
	wrongPrecision := gas
	wrongPrecision.precision = 1
	badPrior := *prior
	badPrior.Value = 1
	for _, tc := range []struct {
		name string
		prior []*wire.TxOut
		gas nativeXAPDeploymentRef
		debit *big.Int
	}{
		{"missing prior", nil, gas, want},
		{"wrong prior tier", []*wire.TxOut{{}}, gas, want},
		{"unaccounted sats", []*wire.TxOut{&badPrior}, gas, want},
		{"missing deployment", []*wire.TxOut{prior}, badGas, want},
		{"wrong deployment chain", []*wire.TxOut{prior}, wrongChain, want},
		{"wrong precision", []*wire.TxOut{prior}, wrongPrecision, want},
		{"missing debit", []*wire.TxOut{prior}, gas, nil},
		{"different proof debit", []*wire.TxOut{prior}, gas, new(big.Int).Sub(want, big.NewInt(1))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := checkNativeXAPFullMoveNetworkFee(&tx, tc.prior, height, tc.gas, tc.debit); err == nil {
				t.Fatal("unexpected fee acceptance")
			}
		})
	}
}
