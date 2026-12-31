# HTTP API Reference

All `/internal/*` endpoints accept and return `application/json` and require the shared secret header:

```http
X-Matrix-E2EE-Secret: <MATRIX_E2EE_SECRET>
Content-Type: application/json
```

`matrix-e2ee` verifies `X-Matrix-E2EE-Secret` using constant-time comparison (`crypto/subtle.ConstantTimeCompare`). Missing or mismatched headers return `401 Unauthorized`.

---

## Client Integration Rules (Read First)

1. **You own the `since` (`next_batch`) cursor per `user_id`:**
   `matrix-e2ee` intentionally does not store your application's poll cursor — it returns `next_batch` from `/internal/sync`, and your app persists it after processing `events` and `invites`.
2. **Deduplicate on `event_id`:**
   When a transient Megolm decryption failure occurs (for example, an encrypted message arrived one poll before its to-device Olm `m.room_key`), `matrix-e2ee` holds `next_batch` equal to the `since` token you sent (up to 5 attempts). Other already-decrypted events in that same batch may therefore be returned more than once across retries — always deduplicate processed events by `event_id`.
3. **One sidecar, many Matrix accounts:**
   Pass each bot/agent's `user_id` and `access_token` on every request. The sidecar caches an isolated `OlmMachine` per `user_id` in memory and isolates all cryptographic rows by `account_id = user_id` in PostgreSQL. If `device_id` is omitted, the sidecar resolves it automatically via Matrix `/_matrix/client/v3/account/whoami` on first use.

---

## `GET /health`

Unauthenticated liveness/readiness probe for Docker, Kubernetes, and Fly.io health checks.

### Response (`200 OK`)

```json
{
  "auto_join_invites": false,
  "service": "matrix-e2ee",
  "status": "ok"
}
```

---

## `POST /internal/sync`

Performs a non-blocking Matrix Client-Server v3 `/sync` for `user_id`:
1. Initializes the `OlmMachine`, uploads device keys/OTKs, and self-signs cross-signing keys (if not yet signed).
2. Processes incoming to-device Olm `m.room_key` shares.
3. Handles `rooms.invite` (either returning structured `invites` when `auto_join_invites=false`, or auto-joining with bounded retry when `true`).
4. Refreshes `room_member_count` and `m.room.name` on membership/state changes.
5. Decrypts `m.room.encrypted` (Megolm) timeline events and normalizes both encrypted and plaintext `m.room.message` events (excluding self-echoes and `m.notice` server notices).

### Request Body

```json
{
  "user_id": "@chief_of_staff:matrix.example.com",
  "access_token": "syt_...",
  "device_id": "ABCDEF1234",
  "since": "s72595_4483_1934",
  "auto_join_invites": false
}
```

| Field | Type | Required | Description |
|---|---|---|---|
| `user_id` | `string` | **Yes** | Full Matrix user ID (`@localpart:domain`) |
| `access_token` | `string` | **Yes** | Matrix access token bound to a persistent device |
| `device_id` | `string` | No | Matrix device ID; auto-discovered via `/account/whoami` if empty |
| `since` | `string` | No | Previous `next_batch` token (`""` on first sync) |
| `auto_join_invites` | `boolean` | No | Per-request override of the server's `AUTO_JOIN_INVITES` env default |

### Response (`200 OK`)

```json
{
  "next_batch": "s72596_4490_1938",
  "events": [
    {
      "event_id": "$1700000000abc:matrix.org",
      "room_id": "!ops:matrix.example.com",
      "sender": "@alice:matrix.org",
      "sender_name": "alice",
      "body": "@chief_of_staff can you review the release checklist?",
      "origin_server_ts": 1735584000000,
      "room_member_count": 4,
      "room_name": "Joint Ops",
      "is_direct_mention": true,
      "in_reply_to_id": "$1699999900xyz:matrix.example.com",
      "sender_is_bot": false,
      "was_encrypted": true
    }
  ],
  "invites": [
    {
      "room_id": "!design:matrix.org",
      "inviter": "@bob:matrix.org",
      "room_name": "Partner Design Review",
      "is_encrypted": true
    }
  ]
}
```

### Event Fields

| Field | Type | Description |
|---|---|---|
| `event_id` | `string` | Matrix event ID (`$...`) — use as your primary idempotency key |
| `room_id` | `string` | Matrix room ID (`!...`) |
| `sender` | `string` | Sender MXID (`@user:domain`) |
| `sender_name` | `string` | Localpart extracted from `sender` |
| `body` | `string` | Plaintext or Megolm-decrypted UTF-8 message body |
| `origin_server_ts` | `int64` | Homeserver Unix timestamp in milliseconds |
| `room_member_count` | `int` | Joined member count (`2` = 1:1 DM; `>2` = group room; treat `<=0` fail-closed as group room) |
| `room_name` | `string` | Room name from `m.room.name` (`""` for unnamed DMs) |
| `is_direct_mention` | `boolean` | `true` if `user_id` is in MSC3952 `m.mentions.user_ids` or `@localpart`/MXID appears in `body` |
| `in_reply_to_id` | `string` | Parent `event_id` from `m.relates_to.m.in_reply_to` (omitted when not a reply) |
| `sender_is_bot` | `boolean` | `true` if `org.glassreef.bot` / `sender_is_bot` flag is set or sender localpart ends with `bot` |
| `was_encrypted` | `boolean` | `true` if decrypted from `m.room.encrypted` (Megolm), `false` if plaintext room |

---

## `POST /internal/join`

Explicitly joins a room (by `!room_id:domain` or `#alias:domain`), refreshes `JoinedMembers` + `m.room.name`, uploads/shares Olm keys, and backfills recent decrypted messages so your bot has immediate room context.

### Request Body

```json
{
  "user_id": "@chief_of_staff:matrix.example.com",
  "access_token": "syt_...",
  "room_id": "!design:matrix.org",
  "backfill_limit": 10
}
```

| Field | Type | Required | Description |
|---|---|---|---|
| `user_id` | `string` | **Yes** | Matrix user ID joining the room |
| `access_token` | `string` | **Yes** | Matrix access token |
| `device_id` | `string` | No | Optional Matrix device ID |
| `room_id` | `string` | **Yes** | Room ID (`!...`) or room alias (`#...`) |
| `backfill_limit` | `int` | No | Recent messages to fetch after join (default `10`, max `50`) |

### Response (`200 OK`)

```json
{
  "room_id": "!design:matrix.org",
  "room_name": "Partner Design Review",
  "room_member_count": 3,
  "encrypted": true,
  "events": []
}
```

---

## `POST /internal/send`

Sends an `m.room.message` (`m.text`) to `room_id`. Automatically detects whether the room has `m.room.encryption` enabled:
- **Encrypted room:** Refreshes `JoinedMembers`, shares an outbound Megolm group session over Olm `to-device` to any member devices missing the session, encrypts with Megolm, and sends `m.room.encrypted`.
- **Plaintext room:** Sends standard plaintext `m.room.message`.

### Request Body

```json
{
  "user_id": "@chief_of_staff:matrix.example.com",
  "access_token": "syt_...",
  "room_id": "!ops:matrix.example.com",
  "body": "Checklist looks good — ready to tag v0.2.0.",
  "in_reply_to_id": "$1700000000abc:matrix.org",
  "extra_content": {
    "org.glassreef.bot": true
  }
}
```

> **Note on `extra_content`:** Any custom keys in `extra_content` are merged into the top-level Matrix `m.room.message` JSON payload *before* Megolm encryption, while reserved keys (`body`, `msgtype`, `m.relates_to`) cannot be overridden.

### Response (`200 OK`)

```json
{
  "encrypted": true,
  "event_id": "$1700000009def:matrix.example.com",
  "room_id": "!ops:matrix.example.com"
}
```

---

## `POST /internal/react`

Sends an `m.reaction` (`m.annotation`) to `target_event_id`, automatically encrypting it via Megolm in encrypted rooms.

### Request Body

```json
{
  "user_id": "@chief_of_staff:matrix.example.com",
  "access_token": "syt_...",
  "room_id": "!ops:matrix.example.com",
  "target_event_id": "$1700000000abc:matrix.org",
  "emoji": "👍"
}
```

### Response (`200 OK`)

```json
{
  "encrypted": true,
  "event_id": "$1700000012ghi:matrix.example.com",
  "room_id": "!ops:matrix.example.com"
}
```

---

## Error Responses

All errors return `{"error": "<message>"}`:

| HTTP Status | Meaning |
|---|---|
| `400 Bad Request` | Malformed JSON, missing `user_id` / `access_token` / `room_id`, or `/account/whoami` failure |
| `401 Unauthorized` | Missing or invalid `X-Matrix-E2EE-Secret` header |
| `502 Bad Gateway` | Upstream Matrix homeserver error during `/sync`, `/join`, or `/send` |
