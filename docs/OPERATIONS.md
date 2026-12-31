# Operations & Deployment Guide

Day-2 guide for running `matrix-e2ee` in production across Docker Compose, Kubernetes, and Fly.io.

---

## 1. Homeserver Compatibility

`matrix-e2ee` speaks standard **Matrix Client-Server API v3** and works with any compliant homeserver:

| Homeserver | Status | Notes |
|---|---|---|
| **[Tuwunel](https://github.com/matrix-construct/tuwunel)** (`v2.x`) | Tested in production | Lightweight Rust homeserver (~40 MB RAM); supports `m.login.dummy` UIAA cross-signing out of the box |
| **Conduit / Conduwuit** | Compatible | Same Rust Client-Server v3 surface |
| **Synapse** | Compatible | Ensure `m.login.dummy` or passwordless UIAA is permitted for bot cross-signing upload, or pre-sign once |
| **Dendrite** | Compatible | Standard CS v3 `/sync`, `/keys/*`, `/sendToDevice` |

---

## 2. Provisioning Bot Accounts & Persistent Device Tokens

Matrix E2EE keys belong to a specific `(user_id, device_id)` pair — **do not log out or rotate the access token on every restart**, because logging out destroys that `device_id` on the homeserver and invalidates existing Olm/Megolm sessions!

One-time registration recipe (e.g. on Tuwunel / Synapse with registration token enabled):

```bash
# Step 1: Start UIAA registration session
SESSION=$(curl -s -X POST http://127.0.0.1:6167/_matrix/client/v3/register \
  -H "Content-Type: application/json" \
  -d '{"username":"my_agent","password":"<strong-random-password>","initial_device_display_name":"matrix-e2ee"}' \
  | jq -r '.session')

# Step 2: Complete registration and save user_id, device_id, and access_token
curl -s -X POST http://127.0.0.1:6167/_matrix/client/v3/register \
  -H "Content-Type: application/json" \
  -d "{
    \"username\": \"my_agent\",
    \"password\": \"<strong-random-password>\",
    \"initial_device_display_name\": \"matrix-e2ee\",
    \"auth\": {
      \"type\": \"m.login.registration_token\",
      \"token\": \"local-dev-reg-token\",
      \"session\": \"${SESSION}\"
    }
  }" | jq '{user_id, device_id, access_token}'
```

Store the returned `access_token` (and optional `device_id`) in your application's secret store and lock public homeserver registration back off (`TUWUNEL_ALLOW_REGISTRATION=false`).

---

## 3. Resource Sizing & Concurrency

- **Memory:** ~20–35 MB RSS idle; a `256 MB` container limit comfortably serves **30–100 concurrent agent identities**.
- **CPU:** Pure-Go `goolm` Curve25519/AES-256 operations take sub-millisecond CPU time per message (`shared-cpu-1x` / `50m–500m` K8s CPU is plenty).
- **Replica Count:** Run **1 active replica** per shard of `user_id`s (recommended default: `replicas: 1`). Because `matrix-e2ee` serializes per-`user_id` Olm/Megolm ratchet mutations with an in-process mutex (`sess.mu`), routing the same `user_id` concurrently across multiple replicas can cause one-time-prekey or outbound-ratchet contention.

---

## 4. Backups & Disaster Recovery

To restore E2EE seamlessly without breaking active encrypted rooms, you need **both**:
1. Your PostgreSQL database (`matrix_e2ee`) backup, **and**
2. The exact `MATRIX_E2EE_PICKLE_KEY` used to encrypt those rows.

> **Warning:** Changing `MATRIX_E2EE_PICKLE_KEY` without wiping the database will cause `olm machine load` unpickling errors, because existing Postgres rows are encrypted with the old key.

### How to Reset a Corrupted or Rotated Bot Identity
If `MATRIX_E2EE_PICKLE_KEY` or the Postgres database is ever lost:
1. Log in to the homeserver as the bot to mint a **new `access_token` and new `device_id`** (and delete the old dead `device_id`).
2. Delete the old `account_id = '<user_id>'` rows from the `matrix_e2ee` database (or start with a fresh `matrix_e2ee` DB).
3. Call `POST /internal/sync` with the new token — `matrix-e2ee` will upload fresh device keys and new cross-signing keys so future encrypted messages work immediately. (Historical messages encrypted exclusively to the lost device cannot be decrypted unless shared again by room peers.)

---

## 5. Troubleshooting

| Symptom | Cause & Fix |
|---|---|
| Sidecar exits immediately with `MATRIX_E2EE_PICKLE_KEY is required` or `MATRIX_E2EE_SECRET is required` | Fail-closed startup guard. Set both secrets (`openssl rand -hex 32`) in your environment / secret manager. |
| `401 {"error": "unauthorized"}` | `X-Matrix-E2EE-Secret` request header is missing or does not match `MATRIX_E2EE_SECRET`. |
| `next_batch` returned by `/internal/sync` equals `since` for a few polls | Expected during transient Megolm key-arrival races (or `AUTO_JOIN_INVITES=true` transient join errors). Check sidecar logs for `failed to decrypt Megolm event; will retry`; it resolves automatically or advances after 5 attempts. |
| `400 {"error": "whoami failed: ..."}` | `access_token` is invalid/revoked on the homeserver, or `MATRIX_HOMESERVER_URL` is unreachable from the sidecar container. |
| Cross-signing logs `cross-signing key upload returned warning; will retry` | Your homeserver requires interactive password auth instead of `m.login.dummy` for UIAA cross-signing key resets (common if the account *already* had cross-signing keys from Element Web). Regular Olm/Megolm encryption still works normally. |
