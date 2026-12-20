# Nodovi agent ↔ relay protocol — v1 (Phase 0)

Transport: one WebSocket per node, **dialed outbound by the agent** to
`wss://<relay>/agent/connect`. The agent authenticates in the HTTP upgrade
(`Authorization: Bearer <node token>`, `X-Nodovi-Node: <node id>`,
`X-Nodovi-Proto: 1`); credentials never appear in frames or URLs.

All frames are UTF-8 JSON text messages with a `type` field. Requests are
multiplexed by `rid` (relay-generated, opaque). Go types: `agent/internal/proto`.
TypeScript types: `relay/src/proto.ts`. Keep both in sync (a JSON Schema
with generated types is a Phase 1 task); bump `PROTO_VERSION` on any
breaking change.

| type      | dir | fields | notes |
|-----------|-----|--------|-------|
| `hello`   | A→R | `v, agent_version, backend{kind, version?}, max_concurrency, hw?{os, arch, hostname, gpu}, enc_key?` | first frame after upgrade; `hw` is display-only; `enc_key` is the machine's public key for provider-key delivery |
| `welcome` | R→A | `v, session_id, max_concurrency, max_body_bytes` | relay's effective limits (min of both sides) |
| `advert`  | A→R | `models[{id, loaded, state?}], mcp?[server], control?["models"]` | sent on connect and **only on change** (plus ≤1/min refresh) |
| `req`     | R→A | `rid, op, body, stream, deadline_ms, alias` | `op` ∈ allowlist (`chat.completions`); `body` is the OpenAI JSON body with `model` already rewritten to the upstream model; the agent rewrites `model` in responses back to `alias` |
| `start`   | A→R | `rid, status, content_type` | sent once the backend answered 2xx; first byte will follow |
| `chunk`   | A→R | `rid, seq, data` | raw backend bytes (UTF-8 text); agent batches every ≤50 ms |
| `end`     | A→R | `rid, usage?, timings{total_ms, ttft_ms?}` | stream complete |
| `error`   | A→R | `rid, code, message, status, retryable, started` | `started=true` ⇒ bytes already sent; caller stream is terminated, **never replayed** |
| `cancel`  | R→A | `rid` | caller disconnected / deadline; agent aborts the backend request |
| `drain`   | A→R | — | agent stopping: finish in-flight, accept nothing new |
| `keys.get` | A→R | — | asks for the provider keys assigned to this machine; sent after `welcome` and every 5 min; relay answers at most once per 20 s |
| `keys`    | R→A | `keys[{id, provider, label, base_url?, envelope}]` | the full current set (keys missing from it are no longer assigned); `envelope` opens only with this machine's private key |

Liveness: **WebSocket protocol pings from the agent** (free on Cloudflare and do
not wake a hibernated Durable Object). No application-level heartbeat frames.

Error codes: `backend_unavailable` (503), `backend_error` (502, upstream 5xx),
`bad_request` (400, upstream 4xx), `timeout` (504), `overloaded` (429),
`op_not_allowed` (400), `policy_denied` (403, owner's local veto), `cancelled`.

Limits (Phase 0 defaults): body ≤ 1 MiB, frame ≤ 1 MiB, deadline ≤ 300 s,
max_concurrency default 1 (consumer GPU).

Phase 0 gaps (tracked for Phase 1): relay-signed `req` envelopes (HMAC/Ed25519 over
rid+ts+body hash, 30 s skew), signed `config` frames, binary chunk frames.

## MCP tunnelling (`op: "mcp.rpc"`)

`advert.mcp` lists the MCP servers the machine's policy file exposes
(`mcp_servers.<name>.expose.tools`). The relay sends a `req` with
`op: "mcp.rpc"`, `stream: false` and
`body: {server, method, params}`; `method` is only `tools/list` or
`tools/call` (the relay answers `initialize` and `ping` itself). The agent
re-checks exposure, calls the server over a pooled connection, and always
answers `start` (200, `application/json`) with a body of `{"result": …}` or
`{"error": {"code", "message"}}` split into chunks on UTF-8 boundaries.
`tools/list` is filtered to exposed tools; calling any other tool returns
JSON-RPC error -32602. Results over 1 MiB are an error. Unknown or unexposed
server → `error` with code `mcp_server_not_found` (404). MCP requests have
their own limit of 16 in flight per machine and don't use model slots.
Arguments and results are never logged; usage records `mcp:<server>/<tool>`.

## Remote model control (`op: "model.load"` / `"model.unload"`)

Fleet management. `body: {model}`, `stream: false`. Allowed only when the
owner's policy file sets `"remote_model_control": true` **and** the backend
supports it (llama-server in router mode, detected from per-model `status` in
`/v1/models`); the agent then advertises `control: ["models"]` and each model's
router `state` (`loaded`, `loading`, `unloaded`, `sleeping`, `failed`,
`downloading`). The model id must be in the backend's own list and pass
`allowed_models`; loading also needs the machine to be serving (not paused or in
quiet hours). The agent calls `POST /models/load` or `/models/unload`, answers
`start` 200 + `{"ok":true}`, then polls the model list every 2 s for 2 minutes so
the new state is advertised quickly. Errors: `policy_denied` (403, opt-in off or
model not allowed), `op_not_allowed` (400, backend can't), `model_not_found`
(404), `overloaded` (429, at most 2 changes at once), `backend_error` (502).
These requests don't use model slots and record no usage.

## Provider-key delivery (`keys.get` / `keys`)

An organization's provider keys (Anthropic, OpenAI, OpenRouter, ...) reach
only the machines an admin assigns them to, directly or by tag.

- The agent makes an X25519 key pair at enrollment (or on first start after
  upgrading) and keeps the private half in its credentials file. The public
  half goes in the enrollment request and in every `hello`.
- The dashboard server holds `PROVIDER_KEYS_SECRET`, decrypts the stored key
  and seals it per machine:
  `x1.<ephemeral pub>.<nonce>.<AES-256-GCM ciphertext+tag>` (base64url), AES key =
  HKDF-SHA256(X25519(ephemeral, machine), salt = ephemeral pub ‖ machine pub,
  info = `nodovi provider key x1`), additional data =
  `nodovi-pk|x1|<node id>|<key id>`. Implementations: `web/lib/node-seal.ts`,
  `agent/internal/keybox`.
- The relay reads envelopes with `relay_node_provider_keys` (only keys still
  assigned to that machine, sealed to its current public key) and never sees
  a usable key. TLS protects the tunnel; the envelope is what keeps the relay
  blind.
- The agent keeps opened keys in memory only and uses one only where the
  machine's policy names it (`"nodovi_key": "<label>"`).

## Deprovisioning (`deprovisioned`)

When a machine is removed (by its owner or Nodovi staff), or its organization
is suspended or scheduled for deletion, the relay sends one final frame and
closes the connection with code 4003:

```json
{"type": "deprovisioned", "reason": "removed", "message": "This machine was removed from its Nodovi organization, so it was disconnected."}
```

`reason` is `removed`, `org_suspended`, `org_deleted` or `deleted`. Reconnects are then
refused with `{"error": {"code": "machine_deprovisioned", "reason": "…"}}`
(HTTP 401 for `removed`, 403 otherwise). The agent logs the message, stops its
reconnect loop (`removed`: until restarted; the organization reasons: one try
every 15 minutes, in case it's restored) and shows the notice in
`nodovi status` and the local panel. For those reasons it is a notice only:
nothing runs on the machine because of it.

`deleted` (an owner deleted a disabled machine in the dashboard) is the one
exception: the agent runs its own built-in uninstall (`nodovi uninstall
--keep-models`) and exits. It's a fixed action, never a command from the
cloud, and the machine's owner can turn it off in the local policy file with
`"remote_uninstall": false` (the agent then just stops, like `removed`).

## Enrollment (HTTP, before the WebSocket exists)

Device-code flow used by `nodovi up`. Both endpoints are unauthenticated and
rate limited per IP; the device code is a secret held only by the agent.

| Step | Call | Response |
|---|---|---|
| 1 | `POST /agent/enroll/start` `{hostname?, os?, arch?, version?, enc_key?}` | `{device_code, user_code, expires_at, verification_uri, verification_uri_complete, interval}` |
| 2 | User enters `user_code` at `verification_uri` (dashboard → `approve_enrollment`) | — |
| 3 | `POST /agent/enroll/poll` `{device_code}` every `interval` s | `{status: "pending" \| "expired"}` or, exactly once, `{status: "approved", node_id, node_token}` |

Codes expire after 15 minutes and are single use. The agent stores
`{api_url, node_id, node_token, enc_key}` in `<config dir>/nodovi/credentials.json`
(mode 0600) and derives the WebSocket URL as `wss://<api host>/agent/connect`.

## Node status and usage (relay → control plane)

- The NodeSession reports `online` on `hello` and on advert changes (and at most
  every 5 min on the agent's periodic refresh, to keep `last_seen_at` fresh),
  and `offline` when the last socket closes. The dashboard treats `online` rows
  not refreshed for 25 min as offline.
- Every request produces exactly one usage event (success, error, timeout,
  cancel or rejection), metadata only. Events are batched per node and flushed
  every 30 s or 100 events via `relay_record_usage`.
