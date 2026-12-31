# matrix-e2ee

[![CI & Container Image](https://github.com/eidolonlabs-ai/matrix-e2ee/actions/workflows/ci.yml/badge.svg)](https://github.com/eidolonlabs-ai/matrix-e2ee/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](./LICENSE)
[![GHCR](https://img.shields.io/badge/ghcr.io-eidolonlabs--ai%2Fmatrix--e2ee-2ea44f)](https://github.com/eidolonlabs-ai/matrix-e2ee/pkgs/container/matrix-e2ee)

Pure-Go, zero-CGO **Matrix End-to-End Encryption (`Olm` + `Megolm` + `Cross-Signing`) HTTP sidecar** powered by [`mautrix-go`](https://github.com/mautrix/go) + `goolm` and backed by **PostgreSQL (`SQLCryptoStore`)**.

Drop it next to any Python, TypeScript, Go, or Rust bot / AI agent control plane — your app speaks simple JSON over internal HTTP (`/internal/sync`, `/internal/join`, `/internal/send`, `/internal/react`), while `matrix-e2ee` handles device keys, one-time prekeys, cross-signing, Megolm encryption/decryption, and room metadata in ~25 MB of RAM.

```bash
docker pull ghcr.io/eidolonlabs-ai/matrix-e2ee:0.1.0
```

Built for and running in production across **[GlassReef](https://github.com/glassreef/control-plane)** (open-source multi-agent command center) and **Eidolon**.

---

## Why This Sidecar Exists (Problems Solved)

Running Matrix E2EE directly inside a Python/Node app (`matrix-nio[e2e]`, `matrix-bot-sdk`, etc.) breaks down quickly in multi-agent, containerized production environments. `matrix-e2ee` solves five concrete problems:

1. **PostgreSQL Key Storage vs. Local SQLite Files (`matrix-nio`):**
   In-process libraries store Olm/Megolm keys in local SQLite files on disk. On stateless containers (Fly.io VMs, Kubernetes pods, multi-replica workers), any container reschedule or disk wipe destroys Megolm session keys — permanently breaking decryption in active rooms and spawning duplicate unverified devices. `mautrix-go` provides a battle-tested **PostgreSQL `SQLCryptoStore`** isolated per `user_id` (`account_id`) and encrypted at rest with `MATRIX_E2EE_PICKLE_KEY`, so one stateless sidecar serves dozens of agents across restarts with zero local volumes.
2. **First-Class Cross-Signing (No Red Warning Shields in Element / Beeper):**
   Modern Matrix clients flag bots with red *"Unverified / Untrusted device"* shields — and refuse to share room keys under strict trust policies — unless the account uploads **cross-signing master/self-signing keys** and self-signs its device. `matrix-e2ee` generates cross-signing keys and self-signs agent devices automatically.
3. **Pure Go (`CGO_ENABLED=0`) vs. Fragile C/Rust Wheel Chains:**
   Eliminates deprecated C `libolm` / `SQLCipher` packages and Python-version-coupled `vodozemac` FFI wheel breakages across `linux/amd64` and `linux/arm64` builds. Compiles to a single ~15 MB static binary.
4. **Megolm Key-Arrival Races Without Silently Dropping Messages:**
   In federated rooms, `m.room.encrypted` timeline events can arrive one poll before their to-device Olm `m.room_key`. Naive loops log an error and advance `next_batch`, losing the message forever. `matrix-e2ee` holds `next_batch` at `since` for up to 5 retry attempts (`maxSyncRetryAttempts`), then advances cleanly so a permanently missing key never wedges `/sync`.
5. **Accurate Group-Room Metadata & Governance-Friendly Invites:**
   Caches and refreshes `JoinedMembers` + `m.room.name` on membership changes (so callers can reliably distinguish 1:1 DMs from multi-party group rooms) and defaults to `AUTO_JOIN_INVITES=false` — returning structured `invites` so enterprise control planes can require human approval before calling `POST /internal/join`.

### How It Compares to Existing Matrix E2EE Options

Before building `matrix-e2ee`, we evaluated the existing open-source ecosystem for running dozens of E2EE Matrix agents on stateless cloud containers:

| Option | Crypto Engine | Key Store | Headless Auto Cross-Signing | Multi-Account Stateless Cloud Fit |
|---|---|---|---|---|
| **[Pantalaimon](https://github.com/matrix-org/pantalaimon)** | Deprecated C `libolm` (`python-olm`) | Local SQLite files only | Manual CLI (`panctl`) | Desktop-oriented; spawns permanent background `/sync` loops in RAM and loses keys on ephemeral container disks |
| **`matrix-nio[e2e]`** | C `libolm` or Rust `vodozemac` FFI | Local SQLite files only | Not built-in | Couples Python versions/FFI wheels to your main app container; requires sticky volumes per worker |
| **`matrix-rust-sdk`** | Rust `vodozemac` | SQLite / IndexedDB (client-focused) | Yes | Built for single-user mobile/web apps; no official PostgreSQL `CryptoStore` or language-agnostic HTTP daemon |
| **`mautrix-*` Bridges** | `mautrix-go` + `goolm` | **PostgreSQL (`SQLCryptoStore`)** | **Yes** | Battle-tested at Beeper scale, **but** embedded inside chat-specific bridges (Slack/Discord/WhatsApp) or static Homeserver AppService YAML namespaces |
| **`matrix-e2ee` (this repo)** | **Upstream `mautrix-go` + `goolm` (`CGO_ENABLED=0`)** | **PostgreSQL (`SQLCryptoStore`)** | **Yes (auto + retry)** | **~650 lines of thin HTTP glue** exposing `mautrix-go`'s Postgres `OlmMachine` to any language over 4 JSON endpoints |

> **Zero Custom Crypto:** `matrix-e2ee` does **not** roll its own cryptography or ratchet persistence. 100% of the Olm/Megolm protocol implementation, `goolm` primitives, cross-signing, replay protection, and the 11 PostgreSQL crypto tables come unmodified from upstream [`mautrix-go`](https://github.com/mautrix/go).

---

## Architecture & E2EE Flow

```mermaid
flowchart LR
    subgraph Private["Private Network / Loopback / K8s ClusterIP / Fly 6PN"]
        App["Your Bot / Control Plane<br/>(Python, TypeScript, etc.)"]
        Sidecar["matrix-e2ee<br/>(mautrix-go + goolm)"]
        PG[("PostgreSQL 16+<br/>Pickled SQLCryptoStore<br/>isolated per user_id")]
    end

    HS["Matrix Homeserver<br/>(Tuwunel / Conduit / Synapse)"]
    Fed["Federated Matrix Clients<br/>(Element, Beeper, Cinny, Remote Bots)"]

    App <-->|"X-Matrix-E2EE-Secret<br/>Plaintext JSON"| Sidecar
    Sidecar <-->|"Encrypted Olm/Megolm<br/>Ratchet State"| PG
    Sidecar <-->|"Matrix CS v3<br/>Olm to-device + Megolm"| HS
    HS <-->|"Matrix Federation"| Fed
```

```mermaid
sequenceDiagram
    participant App as Your Application
    participant E2EE as matrix-e2ee
    participant PG as PostgreSQL
    participant HS as Matrix Homeserver

    App->>E2EE: POST /internal/sync {user_id, access_token, since}
    E2EE->>PG: Load pickled OlmMachine (account_id = user_id)
    E2EE->>HS: Ensure Cross-Signing + GET /_matrix/client/v3/sync
    HS-->>E2EE: to-device Olm m.room_key + m.room.encrypted + rooms.invite
    E2EE->>PG: Save inbound Megolm sessions & replay indices
    E2EE-->>App: {next_batch, events (decrypted), invites}

    opt Human-Approved Invite (when AUTO_JOIN_INVITES=false)
        App->>E2EE: POST /internal/join {user_id, access_token, room_id}
        E2EE->>HS: Join room + JoinedMembers + m.room.name + ShareKeys
        E2EE-->>App: {room_id, room_name, room_member_count, encrypted, events}
    end

    App->>E2EE: POST /internal/send {user_id, access_token, room_id, body}
    E2EE->>HS: Share outbound Megolm session via Olm (if E2EE room) + Send event
    E2EE-->>App: {event_id, room_id, encrypted}
```

---

## 3-Minute Local Quickstart (Docker Compose)

The included [`docker-compose.yml`](./docker-compose.yml) boots **PostgreSQL 16**, **[Tuwunel](https://github.com/matrix-construct/tuwunel)** (a ~40 MB Rust Matrix homeserver), and **`matrix-e2ee`** on loopback (`127.0.0.1`):

```bash
git clone https://github.com/eidolonlabs-ai/matrix-e2ee.git
cd matrix-e2ee

# 1. Configure random secrets
cp .env.example .env
sed -i.bak "s/replace-me-with-openssl-rand-hex-32/$(openssl rand -hex 32)/" .env
# (Generate a distinct second key for MATRIX_E2EE_PICKLE_KEY in production)

# 2. Start Postgres + Tuwunel + matrix-e2ee
docker compose up -d

# 3. Verify health
curl -s http://127.0.0.1:8092/health
# -> {"auto_join_invites":false,"service":"matrix-e2ee","status":"ok"}
```

Register a local Matrix bot account on Tuwunel and run your first E2EE-ready `/internal/sync` (auto-uploads device keys + cross-signing keys):

```bash
# Step A: Start Tuwunel registration session
SESSION=$(curl -s -X POST http://127.0.0.1:6167/_matrix/client/v3/register \
  -H "Content-Type: application/json" \
  -d '{"username":"demo_bot","password":"demo-bot-password-123","initial_device_display_name":"matrix-e2ee"}' \
  | jq -r '.session')

# Step B: Complete token-gated registration
CREDS=$(curl -s -X POST http://127.0.0.1:6167/_matrix/client/v3/register \
  -H "Content-Type: application/json" \
  -d "{
    \"username\":\"demo_bot\",
    \"password\":\"demo-bot-password-123\",
    \"initial_device_display_name\":\"matrix-e2ee\",
    \"auth\":{\"type\":\"m.login.registration_token\",\"token\":\"local-dev-reg-token\",\"session\":\"${SESSION}\"}
  }")
USER_ID=$(echo "$CREDS" | jq -r '.user_id')
ACCESS_TOKEN=$(echo "$CREDS" | jq -r '.access_token')

# Step C: Poll via matrix-e2ee (initializes OlmMachine + Cross-Signing in Postgres)
SECRET=$(grep '^MATRIX_E2EE_SECRET=' .env | cut -d= -f2-)
curl -s -X POST http://127.0.0.1:8092/internal/sync \
  -H "Content-Type: application/json" \
  -H "X-Matrix-E2EE-Secret: ${SECRET}" \
  -d "{\"user_id\":\"${USER_ID}\",\"access_token\":\"${ACCESS_TOKEN}\",\"since\":\"\"}" | jq .
```

---

## Minimal Integration Examples

### Python (`httpx`)

```python
import httpx

SIDECAR_URL = "http://matrix-e2ee:8092"
HEADERS = {"X-Matrix-E2EE-Secret": "your-matrix-e2ee-secret"}

async def poll_and_reply(user_id: str, access_token: str, since: str, seen_ids: set[str]) -> str:
    async with httpx.AsyncClient(timeout=30.0) as client:
        # 1. Sync decrypted room events & pending invites
        sync = (await client.post(
            f"{SIDECAR_URL}/internal/sync",
            headers=HEADERS,
            json={"user_id": user_id, "access_token": access_token, "since": since},
        )).raise_for_status().json()

        for ev in sync.get("events", []):
            # Always deduplicate by event_id (next_batch is held during transient Megolm retries)
            if ev["event_id"] in seen_ids:
                continue
            seen_ids.add(ev["event_id"])

            if ev["is_direct_mention"]:
                # 2. Send reply (automatically Megolm-encrypted if room is E2EE)
                await client.post(
                    f"{SIDECAR_URL}/internal/send",
                    headers=HEADERS,
                    json={
                        "user_id": user_id,
                        "access_token": access_token,
                        "room_id": ev["room_id"],
                        "body": f"Hi {ev['sender_name']}, got your message!",
                        "in_reply_to_id": ev["event_id"],
                    },
                )

        return sync.get("next_batch") or since
```

### TypeScript / Node.js (`fetch`)

```ts
const SIDECAR_URL = process.env.MATRIX_E2EE_URL ?? "http://matrix-e2ee:8092";
const HEADERS = {
  "Content-Type": "application/json",
  "X-Matrix-E2EE-Secret": process.env.MATRIX_E2EE_SECRET!,
};

export async function syncMatrixAgent(userId: string, accessToken: string, since = "") {
  const res = await fetch(`${SIDECAR_URL}/internal/sync`, {
    method: "POST",
    headers: HEADERS,
    body: JSON.stringify({ user_id: userId, access_token: accessToken, since }),
  });
  if (!res.ok) throw new Error(`matrix-e2ee sync failed: ${res.status}`);
  return (await res.json()) as {
    next_batch: string;
    events: Array<{
      event_id: string;
      room_id: string;
      sender: string;
      sender_name: string;
      body: string;
      room_member_count: number;
      room_name: string;
      is_direct_mention: boolean;
      in_reply_to_id?: string;
      was_encrypted: boolean;
    }>;
    invites?: Array<{
      room_id: string;
      inviter: string;
      room_name: string;
      is_encrypted: boolean;
    }>;
  };
}
```

---

## Configuration

| Variable | Required | Default | Description |
|---|---|---|---|
| `DATABASE_URL` | **Yes** | — | PostgreSQL connection URL (dedicated DB recommended, e.g. `matrix_e2ee`) |
| `MATRIX_E2EE_SECRET` | **Yes*** | — | Shared secret verified in constant time via `X-Matrix-E2EE-Secret` |
| `MATRIX_E2EE_PICKLE_KEY` | **Yes*** | — | High-entropy seed hashed (SHA-256) to 32-byte key for encrypting Postgres crypto rows |
| `MATRIX_HOMESERVER_URL` | No | `http://tuwunel:6167` | Matrix homeserver base URL (also accepts `TUWUNEL_BASE_URL`) |
| `AUTO_JOIN_INVITES` | No | `false` | `false`: return `invites` for human/policy review; `true`: auto-join on `/internal/sync` |
| `PORT` | No | `8092` | HTTP listen port (*bind to private network / loopback only*) |
| `ALLOW_INSECURE_DEV_SECRETS` | No | `false` | Local unit-test opt-in only (**never enable in production**) |

---

## HTTP Endpoints Overview

| Method & Path | Auth | Purpose |
|---|---|---|
| `GET /health` | None | Readiness check returning `{"status":"ok","service":"matrix-e2ee","auto_join_invites":...}` |
| `POST /internal/sync` | `X-Matrix-E2EE-Secret` | Sync rooms, process Olm keys, decrypt Megolm messages, return `{next_batch, events, invites}` |
| `POST /internal/join` | `X-Matrix-E2EE-Secret` | Join a room by ID/alias, refresh members & room name, share keys, backfill recent messages |
| `POST /internal/send` | `X-Matrix-E2EE-Secret` | Send `m.room.message` (auto-encrypts Megolm in E2EE rooms; supports `extra_content`) |
| `POST /internal/react` | `X-Matrix-E2EE-Secret` | Send `m.reaction` emoji annotation (auto-encrypts Megolm in E2EE rooms) |

---

## Documentation

- **[HTTP API Reference](./docs/API_REFERENCE.md)** — Full JSON request/response schemas, field definitions, error codes, and cursor/idempotency rules.
- **[Cryptography & Security Model](./docs/CRYPTO_AND_SECURITY.md)** — Deep dive into `Olm` + `Megolm` + `Cross-Signing`, bounded `next_batch` race recovery, and PostgreSQL envelope encryption.
- **[Operations & Deployment Guide](./docs/OPERATIONS.md)** — Homeserver compatibility (Tuwunel, Conduit, Synapse, Dendrite), bot registration, backups/recovery, resource sizing, and troubleshooting.
- **[Fly.io Private 6PN Example](./fly.toml.example)** — Production private-network Fly config (~256 MB VM, zero public IP).
- **[Security Policy](./SECURITY.md)** & **[Contributing Guide](./CONTRIBUTING.md)**.

## License

[MIT](./LICENSE) © Eidolon Labs
