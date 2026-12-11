//go:build rpctest

package blockchain

import (
	"encoding/hex"
	"io"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/wire"
)

const DevBTCNativeTD3ArchiveMode = "sn-native-t-btc-d3/h35/v1"
const DevBTCNativeTETHD3ArchiveMode = "sn-native-t-eth-d3/h35/v1"

// The nested field layout is the same canonical archive vocabulary. The T
// mode and only this route require a separate real D3 successor. An empty
// confirmation denotes an archived D3 that has not yet acquired that child.
type DevBTCNativeTD3ArchiveRead struct {
	DevBTCNativeMToTArchiveRead
	ConfirmationBlockHash string `json:"confirmation_block_hash"`
}

func (b *BlockChain) DevBTCNativeTD3ArchiveEnabled() bool {
	return b.DevBTCNativeTRegistrationEnabled() && b.devBTCNativeM.tD3Route() == devTD3BTCRoute
}

func (b *BlockChain) DevBTCNativeTETHD3ArchiveEnabled() bool {
	return b.DevBTCNativeTRegistrationEnabled() && b.devBTCNativeM.tD3Route() == devTD3ETHRoute
}

// CheckRPCTestBTCTD3Shape checks a BTC development template only. The wire
// writer checks canonical basket syntax, not registered precision, balance,
// fees or authority to approve the template. Admission still uses the
// narrower Gas-only devTD3RouteOf.
func CheckRPCTestBTCTD3Shape(tx *wire.MsgTx) error {
	route, err := readDevTD3RouteShape(tx)
	if err != nil || route != devTD3BTCRoute || tx.WriteNativeXAPOutputs(io.Discard, MaxBlockBaseSize) != nil {
		return wire.ErrInvalidNativeXAPFrame
	}
	return nil
}

// ReadDevBTCNativeTD3Archive uses only a local coherent committed snapshot.
// R:0 must have been consumed, never available for a second spend. The read
// exposes no Bitcoin target-cut, fee, or target spendability information.
func (b *BlockChain) ReadDevBTCNativeTD3Archive(n chainhash.Hash, universe [32]byte, instance, genesis string) (*DevBTCNativeTD3ArchiveRead, error) {
	return b.readDevBTCNativeTD3Archive(n, universe, instance, genesis, devTD3BTCRoute)
}

// ReadDevBTCNativeTETHD3Archive retains the same canonical schema but
// never reads a BTC-route marker. It does not report live ETH state.
func (b *BlockChain) ReadDevBTCNativeTETHD3Archive(n chainhash.Hash, universe [32]byte, instance, genesis string) (*DevBTCNativeTD3ArchiveRead, error) {
	return b.readDevBTCNativeTD3Archive(n, universe, instance, genesis, devTD3ETHRoute)
}

func (b *BlockChain) readDevBTCNativeTD3Archive(n chainhash.Hash, universe [32]byte, instance, genesis string,
	route devTD3Route) (*DevBTCNativeTD3ArchiveRead, error) {
	if !b.DevBTCNativeTRegistrationEnabled() || b.devBTCNativeM.tD3Route() != route || n == (chainhash.Hash{}) {
		return nil, errDevBTCNativeMUnavailable
	}
	mode := DevBTCNativeTD3ArchiveMode
	if route == devTD3ETHRoute {
		mode = DevBTCNativeTETHD3ArchiveMode
	}
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()
	m, tip := b.devBTCNativeM, b.bestChain.Tip()
	if tip == nil || tip.height < devTD3Height || m.target.Universe != universe || m.instance != instance || m.btcGenesis != genesis {
		return nil, errDevBTCNativeMUnavailable
	}
	tip, err := b.nativeXAPLiveParentLocked(tip.height, tip.hash)
	if err != nil {
		return nil, err
	}
	node := tip.Ancestor(devTD3Height)
	if node == nil || node.parent == nil || node.parent.parent == nil {
		return nil, errDevBTCNativeMUnavailable
	}
	var result *DevBTCNativeTD3ArchiveRead
	err = b.db.View(func(dbTx database.Tx) error {
		if err := checkNativeXAPDurableParent(dbTx, tip); err != nil {
			return err
		}
		r, err := dbReadDevTD3Record(dbTx, n, route)
		if err != nil {
			return err
		}
		if r == nil || r.scope != m.scope || r.block != node.hash || r.parent != node.parent.hash {
			return errDevBTCNativeMUnavailable
		}
		indexed, err := dbFetchHashByHeight(dbTx, node.height)
		if err != nil || indexed == nil || *indexed != node.hash {
			return errDevBTCNativeMUnavailable
		}
		block, err := dbFetchOwnedDevBTCNativeMBlock(dbTx, &node.hash)
		if err != nil {
			return err
		}
		block.SetHeight(node.height)
		if err := b.dbCheckDevTD3Commit(dbTx, node, block); err != nil {
			return err
		}
		var childHash string
		if child := tip.Ancestor(devTD3Height + 1); child != nil {
			if child.parent != node {
				return devBTCNativeMCorruption("native T D3 successor is not the actual child")
			}
			indexed, err := dbFetchHashByHeight(dbTx, child.height)
			if err != nil || indexed == nil || *indexed != child.hash {
				return errDevBTCNativeMUnavailable
			}
			rawChild, err := dbFetchOwnedDevBTCNativeMBlock(dbTx, &child.hash)
			if err != nil || rawChild.MsgBlock().Header.PrevBlock != node.hash || *rawChild.Hash() != child.hash {
				return devBTCNativeMCorruption("native T D3 successor archive differs")
			}
			childHash = child.hash.String()
		}
		bucket := dbTx.Metadata().Bucket(devBTCNativeMReceiptBucket)
		birth, err := dbReadDevBTCNativeMReceipt(bucket, r.host, devBTCNativeTMode)
		if err != nil {
			return err
		}
		if birth == nil || birth.id != r.registration || len(birth.origin.spends) != 1 ||
			birth.height != node.parent.parent.height || birth.block != node.parent.parent.hash ||
			birth.slot != 1 || !birth.onParentBranch(node.parent) {
			return devBTCNativeMCorruption("native T D3 archive birth mismatch")
		}
		o := birth.origin
		result = &DevBTCNativeTD3ArchiveRead{DevBTCNativeMToTArchiveRead: DevBTCNativeMToTArchiveRead{
			Mode: mode, Universe: hex.EncodeToString(m.target.Universe[:]),
			SourceInstance: m.instance, SourceGenesis: m.btcGenesis, Height: node.height,
			BlockHash: node.hash.String(), ParentHash: node.parent.hash.String(), TxIndex: 1,
			TxID: r.spend.String(), WitnessID: r.witness.String(), RawSHA256: hex.EncodeToString(r.rawHash[:]),
			Origin: DevBTCNativeMToTArchiveOrigin{HostTxID: o.host.String(), WitnessID: o.witness.String(),
				Height: o.height, BlockHash: o.block.String(), ParentHash: o.parent.String(), TxIndex: o.slot,
				CarrierIndex: o.carrier, XAPTxID: o.point.Hash.String(), XAPVout: o.point.Index,
				SourceSpends: []DevBTCNativeMRegistrationSpend{{TxID: o.spends[0].Hash.String(), Vout: o.spends[0].Index}}},
			Birth: DevBTCNativeMToTArchiveBirth{TxID: birth.id.String(), Vout: 0, Height: birth.height,
				BlockHash: birth.block.String(), ParentHash: birth.parent.String(), TxIndex: birth.slot, ChildHash: node.parent.hash.String()},
		}, ConfirmationBlockHash: childHash}
		return nil
	})
	return result, err
}
