# Quantum-safe status

_Last updated: 2026-12-06 · Mode: migration of existing app_

## Summary

- **Key exchange:** the mitmproxy egress sidecar already offers hybrid `X25519MLKEM768` on its upstream
  connections, so intercepted (MITM'd) traffic leaving the host is post-quantum, including injected
  credentials. With this change the service image moves from Debian bookworm (OpenSSL 3.0.20) to trixie
  (OpenSSL 3.5.x), so the service's own outbound TLS offers `X25519MLKEM768` too. Classical `X25519` stays as
  the fallback.
- **Data at rest:** none. The service stores no encrypted data and wraps no keys.
- **Signatures:** the egress MITM CA and mitmproxy's leaf certificates stay classical (RSA). Nothing on the
  client side can verify ML-DSA certificates yet.
- **Broken-today fixes:** none needed. No MD5, SHA-1, DES/3DES, RC4, ECB or TLS < 1.2 anywhere in the repo.
- **Agility:** there is no app-level crypto to put behind a module. The agility layer is the base image's
  OpenSSL plus not overriding its default TLS groups. `AGENTS.md` now records that rule.

Not claimed: the inbound API hop (DAIV → sandbox, which carries egress credentials) is terminated outside this
repo and its client, the DAIV image, still runs OpenSSL 3.0. Tunnelled (non-intercepted) egress traffic gets
whatever TLS the sandbox image's own client offers.

## Inventory

`pqc_scan.py` found 0 critical/high/medium/low findings in production code. Every hit was a throwaway RSA-2048
test fixture (`tests/integration_tests/test_browser.py:302`, `tests/integration_tests/test_egress_proxy.py:37`).
The table adds what manual review found.

| #   | Location                                                                  | What                                                                                                                                                  | Category                                              | Lifetime                               | Exposure                      | Severity    | Decision                                               | Status            |
| --- | ------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------- | -------------------------------------- | ----------------------------- | ----------- | ------------------------------------------------------ | ----------------- |
| 1   | `Dockerfile:4`, `Dockerfile:32`                                           | Service image on `python:3.14.7-slim-bookworm` → OpenSSL 3.0.20, classical-only TLS for outbound clients (Sentry, Redis `rediss://`, Docker over TLS) | key exchange                                          | error reports / lock keys: days–months | internet (Sentry) / internal  | high        | move base to `python:3.14.7-slim-trixie` (OpenSSL 3.5) | done              |
| 2   | `egress_proxy/Dockerfile:3`                                               | mitmproxy 12.1.2 (Python 3.13, cryptography 45.0.6, OpenSSL 3.5.2); `tls_ecdh_curve_server` unset → OpenSSL defaults                                  | key exchange (upstream, carries injected credentials) | until credentials rotate               | internet                      | info (good) | leave; verified it offers `X25519MLKEM768` first       | verified          |
| 3   | `browser/Dockerfile:15`                                                   | Chromium 156 on trixie (OpenSSL 3.5.7, NSS 3.110), PQ hybrid by default                                                                               | key exchange                                          | session                                | internet (via egress)         | info (good) | leave                                                  | verified versions |
| 4   | `README.md:428` (operator-generated)                                      | Egress MITM CA: RSA-4096, 10-year validity; installed in every egress sandbox                                                                         | signature (long-lived root, but sandbox-local trust)  | 10 yrs                                 | trusted only inside sandboxes | medium      | leave, see "Still classical"                           | blocked           |
| 5   | mitmproxy runtime                                                         | Leaf certs mitmproxy signs per host with its own RSA key                                                                                              | signature (short-lived)                               | session                                | sandbox ↔ sidecar, same host  | medium      | leave                                                  | blocked           |
| 6   | `daiv_sandbox/egress/addon.py:140`                                        | `intercept: "credentialed"` tunnels non-credentialed hosts untouched; TLS is the sandbox client's own                                                 | key exchange                                          | varies                                 | internet                      | info        | outside repo (sandbox image)                           | documented        |
| 7   | `daiv_sandbox/browser.py:338`                                             | SHA-256 integrity check of the uploaded extension archive                                                                                             | hash                                                  | n/a                                    | n/a                           | none        | leave (SHA-256 is fine)                                | n/a               |
| 8   | `daiv_sandbox/egress/policy.py:258`, `daiv_sandbox/egress/manager.py:269` | SHA-256 config fingerprints in logs                                                                                                                   | hash (non-security)                                   | n/a                                    | n/a                           | none        | leave                                                  | n/a               |
| 9   | `browser/launch.py:73`                                                    | SHA-256 → Chromium extension ID                                                                                                                       | hash (fixed by Chromium)                              | n/a                                    | n/a                           | none        | leave                                                  | n/a               |
| 10  | `daiv_sandbox/sessions.py:914`, `browser/save_tabs.py:51`                 | `secrets.token_hex`, `os.urandom` for a process marker and WebSocket key/mask                                                                         | randomness                                            | n/a                                    | n/a                           | none        | leave (CSPRNG)                                         | n/a               |
| 11  | `relay/` (Go 1.25)                                                        | Plain TCP relay, no TLS or crypto                                                                                                                     | none                                                  | n/a                                    | n/a                           | none        | leave                                                  | n/a               |

## What changed

| Change                                                    | Where                                            | Notes / rollback                                                                                                                                                                         |
| --------------------------------------------------------- | ------------------------------------------------ | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Service base image bookworm → trixie (same Python 3.14.7) | `Dockerfile:4`, `Dockerfile:32`                  | OpenSSL 3.0.20 → 3.5.x, PQ hybrid by default. User and group setup checked on trixie (`adduser` only warns that uid 1001 is above `SYS_UID_MAX`). Rollback: revert the two `FROM` lines. |
| Changelog entry                                           | `CHANGELOG.md` (Unreleased → Changed)            |                                                                                                                                                                                          |
| Quantum-safe rules for agents                             | `AGENTS.md` (end, "Cryptography (quantum-safe)") |                                                                                                                                                                                          |

Tests: 711 unit tests passed before and after (`pytest tests/unit_tests`). No Python code changed. The
integration suite and a full `docker build` were not run here. `.github/workflows/docker.yml` builds the image
on pull requests.

Handshake checks, run locally against an `openssl s_server` (OpenSSL 3.5.7) on a throwaway Docker network:

| Client                                                                                       | Groups offered                       |
| -------------------------------------------------------------------------------------------- | ------------------------------------ |
| `python:3.14.7-slim-bookworm` (old service base)                                             | `x25519:secp256r1:x448:…`, no ML-KEM |
| `python:3.14-slim-trixie` (new service base)                                                 | `X25519MLKEM768:x25519:secp256r1:…`  |
| `ghcr.io/srtab/daiv-sandbox-egress:0.6.0`, upstream leg (classical client on the other side) | `X25519MLKEM768:x25519:secp256r1:…`  |

## Still classical, and why

| What                              | Where                               | Why                                                                                                                                                                                                                                                                                    | Unblocked by                                          |
| --------------------------------- | ----------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------- |
| Egress MITM CA (RSA-4096)         | operator-generated, `README.md:428` | mitmproxy signs leaf certs with cryptography's X.509 builder (no ML-DSA in 45.x). Sandbox clients (curl, git, Python, Node), NSS and Chromium don't verify ML-DSA certificate chains. Authentication isn't exposed to harvest-now-decrypt-later, and trust is confined to the sandbox. | ML-DSA X.509 in mitmproxy and the clients' TLS stacks |
| mitmproxy leaf certificates (RSA) | mitmproxy runtime                   | Same as above                                                                                                                                                                                                                                                                          | Same as above                                         |

There are no `TODO(pqc)` markers in the code: nothing in the repo does app-level crypto.

## Outside the repo

| System                                                              | Current                                         | Needed                                                                                                              | Owner                     | How to check                                 |
| ------------------------------------------------------------------- | ----------------------------------------------- | ------------------------------------------------------------------------------------------------------------------- | ------------------------- | -------------------------------------------- |
| TLS terminator in front of the API (reverse proxy / ingress)        | unknown                                         | offer `X25519MLKEM768` first, keep `X25519` (OpenSSL 3.5+ / current nginx, Caddy, Envoy, Traefik)                   | deployment                | `check_tls.sh <api-host>:443` from the skill |
| DAIV client (`ghcr.io/srtab/daiv:main`)                             | Debian 12 (bookworm), OpenSSL 3.0.20, no ML-KEM | move its base image to trixie / OpenSSL 3.5 so calls to the sandbox API (which carry egress credentials) are hybrid | daiv repo                 | same as above, with DAIV as the client       |
| Docker daemon, if reached over TCP+TLS rather than the local socket | depends on the daemon                           | Go 1.24+ daemon (PQ by default); the service side is covered by this change                                         | deployment                |                                              |
| Sandbox base images used for sessions                               | user-chosen                                     | for tunnelled hosts the sandbox's own TLS client negotiates upstream; OpenSSL 3.5+ images (e.g. trixie) get PQ      | DAIV users / repo configs |                                              |
| Sentry ingest                                                       | sentry.io / self-hosted                         | server must accept `X25519MLKEM768` (the client side is covered by this change)                                     | Sentry                    | `check_tls.sh <ingest-host>`                 |

## Key rotation steps

None needed. No real key is quantum-vulnerable in a way that requires rotation now. When ML-DSA certificates
become verifiable by sandbox clients, regenerate the egress CA (`README.md:424`) with an ML-DSA key, roll it out
by updating `DAIV_SANDBOX_EGRESS_CA_CERT_FILE` / `DAIV_SANDBOX_EGRESS_CA_KEY_FILE`, and recreate sessions
(each sandbox gets the CA at creation).

## Data migration

None. The service keeps no encrypted data.

## Next steps

1. Build and smoke-test the trixie service image: the PR's `docker.yml` run, then the integration suite with
   Docker (`make test`).
2. Move the DAIV client image to trixie / OpenSSL 3.5 (daiv repo).
3. Confirm the API's TLS terminator negotiates `X25519MLKEM768` (`check_tls.sh`).
4. When bumping mitmproxy (`egress_proxy/Dockerfile:3`), keep its OpenSSL at 3.5+ and don't set
   `tls_ecdh_curve_server`.

## References

- FIPS 203 (ML-KEM), FIPS 204 (ML-DSA), FIPS 205 (SLH-DSA)
- NIST IR 8547: deprecate quantum-vulnerable 112-bit public-key algorithms after 2030, disallow after 2035
- NSA PP-26-4956 (2 Dec 2026), _Immediate Actions to Push Toward Post-Quantum_
- OpenSSL 3.5 default TLS groups (`X25519MLKEM768` first)
