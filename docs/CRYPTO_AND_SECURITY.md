# Cryptography & Security Model

This document explains how Matrix End-to-End Encryption (`Olm` + `Megolm` + `Cross-Signing`) operates inside `matrix-e2ee`, how keys are protected at rest in PostgreSQL, and why this architecture avoids local SQLite files, Redis, and per-message KMS calls.

---

## 1. End-to-End Lifecycle (`Olm` + `Megolm` + `Cross-Signing`)

Matrix encrypts **per device**, not per user. Pairing pairwise **Olm** (1-to-1 Double Ratchet) with **Megolm** (1-to-N AES-256 + HMAC-SHA-256 group hash ratchet) lets group rooms scale without encrypting `N × M` copies of every message.

```mermaid
sequenceDiagram
    autonumber
    participant App as Your App / Control Plane
    participant Sidecar as matrix-e2ee (mautrix-go)
    participant PG as PostgreSQL (SQLCryptoStore)
    participant HS as Matrix Homeserver (Tuwunel / Synapse)
    participant Remote as Remote Human / Agent Devices

    Note over Sidecar,HS: First Session Bootstrap (Per user_id)
    App->>Sidecar: POST /internal/sync (user_id, access_token)
    Sidecar->>PG: Load or create pickled Olm account + OTKs
    Sidecar->>HS: Upload Curve25519/Ed25519 device keys + One-Time Prekeys
    Sidecar->>HS: Upload Cross-Signing Master/Self-Signing keys & sign own device

    Note over Remote,Sidecar: Inbound Encrypted Group Message
    Remote->>HS: to-device Olm message (shares inbound Megolm m.room_key)
    Remote->>HS: Room timeline m.room.encrypted (Megolm ciphertext)
    Sidecar->>HS: GET /_matrix/client/v3/sync
    HS-->>Sidecar: to-device Olm keys + m.room.encrypted timeline
    Sidecar->>PG: Persist pickled inbound Megolm session & message index
    Sidecar-->>App: Plaintext normalizedEvent (was_encrypted: true)

    Note over App,Remote: Outbound Encrypted Reply
    App->>Sidecar: POST /internal/send (room_id, body)
    Sidecar->>HS: Refresh JoinedMembers & claim missing remote OTKs
    Sidecar->>HS: to-device Olm share of outbound Megolm session (if new/rotated)
    Sidecar->>PG: Advance & persist pickled outbound Megolm ratchet
    Sidecar->>HS: PUT m.room.encrypted
```

---

## 2. Bounded `next_batch` Hold (Solving Federated Key-Arrival Races)

In federated Matrix rooms, a timeline `m.room.encrypted` event from `@alice:remote.org` can reach your homeserver slightly **before** Alice's to-device Olm `m.room_key` finishes federating.

```mermaid
flowchart LR
    A["Receive m.room.encrypted"] --> B{"Megolm key in Postgres?"}
    B -- "Yes" --> C["Decrypt & emit event<br/>Advance next_batch"]
    B -- "No (attempt < 5)" --> D["Hold next_batch = since<br/>Retry on next /internal/sync"]
    B -- "No (attempt == 5)" --> E["Log error & clear counter<br/>Advance next_batch (no wedge)"]
```

- **Without cursor holding:** The client logs an undecryptable event and advances `next_batch`, **permanently losing the message** even when the `m.room_key` arrives 1 second later.
- **With unbounded cursor holding:** One genuinely lost key from a broken remote client wedges `/sync` forever.
- **`matrix-e2ee` approach:** Holds `next_batch = since` for up to `maxSyncRetryAttempts = 5` polls per event (and per transient `5xx`/`429` invite auto-join), then advances and deletes the failure counter so memory stays bounded.

---

## 3. Envelope Encryption at Rest (PostgreSQL + Secret Manager)

`matrix-e2ee` uses **envelope encryption** — separating the static master key from the high-churn transactional ratchet tables:

| Layer | Where It Lives | What It Holds |
|---|---|---|
| **Key-Encryption Key (KEK)** | Secret Manager / K8s Secret / Fly Secrets (`MATRIX_E2EE_PICKLE_KEY`) | High-entropy secret hashed with SHA-256 into a 32-byte pickle key |
| **Encrypted Ratchet State** | PostgreSQL (`crypto_account`, `crypto_olm_session`, `crypto_megolm_inbound_session`, `crypto_megolm_outbound_session`, `crypto_device`, `crypto_cross_signing_keys`, `crypto_message_index`) | Pickled (encrypted) Olm/Megolm keys, remote device trust, and `(sender_key, session_id, index)` replay-protection records |

### Why PostgreSQL Instead of SQLite, Redis, or a Key Vault?

- **Why not local SQLite files?** Container reschedules or ephemeral disk wipes destroy Megolm keys (breaking decryption in active rooms) and spawn duplicate device IDs.
- **Why not a Key Vault (Vault / AWS KMS / Secret Manager) directly?** Matrix E2EE is not one static key — every message mutates ratchet indices and writes replay-protection rows across ~11 tables. Calling a KMS per message hits API rate limits, adds latency/cost, and lacks multi-table ACID transactions.
- **Why not Redis?** Losing even a few seconds of writes during an AOF fsync window, failover, or eviction permanently desynchronizes Olm double ratchets (*"Unable to decrypt"*). PostgreSQL WAL gives full ACID durability with sub-millisecond indexed queries.

---

## 4. Security Invariants Enforced in Code

1. **Fail-Fast Secret Check (`loadRuntimeSecrets`):** The binary refuses to boot unless both `MATRIX_E2EE_SECRET` and `MATRIX_E2EE_PICKLE_KEY` are non-empty (unless `ALLOW_INSECURE_DEV_SECRETS=true` is explicitly set for local tests).
2. **Constant-Time Auth (`checkAuth`):** `X-Matrix-E2EE-Secret` is verified with `subtle.ConstantTimeCompare` and fails closed when the server secret is empty.
3. **Per-Account Isolation:** Every `SQLCryptoStore` instance scopes queries to `account_id = user_id` and `device_id`, preventing cross-account key leakage when dozens of agents share one sidecar.
4. **Replay Protection:** `mautrix-go` records decrypted `(sender_key, session_id, message_index)` tuples in Postgres so replayed Megolm ciphertexts are rejected.
