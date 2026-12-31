# matrix-e2ee

Pure-Go, zero-CGO Matrix End-to-End Encryption (Olm/Megolm) HTTP sidecar powered by [`mautrix-go`](https://github.com/mautrix/go) + `goolm` and backed by PostgreSQL (`SQLCryptoStore`).

Designed as a shared, stateless-container E2EE crypto sidecar for multi-agent Matrix bots and gateways (including [GlassReef](https://github.com/glassreef/control-plane) and Eidolon).

## Features
- **Pure Go (`CGO_ENABLED=0`)**: No `libolm`, Rust `vodozemac`, or native C toolchains required in your Python/Node app container.
- **PostgreSQL Crypto Store**: Isolates Olm/Megolm keys per `user_id` (`account_id`) in a shared Postgres database so multiple agent profiles can run concurrently behind one sidecar.
- **Auto Cross-Signing**: Automatically generates cross-signing keys and self-signs device identities (with bounded retry).
- **Reliable `next_batch` Handling**: Holds the sync cursor up to 5 attempts on transient Megolm decryption or join failures so encrypted messages are not silently dropped.
- **Governance-Friendly Invites**: Defaults to `AUTO_JOIN_INVITES=false` — `/internal/sync` returns structured `invites` so your control plane can require human approval before calling `/internal/join`. Set `AUTO_JOIN_INVITES=true` for unattended auto-join.
- **Fail-Closed Security**: Requires both `MATRIX_E2EE_SECRET` and `MATRIX_E2EE_PICKLE_KEY` at startup (constant-time `X-Matrix-E2EE-Secret` verification).

## Environment Variables

| Variable | Required | Default | Description |
|---|---|---|---|
| `DATABASE_URL` | Yes | — | PostgreSQL connection URL (dedicated DB recommended) |
| `MATRIX_E2EE_SECRET` | Yes* | — | Shared secret checked via `X-Matrix-E2EE-Secret` |
| `MATRIX_E2EE_PICKLE_KEY` | Yes* | — | Seed hashed to 32-byte key for Postgres key storage |
| `MATRIX_HOMESERVER_URL` | No | `http://tuwunel:6167` | Matrix homeserver URL (also accepts `TUWUNEL_BASE_URL`) |
| `AUTO_JOIN_INVITES` | No | `false` | Auto-join invited rooms during `/internal/sync` |
| `PORT` | No | `8092` | HTTP listen port |
| `ALLOW_INSECURE_DEV_SECRETS` | No | `false` | Local dev opt-in only |

## HTTP API
- `GET /health`
- `POST /internal/sync` — syncs rooms, decrypts Megolm events, returns `next_batch`, `events`, and `invites`
- `POST /internal/join` — joins a room by ID/alias, refreshes members/name, shares keys, and backfills recent messages
- `POST /internal/send` — encrypts (if room is E2EE) and sends an `m.room.message` (supports optional `extra_content`)
- `POST /internal/react` — encrypts (if room is E2EE) and sends an `m.reaction`

## License
MIT
