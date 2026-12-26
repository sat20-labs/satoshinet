//go:build xap_plan_chain

package common

import (
	"encoding/hex"
	"math/big"
	"reflect"
	"slices"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// ResolvePlanSource reopens the exact signed carrier. The account
// indexer authenticates canonical inclusion, successful execution,
// deployment identity and the sender's balance at the debit position.
func ResolvePlanSource(chain uint32, host string, s indexapi.ExportSource) (accountbtc.ExportTerms, uint64, error) {
	if chain == uint32(DevXAPBTCChain) {
		t, err := s.Resolve(host)
		return t, uint64(s.Event.Block.Height), err
	}
	var z accountbtc.ExportTerms
	e, rules, limit := s.ETH, s.Status.Rules, s.Status.MaxActionBytes
	if chain != accounteth.Chain || !rules.Enabled[chain] || e == nil || e.Reverted || e.Invalid != "" ||
		e.TxID != host || !e.Operation.IsTransfer() || !e.Result.Accepted() ||
		e.Result.Registration != nil || e.Result.GasNonce != nil ||
		e.Result.Minimum == nil || e.Result.Fee == nil || e.Height == 0 ||
		!chainindex.ValidHash(e.BlockHash) || e.GasUsed == 0 || s.ETHHead.Height < int64(e.Height) ||
		s.ETHHead.Height == int64(e.Height) && s.ETHHead.Hash != e.BlockHash || !chainindex.ValidHash(s.ETHHead.Hash) ||
		indexapi.CheckRegOriginal(host, s.Original.Signed) != nil {
		return z, 0, indexapi.ErrChanged
	}
	var signed types.Transaction
	id := big.NewInt(envelope.PlanETHID)
	if signed.UnmarshalBinary(s.Original.Signed) != nil || signed.Type() != types.DynamicFeeTxType ||
		signed.ChainId().Cmp(id) != 0 || signed.To() == nil || signed.Value().Sign() != 0 || signed.Gas() < e.GasUsed {
		return z, 0, indexapi.ErrChanged
	}
	from, err := types.Sender(types.NewLondonSigner(id), &signed)
	if err != nil || hex.EncodeToString(from[:]) != e.From || hex.EncodeToString(signed.To().Bytes()) != e.To {
		return z, 0, indexapi.ErrChanged
	}
	// Baskets and C lists can start with a local receipt. ResolveHost
	// authenticates that slot against the signed to before projection.
	isBasket := e.Result.HasBaskets() || len(e.Result.Departed) != 0
	localFirst := len(e.Result.CExtras) > 0 && e.Result.Confidential != nil && e.Result.Confidential.Transfer.Destination == 0
	if from != *signed.To() && !localFirst && (!isBasket || e.Result.Confidential != nil || e.Result.Private != nil) {
		return z, 0, indexapi.ErrChanged
	}
	// Preserve the signed opcode. The source reader below verifies
	// the complete route at the actual inclusion height.
	frame, err := envelope.Decode(signed.Data(), limit)
	if err != nil || frame.Operation != e.Operation {
		return z, 0, indexapi.ErrChanged
	}
	x := envelope.Context{Universe: rules.Bitcoin.Universe, Chain: chain}
	var t accountbtc.ExportTerms
	var basket *account.BasketTransfer
	if e.Result.Confidential != nil {
		domain, domainErr := accounteth.HistoryDomain(s.Status.Instance, rules.ETHGenesis)
		if domainErr != nil {
			return z, 0, indexapi.ErrChanged
		}
		fact, e1 := accounteth.ResolveHost(x, domain, signed.Data(), from, *signed.To(), signed.Nonce(), signed.Hash(), e.Height, limit)
		if e1 != nil || !slices.Equal(e.Additional, accounteth.AdditionalOwners(fact)) {
			return z, 0, indexapi.ErrChanged
		}
		terms, e2 := s.ProjectC(fact, e.Result, signed.Data(), len(signed.Data()))
		if e2 != nil {
			return z, 0, e2
		}
		return terms, e.Height, nil
	}
	if isBasket {
		domain, domainErr := accounteth.HistoryDomain(s.Status.Instance, rules.ETHGenesis)
		if domainErr != nil || rules.BasketKey == "" || e.Result.Private != nil {
			return z, 0, indexapi.ErrChanged
		}
		fact, resolveErr := accounteth.ResolveHost(x, domain, signed.Data(), from, *signed.To(), signed.Nonce(), signed.Hash(), e.Height, limit)
		if resolveErr != nil || !slices.Equal(e.Additional, accounteth.AdditionalOwners(fact)) || !s.MatchBasketExport(fact, e.Result) {
			return z, 0, indexapi.ErrChanged
		}
		basket = fact.Basket
		t, err = accounteth.BasketExport(fact, e.Result, signed.Data(), rules.GasPrecision, limit)
	} else if e.Result.Private != nil {
		domain, domainErr := accounteth.HistoryDomain(s.Status.Instance, rules.ETHGenesis)
		if domainErr != nil {
			return z, 0, indexapi.ErrChanged
		}
		fact, resolveErr := accounteth.ResolveHost(x, domain, signed.Data(), from, *signed.To(), signed.Nonce(), signed.Hash(), e.Height, limit)
		if resolveErr != nil || !fact.MatchIntent(&e.Result.Private.Statement.Intent) || !s.Status.MatchMExport(fact, e.Result) {
			return z, 0, indexapi.ErrChanged
		}
		t, err = accounteth.ReadMExport(fact, signed.Data(), signed.Hash(), rules.GasPrecision, limit)
		if err == nil {
			err = s.Status.ProjectRecovery(&t, *fact.Private)
		}
	} else {
		t, err = accounteth.ReadExport(x, signed.Data(), signed.Hash(), e.Height, rules.GasPrecision, limit)
	}
	if err != nil || t.Minimum.Cmp(e.Result.Minimum) != 0 || t.Body.Fee.Cmp(e.Result.Fee) != 0 ||
		e.Result.Fee.Cmp(t.Minimum) < 0 {
		return z, 0, indexapi.ErrChanged
	}
	want := []account.Change{{Holding: account.Holding{Owner: e.From, DeployID: rules.GasTxID},
		Delta: new(big.Int).Neg(e.Result.Fee)}}
	if basket != nil {
		t.NativeSlot = rules.NativeSlot
		if err = s.ProjectBasketCredits(&t, e.Height); err != nil {
			return z, 0, err
		}
		return t, e.Height, nil
	}
	for _, out := range t.Body.Outputs {
		for _, entry := range out.PublicAssets {
			a, ok := s.Assets[entry.Ticker]
			if !ok || !chainindex.ValidHash(a.TxID) || a.Terms.Ticker != entry.Ticker ||
				a.Terms.Precision != entry.Precision || (entry.Ticker == "gas") != (a.TxID == rules.GasTxID) {
				return z, 0, indexapi.ErrChanged
			}
			want = append(want, account.Change{Holding: account.Holding{Owner: e.From, DeployID: a.TxID},
				Delta: new(big.Int).Neg(entry.Amount)})
			if out.SpendChain == chain {
				addr, err := txcore.DecodeEthereumEOACondition(chain, out)
				if err != nil {
					return z, 0, indexapi.ErrChanged
				}
				want = append(want, account.Change{Holding: account.Holding{Owner: hex.EncodeToString(addr[:]), DeployID: a.TxID}, Delta: entry.Amount})
			}
		}
	}
	if !reflect.DeepEqual(want, e.Result.Changes) {
		return z, 0, indexapi.ErrChanged
	}
	return t, e.Height, nil
}
