//go:build xap_plan_chain

package posminer

import "github.com/sat20-labs/satoshinet/wire"

func (m *POSMiner) checkPlan(b *wire.MsgBlock) error { return m.g.BlockChain().CheckPlanCandidate(b) }
