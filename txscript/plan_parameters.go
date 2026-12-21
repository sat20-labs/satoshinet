//go:build xap_plan_chain && xap_account_regtest

package txscript

import (
	"crypto/sha256"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// BindPlanKeys rebuilds the same account manifest, native slots and F seal
// for the wallet, the independent verifier and the native node. If the
// caller already knows the instance, reject any change to that manifest.
func BindPlanKeys(s indexapi.AccountStatus, genesis string, k *txcore.PlanKeys) (indexapi.AccountStatus, *PlanM, error) {
	var p *PlanM
	var err error
	r := &s.Rules
	if genesis == "" || r.ETHGenesis != "" && r.ETHGenesis != genesis {
		return s, nil, indexapi.ErrInstance
	}
	r.ETHGenesis = genesis
	if k != nil {
		if k.Set != nil {
			if err = r.UseBaskets(k.Set); err != nil {
				return s, nil, err
			}
			p, err = NewPlanM(*r, map[byte]uint32{0: s.Chain, 1: account.PlanNativeChain, 2: accounteth.Chain}, k.Set)
			if err != nil {
				return s, nil, err
			}
			r.NativeM, r.NativeSlot = true, p.Slot()
		}
		if k.C != nil {
			if err = r.UseC(*k.C); err != nil {
				return s, nil, err
			}
		}
		if p != nil {
			p, err = p.WithAccounts(s)
			if err != nil {
				return s, nil, err
			}
			if len(k.Conversions) > 0 || k.Baskets.Universal() {
				p, err = p.WithFull(PlanFull{Conversions: k.Conversions, Baskets: k.Baskets, Moves: k.Moves})
				if err != nil {
					return s, nil, err
				}
			}
		}
	}
	if r.CheckBaskets() != nil || r.CheckC() != nil || r.NativeM != (p != nil) {
		return s, nil, indexapi.ErrInstance
	}
	raw, err := s.AccountManifest()
	if err != nil {
		return s, nil, err
	}
	id := indexapi.Hex(sha256.Sum256(raw))
	if s.Instance != "" && s.Instance != id {
		return s, nil, indexapi.ErrInstance
	}
	s.Instance = id
	return s, p, nil
}
