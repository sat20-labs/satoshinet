//go:build rpctest && xapnative

package blockchain

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/big"
	"mime"
	"net/http"
	"slices"
	"time"

	btcwire "github.com/btcsuite/btcd/wire"
	assetcommon "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/gas"
	"github.com/sat20-labs/xaplib/txcore"
)

const devNativeFSpendProofPath = "/btc-ascend/native-f-spend-proof/v1"
const devNativeFSpendProofRequestTag = "xap/dev/native-f-spend-proof/v1\x00"

// These private DTOs match indexapi.NativeFSpendProofRequest/Reply.
// Use the node's existing lightweight view projection rather than importing
// the entire indexer/proving stack into the consensus module.
type devNativeFSpendProofRequest struct {
	Version uint8 `json:"version"`
	Nonce string `json:"nonce"`
	Instance string `json:"instance"`
	Universe string `json:"universe"`
	BTCGenesis string `json:"btc_genesis"`
	SNGenesis string `json:"sn_genesis"`
	HostTxID string `json:"host_txid"`
	Parent devASCENDFrontier `json:"parent"`
	RegistrationID string `json:"registration_txid"`
	Full []byte `json:"full"`
}

type devNativeFProofRelation struct {
	Name string `json:"name"`
	Fingerprint string `json:"fingerprint"`
}

type devNativeFSpendProofReply struct {
	Version uint8 `json:"version"`
	RequestSHA string `json:"request_sha256"`
	HostTxID string `json:"host_txid"`
	OriginWitness string `json:"origin_wtxid"`
	Origin string `json:"origin"`
	RegistrationID string `json:"registration_txid"`
	RegistrationBlock string `json:"registration_block"`
	Parent devASCENDFrontier `json:"parent"`
	PriorOutputSHA string `json:"prior_output_sha256"`
	TxID string `json:"txid"`
	WitnessID string `json:"wtxid"`
	Fee string `json:"fee"`
	GasChain uint32 `json:"gas_chain"`
	GasHostTxID string `json:"gas_host_txid"`
	GasPrecision uint8 `json:"gas_precision"`
	GasDeploy indexapi.NativeFSpendGasEvidence `json:"gas_deploy"`
	Verifier devNativeFProofRelation `json:"verifier"`
	VerifierKey []byte `json:"verifier_key"`
	OriginTx []byte `json:"origin_tx"`
	Live devASCENDFence `json:"live"`
	Stable devASCENDFence `json:"stable"`
}

// The preparation owns the complete Full and the exact local predecessor.
// It cannot be constructed from a caller's HTTP reply, and grants no
// admission, reservation or permission to sign a block.
type DevNativeFSpendPreparation struct {
	chain *BlockChain
	best *BestState
	scope, host, registration chainhash.Hash
	id, witness chainhash.Hash
	full, previous []byte
	slot byte
	// The exact locally verified result, including the real parent inputs
	// and the proof-bound network debit. Keep it for the common executor
	// rather than reconstructing an authorization from the preflight reply.
	checked *nativeXAPCheckedSpend
	validUntil time.Time
}

func (p *DevNativeFSpendPreparation) matches(b *BlockChain, tx *btcutil.Tx) bool {
	if p == nil || b == nil || p.chain != b || tx == nil || b.devBTCNativeM == nil ||
		p.scope != b.devBTCNativeM.scope || b.devBTCNativeM.fManifest == nil || p.checked == nil ||
		p.best == nil || p.checked.parent != p.best.Hash || p.checked.height != p.best.Height+1 ||
		p.checked.id != p.id || p.checked.witness != p.witness || !bytes.Equal(p.checked.full, p.full) ||
		p.slot != b.devBTCNativeM.fManifest.spendChainSlot ||
		b.BestSnapshot() != p.best || !time.Now().Before(p.validUntil) ||
		*tx.Hash() != p.id || *tx.WitnessHash() != p.witness {
		return false
	}
	var raw bytes.Buffer
	return tx.MsgTx().Serialize(&raw) == nil && bytes.Equal(raw.Bytes(), p.full)
}

func (s *devBTCNativeFPairedSource) proofClient() *devASCENDClient {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client == nil {
		s.client, _ = newDevASCENDClient(s.cfg.Socket, s.cfg.Instance, s.cfg.BitcoinGenesis, s.cfg.Universe)
	}
	return s.client
}

// PrepareDevNativeFSpend is a deliberately non-admitting local proof and
// UTXO check for the enrolled first F transfer. All external reads run
// unlocked. Both the source proof and local predecessor are rebound before
// a positive result can escape this method.
func (b *BlockChain) PrepareDevNativeFSpend(ctx context.Context, parentHeight int32,
	parent, host, registration chainhash.Hash, raw []byte) (*DevNativeFSpendPreparation, error) {
	if b == nil || ctx == nil || !b.DevBTCNativeFRegistrationEnabled() ||
		parentHeight != devBTCNativeStockPOSV2Height+2 || len(raw)==0 || len(raw)>32<<10 {
		return nil, errDevBTCNativeMUnavailable
	}
	m := b.devBTCNativeM
	f := m.fManifest
	if f == nil || f.moveRelation == "" || f.moveFingerprint == ([32]byte{}) {
		return nil, errDevBTCNativeMUnavailable
	}
	source, err := m.requireDevBTCNativeFPairedSource(m.source)
	if err != nil || source == nil {
		return nil, errDevBTCNativeMUnavailable
	}
	work,cancel := context.WithTimeout(ctx,devXAPCombinedPreparationTimeout)
	defer cancel()
	best := b.BestSnapshot()
	if best == nil || best.Hash != parent || best.Height != parentHeight {
		return nil, errDevBTCNativeMUnavailable
	}
	previous := wire.OutPoint{Hash:registration}
	draft, _, frame, err := wire.ParseDevNativeXAPFullMove(bytes.Clone(raw), m.target, previous, f.spendChainSlot, 32<<10)
	if err != nil { return nil, err }
	// The fee-only TxData uses the common canonical u128 amount and
	// two zero fields. Do not pull a proving runtime into the node.
	data:=draft.TxData
	if len(data)<3 || len(data)>21 || data[len(data)-2]!=0 || data[len(data)-1]!=0 {
		return nil,wire.ErrInvalidNativeXAPFrame
	}
	fee,n,err:=amount.ReadU128(data[:len(data)-2])
	if err != nil || fee == nil || fee.Sign()<=0 || n!=len(data)-2 {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	var member wire.MsgTx
	if err := member.DeserializeBytes(frame.FullBytes()); err != nil {
		return nil, err
	}
	if member.TxHash()!=frame.TxID() || member.WitnessHash()!=frame.WitnessID() {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	if _,_,_,err:=checkedNativeFullMoveOutputs(btcutil.NewTx(&member),f.spendChainSlot);err!=nil {
		return nil,err
	}
	facts,err:=b.readDevBTCNativeFParent(work,parent,host,previous)
	if err!=nil {return nil,err}
	prior,err:=wire.EncodeNativeXAPFullLocalOutput(facts.output,f.spendChainSlot,wire.MaxBlockPayload)
	if err!=nil {return nil,err}
	c:=source.proofClient()
	if c==nil || c.request.Instance!=m.instance || c.request.Genesis!=m.btcGenesis {
		return nil,errDevBTCNativeMUnavailable
	}
	var nonce [32]byte
	if _,err:=rand.Read(nonce[:]);err!=nil || nonce==([32]byte{}) {
		return nil,errDevBTCNativeMUnavailable
	}
	q:=devNativeFSpendProofRequest{Version:1,Nonce:hex.EncodeToString(nonce[:]),
		Instance:m.instance,Universe:hex.EncodeToString(m.target.Universe[:]),BTCGenesis:m.btcGenesis,
		SNGenesis:f.snGenesis.String(),HostTxID:host.String(),
		Parent:devASCENDFrontier{Height:int64(parentHeight),Hash:parent.String()},
		RegistrationID:registration.String(),Full:frame.FullBytes()}
	reply,err:=c.readNativeFSpendProof(work,q)
	if err!=nil || !matchesDevNativeFProof(q,reply,f,facts,frame,prior,fee.String()) {
		return nil,errDevBTCNativeMUnavailable
	}
	// Independently recover the immutable fixed GAS registration from its
	// actual Bitcoin host and containing block before using its identity in
	// the proof/fee statement. Canonical BTC history and bootstrap acceptance
	// still belong to this enrolled, isolated regtest source.
	if err := checkDevNativeFSpendGasDeploy(m, facts, reply); err != nil {
		return nil, err
	}
	gasDeployment, feeAssets, err := projectDevNativeFSpendFee(m.target, uint64(parentHeight)+1, &member, facts.output, reply, fee)
	if err != nil { return nil, err }
	// Reconstruct the prior public opening from the actual H/W committed by
	// the node, calculate DEFAULT over this exact candidate Base and actual
	// UTXO, then verify Groth16 with the manifest-pinned key locally. The
	// protected source supplies bytes, not authority to skip verification.
	if err := verifyDevNativeFSpendLocally(m, facts, frame, reply, uint64(parentHeight)+1, fee); err != nil {
		return nil, err
	}
	// Re-read the actual local UTXO and retained receipt. The protected
	// proof response does not establish unspentness on either node.
	again,err:=b.readDevBTCNativeFParent(work,parent,host,previous)
	if err!=nil {return nil,err}
	after,err:=wire.EncodeNativeXAPFullLocalOutput(again.output,f.spendChainSlot,wire.MaxBlockPayload)
	if err!=nil || !bytes.Equal(prior,after) || again.scope!=facts.scope ||
		again.registration.block!=facts.registration.block || b.BestSnapshot()!=best || work.Err()!=nil {
		return nil,errDevBTCNativeMUnavailable
	}
	// The proof source does not authorize a cache mutation. Re-pin the
	// same parent and load owned UTXOs through the common read-only path.
	tx := btcutil.NewTx(&member)
	slots := nativeSpendLocalSlots(&member, f.spendChainSlot)
	// Resolve the actual archived local R at the held parent. The source
	// maturity and proof-bound GAS deployment were checked separately.
	view, node, accepted, err := b.readNativeXAPSpendView(parentHeight, parent, best, tx, m, m.target,
		[]nativeXAPAcceptedPrevious{{
			original: nativeXAPOriginal{outpoint: previous, birth: m.target,
				spendChain: m.target.ExecChain, hostTxID: registration,
				height: uint32(again.registration.height), blockHash: again.registration.block},
			output: *again.output,
		}}, []nativeXAPDeploymentRef{gasDeployment}, slots)
	if err != nil { return nil, err }
	prepared, err := prepareNativeXAPInputs(node, view, m.target, member.TxIn, accepted, b.chainParams, slots)
	if err != nil { return nil, err }
	// Use the prepared actual predecessor for the common checked UTXO
	// transition, while retaining the relation's original proof-bound bytes.
	checked, err := wire.EncodeNativeXAPFullLocalOutput(prepared.FetchPrevOutput(previous), f.spendChainSlot, wire.MaxBlockPayload)
	if err != nil || !bytes.Equal(checked, prior) {
		return nil, errDevBTCNativeMUnavailable
	}
	checkedSpend, err := view.prepareVerifiedNativeXAPSpend(tx, frame.FullBytes(), parentHeight+1, slots, prepared, 0, feeAssets)
	if err != nil {
		return nil, err
	}
	if err := view.installCheckedNativeXAPSpend(tx, parentHeight+1, checkedSpend); err != nil {
		return nil, err
	}
	undo, err := view.applyInstalledNativeXAPSpend(tx, parentHeight+1, b.chainParams)
	if err != nil { return nil, err }
	if len(undo) != len(member.TxIn) || b.BestSnapshot() != best || work.Err() != nil {
		return nil, errDevBTCNativeMUnavailable
	}
	until,_:=work.Deadline()
	return &DevNativeFSpendPreparation{chain:b,best:best,scope:m.scope,host:host,registration:registration,
		id:frame.TxID(),witness:frame.WitnessID(),full:frame.FullBytes(),previous:prior,
		slot:f.spendChainSlot,checked:checkedSpend,validUntil:until},nil
}

// verifyDevNativeFSpendLocally supplements the isolated source history
// join with an independent check of the actual successor proof. The source
// registry/canonical BTC history policy is still the enrolled regtest policy;
// neither a valid key nor this proof is production source authentication.
func verifyDevNativeFSpendLocally(m *devBTCNativeMContext, facts devBTCNativeFParent,
	frame *wire.NativeXAPFrame, reply devNativeFSpendProofReply, height uint64, expectedFee *big.Int) error {

	if m == nil || m.fManifest == nil || facts.output == nil || facts.output.SAssets == nil ||
		frame == nil || expectedFee == nil || len(reply.OriginTx) == 0 || len(reply.OriginTx) > wire.MaxBlockPayload {
		return errDevBTCNativeMUnavailable
	}
	f := m.fManifest
	origin := facts.registration.origin
	var host btcwire.MsgTx
	reader := bytes.NewReader(reply.OriginTx)
	if err := host.Deserialize(reader); err != nil || reader.Len() != 0 ||
		host.TxHash() != envelope.TxID(origin.host) || host.WitnessHash() != envelope.TxID(origin.witness) {
		return errDevBTCNativeMUnavailable
	}
	var serialized bytes.Buffer
	if err := host.Serialize(&serialized); err != nil || !bytes.Equal(serialized.Bytes(), reply.OriginTx) {
		return errDevBTCNativeMUnavailable
	}
	commitment, rho, recovery, entries, err := txcore.BTCFullCreationOpeningAt(&host, origin.carrier,
		envelope.Context{Universe:m.target.Universe, Chain:devASCENDBTC}, envelope.TxID(origin.host),
		envelope.TxID(origin.witness), origin.point.Index, devASCENDSN, f.budgetBytes)
	if err != nil {
		return err
	}
	lock, err := wire.ExtractNativeXAPFullLock(facts.output.PkScript)
	if err != nil || lock != commitment || !bytes.Equal(recovery, facts.output.SAssets.Recovery) {
		return errDevBTCNativeMUnavailable
	}
	params, err := txcore.LoadDevNativeFToFVerifier(entries,
		txcore.Budget{Bytes:f.budgetBytes, Work:f.budgetWork}, f.moveRelation, f.moveFingerprint, reply.VerifierKey)
	if err != nil {
		return err
	}
	previous := facts.registration.outpoint()
	draft, witness, exact, err := wire.ParseDevNativeXAPFullMove(frame.FullBytes(), m.target, previous, f.spendChainSlot, 32<<10)
	if err != nil || exact.TxID() != frame.TxID() || exact.WitnessID() != frame.WitnessID() || draft.Output.SAssets == nil {
		return wire.ErrInvalidNativeXAPFrame
	}
	digest, err := txscript.CalcDevNativeXAPFullMoveSignatureHash(frame.BaseBytes(), m.target, previous,
		f.spendChainSlot, facts.output, 0, txscript.SigHashDefault, wire.MaxBlockPayload)
	if err != nil || len(digest) != 32 {
		return wire.ErrInvalidNativeXAPFrame
	}
	newCommitment, err := wire.ExtractNativeXAPFullLock(draft.Output.PkScript)
	if err != nil {
		return err
	}
	fee, err := params.VerifyResolved(envelope.Context{Universe:m.target.Universe, Chain:devASCENDSN}, height,
		envelope.OutPoint{Hash:envelope.TxID(previous.Hash), Index:previous.Index}, commitment, rho,
		txcore.NativeDeployment{HostChain:reply.GasChain, HostTxID:reply.GasHostTxID}, reply.GasPrecision,
		txcore.DevNativeFToFOutput{Commitment:newCommitment, Recovery:draft.Output.SAssets.Recovery},
		draft.TxData, [32]byte(digest), txcore.DevNativeFToFWitness(witness))
	if err != nil {
		return err
	}
	if fee.Cmp(expectedFee) != 0 {
		return errDevBTCNativeMUnavailable
	}
	return nil
}

func checkDevNativeFSpendGasDeploy(m *devBTCNativeMContext, facts devBTCNativeFParent,
	reply devNativeFSpendProofReply) error {
	if m == nil || m.fManifest == nil || reply.GasChain != devASCENDBTC ||
		!devASCENDID(reply.GasHostTxID) {
		return errDevBTCNativeMUnavailable
	}
	d := reply.GasDeploy
	origin := facts.registration.origin
	if d.Height == 0 || d.Height >= uint64(origin.height) ||
		!devASCENDID(d.BlockHash) || !devASCENDID(d.ParentHash) ||
		d.BlockHash == d.ParentHash ||
		!reply.Live.coversBTCASCEND(m.instance, d.Height, d.BlockHash) {
		return errDevBTCNativeMUnavailable
	}
	host, err := chainhash.NewHashFromStr(reply.GasHostTxID)
	if err != nil {
		return errDevBTCNativeMUnavailable
	}
	tx, _, ok := checkDevASCENDOriginal(d.RawBlock, d.BlockHash, d.ParentHash,
		d.TxIndex, d.CarrierIndex, envelope.TxID(*host))
	if !ok {
		return errDevBTCNativeMUnavailable
	}
	f := m.fManifest
	reg, err := txcore.ReadBTCGasDeployRegistration(tx, d.CarrierIndex,
		envelope.Context{Universe: m.target.Universe, Chain: devASCENDBTC},
		envelope.TxID(*host), txcore.Budget{Bytes: f.budgetBytes, Work: f.budgetWork})
	if err != nil || reg.Definition.Precision != reply.GasPrecision {
		return errDevBTCNativeMUnavailable
	}
	// Reproduce the existing immutable policy fingerprint, including the
	// full registration and fixed pool owner. The source cannot substitute
	// a different definition with the same ticker or decimal precision.
	policy, err := gas.NewPolicy(gas.Params{
		Context: envelope.Context{Universe: m.target.Universe, Chain: devASCENDBTC},
		Registration: reg, Pool: gas.Pool{Owner: d.PoolOwner},
	})
	if err != nil {
		return err
	}
	pin, err := policy.Fingerprint()
	if err != nil || pin != f.policyPin {
		return errDevBTCNativeMUnavailable
	}
	return nil
}

// projectDevNativeFSpendFee is used only after the enrolled proof source
// verified this Full against the authenticated creation and fixed GAS registry.
// Recompute the tariff at the candidate inclusion height, not the source or
// parent height. The current F-only shape carries no sats and no extra fee.
// This projection does not authorize a block or a payment to a miner.
func projectDevNativeFSpendFee(ctx wire.NativeXAPContext, height uint64, tx *wire.MsgTx, prior *wire.TxOut,
	r devNativeFSpendProofReply, debit *big.Int) (nativeXAPDeploymentRef, wire.TxAssets, error) {
	var zero nativeXAPDeploymentRef
	if tx == nil || debit == nil || r.Fee != debit.String() ||
		r.GasChain != uint32(ctx.ExecChain[1]) || !devASCENDID(r.GasHostTxID) {
		return zero, nil, errDevBTCNativeMUnavailable
	}
	actual, _, ok := tx.NativeXAPFields()
	if !ok || actual != ctx || ctx.ExecChain != ([2]byte{1, 2}) {
		return zero, nil, wire.ErrInvalidNativeXAPFrame
	}
	host, err := chainhash.NewHashFromStr(r.GasHostTxID)
	if err != nil || *host == (chainhash.Hash{}) {
		return zero, nil, errDevBTCNativeMUnavailable
	}
	gas := nativeXAPDeploymentRef{name: wire.AssetName{Protocol: "xap", Type: assetcommon.ASSET_TYPE_FT, Ticker: "gas"},
		precision: r.GasPrecision, hostChain: [2]byte{0, ctx.ExecChain[1]}, hostTxID: *host}
	assets, err := checkNativeXAPFullMoveNetworkFee(tx, []*wire.TxOut{prior}, height, gas, debit)
	if err != nil {
		return zero, nil, err
	}
	return gas, assets, nil
}

func (c *devASCENDClient) readNativeFSpendProof(ctx context.Context, q devNativeFSpendProofRequest) (devNativeFSpendProofReply,error) {
	var reply devNativeFSpendProofReply
	if c==nil || c.client==nil || ctx==nil {
		return reply,errDevBTCNativeMUnavailable
	}
	body,err:=json.Marshal(q)
	if err!=nil || len(body)>64<<10 {return reply,errDevBTCNativeMUnavailable}
	req,err:=http.NewRequestWithContext(ctx,http.MethodPost,"http://xap-dev-ascend.invalid"+devNativeFSpendProofPath,bytes.NewReader(body))
	if err!=nil{return reply,err}
	req.Header.Set("Content-Type","application/json")
	res,err:=c.client.Do(req)
	if err!=nil{return reply,errDevBTCNativeMUnavailable}
	defer res.Body.Close()
	media,_,err:=mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err!=nil || media!="application/json" || res.StatusCode!=http.StatusOK ||
		len(res.Header.Values("Content-Encoding"))!=0 || res.ContentLength>indexapi.MaxNativeFSpendProofReplyBytes {
		return reply,errDevBTCNativeMUnavailable
	}
	raw,err:=io.ReadAll(io.LimitReader(res.Body,indexapi.MaxNativeFSpendProofReplyBytes+1))
	if err!=nil || len(raw)>indexapi.MaxNativeFSpendProofReplyBytes || json.Unmarshal(raw,&reply)!=nil {
		return devNativeFSpendProofReply{},errDevBTCNativeMUnavailable
	}
	exact,err:=json.Marshal(reply)
	digest:=sha256.Sum256(append([]byte(devNativeFSpendProofRequestTag),body...))
	if err!=nil || !bytes.Equal(exact,raw) || reply.RequestSHA!=hex.EncodeToString(digest[:]) || ctx.Err()!=nil {
		return devNativeFSpendProofReply{},errDevBTCNativeMUnavailable
	}
	return reply,nil
}

func matchesDevNativeFProof(q devNativeFSpendProofRequest, r devNativeFSpendProofReply,
	f *devBTCNativeFVerifiedManifest, facts devBTCNativeFParent, frame *wire.NativeXAPFrame, prior []byte, fee string) bool {
	if f==nil || frame==nil || facts.output==nil || len(prior)==0 {
		return false
	}
	rec:=facts.registration
	origin:=rec.origin
	sum:=sha256.Sum256(prior)
	if r.Version!=1 || r.Parent!=q.Parent || r.HostTxID!=q.HostTxID ||
		q.HostTxID!=origin.host.String() || r.OriginWitness!=origin.witness.String() ||
		r.Origin!=origin.point.String() || r.RegistrationID!=q.RegistrationID ||
		r.RegistrationID!=rec.id.String() || r.RegistrationBlock!=rec.block.String() ||
		r.PriorOutputSHA!=hex.EncodeToString(sum[:]) || r.TxID!=frame.TxID().String() ||
		r.WitnessID!=frame.WitnessID().String() || r.Fee!=fee ||
		r.Verifier.Name!=f.moveRelation || r.Verifier.Fingerprint!=hex.EncodeToString(f.moveFingerprint[:]) ||
		!r.Live.coversBTCASCEND(q.Instance,uint64(origin.height),origin.block.String()) ||
		r.Stable.Instance!=q.Instance || r.Stable.Scope!="stable" || r.Live.ReplayEpoch!=r.Stable.ReplayEpoch ||
		!slices.Equal(r.Stable.Chains,r.Live.Chains) {
		return false
	}
	snOK:=false
	for _,chain:=range r.Live.Chains {
		if chain.Chain==devASCENDSN && chain.Live==q.Parent {snOK=true}
	}
	if !snOK {return false}
	for _,chain:=range r.Live.Chains {
		if chain.Chain==devASCENDBTC {
			return chain.Live.Height>=int64(origin.height)+6 && chain.Mature.Height>=int64(origin.height) &&
				(chain.Mature.Height!=int64(origin.height) || chain.Mature.Hash==origin.block.String())
		}
	}
	return false
}

// CheckDevNativeFSpendProof exercises the complete node-owned proof and
// predecessor preflight without admitting or reserving a transaction.
func (b *BlockChain) CheckDevNativeFSpendProof(ctx context.Context, parentHeight int32,
	parent, host, registration chainhash.Hash, raw []byte) error {
	p, err := b.PrepareDevNativeFSpend(ctx, parentHeight, parent, host, registration, raw)
	if err != nil {
		return err
	}
	var member wire.MsgTx
	if err := member.DeserializeBytes(p.full); err != nil {
		return err
	}
	if !p.matches(b, btcutil.NewTx(&member)) {
		return errDevBTCNativeMUnavailable
	}
	return nil
}
