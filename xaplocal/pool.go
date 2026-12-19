//go:build xap_plan_chain && xap_account_regtest

package xaplocal

import (
	"bytes"
	"context"
	"errors"

	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/mempool"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/indexapi"
)

type Pool interface {
	Submit(context.Context, *wire.MsgTx) string
	Pending(string) (*indexapi.NativePoolRecord, error)
}

type LocalPool struct{ Pool *mempool.TxPool }

func (l LocalPool) Submit(ctx context.Context, tx *wire.MsgTx) string {
	pool := l.Pool
	if pool == nil || ctx.Err() != nil {
		return "unknown"
	}
	id, witness := tx.TxHash(), tx.WitnessHash()
	rows, err := pool.ProcessTransaction(btcutil.NewTx(tx), false, false, 0)
	var rule blockchain.RuleError
	var policy mempool.RuleError
	switch {
	case err == nil && len(rows) > 0 && *rows[0].Tx.Hash() == id && *rows[0].Tx.WitnessHash() == witness:
		return "submitted"
	case errors.As(err, &rule) || errors.As(err, &policy):
		return "rejected"
	}

	return "unknown"
}

func (l LocalPool) Pending(id string) (*indexapi.NativePoolRecord, error) {
	pool := l.Pool
	if pool == nil {
		return nil, indexapi.ErrNotReady
	}
	key, err := chainhash.NewHashFromStr(id)
	if err != nil || key.String() != id {
		return nil, indexapi.ErrRequest
	}
	// FetchTransaction reads the main pool only. Its sole error is
	// absence. Orphan admission does not establish a pending payment.
	entry, err := pool.FetchTransaction(key)
	if err != nil {
		return &indexapi.NativePoolRecord{}, nil
	}
	tx := entry.MsgTx()
	if _, anchor := sncommon.PlanLocator(tx); !anchor && (!tx.IsNativeXAP() || blockchain.IsAnchorTx(tx) || UnsupportedExit(tx)) {
		return nil, indexapi.ErrUnsupported
	}
	var raw bytes.Buffer
	if tx.TxHash() != *key || tx.Serialize(&raw) != nil {
		return nil, indexapi.ErrChanged
	}
	if raw.Len() > indexapi.MaxSignedTransactionBytes {
		return nil, indexapi.ErrTooLarge
	}
	return &indexapi.NativePoolRecord{Original: raw.Bytes()}, nil
}
func UnsupportedExit(tx *wire.MsgTx) bool {
	if !txscript.NativeTransparentD3(tx) {
		return false
	}
	_, _, ok := txscript.PlanRecipient(tx)
	return !ok
}
