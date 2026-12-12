// Copyright (c) 2024 The sats20 developers

package mempool

import (
	"fmt"

	"github.com/sat20-labs/satoshinet/anchortx"
	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

const (
	// 65 txid,
	// 35 output script, it should be p2tr
	// 8 amount for Anchor
	// 8 extra nonce
	MIN_LEN_ANCHORTX_SCRIPT = 102
	MAX_LEN_ANCHORTX_SCRIPT = 116
)

// txscript.NewScriptBuilder().AddData(txid).AddData(pkScript).
// AddInt64(int64(amount)).AddInt64(int64(extraNonce)).Script()
// type LockedTxInfo struct {
// 	TxId     string // the txid with locked in lnd
// 	Index    int32  // the index with locked in lnd
// 	PkScript []byte // pkScript for locked in lnd
// 	Amount   int64  // the amount with locked in lnd
// }

type preparedLuckyAnchor struct {
	witnessHash chainhash.Hash
	info        *anchortx.AscendInfo
}

// CheckAnchorTxValid validates a standalone Anchor at the supplied height.
// Mempool admission uses checkAnchorTxValid with its own locked context.
func (mp *TxPool) CheckAnchorTxValid(tx *wire.MsgTx, isNew bool, txHeight int32) error {
	if tx == nil {
		return fmt.Errorf("anchor requires one input")
	}
	lucky, err := common.BTCLuckyMetadataFromOutputs(tx.TxOut)
	if err != nil {
		return err
	}
	info, err := anchortx.CheckAnchorTxValid(tx, isNew || lucky != nil, mp.cfg.ChainParams.POSV2Active(txHeight))
	if err != nil {
		return err
	}
	mp.mtx.RLock()
	defer mp.mtx.RUnlock()
	return mp.checkAnchorFundingUnique(tx, info)
}

// Prepare only marked Lucky Anchors before acquiring the admission lock.
// The signed payout and BTC evidence must both pass; no ordinary/native
// anchor path or historical validation is moved here.
func (mp *TxPool) prepareLuckyAnchor(tx *btcutil.Tx) (*preparedLuckyAnchor, error) {
	if tx == nil || tx.MsgTx() == nil || len(tx.MsgTx().TxIn) != 1 || tx.MsgTx().TxIn[0] == nil ||
		!blockchain.IsAnchorTx(tx.MsgTx()) {
		return nil, nil
	}
	msg := tx.MsgTx()
	lucky, err := common.BTCLuckyMetadataFromOutputs(msg.TxOut)
	if err != nil {
		return nil, txRuleError(wire.RejectInvalid, fmt.Sprintf("The anchor tx is invalid: %v", err))
	}
	if lucky == nil {
		return nil, nil
	}
	if err := blockchain.CheckTransactionSanity(tx); err != nil {
		if cerr, ok := err.(blockchain.RuleError); ok {
			return nil, chainRuleError(cerr)
		}
		return nil, err
	}
	if err := checkMempoolContractAndAssetEnvelope(msg); err != nil {
		return nil, err
	}
	// Preserve the fast duplicate rejection without holding even a read
	// lock over indexer requests. Admission checks this again under lock.
	id := msg.TxHash()
	mp.mtx.RLock()
	duplicate := mp.isTransactionInPool(&id) || mp.isOrphanInPool(&id)
	mp.mtx.RUnlock()
	if duplicate {
		return nil, txRuleError(wire.RejectDuplicate, fmt.Sprintf("already have transaction in mempool %v", &id))
	}
	// An L2 disconnect can return a Lucky Anchor to the pool; it also needs
	// current evidence, regardless of the isNew flag of that admission.
	witnessHash := msg.WitnessHash()
	info, err := anchortx.CheckAnchorTxValid(msg, true, mp.cfg.ChainParams.POSV2Active(mp.cfg.BestHeight()+1))
	if err != nil {
		return nil, txRuleError(wire.RejectInvalid, fmt.Sprintf("The anchor tx is invalid %v:%v", &id, err))
	}
	return &preparedLuckyAnchor{witnessHash: witnessHash, info: info}, nil
}

// checkAnchorTxValid runs with the admission lock held. Prepared Lucky work
// cannot bypass current local policy, Core membership or funding uniqueness.
func (mp *TxPool) checkAnchorTxValid(tx *wire.MsgTx, isNew bool, txHeight int32, prepared *preparedLuckyAnchor) error {
	bind := mp.cfg.ChainParams.POSV2Active(txHeight)
	if prepared != nil {
		if !bind || prepared.witnessHash != tx.WitnessHash() || !anchortx.IsCoreNode(prepared.info.PubKeyA) {
			return fmt.Errorf("BTC lucky Anchor admission context changed; retry")
		}
		return mp.checkAnchorFundingUnique(tx, prepared.info)
	}
	lucky, err := common.BTCLuckyMetadataFromOutputs(tx.TxOut)
	if err != nil {
		return err
	}
	if lucky != nil {
		return fmt.Errorf("BTC lucky Anchor admission requires prepared live evidence")
	}
	info, err := anchortx.CheckAnchorTxValid(tx, isNew, bind)
	if err != nil {
		return err
	}
	return mp.checkAnchorFundingUnique(tx, info)
}

func (mp *TxPool) checkAnchorFundingUnique(tx *wire.MsgTx, txInfo *anchortx.AscendInfo) error {
	log.Debugf("The locked txInfo: %v", txInfo)

	// Check the locked tx is is not anchor in sats net
	info, err := mp.cfg.FetchAnchorTx(txInfo.Utxo)
	if err != nil {
		return fmt.Errorf("cannot verify anchor registration %s: %w", txInfo.Utxo, err)
	}
	if info != nil {
		log.Errorf("The anchor is exist, anchorTx %s, utxo %s", info.AnchorTxid, txInfo.Utxo)
		// 内存池不能再次接受同一个tx，必须返回错误
		// if info.AnchorTxid == tx.TxID() {
		// 	log.Infof("The anchor tx %s is valid and accepted before", tx.TxID())
		// 	return nil
		// }
		// The anchor tx is found in sats net
		return fmt.Errorf("the locked tx is anchored already in sats net, anchorTx %s, utxo %s", info.AnchorTxid, txInfo.Utxo)
	}
	if conflict, ok := mp.anchorOutpoints[txInfo.Utxo]; ok {
		err := fmt.Errorf("the locked tx is already anchored in mempool, anchorTx %s, utxo %s", conflict.Hash(), txInfo.Utxo)
		log.Errorf("%v", err)
		return err
	}

	// Check the locked tx has completed, all the assets is locked in lnd will be mapped to sats net only one times

	log.Infof("The anchor tx %s is valid", tx.TxID())
	return nil
}

func anchorFundingUtxo(tx *btcutil.Tx) (string, error) {
	// Bookkeeping only: admission already authenticated the complete transaction.
	// Do not reverify a removed transaction using a later activation height.
	txInfo, err := anchortx.ParseAnchorScript(tx.MsgTx().TxIn[0].SignatureScript)
	if err != nil {
		return "", err
	}
	return txInfo.Utxo, nil
}
