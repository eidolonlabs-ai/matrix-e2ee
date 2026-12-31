# Contributing to `matrix-e2ee`

Contributions, bug reports, and documentation improvements are welcome!

## Design Principles

- **Pure Go (`CGO_ENABLED=0`):** Do not introduce C dependencies (`libolm`, `go-sqlite3` in production code, etc.). All cryptographic primitives come from `mautrix-go` + `goolm`.
- **Stateless Process, Durable Postgres State:** All Olm/Megolm state must live in PostgreSQL (`SQLCryptoStore`) keyed by `user_id` (`account_id`), never on local container disk.
- **Fail-Closed Security:** Startup must fail fast when required secrets are missing, and auth checks must remain constant-time (`subtle.ConstantTimeCompare`).
- **Generic Wire Contract:** Keep endpoints product-agnostic so any Python, TypeScript, Go, or Rust bot framework can use the sidecar.

## Local Checks Before Opening a PR

Requires Go `1.25+` (tested on `1.27`):

```bash
gofmt -w .
go vet ./...
go test -race -count=1 ./...
CGO_ENABLED=0 go build -trimpath .
```

To test against a live local Matrix homeserver and Postgres 16:

```bash
cp .env.example .env
# Edit .env with random secrets
docker compose up -d --build
curl -s http://127.0.0.1:8092/health
```
