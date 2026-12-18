# RGB11 registration and SatoshiNet asset names

The public contract registry retains the complete RGB11 ContractID. Public
Transcend uses `rgb11:f:<normalized_ticker>@<contract_id_suffix>` in its signed
deployment content, contract path, and SatoshiNet deposit Anchor. The suffix
takes the last four ASCII letters or digits in the official RGB ContractID
payload, preserving case and order. The scan excludes the `rgb:` prefix,
group separators, `_`, and `~`. A payload with fewer than four eligible
characters remains a valid RGB identifier and cannot receive a new SAT20
short name. The Bitcoin RGB wallet, Core registration and Anchor verification
share one function for the complete `AssetName`. Proofs and public contract
lookup retain the full ContractID separately.

## DKVS records

| Path | Value |
| --- | --- |
| `/contract/rgb11/<contract_id>` | Version byte `1` and a CompactSize-prefixed standard public RGB contract file. |
| `/contract/rgb11-name/<normalized_ticker>/<hex_encoded_suffix>` | Version byte `1` and the 32-byte full ContractID. |
| `/contract/evm/source/<contract_address>` | EVM source record managed by the EVM source verifier. |

The Core authority signs the RGB records. The storage envelope has `TTL=0`,
zero flags, no fee proof, and a compressed signer key. A public contract uses
`Seq=1`. A short name uses `Seq=1` to claim the key atomically. After reading
back the matching claim from the same registry, Core signs and publishes
`Seq=2` for the same key and value. Only `Seq=2` is valid in an Anchor. A retry
with the same value can complete a previously committed claim. Two full
ContractIDs producing the same short ticker conflict at the immutable key.
Generic wallet DKVS writes and deletes cannot alter either record.

The short-name key encodes the four suffix bytes as eight lowercase
hexadecimal digits. Previous public records can be verified under their
original signed key for registry reads. New claims use the encoded key.

## Registration and deployment

`POST /v3/rgb11/contracts/register` on the STP Core accepts the public RGB
contract under `contract_consignment_base64`. A request with `register_name`
set to `true` also registers the deterministic SatoshiNet name. Core verifies
the public Genesis, asset type, and Bitcoin network, then computes the name
from the Genesis ticker and full ID. The public contract path also serves
wallet recovery and can be populated independently.

The wallet resolves the name before constructing the deployment request. The
Core validates the registered name on the Transcend deployment entry points.
The Anchor's native proof carries the signed binding and RGB history. Nodes
validate the signature, independently derive the expected name from the proof,
and check that the proof's full ContractID matches the binding. An RGB-only
public Anchor credits zero sats on SatoshiNet.

SatoshiNet ticker, holder, and named UTXO queries take the canonical short
asset name. The `/v3/tick/info/:ticker` response exposes the on-chain name in
`name` and `displayname`. It includes a separate `contract_id` when the node
can verify the signed DKVS name binding. Clients use this returned name and
the full ContractID for identity checks.

For `TRGB241`, the full ContractID
`8650c89a895329747b8140166be3296432e8c0205a2ac838e097d154c53f0e8a`
yields `rgb11:f:trgb241@UDoo` and key suffix `55446f6f`. The ticker field
requires the short asset name.
