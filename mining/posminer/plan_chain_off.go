//go:build !xap_plan_chain

package posminer

import "github.com/sat20-labs/satoshinet/wire"

func (*POSMiner) checkPlan(*wire.MsgBlock) error { return nil }
