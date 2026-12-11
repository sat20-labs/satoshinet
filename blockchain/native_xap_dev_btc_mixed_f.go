//go:build darwin || linux

package blockchain

import (
	"bytes"
	"context"

	btchash "github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

func prepareDevBTCMixedF(ctx context.Context, client *devASCENDClient, target wire.NativeXAPContext,
	version int32, c devBTCNativeMCandidate) (nativeXAPOriginal, devASCENDSourceEvidence, wire.OutPoint, error) {
	var zero nativeXAPOriginal
	var noSource devASCENDSourceEvidence
	var noSpend wire.OutPoint
	slot, err := xwire.ResolveChainSlot(c.btcMSlots, devASCENDSN)
	if err != nil || client == nil {
		return zero, noSource, noSpend, errDevASCENDUnavailable
	}
	source, err := client.prepare(ctx, btchash.Hash(c.host))
	if err != nil || !source.reply.mixedFull() {
		return zero, noSource, noSpend, errDevASCENDUnavailable
	}
	r := source.reply
	tx, w, ok := checkDevASCENDOriginal(r.RawBlock, r.BlockHash, r.ParentHash, r.TxIndex, r.CarrierIndex, btchash.Hash(c.host))
	if !ok || w != source.witnessID {
		return zero, noSource, noSpend, errDevASCENDUnavailable
	}
	b := envelope.Context{Universe: target.Universe, Chain: devASCENDBTC}
	mixed, err := txcore.ReadBTCFullMove(tx, r.CarrierIndex, b, tx.TxHash(), w, c.btcMSlots, MaxBlockBaseSize)
	if err != nil || !mixed.IsMixedFullMove() || mixed.TxID().String() != r.XAPTxID {
		return zero, noSource, noSpend, errDevASCENDUnavailable
	}
	base, err := xwire.ParseBase(mixed.Base(), MaxBlockBaseSize, false)
	if err != nil || len(base.TxOut) != len(r.Outputs) || len(base.TxIn) != 1 {
		return zero, noSource, noSpend, errDevASCENDUnavailable
	}
	var actual wire.MsgTx
	if err := actual.DeserializeBytes(c.raw); err != nil || !actual.IsNativeXAP() || actual.HasWitness() {
		return zero, noSource, noSpend, errDevASCENDUnavailable
	}
	for i := range base.TxOut {
		route, ok := mixed.FullMoveOutputAt(uint32(i))
		if !ok || route.Descriptor.SpendChain != r.Outputs[i].SpendChain {
			return zero, noSource, noSpend, errDevASCENDUnavailable
		}
	}
	original, err := envelope.Decode(mixed.ProofCarrier(), MaxBlockBaseSize)
	if err != nil {
		return zero, noSource, noSpend, errDevASCENDUnavailable
	}
	body, err := txcore.DecodeTieredTransfer(original.Data, MaxBlockBaseSize)
	if err != nil {
		return zero, noSource, noSpend, errDevASCENDUnavailable
	}
	receipts, err := txcore.CheckBTCAnchorOutputs(body, actual.TxOut, slot, MaxBlockBaseSize)
	if err != nil || len(receipts) == 0 || len(actual.TxIn) != 1 {
		return zero, noSource, noSpend, rejectDevXAPCombined("Bitcoin source does not authorize the native F Anchor outputs")
	}
	f, err := wire.NewNativeBTCMixedFBase(target, version, actual.TxIn[0].SignatureScript,
		slot, actual.TxOut, MaxBlockBaseSize)
	if err != nil || f.TxID() != c.id || !bytes.Equal(f.BaseBytes(), c.raw) {
		return zero, noSource, noSpend, rejectDevXAPCombined("Bitcoin source does not authorize the native F Anchor outputs")
	}
	block, err := chainhash.NewHashFromStr(r.BlockHash)
	if err != nil {
		return zero, noSource, noSpend, errDevASCENDUnavailable
	}
	id := mixed.Inputs()[0]
	return nativeXAPOriginal{
		outpoint:   wire.OutPoint{Hash: chainhash.Hash(mixed.TxID()), Index: receipts[0].Ordinal},
		birth:      wire.NativeXAPContext{Universe: target.Universe, ExecChain: [2]byte{0, 2}},
		spendChain: target.ExecChain, hostTxID: c.host, height: uint32(r.Height), blockHash: *block,
	}, source, wire.OutPoint{Hash: chainhash.Hash(id.Hash), Index: id.Index}, ctx.Err()
}
