//go:build xap_plan_chain

package common

import (
	"bytes"

	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// A deployment has a single locator H:0. The unspendable name marker
// distinguishes it from a transfer and binds the claimed ticker.
const namePrefix = "XAPN"

func NameAnchor(chain uint32, host xwire.TxID, ticker string) (*wire.MsgTx, error) {
	if asset.ValidateTicker(ticker) != nil || ticker == "gas" ||
		chain != envelope.PlanBTC && chain != envelope.PlanETH {
		return nil, indexapi.ErrRequest
	}
	script, err := xwire.ItemScript(chain, host, 0)
	if err != nil {
		return nil, err
	}
	data := namePrefix + ticker
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Index: wire.AnchorTxOutIndex}, SignatureScript: script, Sequence: wire.AnchorTxOutIndex})
	tx.AddTxOut(wire.NewTxOut(0, nil, append([]byte{0x6a, byte(len(data))}, data...)))
	return tx, nil
}

func RegistrationName(tx *wire.MsgTx) (string, bool) {
	ref, ok := PlanLocator(tx)
	if !ok || ref.Index != 0 || tx.HasWitness() || tx.IsNativeXAP() || len(tx.TxOut) != 1 || tx.TxOut[0] == nil {
		return "", false
	}
	s := tx.TxOut[0].PkScript
	if len(s) <= 2+len(namePrefix) || !bytes.HasPrefix(s[2:], []byte(namePrefix)) {
		return "", false
	}
	name := string(s[2+len(namePrefix):])
	want, err := NameAnchor(ref.Chain, ref.Hash, name)
	var a, b bytes.Buffer
	if err != nil || tx.Serialize(&a) != nil || want.Serialize(&b) != nil || !bytes.Equal(a.Bytes(), b.Bytes()) {
		return "", false
	}
	return name, true
}

// ResolveName reopens the authenticated host transaction, including its
// issuer and paid fee. A candidate alone never reserves its ticker.
func ResolveName(chain uint32, host, name string, s indexapi.ExportSource) (account.Asset, error) {
	var a account.Asset
	var tx account.Transaction
	var err error
	r := s.Event.Result
	switch chain {
	case envelope.PlanBTC:
		if s.ETH != nil || s.Event.TxID != host || s.Event.Operation != envelope.Deploy {
			return a, indexapi.ErrChanged
		}
		tx, err = s.Original.ResolveBTC(s.Status, s.Event)
		if (tx.DID != "") != (s.DIDOwner != "") {
			return a, indexapi.ErrChanged
		}
		tx.DIDOwner = s.DIDOwner
	case envelope.PlanETH:
		signed, e := signedSource(chain, host, s)
		if e != nil || s.ETH.Operation != envelope.Deploy {
			return a, indexapi.ErrChanged
		}
		ctx := envelope.Context{Chain: chain, Universe: s.Status.Rules.Bitcoin.Universe}
		tx, err = accounteth.Resolve(ctx, signed.Data(), signed.from, *signed.To(), signed.Hash(), s.ETH.Height, s.Status.MaxActionBytes)
		r = s.ETH.Result
	default:
		return a, indexapi.ErrRequest
	}
	if err != nil || tx.TxID != host || tx.Context.Chain != chain || tx.Terms == nil || tx.Terms.Ticker != name || !r.MatchesDeploy(tx, s.Status.Rules) {
		return a, indexapi.ErrChanged
	}
	return *r.Registration, nil
}
