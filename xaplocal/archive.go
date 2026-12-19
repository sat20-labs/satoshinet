//go:build xap_plan_chain && xap_account_regtest

package xaplocal

import (
	"bytes"
	"context"
	"io"
	"net/http"

	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/mempool"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
	xwire "github.com/sat20-labs/xaplib/wire"
)

type unspent struct {
	Tip    chainview.Point
	ID     wire.OutPoint
	Height uint64
	Reward bool
	Output []byte
}

func outputBytes(out *wire.TxOut) ([]byte, error) {
	var buf bytes.Buffer
	if err := xwire.WriteTxOutput(&buf, out, indexapi.MaxSignedTransactionBytes); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func readOutput(raw []byte) (*wire.TxOut, error) {
	r := &io.LimitedReader{R: bytes.NewReader(raw), N: int64(len(raw))}
	o, err := xwire.ReadTxOutput(r)
	if err != nil || r.N != 0 {
		return nil, chainview.ErrHistory
	}
	return o, nil
}

type reply struct{ ID, Witness, State string }

func NativeHandler(node *blockchain.BlockChain, pool *mempool.TxPool) http.Handler {
	m := http.NewServeMux()
	local := LocalPool{Pool: pool}
	handle(m, "tip", func(context.Context, struct{}) (chainview.Point, error) {
		s := node.BestSnapshot()
		return chainview.Point{Hash: s.Hash, Height: uint64(s.Height)}, nil
	})
	handle(m, "hash", func(_ context.Context, h int32) (*chainhash.Hash, error) { return node.BlockHashByHeight(h) })
	handle(m, "block", func(_ context.Context, h int32) ([]byte, error) {
		b, e := node.BlockByHeight(h)
		if e != nil {
			return nil, e
		}
		return b.Bytes()
	})
	handle(m, "ordinary", func(_ context.Context, p chainview.Point) (bool, error) {
		b, e := node.BlockByHeight(int32(p.Height))
		if e != nil || *b.Hash() != p.Hash {
			return false, chainview.ErrNotReady
		}
		return node.PlanOrdinary(b)
	})
	handle(m, "unspent", func(_ context.Context, q unspent) (bool, error) {
		o, e := readOutput(q.Output)
		if e != nil || o.SAssets != nil && !node.PlanMProfile().LocalPrivate(o) {
			return false, chainview.ErrHistory
		}
		return node.PlanUnspent(q.Tip, q.ID, q.Height, q.Reward, o)
	})
	handle(m, "pending", func(_ context.Context, id string) (*indexapi.NativePoolRecord, error) { return local.Pending(id) })
	handle(m, "submit", func(ctx context.Context, b []byte) (reply, error) {
		var tx wire.MsgTx
		var buf bytes.Buffer
		if len(b) > indexapi.MaxSignedTransactionBytes || tx.DeserializeBytes(b) != nil || tx.Serialize(&buf) != nil || !bytes.Equal(buf.Bytes(), b) {
			return reply{}, indexapi.ErrRequest
		}
		if _, anchor := sncommon.PlanLocator(&tx); !anchor {
			if !tx.IsNativeXAP() || blockchain.IsAnchorTx(&tx) || UnsupportedExit(&tx) {
				return reply{}, indexapi.ErrUnsupported
			}
			profile := node.PlanMProfile()
			if !txscript.PlanTOutputs(&tx) && (profile == nil || !txscript.PlanLocalM(&tx) && !profile.LocalF(&tx) && !txscript.NativeSemiD3(&tx)) {
				return reply{}, indexapi.ErrUnsupported
			}
		} else if tx.HasWitness() {
			return reply{}, indexapi.ErrRequest
		}
		return reply{tx.TxHash().String(), tx.WitnessHash().String(), local.Submit(ctx, &tx)}, nil
	})
	return m
}

// Native is the same archive and relay used by the account writer.
// A missing tip is never a valid genesis or a rollback.
type Native struct {
	Proofs  string
	Profile *txscript.PlanM
	*Peer
	Context context.Context
}

func (n Native) PlanProofPin() string          { return n.Proofs }
func (n Native) PlanMProfile() *txscript.PlanM { return n.Profile }
func (n Native) Tip() chainview.Point {
	var p chainview.Point
	if n.call(n.Context, "tip", struct{}{}, &p) != nil {
		return chainview.Point{}
	}
	return p
}
func (n Native) ChainParams() *chaincfg.Params { return &chaincfg.RegressionNetParams }
func (n Native) BlockHashByHeight(h int32) (*chainhash.Hash, error) {
	var v chainhash.Hash
	err := n.call(n.Context, "hash", h, &v)
	return &v, err
}
func (n Native) BlockByHeight(h int32) (*btcutil.Block, error) {
	var raw []byte
	if err := n.call(n.Context, "block", h, &raw); err != nil {
		return nil, err
	}
	b, err := btcutil.NewBlockFromBytes(raw)
	if err != nil {
		return nil, err
	}
	b.SetHeight(h)
	return b, nil
}
func (n Native) PlanOrdinary(b *btcutil.Block) (bool, error) {
	var ok bool
	err := n.call(n.Context, "ordinary", chainview.Point{Hash: *b.Hash(), Height: uint64(b.Height())}, &ok)
	return ok, err
}
func (n Native) PlanUnspent(tip chainview.Point, id wire.OutPoint, height uint64, reward bool, o *wire.TxOut) (bool, error) {
	raw, err := outputBytes(o)
	if err != nil {
		return false, err
	}
	var ok bool
	err = n.call(n.Context, "unspent", unspent{tip, id, height, reward, raw}, &ok)
	return ok, err
}
func (n Native) Pending(id string) (*indexapi.NativePoolRecord, error) {
	var r indexapi.NativePoolRecord
	if err := n.call(n.Context, "pending", id, &r); err != nil {
		return nil, indexapi.ErrNotReady
	}
	return &r, nil
}
func (n Native) Submit(ctx context.Context, tx *wire.MsgTx) string {
	var b bytes.Buffer
	var r reply
	if tx.Serialize(&b) != nil || n.call(ctx, "submit", b.Bytes(), &r) != nil || r.ID != tx.TxHash().String() || r.Witness != tx.WitnessHash().String() {
		return "unknown"
	}
	if r.State == "submitted" || r.State == "rejected" {
		return r.State
	}
	return "unknown"
}
