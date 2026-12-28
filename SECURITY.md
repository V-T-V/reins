# Security Policy

## Scope

This policy covers the reins repository (relay, agent, CLI, SDK, protocol, web console). It applies to all released binaries and the default branch.

## Reporting a vulnerability

**Do not open a public GitHub issue for security vulnerabilities.**

- Email: 1207565967@qq.com *(与 git 提交作者邮箱一致;如需专用安全邮箱请替换)*
- Include: affected version/tag, reproduction steps (PoC), impact assessment, and any relevant logs.
- Please withhold public disclosure until the fix is released.

**Response timeline:**

| Step | Target |
|---|---|
| Acknowledgment | within 72 hours |
| Triage & severity assessment | within 7 days |
| Fix release (critical) | within 14 days if feasible |
| Fix release (others) | next monthly release |
| Public advisory | with the release, crediting the reporter unless anonymous reporting is requested |

## Supported versions

Only the latest tagged release receives security fixes.

## Verification of release artifacts

Every release publishes a `SHA256SUMS` file. Verify before deploying:

```powershell
# Windows
Get-FileHash .\reins-agent-windows-amd64.exe -Algorithm SHA256
```

```bash
# Linux/macOS
sha256sum -c SHA256SUMS
```

Binaries are built by GitHub Actions from the tagged commit (`.github/workflows/release.yml`); build provenance is recorded by the workflow run. Prefer building from source if your threat model requires it — the project is pure Go with no C dependencies.

## Security architecture summary

- Agents connect **outbound only** (reverse WebSocket); no inbound ports are required on managed hosts.
- Optional **mTLS** with a built-in CA; per-device client certificates; CRL-based revocation (`POST /api/agents/revoke`).
- **A credential always maps to one server-side identity.** The Relay compares only the secret; the tenant and role come from the Relay's own configuration entry, never from what the caller claims (see [Credentials](#credentials-and-identity)).
- **Object-level tenant isolation.** Every agent ID is bound the first time it registers — to the tenant whose credential registered it, or to an admin-domain class (global admin credential / deployment token / certificate-only) — and the binding is persisted. Agents, tasks, batches, DAGs, cron rules, scripts, secrets, audit records and the live event stream are scoped to that ownership on read, write and subscribe paths. Writes keyed by a caller-chosen ID (cancelling or resubmitting a task, agent result frames) are checked against the stored record, not against what the request says.
- **Roles are enforced, not advisory.** `viewer` is read-only by default-deny and cannot connect to the agent channel at all; admin-only operations (revocation, power, self-update, secret management, enrollment tokens) cannot be reached through side endpoints — the power/update gate applies to every path that creates a task (single, sync/async batch, DAG nodes, cron, streaming, script library).
- Command policy enforced on both Relay and Agent (including offline-queued tasks — a blacklisted command targeted at an offline agent is rejected at submission with 403, never queued for later delivery). The script library passes through the same policy.
- Append-only **hash-chained audit log** with SIEM export (CEF/Syslog/JSON) and session recording (asciinema v2). The chain continues across Relay restarts. See [Known limits](#known-limits) for what it cannot detect.
- Secrets are a short-lived store (`POST`/`GET`/`DELETE /api/secrets`) with TTL and one-time semantics, scoped to the creator's tenant; secret values are never written to the audit log. Tasks do **not** resolve secret references — there is no `secret_ref` substitution anywhere in Relay or Agent.
- **Agent-reported data is treated as untrusted input.** At registration the Relay reduces every self-reported field: capabilities are dropped unless they are known names, display strings are stripped of control and format characters and length-capped, tags are capped, and direct-transfer addresses must be a valid `host:port`. The web console escapes every dynamic interpolation (agent-supplied result fields, capabilities, progress, error text returned by target machines), renders images only from inline bitmap `data:` URLs, and re-attaches its event listeners on every SSE reconnect.
- **`/install.ps1` treats the request as untrusted.** The server URL, relay URL and deployment token are baked into single-quoted literals — nothing in them is expanded on the target machine — and unless `-external-url` is set the request's `Host` header must consist only of domain / IP / port characters; anything else is a 400. `GET /api/bootstrap` validates `?host=` and `?port=` the same way.
- **File paths are checked on the real path.** The agent's path policy resolves the nearest existing ancestor of the target before applying the denylist and the allowed roots, so a symlinked or junctioned parent directory cannot route a new upload outside the allowed roots; a path that cannot be resolved is rejected.
- **Transfer digests are validated at both ends.** The Relay rejects a `?sha256=` that is not 64 hex characters before any data reaches the agent; the agent never indexes a digest at a fixed offset and discards a leftover `.part` that is larger than the declared size instead of completing it.
- **The streaming endpoint leaves the same audit trail.** `POST /api/tasks/stream` writes audit entries, counts policy blocks and fires webhooks exactly like `POST /api/tasks`, and queues tasks for offline agents the same way.

## Trust model

**One Relay is one trust domain.** Whoever operates the Relay (holds its configuration and data directory) is trusted for everything on it. Tenant isolation keeps *credentialed users* of a shared Relay apart from each other; it is not a hard boundary between mutually untrusting parties. To separate customers, departments with different clearance levels, or production from everything else, **deploy separate Relays**.

### Credentials and identity

The Relay's `-token` (or `REINS_RELAY_TOKEN`) holds one credential or a comma-separated list:

| Form | Meaning |
|---|---|
| `secret` (no comma in the setting) | a single global **admin** credential — the legacy format, unchanged |
| `tenant:role:secret` (no comma in the setting) | a single credential bound to that tenant and role |
| `:admin:s1,acme:operator:s2,globex:viewer:s3` | a list. **Every entry must be written in full**; the global admin entry is `:admin:secret` |

- The secret is the only thing that authenticates. Callers may present `s2`, `acme:operator:s2` or even `victim:admin:s2` — the identity is always the Relay's entry for `s2` (here `acme` / `operator`). Dropping or forging the prefix grants nothing.
- Listing a bare secret among comma-separated entries is rejected at startup: it is indistinguishable from a legacy single token that happens to contain a comma being split in two.
- Also rejected at startup: an **empty secret** (`:admin:` — presented as `x:y:` its secret segment is empty too and would compare equal to every such presentation), a **tenant-less `operator`/`viewer`** (`:operator:s` — object filtering is by tenant, so a tenant-less role of any kind would act across all tenants), a secret that **contains `:`** inside a list (it could never be presented bare), a secret containing whitespace or control characters, and a duplicate secret. The startup error names the offending entry by label (`acme:operator:***`) and never prints a secret.
- Configuration is validated before the Relay starts listening: `-mtls` without `-tls-cert`/`-tls-key` is refused instead of silently falling back to plain HTTP.
- Organizations for every tenant in the list are provisioned at startup. To remove a tenant, remove its credential and restart. (There is currently no runtime API for disabling an organization; `SetOrgEnabled` exists in the tenant manager but is not exposed over HTTP.)
- Bearer header and the same-origin `reins_token` cookie go through the same authentication and the same authorization. There is no client that yields a different role for the same credential.

### Roles

| Role | Can | Cannot |
|---|---|---|
| global `admin` (bare secret or `:admin:s`) | everything | — |
| tenant admin (`tenant:admin:s`) | every admin action **within its own tenant's objects**; read tenant-scoped secrets | touch other tenants' agents/tasks/secrets; write the Relay-wide update repository (`POST /api/updates/upload`); enumerate or remove agent bindings |
| `operator` | run tasks, shells, transfers, tunnels, scripts, cron, DAG/batch; read secrets scoped to its tenant | revoke agents, power operations, self-update, manage secrets, mint enrollment tokens, unbind agents |
| `viewer` | read-only endpoints; submit `monitor` tasks | everything else, by default-deny (a new endpoint is invisible to `viewer` until explicitly allow-listed). A `viewer` credential is refused at the `/agent` WebSocket handshake — registering an agent, reporting results and pushing terminal output are all writes. |

`sysinfo`, `service` and `proc` in the CLI are wrappers over PowerShell tasks, so they are not available to `viewer`: the Relay cannot tell "list services" from an arbitrary command.

### Agent ownership

- Every agent ID is bound the **first time it registers** and the binding is persisted (`agent_tenants`), as soon as the configuration contains at least one tenant credential. A single-admin deployment writes no bindings (behaviour unchanged). Tags an agent reports about itself (including a `tenant` tag) are display data and never authorize anything.
- A connection may register an ID only if its identity equals the binding: the same tenant for tenant credentials; the same credential class for the admin domain (an ID registered by the global admin credential cannot be taken over by the deployment token, and vice versa). A tenant credential cannot claim an ID that is already registered in the admin domain.
- The **global admin credential is not bound** — but it cannot displace a non-admin connection that is currently online for that ID, and registering a tenant's agent while it is offline does not change ownership: the tenant still sees and addresses its agent.
- Result frames (`task_result`, `task_ack`, `task_nack`, `task_progress`) are accepted only for tasks whose stored target is the reporting connection's agent. Heartbeats apply only to the registered agent. Frames sent before `register` are dropped.
- Data-plane connections (`/agent?data=N`) must present the same credential class and tenant as the agent's main connection; otherwise they are not attached to the agent's transfer pool.
- Tasks queued for an offline agent are only ever dispatched over a connection of the same tenant (enforced centrally in the dispatch path).
- Bindings have a management exit for the global admin: `GET /api/agents/bindings` lists them, `POST /api/agents/unbind` removes one (the ID is then "never seen" again and the next registration re-binds it).
- In mTLS mode the certificate authenticates the agent ID; the tenant still comes from a credential presented alongside it (certificates carry no tenant). A certificate-only registration binds the ID to the certificate-only class.

### Deployment token (`-install-token`)

`/install.ps1` is served without authentication and embeds this token, so **treat it as public**. It can:

- register **new** agent IDs (they land in the admin domain, bound to the deployment-token class), and reconnect agents it registered before, and
- answer "is agent X online" for one ID at a time (`GET /api/agents?agent_id=X`) — nothing more: no listing, no hostnames, tags or capabilities.

It reaches no other endpoint, cannot register an ID bound to another class or tenant, and cannot attach itself to another agent's transfer pool. Enable it for a deployment window and rotate it; on internet-facing Relays prefer mTLS enrollment.

The served script puts the server URL, relay URL and this token into single-quoted string literals, so a token containing `$` reaches the target machine unchanged (in a double-quoted literal PowerShell would expand it, and the installed agent would authenticate with a different token than the one issued). With `-external-url` unset, the request's `Host` header is baked only if it consists of domain / IP / port characters — behind a reverse proxy that rewrites `Host`, set `-external-url`.

### Other surfaces

- `/metrics` accepts the dedicated `-metrics-token` or the global admin credential; tenant credentials cannot scrape Relay-wide metrics.
- `GET /api/bootstrap` echoes only the caller's own credential. It never returns the credential list.
- Startup and structured logs never contain credentials: the configuration type redacts itself for `slog`, the startup banner prints no fragment of the token, and startup errors about invalid credentials print labels only. (`-h` still prints defaults taken from environment variables — do not put real credentials in the environment of a shell you log.)
- Update packages: `version` is restricted to `[A-Za-z0-9._-]` on upload and download, so an update can no longer be written to or read from outside the repository directory; uploading requires the **global** admin credential.
- Update downloads carry the agent's own credential, so the download address is never taken from whoever triggers the update: with `-external-url` unset, the `download_url` of a download-mode update task is derived from the address **that agent's own connection** used (scheme plus its `Host`, restricted to domain / IP / port characters; otherwise the task falls back to inline). The triggering request's `Host` / `X-Forwarded-Host` / `X-Forwarded-Proto` are not used. The agent applies the same rule on its side: it sends its credential only to the origin of its configured `relay_url`, and fetches the package from that origin even when a task points somewhere else. (Earlier builds derived the address from the triggering request and the agent followed it.)

## Known limits

These are deliberate or documented trade-offs, not oversights:

- **Not a hard multi-tenant boundary.** All tenants on a Relay share one process, one command policy, one update repository (writes are global-admin only) and Relay-wide aggregate counters. The Relay operator can do anything. Use separate Relays for hard separation.
- **Non-mTLS mode:** the credential on each agent *is* that agent's identity. Anyone holding a credential that is valid on the Relay can register agents within its scope.
- **Deployment token = public registration** for new agent IDs in non-mTLS mode (see above).
- **`-mtls` requires the Relay to terminate TLS itself.** Do not put a TLS-terminating reverse proxy in front of an `-mtls` Relay; client certificates must reach the Relay.
- **Offline-queued tasks have no expiry.** They run when the agent reconnects — possibly much later. Cancel them explicitly if that is not what you want.
- **Upgrade window.** An agent that was registered before tenant bindings existed stays unbound until it reconnects once; until then a tenant credential can still register that ID. Admin-domain agents get their binding on their first reconnect after the upgrade.
- **The audit chain has no external anchor.** It detects edits to a record, deletion/insertion/reordering in the middle of the file, truncation without a restart and a torn tail. It cannot detect: the tail being cut and the Relay restarted, a forged self-consistent tail written before a restart, or the whole file being replaced or rolled back. Export the latest hash to a system you trust separately.
- **IDs are not secrets.** Agent IDs are `agent-<hostname>-<8 hex>` and task IDs are chosen by clients (the CLI and SDK derive them from timestamps). Authorization never depends on keeping an ID unknown — it is checked against stored ownership — but IDs do show up in listings, audit records and events visible to the same tenant.
- **Events.** Tenant subscribers only receive events for agents bound to their tenant; events without an agent ID are not delivered to tenants (the Relay no longer produces any in normal operation).
- **Not exposed over HTTP yet:** disabling an organization at runtime (`SetOrgEnabled` exists but has no endpoint). To stop a tenant, remove its credential and restart.
- **Readable by every authenticated identity, including `viewer`:** the update repository listing and download endpoints (`GET /api/updates`, `/latest`, `/download`), `/api/version`, `/api/tools` and Relay-wide aggregate counters in `/api/metrics` and `/healthz` (only `agents_online` / `agents` are per-tenant).
- **Request bodies are capped, not rate-limited.** Every JSON endpoint refuses a body over its limit before decoding it (1 MiB for small requests, 17 MiB for the task endpoints, 64 MiB for `/api/dag`, 64 KiB for `/api/enroll` and `/api/renew`; 413 plus an audit record `request_oversized`). A body at the limit still costs about four times the limit in Relay memory while it is decoded. A body that stalls mid-send is cut off: at most 30 seconds may pass between two reads (408, connection closed; slow-but-steady senders are unaffected), and the same bound covers net/http's own drain step, so even a request answered before its body is read (401/404/413) is delivered within 30 seconds of the body stalling. Update packages are capped at 512 MiB. A client that sends one byte every 29 seconds can still hold a connection for a long time — the deadline is per-gap, not per-body; a total-body deadline is left to the owner. The same bounds apply to the Agent's own HTTP listeners (the `/xfer/*` direct-transfer endpoints and the local metrics endpoint): a stalled body is cut off after 30 seconds idle, partial uploads are kept for resume, and probe/begin keep their whole-body 15-second cap. The direct listener is TLS with a self-signed certificate; the authorized-stall case requires holding a data_token. The limits and timeouts are constants, not settings. Tunnel data streams under its own 30-minute cap and is not covered; update-package uploads stream to disk under the idle deadline and the 512 MiB cap.
- **Debug surfaces:** `-debug-pprof` serves pprof without authentication; `-h` prints flag defaults taken from environment variables.
- **Windows:** tenant IDs are case-sensitive but NTFS directories are not, so tenants `Acme` and `acme` would share a script-library namespace. Use lowercase tenant IDs.
- The default command blacklist is best-effort — strict environments should enable allow-only mode (`-policy-allow` on the relay, `policy_allow` in agent config). See [README.zh-CN.md](./README.zh-CN.md#安全与负责任使用).
- **Command quoting in the remaining operations commands.** `service`, `proc`, `net`, `logs`, `find`, `snapshot`, `watch`, `tag` and `sync` interpolate their arguments into PowerShell / shell single-quoted strings; an argument containing a single quote breaks the remote script. This is a robustness defect rather than a privilege boundary — the caller is already authorized to run arbitrary commands on that agent. `config set` was fixed (it also reported success when the remote step failed); for the other commands the quoting is known to be wrong, and whether each one reports the failure honestly has not been checked.
- **The web console has no Content Security Policy**, and `index.html` keeps static inline event handlers. All dynamic data is escaped and guarded by `relay/testdata/console_harness.js`; a CSP would add defence in depth but needs the inline handlers removed first.
- **Agent self-reported fields are reduced, not verified.** Hostname, OS, version and tags are display data supplied by the agent; the Relay strips control characters and caps their length but cannot confirm they are true.

## Responsible use

reins is intended for managing machines you own or are contractually authorized to manage. Building stealth, anti-detection, or anonymous-access functionality into this project will not be accepted.
