# Quantum-safe status

_Last updated: 2026-12-14 · Mode: migration of existing app_

## Summary

- **Key exchange:** since 1.0 the egress proxy runs inside `sandboxd`, on Go 1.27's `crypto/tls`, which offers hybrid
  `X25519MLKEM768` by default (Go 1.24+). Its upstream connections, which carry injected credentials, are therefore
  post-quantum, and so are the service's own outbound TLS connections (Sentry, and a Docker daemon reached over
  TLS). Classical `X25519` stays as the fallback. The Python service image and the mitmproxy sidecar, which 0.6.1
  moved to OpenSSL 3.5, are gone.
- **Data at rest:** no encrypted data and no wrapped keys. The egress state file (`$DAIV_SANDBOX_STATE_DIR/egress.json`)
  holds the live sessions' secrets in plain text; that is a known limitation, not a crypto use.
- **Signatures:** the egress MITM CA stays classical (RSA, operator-generated), and so do the leaf certificates
  `sandboxd` mints from it (ECDSA P-256 since 1.0; mitmproxy's were RSA). Nothing on the client side can verify ML-DSA
  certificates yet.
- **Broken-today fixes:** none needed. No MD5, SHA-1, DES/3DES, RC4, ECB or TLS < 1.2 anywhere in the repo.
- **Agility:** there is no app-level crypto module. The agility layer is Go's `crypto/tls` defaults, the browser
  image's Chromium, and not overriding their default groups (no `CurvePreferences`, no `GODEBUG=tlsmlkem=0`).
  `AGENTS.md` records that rule.

Not claimed: the inbound API hop (DAIV → router or `sandboxd`, which carries egress credentials) is plain HTTP in this
repo and terminated by the deployment, and its client, the DAIV image, still runs OpenSSL 3.0. Tunnelled
(non-intercepted) egress traffic gets whatever TLS the sandbox image's own client offers.

## Inventory

Rows 1–11 are the 2026-12-06 inventory of the Python service, kept as its record; their status says what 1.0 did with
each. Rows 12–23 are the Go service of 1.0, from a `pqc_scan.py` run on 2026-12-10 (0 critical/high, 9 medium, all in
rows 14, 22 and 23; 1 info, a test certificate in `testinfra/context/`) and a review of every `crypto/` import.

| #   | Location                                                                                           | What                                                                                                                                                                     | Category                                              | Lifetime                               | Exposure                        | Severity    | Decision                                               | Status                                       |
| --- | -------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | ----------------------------------------------------- | -------------------------------------- | ------------------------------- | ----------- | ------------------------------------------------------ | -------------------------------------------- |
| 1   | `Dockerfile:4`, `Dockerfile:32`                                                                    | Service image on `python:3.14.7-slim-bookworm` → OpenSSL 3.0.20, classical-only TLS for outbound clients (Sentry, Redis `rediss://`, Docker over TLS)                    | key exchange                                          | error reports / lock keys: days–months | internet (Sentry) / internal    | high        | move base to `python:3.14.7-slim-trixie` (OpenSSL 3.5) | done in 0.6.1; image removed in 1.0 (row 12) |
| 2   | `egress_proxy/Dockerfile:3`                                                                        | mitmproxy 12.1.2 (Python 3.13, cryptography 45.0.6, OpenSSL 3.5.2); `tls_ecdh_curve_server` unset → OpenSSL defaults                                                     | key exchange (upstream, carries injected credentials) | until credentials rotate               | internet                        | info (good) | leave; verified it offers `X25519MLKEM768` first       | verified; removed in 1.0 (row 13)            |
| 3   | `browser/Dockerfile:11`                                                                            | Chromium 156 on trixie (OpenSSL 3.5.7, NSS 3.110), PQ hybrid by default                                                                                                  | key exchange                                          | session                                | internet (via egress)           | info (good) | leave                                                  | verified versions (0.6.0 image)              |
| 4   | `README.md:52` (operator-generated)                                                                | Egress MITM CA: RSA-4096, 10-year validity; installed in every egress sandbox                                                                                            | signature (long-lived root, but sandbox-local trust)  | 10 yrs                                 | trusted only inside sandboxes   | medium      | leave, see "Still classical"                           | blocked                                      |
| 5   | mitmproxy runtime                                                                                  | Leaf certs mitmproxy signs per host with its own RSA key                                                                                                                 | signature (short-lived)                               | session                                | sandbox ↔ sidecar, same host    | medium      | leave                                                  | removed in 1.0 (row 14)                      |
| 6   | `daiv_sandbox/egress/addon.py:140`                                                                 | `intercept: "credentialed"` tunnels non-credentialed hosts untouched; TLS is the sandbox client's own                                                                    | key exchange                                          | varies                                 | internet                        | info        | outside repo (sandbox image)                           | removed in 1.0 (row 15)                      |
| 7   | `daiv_sandbox/browser.py:338`                                                                      | SHA-256 integrity check of the uploaded extension archive                                                                                                                | hash                                                  | n/a                                    | n/a                             | none        | leave (SHA-256 is fine)                                | removed in 1.0 (row 17)                      |
| 8   | `daiv_sandbox/egress/policy.py:258`, `daiv_sandbox/egress/manager.py:269`                          | SHA-256 config fingerprints in logs                                                                                                                                      | hash (non-security)                                   | n/a                                    | n/a                             | none        | leave                                                  | removed in 1.0                               |
| 9   | `browser/launch.py:73`                                                                             | SHA-256 → Chromium extension ID                                                                                                                                          | hash (fixed by Chromium)                              | n/a                                    | n/a                             | none        | leave                                                  | n/a                                          |
| 10  | `daiv_sandbox/sessions.py:914`, `browser/save_tabs.py:51`                                          | `secrets.token_hex`, `os.urandom` for a process marker and WebSocket key/mask                                                                                            | randomness                                            | n/a                                    | n/a                             | none        | leave (CSPRNG)                                         | `sessions.py` removed in 1.0 (row 19)        |
| 11  | `relay/` (Go 1.25)                                                                                 | Plain TCP relay, no TLS or crypto                                                                                                                                        | none                                                  | n/a                                    | n/a                             | none        | leave                                                  | removed in 1.0                               |
| 12  | `Dockerfile:2`, `Dockerfile:15`                                                                    | Service and router images: static Go 1.27 binaries on `debian:trixie-slim` with `ca-certificates`; TLS is Go's `crypto/tls`, not OpenSSL                                 | key exchange                                          | n/a                                    | n/a                             | info (good) | leave; keep Go ≥ 1.24                                  | Go default                                   |
| 13  | `internal/egress/proxy.go:127`                                                                     | Egress proxy's upstream TLS client: Go defaults, `X25519MLKEM768` first; system roots plus `DAIV_SANDBOX_EGRESS_UPSTREAM_CA_FILE`                                        | key exchange (upstream, carries injected credentials) | until credentials rotate               | internet                        | info (good) | leave; no `CurvePreferences`                           | Go default, not handshake-checked            |
| 14  | `internal/egress/mitm.go:51`, `internal/egress/mitm.go:105`, `internal/egress/mitm.go:118`         | One ECDSA P-256 key per `sandboxd`; a 24-hour leaf per host, signed by the egress CA; the server side offers Go's default groups (hybrid first) to the sandbox's clients | signature (short-lived) and key exchange              | 24 h                                   | sandbox ↔ `sandboxd`, same host | medium      | leave                                                  | blocked (signature)                          |
| 15  | `internal/egress/proxy.go`, `internal/policy`                                                      | `intercept: "credentialed"` tunnels non-credentialed hosts untouched; TLS is the sandbox client's own                                                                    | key exchange                                          | varies                                 | internet                        | info        | outside repo (sandbox image)                           | documented                                   |
| 16  | `internal/obs/log.go:65`                                                                           | Sentry client (`sentry-go` over `net/http`), Go's default TLS groups                                                                                                     | key exchange                                          | error reports                          | internet                        | info (good) | leave                                                  | Go default                                   |
| 17  | `internal/node/browser.go:233`                                                                     | SHA-256 integrity check of the uploaded extension archive (the API's `extension_sha256`)                                                                                 | hash (protocol)                                       | n/a                                    | n/a                             | none        | leave (SHA-256 is fine)                                | n/a                                          |
| 18  | `cmd/sandboxd/main.go:133`                                                                         | SHA-256 of the agent binary names its volume                                                                                                                             | hash (non-security)                                   | n/a                                    | n/a                             | none        | leave                                                  | n/a                                          |
| 19  | `internal/agent/exec.go:356`, `internal/driver/docker/docker.go:849`, `internal/egress/mitm.go:84` | `crypto/rand` for exec ids, container name suffixes and certificate serials                                                                                              | randomness                                            | n/a                                    | n/a                             | none        | leave (CSPRNG)                                         | n/a                                          |
| 20  | `internal/node/api.go:124`, `internal/router/router.go:228`                                        | `crypto/subtle` constant-time API key comparison                                                                                                                         | none                                                  | n/a                                    | n/a                             | none        | leave                                                  | n/a                                          |
| 21  | `internal/wire`, `internal/dialer`, `internal/router`                                              | yamux links to the agents and the dialer over `docker exec` streams on the Docker socket; router ↔ node and client ↔ API over plain HTTP                                 | none in the repo                                      | n/a                                    | host / deployment network       | info        | outside repo (TLS terminator, overlay encryption)      | documented                                   |
| 22  | `scripts/gen-ca.sh:24`, `scripts/gen-ca.sh:29`, `scripts/gen-ca.sh:43`                             | Dev stack's test CAs and upstream leaf (RSA)                                                                                                                             | signature (test only)                                 | dev stack                              | local                           | none        | leave                                                  | n/a                                          |
| 23  | `bench/do-round3.sh:112`                                                                           | Throwaway ed25519 SSH key for a benchmark droplet                                                                                                                        | signature (throwaway)                                 | hours                                  | internet (SSH)                  | low         | leave                                                  | n/a                                          |
| 24  | `internal/egress/truststore.go`                                                                    | Java trust store (PKCS#12, `software.sslmate.com/src/go-pkcs12`) for containers of a session's Docker engine: public certificates only, no encryption, no MAC            | none (container format)                               | session                                | local                           | info        | leave                                                  | n/a                                          |

## What changed

| Change                                                    | Where                                            | Notes / rollback                                                                                                                                                                                                           |
| --------------------------------------------------------- | ------------------------------------------------ | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Service base image bookworm → trixie (same Python 3.14.7) | `Dockerfile:4`, `Dockerfile:32`                  | OpenSSL 3.0.20 → 3.5.x, PQ hybrid by default. User and group setup checked on trixie (`adduser` only warns that uid 1001 is above `SYS_UID_MAX`). Rollback: revert the two `FROM` lines.                                   |
| Changelog entry                                           | `CHANGELOG.md` (Unreleased → Changed)            |                                                                                                                                                                                                                            |
| Quantum-safe rules for agents                             | `AGENTS.md` (end, "Cryptography (quantum-safe)") |                                                                                                                                                                                                                            |
| 1.0: the Go service replaces the Python one               | `Dockerfile`, `internal/egress`                  | TLS moves from OpenSSL 3.5 to Go 1.25's `crypto/tls`, hybrid by default; the mitmproxy sidecar is gone; leaves become ECDSA P-256. Rollback: the `:0.6.1` images.                                                          |
| 1.0: the agent rules follow the Go stack                  | `AGENTS.md` ("Cryptography (quantum-safe)")      | Go's `crypto/*` instead of pyca/cryptography; `CurvePreferences` and `GODEBUG=tlsmlkem=0` instead of OpenSSL group settings.                                                                                               |
| Go 1.25 → 1.27                                            | `go.mod`, `Dockerfile`, `Makefile`               | `crypto/tls` still offers `X25519MLKEM768` first by default (`SecP256r1MLKEM768` and `SecP384r1MLKEM1024` follow it); `crypto/x509` can sign ML-DSA certificates. Rollback: revert the `go` line and the `golang:` images. |

Tests for the 0.6.1 change: 711 unit tests passed before and after (`pytest tests/unit_tests`). No Python code
changed. The integration suite and a full `docker build` were not run here. `.github/workflows/docker.yml` (replaced by
`images.yml` in 1.0) built the image on pull requests.

Handshake checks, run locally against an `openssl s_server` (OpenSSL 3.5.7) on a throwaway Docker network, on
2026-12-06 against the Python service's images; none has been run against the 1.0 images yet:

| Client                                                                                       | Groups offered                       |
| -------------------------------------------------------------------------------------------- | ------------------------------------ |
| `python:3.14.7-slim-bookworm` (old service base)                                             | `x25519:secp256r1:x448:…`, no ML-KEM |
| `python:3.14-slim-trixie` (new service base)                                                 | `X25519MLKEM768:x25519:secp256r1:…`  |
| `ghcr.io/srtab/daiv-sandbox-egress:0.6.0`, upstream leg (classical client on the other side) | `X25519MLKEM768:x25519:secp256r1:…`  |

## Still classical, and why

| What                                   | Where                              | Why                                                                                                                                                                                                                                                                                                         | Unblocked by                                      |
| -------------------------------------- | ---------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------- |
| Egress MITM CA (RSA-4096)              | operator-generated, `README.md:52` | `sandboxd` signs leaf certs with Go's `crypto/x509`, which can sign ML-DSA certificates since Go 1.27. Sandbox clients (curl, git, Python, Node), NSS and Chromium don't verify ML-DSA certificate chains. Authentication isn't exposed to harvest-now-decrypt-later, and trust is confined to the sandbox. | ML-DSA X.509 in Go and in the clients' TLS stacks |
| Egress leaf certificates (ECDSA P-256) | `internal/egress/mitm.go`          | Same as above                                                                                                                                                                                                                                                                                               | Same as above                                     |

There are no `TODO(pqc)` markers in the code: the only crypto it does is TLS and leaf certificates through Go's
standard library, with its defaults.

## Outside the repo

| System                                                              | Current                                         | Needed                                                                                                                 | Owner                     | How to check                                 |
| ------------------------------------------------------------------- | ----------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------- | ------------------------- | -------------------------------------------- |
| TLS terminator in front of the API (reverse proxy / ingress)        | unknown                                         | offer `X25519MLKEM768` first, keep `X25519` (OpenSSL 3.5+ / current nginx, Caddy, Envoy, Traefik)                      | deployment                | `check_tls.sh <api-host>:443` from the skill |
| Router ↔ `sandboxd` across hosts                                    | plain HTTP on the stack's overlay network       | TLS in front of each node, or an encrypted overlay (`driver_opts: {encrypted: "true"}`); requests carry egress secrets | deployment                |                                              |
| DAIV client (`ghcr.io/srtab/daiv:main`)                             | Debian 12 (bookworm), OpenSSL 3.0.20, no ML-KEM | move its base image to trixie / OpenSSL 3.5 so calls to the sandbox API (which carry egress credentials) are hybrid    | daiv repo                 | same as above, with DAIV as the client       |
| Docker daemon, if reached over TCP+TLS rather than the local socket | depends on the daemon                           | Go 1.24+ daemon (PQ by default); the service side is Go 1.27 (PQ by default)                                           | deployment                |                                              |
| Sandbox base images used for sessions                               | user-chosen                                     | for tunnelled hosts the sandbox's own TLS client negotiates upstream; OpenSSL 3.5+ images (e.g. trixie) get PQ         | DAIV users / repo configs |                                              |
| Sentry ingest                                                       | sentry.io / self-hosted                         | server must accept `X25519MLKEM768` (the client side is Go's default)                                                  | Sentry                    | `check_tls.sh <ingest-host>`                 |

## Key rotation steps

None needed. No real key is quantum-vulnerable in a way that requires rotation now. When ML-DSA certificates
become verifiable by sandbox clients, regenerate the egress CA (`README.md:52`) with an ML-DSA key. Drain, replace the
files in `DAIV_SANDBOX_EGRESS_CA_CERT_FILE` / `DAIV_SANDBOX_EGRESS_CA_KEY_FILE`, restart `sandboxd` (it loads the CA at
start), and let clients recreate their sessions: each sandbox trusts the CA it was created with, so an older
session's intercepted connections fail after the switch.

## Data migration

None. The service keeps no encrypted data.

## Next steps

1. Run the handshake check against the 1.0 egress proxy's upstream leg and Sentry client (`check_tls.sh` against an
   `openssl s_server`), to confirm Go 1.27 offers `X25519MLKEM768` first, as row 13 assumes.
2. Move the DAIV client image to trixie / OpenSSL 3.5 (daiv repo).
3. Confirm the API's TLS terminator negotiates `X25519MLKEM768` (`check_tls.sh`).
4. When bumping Go (`Dockerfile`, `Makefile`), stay on 1.24 or later and don't set `CurvePreferences` or
   `GODEBUG=tlsmlkem=0`.

## References

- FIPS 203 (ML-KEM), FIPS 204 (ML-DSA), FIPS 205 (SLH-DSA)
- NIST IR 8547: deprecate quantum-vulnerable 112-bit public-key algorithms after 2030, disallow after 2035
- NSA PP-26-4956 (2 Dec 2026), _Immediate Actions to Push Toward Post-Quantum_
- OpenSSL 3.5 default TLS groups (`X25519MLKEM768` first)
- Go 1.24 release notes: `X25519MLKEM768` enabled by default when `Config.CurvePreferences` is nil
