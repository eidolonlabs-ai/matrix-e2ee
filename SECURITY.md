# Security Policy

## Deployment Boundary

`matrix-e2ee` is an **internal cryptographic sidecar**, not a public internet service:

1. **Private network only:** Bind `matrix-e2ee` to loopback (`127.0.0.1`), an internal Docker Compose network, a Kubernetes `ClusterIP` Service (with `NetworkPolicy`), or Fly.io private 6PN (`.internal` with no public `http_service`). Never expose `/internal/*` directly to the public internet.
2. **Required secrets:** Always set cryptographically random `MATRIX_E2EE_SECRET` and `MATRIX_E2EE_PICKLE_KEY` (`openssl rand -hex 32`). Never set `ALLOW_INSECURE_DEV_SECRETS=true` outside isolated unit tests.
3. **Database isolation:** Point `DATABASE_URL` at a dedicated logical database (e.g. `matrix_e2ee`) with TLS enabled over untrusted networks (`sslmode=require` or `verify-full`).

## Reporting a Vulnerability

Please **do not** open a public GitHub issue for security vulnerabilities.

Instead, use GitHub's [Private Vulnerability Reporting](https://github.com/eidolonlabs-ai/matrix-e2ee/security/advisories/new) on this repository. Include:
- Affected version / commit SHA
- Reproduction steps or proof of concept
- Impact assessment

We aim to acknowledge reports within 48 hours and coordinate disclosure once a patch release is published.
