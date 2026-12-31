# matrix-e2ee

Pure-Go, zero-CGO Matrix End-to-End Encryption (Olm/Megolm) HTTP sidecar powered by [`mautrix-go`](https://github.com/mautrix/go) + `goolm` and backed by PostgreSQL (`SQLCryptoStore`).

Designed as a shared, stateless-container E2EE crypto sidecar for multi-agent Matrix bots and gateways (including [GlassReef](https://github.com/glassreef/control-plane) and Eidolon).

---

## Why This Sidecar Exists (Problems Solved)

Running Matrix E2EE directly inside a Python/Node application (`matrix-nio[e2e]`, `matrix-bot-sdk`, etc.) breaks down quickly in multi-agent, containerized production environments. We extracted `matrix-e2ee` to solve five concrete problems:

1. **PostgreSQL Key Storage vs. Local SQLite Files (`matrix-nio`):**
   In-process libraries like `matrix-nio` store Olm/Megolm device keys and outbound/inbound room sessions in local SQLite files on disk. On stateless containers (Fly.io VMs, Kubernetes pods, or multi-replica workers), any container reschedule or ephemeral disk wipe loses Megolm session keys — permanently breaking decryption in existing rooms and spawning duplicate unverified devices. `mautrix-go` provides a battle-tested **PostgreSQL `SQLCryptoStore`** isolated per `user_id` (`account_id`), allowing one lightweight stateless sidecar to serve dozens of agent identities across restarts with zero local volumes.

2. **First-Class Cross-Signing (No Red Shields in Element / Beeper):**
   Modern Matrix clients flag bots with red *"Unverified / Untrusted device"* warnings — and under strict trust settings refuse to share room keys — unless the account uploads **cross-signing master/self-signing keys** and self-signs its device. `matrix-nio` lacks first-class cross-signing key generation, whereas `mautrix-go` (`GenerateAndUploadCrossSigningKeys` + `SignOwnDevice` + `SignOwnMasterKey`) handles it natively (with automatic retry on startup/sync).

3. **Pure Go (`CGO_ENABLED=0`) vs. Fragile C/Rust Wheel Chains:**
   Python E2EE stacks pull in deprecated C `libolm` / `SQLCipher` system libraries or Rust `vodozemac` FFI wheels inside the main app image, frequently breaking across Python minor upgrades (3.12 → 3.14) and multi-arch (`linux/amd64`, `linux/arm64`) builds. `mautrix-go` + `goolm` compiles to a single ~15 MB static Go binary in a minimal Alpine container, keeping your main application container completely free of native crypto dependencies.

4. **Megolm Key-Arrival Races Without Silently Dropping Messages:**
   In federated Matrix rooms, an `m.room.encrypted` timeline event can arrive in `/sync` one poll before its corresponding to-device Olm `m.room_key` arrives from a remote homeserver. Naive clients log an undecryptable `MegolmEvent` warning and advance `next_batch`, permanently dropping the message. `matrix-e2ee` holds `next_batch` at `since` for up to 5 retry attempts (`maxSyncRetryAttempts`) on transient Megolm decryption or room-join failures, then advances cleanly so a permanently missing key can never wedge the sync loop forever.

5. **Accurate Group-Room Metadata & Governance-Friendly Invites:**
   Matrix `/sync` omits `m.joined_member_count` when room membership hasn't changed, and invite deltas (`rooms.invite`) are only delivered once when `next_batch` advances. `matrix-e2ee` caches and refreshes `JoinedMembers` + `m.room.name` on membership changes (so callers can reliably distinguish 1:1 DMs from multi-party group rooms) and defaults to `AUTO_JOIN_INVITES=false` — returning structured `invites` (`room_id`, `inviter`, `room_name`, `is_encrypted`) so enterprise control planes like GlassReef can require human-admin approval before calling `POST /internal/join`.

---

## Architecture

```
┌─────────────────────────────┐        X-Matrix-E2EE-Secret         ┌──────────────────────────┐
│  Control Plane / Bot App    │ ──────────────────────────────────▶ │   matrix-e2ee (Go)       │
│  (Python / TypeScript)      │   /internal/{sync,join,send,react}  │   mautrix-go + goolm     │
└─────────────────────────────┘                                     └──────┬────────────┬──────┘
                                                                           │            │
                                                            Olm/Megolm CS  │            │ SQLCryptoStore
                                                            v3 + Keys/UIA  ▼            ▼ (per user_id)
                                                                    ┌────────────┐ ┌───────────┐
                                                                    │  Tuwunel / │ │ Postgres  │
                                                                    │  Synapse   │ │ 16+       │
                                                                    └────────────┘ └───────────┘
```

---

## Environment Variables

| Variable | Required | Default | Description |
|---|---|---|---|
| `DATABASE_URL` | Yes | — | PostgreSQL connection URL (dedicated DB recommended, e.g. `matrix_e2ee`) |
| `MATRIX_E2EE_SECRET` | Yes* | — | Shared secret checked in constant time via `X-Matrix-E2EE-Secret` |
| `MATRIX_E2EE_PICKLE_KEY` | Yes* | — | Seed hashed (SHA-256) to 32-byte key for encrypting Postgres key material |
| `MATRIX_HOMESERVER_URL` | No | `http://tuwunel:6167` | Matrix homeserver URL (also accepts `TUWUNEL_BASE_URL`) |
| `AUTO_JOIN_INVITES` | No | `false` | Auto-join invited rooms during `/internal/sync` (`true` for consumer bots, `false` for human-gated DMZ) |
| `PORT` | No | `8092` | HTTP listen port |
| `ALLOW_INSECURE_DEV_SECRETS` | No | `false` | Local dev opt-in only (*never enable in production*) |

## HTTP API
All `/internal/*` routes require `X-Matrix-E2EE-Secret: <MATRIX_E2EE_SECRET>`.

- `GET /health` — unauthenticated readiness probe (`{"status": "ok", "service": "matrix-e2ee", "auto_join_invites": false}`)
- `POST /internal/sync` — syncs rooms, processes to-device Olm keys, decrypts Megolm events, and returns `{next_batch, events, invites}`
- `POST /internal/join` — joins a room by ID or alias, refreshes members/room name, shares keys, and backfills recent decrypted messages
- `POST /internal/send` — encrypts (if room has `m.room.encryption`, auto-sharing Megolm group session to joined members) or sends plaintext `m.room.message` (supports optional `extra_content`, e.g. `{"org.glassreef.bot": true}`)
- `POST /internal/react` — encrypts (if room is E2EE) and sends an `m.reaction`

## License
MIT
