package blockchain

import (
	"math/big"
	"testing"

	"github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

func TestNativeXAPParentSnapshotOwnership(t *testing.T) {
	ctx := wire.NativeXAPContext{Universe: [32]byte{1}, ExecChain: [2]byte{1, 2}}
	birth := &blockNode{height: 7, hash: chainhash.Hash{7}}
	parent := &blockNode{height: 8, hash: chainhash.Hash{8}, parent: birth}
	gas := nativeXAPDeploymentRef{name: wire.AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: "gas"},
		precision: 2, hostChain: [2]byte{0, 2}, hostTxID: chainhash.Hash{11}}
	id := wire.OutPoint{Hash: chainhash.Hash{12}, Index: 3}
	key, pub := btcec.PrivKeyFromBytes([]byte{1})
	defer key.Zero()
	lock, err := txscript.PayToTaprootScript(txscript.ComputeTaprootKeyNoScript(pub))
	if err != nil { t.Fatal(err) }
	record := nativeXAPAcceptedPrevious{
		original: nativeXAPOriginal{outpoint: id, birth: ctx, spendChain: ctx.ExecChain, hostTxID: id.Hash, height: 7, blockHash: birth.hash},
		output: *wire.NewTxOut(0, wire.TxAssets{{Name: gas.name, Amount: common.Decimal{Precision: 2, Value: big.NewInt(1000)}}},
			lock),
		deployments: []nativeXAPDeploymentRef{gas},
	}
	s, err := newNativeXAPParentSnapshot(parent, ctx, []nativeXAPAcceptedPrevious{record}, []nativeXAPDeploymentRef{gas})
	if err != nil { t.Fatal(err) }
	// Neither the original slice nor an earlier lookup owns the snapshot.
	record.output.Assets[0].Amount.Value.SetInt64(1)
	record.output.PkScript[0] = 0
	record.deployments[0].precision = 9
	for i:=0;i<2;i++ {
		r, err := s.lookupNativeXAPPrevious(ctx.Universe, id)
		if err != nil || r.output.Assets[0].Amount.Value.Int64()!=1000 ||
			r.output.PkScript[0]!=0x51 || r.deployments[0]!=gas {
			t.Fatal("snapshot changed",err)
		}
		r.output.Assets[0].Amount.Value.SetInt64(2)
		r.output.PkScript[0] = 0
		r.deployments[0].precision = 7
	}
	r,err := s.lookupNativeXAPPrevious(ctx.Universe,id)
	if err != nil {t.Fatal(err)}
	// Local T validation and D3 signing must project the same ordered,
	// authenticated deployment identities into the signature preimage.
	prev, err := nativeXAPSignaturePrevout(&r.output, r.deployments)
	if err != nil || prev.Assets[gas.name].Deployment.HostTxID != gas.hostTxID.String() ||
		prev.Assets[gas.name].Precision != gas.precision {
		t.Fatal("signature projection lost authenticated deployment", err)
	}
	bad := gas
	bad.name.Ticker = "other"
	if _, err := nativeXAPSignaturePrevout(&r.output, []nativeXAPDeploymentRef{bad}); err == nil {
		t.Fatal("signature projection accepted a different asset")
	}
	bad = gas
	bad.hostTxID = chainhash.Hash{}
	if _, err := nativeXAPSignaturePrevout(&r.output, []nativeXAPDeploymentRef{bad}); err == nil {
		t.Fatal("signature projection accepted missing deployment identity")
	}
	if _, err := nativeXAPSignaturePrevout(&r.output, nil); err == nil {
		t.Fatal("signature projection accepted incomplete deployment facts")
	}
	plain, err := nativeXAPSignaturePrevout(wire.NewTxOut(100, nil, lock), nil)
	if err != nil || len(plain.Assets) != 0 {
		t.Fatal("signature projection rejected ordinary sats input", err)
	}
	wrong := gas
	wrong.hostTxID[0] ^= 1
	if _,err := newNativeXAPParentSnapshot(parent,ctx,[]nativeXAPAcceptedPrevious{*r},[]nativeXAPDeploymentRef{wrong});err==nil {
		t.Fatal("accepted mismatched deployment")
	}
	if _,err := newNativeXAPParentSnapshot(parent,ctx,[]nativeXAPAcceptedPrevious{*r,*r},[]nativeXAPDeploymentRef{gas});err==nil {
		t.Fatal("accepted duplicate predecessor")
	}
	r.original.blockHash[0]^=1
	if _,err := newNativeXAPParentSnapshot(parent,ctx,[]nativeXAPAcceptedPrevious{*r},[]nativeXAPDeploymentRef{gas});err==nil {
		t.Fatal("accepted birth on another branch")
	}
	if _,err:=s.lookupNativeXAPPrevious([32]byte{2},id);err==nil {
		t.Fatal("accepted another universe")
	}
	if isNativeXAPParentSnapshot(birth,s) {
		t.Fatal("accepted wrong parent")
	}
}
