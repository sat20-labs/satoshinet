//go:build rpctest && (darwin || linux)

package blockchain

import (
	"context"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
)

const (
	devTETHD3SourceURL = "http://xap-dev-ascend.invalid/btc-ascend/native-t-eth-d3"
	devTETHD3SourceTag = "xap/dev/native-t-eth-d3/v1\x00"
)

// The order is the canonical same-UID request. Every genesis comes from
// the scoped node configuration, never from the candidate or the reply.
type devTETHD3SourceRequest struct {
	Version        uint8              `json:"version"`
	Nonce          string             `json:"nonce"`
	Instance       string             `json:"instance"`
	Universe       string             `json:"universe"`
	BTCGenesis     string             `json:"btc_genesis"`
	SNGenesis      string             `json:"sn_genesis"`
	ETHGenesis     string             `json:"eth_genesis"`
	HostTxID       string             `json:"host_txid"`
	Parent         devMToTProofPoint  `json:"parent"`
	RegistrationID string             `json:"registration_txid"`
	Full           []byte             `json:"full"`
}

func devTETHD3Request(q devMToTProofRequest, genesis string) devTETHD3SourceRequest {
	return devTETHD3SourceRequest{
		Version: q.Version, Nonce: q.Nonce, Instance: q.Instance, Universe: q.Universe,
		BTCGenesis: q.BTCGenesis, SNGenesis: q.SNGenesis, ETHGenesis: genesis,
		HostTxID: q.HostTxID, Parent: q.Parent, RegistrationID: q.RegistrationID, Full: q.Full,
	}
}

func devTETHD3Fence(f devASCENDFence) bool {
	// The generic reply has already validated bounds, frontier shape and
	// exact instance. This opts in only the correct three-host source and
	// does not select or depend on an Ethereum destination-state cut.
	return len(f.Chains) == 3 && f.Chains[0].Chain == devASCENDBTC &&
		f.Chains[1].Chain == devASCENDSN && f.Chains[2].Chain == devASCENDETH
}

func (b *BlockChain) ApproveDevTETHD3Block(ctx context.Context, P, R chainhash.Hash, raw []byte, bootstrap string,
	sign func([]byte) ([]byte, error)) (*btcutil.Block, error) {
	return b.approveDevTD3Block(ctx, P, R, raw, bootstrap, sign, devTD3ETHRoute)
}

func (b *BlockChain) AcceptDevTETHD3Block(ctx context.Context, P, R, B chainhash.Hash, raw []byte) (*btcutil.Block, error) {
	return b.applyDevTD3Block(ctx, P, R, B, raw, "", nil, devTD3ETHRoute)
}

func (b *BlockChain) CheckDevTETHD3Commit(ctx context.Context, P, R, B chainhash.Hash, raw []byte) error {
	return b.checkDevTD3Commit(ctx, P, R, B, raw, devTD3ETHRoute)
}
