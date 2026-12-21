//go:build xap_plan_chain

package txscript

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"

	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// WithAccounts pins the receiver authorization domain before the first
// block. The node can verify a historical invoice without a live wallet.
func (p PlanM) WithAccounts(s indexapi.AccountStatus) (*PlanM, error) {
	raw, err := s.AccountManifest()
	if err != nil || !s.Rules.NativeM {
		return nil, txcore.ErrProfile
	}
	p.basket = s.Rules.BasketKey != ""
	if s.Rules.CKey != "" {
		if err := s.Rules.CheckC(); err != nil {
			return nil, err
		}
		p.credit = s.Rules.CVerifier()
	}
	p.remote, err = accounteth.HistoryDomain(indexapi.Hex(sha256.Sum256(raw)), s.Rules.ETHGenesis)
	if err != nil || !p.Matches(s.Rules) {
		return nil, txcore.ErrProfile
	}
	return &p, nil
}
func (p *PlanM) AccountDomain() [32]byte { return p.remote }

// A basket D3 creates exactly one external M output. Authorization
// comes from the native input signature and proof. The recipient invoice
// is checked by the sender, as for a routed external TRANSFER.
func (p *PlanM) BasketExit(tx *wire.MsgTx) (account.BasketCoin, error) {
	var z account.BasketCoin
	if !p.UsesBaskets() || !NativeSemiD3(tx) || len(tx.TxIn) == 0 || len(tx.TxOut) != 1 && !tx.IsJointPaymentExit() && !NativeMChange(tx) && !NativeTPrivateChange(tx) && !NativeFToMExit(tx) || tx.LockTime != 0 {
		return z, txcore.ErrProfile
	}
	ctx, data, _ := tx.NativeXAPFields()
	if ctx.Universe != p.bitcoin.Universe || !bytes.Equal(data, []byte{0, 0, 0}) {
		return z, txcore.ErrProfile
	}
	out := tx.TxOut[0]
	dest, lock, err := xwire.ParseSemiD3Script(out.PkScript)
	if err != nil {
		return z, err
	}
	id := envelope.OutPoint{Hash: envelope.TxID(tx.TxHash())}
	var coin account.BasketCoin
	switch dest {
	case p.bitcoin.Chain:
		id, err = xwire.ParseOutPointBytes(lock)
		if err != nil || id.Hash == (envelope.TxID{}) {
			return z, txcore.ErrProfile
		}
		coin.Origin = tx.TxHash().String()
	case accounteth.Chain:
		addr, ok := xwire.EthereumSemiAddress(lock)
		if !ok || addr == ([20]byte{}) {
			return z, txcore.ErrProfile
		}
		coin.Owner = hex.EncodeToString(addr[:])
	default:
		return z, txcore.ErrProfile
	}
	birth := envelope.Context{Universe: ctx.Universe, Chain: planNativeChain}
	coin.Previous, err = txcore.NativeSemiPrevious(id, birth, 0, dest, p.slots, out, p.verifier.Budget().Bytes)
	if err != nil || coin.Previous.Output.EntryCount != 1 {
		return z, txcore.ErrProfile
	}
	return coin, nil
}

func (p *PlanM) ExitChain(tx *wire.MsgTx) (uint32, error) {
	if NativePrivateToT(tx) {
		ctx, _, _ := tx.NativeXAPFields()
		dest, _, ok := PlanRecipient(tx)
		if !ok || !p.UsesBaskets() || ctx.Universe != p.bitcoin.Universe {
			return 0, txcore.ErrProfile
		}
		return dest, nil
	}
	if NativeCD3(tx) {
		dest, _, err := p.CDestination(tx)
		return dest, err
	}
	if NativeFullD3(tx) {
		coin, err := p.FullExit(tx)
		return coin.Previous.Output.SpendChain, err
	}
	if p.UsesBaskets() {
		coin, err := p.BasketExit(tx)
		return coin.Previous.Output.SpendChain, err
	}
	dest, _, err := p.AccountExit(tx)
	return dest, err
}

// AccountExit extracts the destination of the sole hidden D3. Signatures
// of the spent UTXO and the conservation proof are checked independently.
func (p *PlanM) AccountExit(tx *wire.MsgTx) (uint32, account.MIntent, error) {
	var z account.MIntent
	if p == nil || p.basket || p.remote == ([32]byte{}) || !NativeSemiD3(tx) || len(tx.TxIn) != 1 || len(tx.TxOut) != 1 || tx.LockTime != 0 {
		return 0, z, txcore.ErrProfile
	}
	ctx, data, _ := tx.NativeXAPFields()
	if ctx.Universe != p.bitcoin.Universe || len(data) <= 3 || data[0] != 0 || data[1] != 0 || data[2] != 0 {
		return 0, z, txcore.ErrProfile
	}
	out := tx.TxOut[0]
	dest, lock, err := xwire.ParsePaymentD3Script(out.PkScript)
	if err != nil {
		return 0, z, err
	}
	slot, err := xwire.ResolveChainSlot(p.slots, dest)
	s := out.SAssets
	if err != nil || s == nil || s.SpendChain != uint32(slot) || len(s.Disclosure) != 33 || s.Disclosure[0] != 1 {
		return 0, z, txcore.ErrProfile
	}
	x := envelope.Context{Universe: ctx.Universe, Chain: dest}
	i := account.MIntent{Mode: account.SendM, Count: 1, Delta: s.Commitment, Recipient: [32]byte(s.Disclosure[1:])}
	switch dest {
	case uint32(envelope.Regtest):
		if err := txcore.CheckBTCInvoice(x, lock, i.Recipient, data[3:]); err != nil {
			return 0, z, err
		}
		i.To = account.BTCRoute(lock)
	case accounteth.Chain:
		to, ok := xwire.EthereumSemiAddress(lock)
		if !ok {
			return 0, z, txcore.ErrProfile
		}
		if err := accounteth.CheckInvoice(x, p.remote, to, i.Recipient, data[3:]); err != nil {
			return 0, z, err
		}
		i.To = account.ETHRoute(p.remote, to)
	default:
		return 0, z, txcore.ErrProfile
	}
	return dest, i, nil
}
