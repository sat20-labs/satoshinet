//go:build xap_plan_chain

package chaincfg

import xwire "github.com/sat20-labs/xaplib/wire"

// XAPParams selects only the network compiled into this account build.
func XAPParams() *Params {
	if xwire.PlanNetwork == xwire.Testnet {
		return &TestNetParams
	}
	return &RegressionNetParams
}
