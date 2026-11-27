//go:build rpctest && (darwin || linux)

package blockchain

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/wire"
)

const (
	devMToTProofURL     = "http://xap-dev-ascend.invalid/btc-ascend/native-m-to-t-proof"
	devMToTProofVersion = 1
	devMToTFullLimit    = 32 << 10
	devMToTRequestLimit = 64 << 10
	devMToTReplyLimit   = 8 << 10
	devMToTRequestTag   = "xap/dev/btc-native-m-to-t-proof/v1\x00"
	devMToTSpendsTag    = "xap/dev/btc-native-m-to-t-source-spends/v1\x00"
)

type devMToTProofPoint struct {
	Height uint64 `json:"height"`
	Hash   string `json:"hash"`
}

type devMToTProofRequest struct {
	Version               uint8                      `json:"version"`
	Nonce                 string                     `json:"nonce"`
	Instance              string                     `json:"instance"`
	Universe              string                     `json:"universe"`
	BTCGenesis            string                     `json:"btc_genesis"`
	SNGenesis             string                     `json:"sn_genesis"`
	HostTxID              string                     `json:"host_txid"`
	Parent                devMToTProofPoint          `json:"parent"`
	RegistrationID string `json:"registration_txid"`
	Full                  []byte                     `json:"full"`
}

type devMToTOccurrence struct {
	Height       uint64 `json:"height"`
	Hash         string `json:"hash"`
	Parent       string `json:"parent_hash"`
	TxIndex      uint32 `json:"tx_index"`
	CarrierIndex uint32 `json:"carrier_index"`
}

type devMToTOrigin struct {
	HostTxID         string                        `json:"host_txid"`
	WitnessID string `json:"wtxid"`
	XAPTxID          string                        `json:"xap_txid"`
	XAPVout          uint32                        `json:"xap_vout"`
	SpendsSHA string `json:"source_spends_sha256"`
	Admission        devMToTOccurrence             `json:"admission"`
	Current          devMToTOccurrence             `json:"current"`
	Depth            devMToTProofPoint             `json:"depth"`
}

type devMToTRegistration struct {
	TxID      string `json:"txid"`
	Height    uint64 `json:"height"`
	Hash      string `json:"hash"`
	Parent    string `json:"parent_hash"`
	TxIndex   uint32 `json:"tx_index"`
	ChildHash string `json:"child_hash"`
}

type devMToTProofReply struct {
	Version                          uint8                 `json:"version"`
	RequestSHA                       string                `json:"request_sha256"`
	Parent                           devMToTProofPoint     `json:"parent"`
	Origin                           devMToTOrigin         `json:"origin"`
	Registration devMToTRegistration `json:"registration"`
	TxID                             string                `json:"txid"`
	WitnessID                        string                `json:"wtxid"`
	Fence                            devASCENDFence        `json:"fence"`
}

// CheckDevNativeMToTHandoff pairs the existing local ownership check with
// the protected indexer's independently pinned asset proof for exactly this
// Full and current durable parent. No nonpositive reply is a protocol verdict.
// A successful read reserves nothing and is not permission to admit a spend.
func (b *BlockChain) CheckDevNativeMToTHandoff(ctx context.Context,
	parentHeight int32, parentHash, host chainhash.Hash, raw []byte) error {

	if b == nil || b.devBTCNativeM == nil || b.devBTCNativeM.mode != wire.PrivacyModeSemi {
		return errDevBTCNativeMDisabled
	}
	m := b.devBTCNativeM
	session, ok := m.source.(*devNativeMBridgeSource)
	if !ok || session == nil || ctx == nil || parentHeight <= m.firstHeight || parentHash == (chainhash.Hash{}) ||
		host == (chainhash.Hash{}) || len(raw) == 0 || len(raw) > devMToTFullLimit {
		return errDevBTCNativeMUnavailable
	}
	work, cancel := context.WithTimeout(ctx, devXAPCombinedPreparationTimeout)
	defer cancel()
	if err := work.Err(); err != nil {
		return err
	}
	full, err := wire.ParseNativeXAPSemiSpendFull(raw, m.target, m.version, devMToTFullLimit)
	if err != nil {
		return err
	}
	archived, err := b.ReadDevBTCNativeMRegistration(host)
	if err != nil {
		return err
	}
	if archived == nil || archived.TipHeight != parentHeight || archived.TipHash != parentHash.String() ||
		archived.SourceInstance != m.instance || archived.SourceGenesis != m.btcGenesis ||
		archived.Universe != hex.EncodeToString(m.target.Universe[:]) {
		return errDevBTCNativeMUnavailable
	}
	r := archived.Registration
	if r == nil || r.RegistrationVout != 0 || r.RegistrationWTxID != r.RegistrationTxID ||
		r.OriginHostTxID != host.String() || !devASCENDID(r.RegistrationTxID) || !devASCENDID(r.ConfirmationBlockHash) {
		return errDevBTCNativeMUnavailable
	}
	pinnedFull := full.FullBytes()
	if err := b.CheckDevNativeMToTOwnership(work, parentHeight, parentHash, host, pinnedFull); err != nil {
		return err
	}
	c := session.get()
	if c == nil || c.request.Instance != m.instance || c.request.Genesis != m.btcGenesis ||
		c.universe != archived.Universe {
		return errDevBTCNativeMUnavailable
	}
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil || nonce == ([32]byte{}) {
		return errDevBTCNativeMUnavailable
	}
	q := devMToTProofRequest{
		Version: devMToTProofVersion, Nonce: hex.EncodeToString(nonce[:]),
		Instance: m.instance, Universe: c.universe, BTCGenesis: m.btcGenesis,
		SNGenesis: b.chainParams.GenesisHash.String(), HostTxID: host.String(),
		Parent: devMToTProofPoint{Height: uint64(parentHeight), Hash: parentHash.String()},
		RegistrationID: r.RegistrationTxID, Full: pinnedFull,
	}
	reply, err := c.readDevMToTProof(work, q)
	if err != nil || !reply.matches(q, r, full.TxID(), full.WitnessID()) {
		return errDevBTCNativeMUnavailable
	}
	// The protected read and all validation of its transcript ran unlocked.
	// No result can survive a change of the actual local parent or durability.
	b.chainLock.RLock()
	defer b.chainLock.RUnlock()
	if err := work.Err(); err != nil {
		return err
	}
	parent, err := b.devMToTLiveParentLocked(parentHeight, parentHash)
	if err != nil {
		return err
	}
	if err := b.db.View(func(dbTx database.Tx) error { return checkDevMToTDurableParent(dbTx, parent) }); err != nil {
		return err
	}
	return work.Err()
}

// The ordinary ASCEND client supplies the exact same pinned socket client,
// redirect refusal, compression policy and timeout as the original M read.
func (c *devASCENDClient) readDevMToTProof(ctx context.Context, q devMToTProofRequest) (devMToTProofReply, error) {
	var reply devMToTProofReply
	body, err := json.Marshal(q)
	if err != nil || len(body) > devMToTRequestLimit {
		return reply, errDevBTCNativeMUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, devMToTProofURL, bytes.NewReader(body))
	if err != nil {
		return reply, errDevBTCNativeMUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	answer, err := c.client.Do(req)
	if err != nil {
		return reply, errDevBTCNativeMUnavailable
	}
	defer answer.Body.Close()
	media, _, err := mime.ParseMediaType(answer.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || answer.StatusCode != http.StatusOK ||
		len(answer.Header.Values("Content-Encoding")) != 0 || answer.ContentLength > devMToTReplyLimit {
		return reply, errDevBTCNativeMUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(answer.Body, devMToTReplyLimit+1))
	if err != nil || len(raw) == 0 || len(raw) > devMToTReplyLimit || json.Unmarshal(raw, &reply) != nil {
		return devMToTProofReply{}, errDevBTCNativeMUnavailable
	}
	canonical, err := json.Marshal(reply)
	requestSHA := sha256.Sum256(append([]byte(devMToTRequestTag), body...))
	if err != nil || !bytes.Equal(raw, canonical) || reply.RequestSHA != hex.EncodeToString(requestSHA[:]) || ctx.Err() != nil {
		return devMToTProofReply{}, errDevBTCNativeMUnavailable
	}
	return reply, nil
}

func (r devMToTOccurrence) valid() bool {
	return r.Height > 0 && r.Height <= devASCENDMaxHeight && devASCENDID(r.Hash) &&
		devASCENDID(r.Parent) && r.Hash != r.Parent && r.TxIndex > 0 &&
		r.TxIndex < 1<<16-1 && r.CarrierIndex < 1<<18
}

func (r *devMToTProofReply) matches(q devMToTProofRequest, archived *DevBTCNativeMRegistrationRecord,
	txID, witnessID chainhash.Hash) bool {

	if r.Version != devMToTProofVersion || r.Parent != q.Parent || r.TxID != txID.String() ||
		r.WitnessID != witnessID.String() || !devASCENDID(r.TxID) || !devASCENDID(r.WitnessID) {
		return false
	}
	o := r.Origin
	wantAdmission := devMToTOccurrence{
		Height: uint64(archived.OriginHeight), Hash: archived.OriginBlockHash, Parent: archived.OriginParentHash,
		TxIndex: archived.OriginTxIndex, CarrierIndex: archived.OriginCarrierIndex,
	}
	if o.HostTxID != q.HostTxID || o.HostTxID != archived.OriginHostTxID || o.WitnessID != archived.OriginWTxID ||
		o.XAPTxID != archived.XAPTxID || o.XAPVout != archived.XAPVout ||
		o.Admission != wantAdmission || !o.Admission.valid() || !o.Current.valid() ||
		o.Current.CarrierIndex != o.Admission.CarrierIndex || o.Current.Hash == o.Admission.Hash && o.Current != o.Admission ||
		o.Depth.Height != o.Current.Height+6 || o.Depth.Height > devASCENDMaxHeight ||
		o.Depth.Hash == o.Current.Hash || !devASCENDID(o.Depth.Hash) ||
		len(archived.SourceSpends) == 0 || o.SpendsSHA != devMToTSpendsSHA(archived.SourceSpends) {
		return false
	}
	wantRegistration := devMToTRegistration{
		TxID: archived.RegistrationTxID, Height: uint64(archived.RegistrationHeight), Hash: archived.RegistrationBlockHash,
		Parent: archived.RegistrationParentHash, TxIndex: archived.RegistrationTxIndex, ChildHash: archived.ConfirmationBlockHash,
	}
	if r.Registration != wantRegistration || r.Registration.TxID != q.RegistrationID ||
		r.Registration.Height+1 > q.Parent.Height ||
		r.Registration.Height+1 == q.Parent.Height && r.Registration.ChildHash != q.Parent.Hash ||
		!r.Fence.coversBTCASCEND(q.Instance, o.Current.Height, o.Current.Hash) {
		return false
	}
	for _, c := range r.Fence.Chains {
		if c.Chain == devASCENDSN {
			height := int64(q.Parent.Height)
			return c.Live.Height > height || c.Live.Height == height && c.Live.Hash == q.Parent.Hash
		}
	}
	return false
}

func devMToTSpendsSHA(spends []DevBTCNativeMRegistrationSpend) string {
	h := sha256.New()
	_, _ = io.WriteString(h, devMToTSpendsTag)
	for _, prev := range spends {
		_, _ = fmt.Fprintf(h, "%s:%d\n", prev.TxID, prev.Vout)
	}
	return hex.EncodeToString(h.Sum(nil))
}
