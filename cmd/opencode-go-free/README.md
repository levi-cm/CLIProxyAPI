# OpenCode Go Free

This Linux gateway is a separate Go executable in the CLIProxyAPI repository.
It reuses the router's protocol translators and calls OpenCode Go directly.
It runs independently of the main router and has no access to the router's
configuration or account state in the example sandbox.

Tailscale Serve handles HTTPS on the existing node and forwards requests to
a private Unix socket. The example client base URL is
`https://<hostname>.<tailnet>.ts.net:8444/v1`. The process opens no TCP
listener and needs no additional Tailscale login or Docker container.

## Client contract

Send `Authorization: Bearer <client key>` on every request. Supply a descriptive
User-Agent and a stable X-Opencode-Session for each conversation, or a supported
native client session header. Keep the upstream key on the gateway host.

| Method and path | Behavior |
| --- | --- |
| GET /v1/models | Exact Go IDs, supported_endpoints, training, zdr and limited_regions flags, reasoning levels |
| POST /v1/chat/completions | Chat Completions for every eligible model, including SSE |
| POST /v1/responses | Responses for every eligible model, including SSE |

### Compatibility for Hermes and other OpenAI clients

Use Chat Completions with the advertised models in a single custom provider.
The gateway adds **no system prompt**. It preserves client instructions and
uses the model's native endpoint where possible. For the other endpoint it
converts the request, response, function tools and streaming events in the
same process. Send full conversation history for translation. Responses
storage and previous_response_id require native Responses support. Multiple
choices require native Chat Completions. This interface does not implement
Anthropic Messages, WebSockets or provider-hosted tools.

OpenCode rejects requests missing X-Opencode-Session. A client-supplied
session header takes priority. For a custom Hermes entry, the optional
setting `session_affinity_header: X-Opencode-Session` lets supported versions
send a conversation-specific value. Without a session identifier, the
gateway derives an opaque cache hint from the prompt cache key or first
user input, or generates a single-use ID when neither is available. Identical
openings can share a cache hint. It never grants access or recovers history.

### Reasoning levels

Discovery copies tool and reasoning support from the live Go catalog, in
OpenCode's shape (`capabilities.reasoning.effort` and `default`) and in
OpenRouter's (`supported_parameters`, `reasoning.supported_efforts` and
`default_effort`). Levels are never guessed. A model that publishes none, such
as Iceman on 2026-12-23, advertises reasoning without a level list. Some models
accept unpublished levels without an error, so HTTP 200 does not prove support.

Set the level with `reasoning_effort` or `reasoning: {"effort": ...}`. On native
Chat Completions routes the gateway sends the object form as `reasoning_effort`,
because Beam rejects the object. Other fields of the object are dropped there.

### Retired model fallback

Only a model previously observed as eligible in an authenticated Go catalog
can trigger fallback. The example service persists this history across
restarts in `fallback/state/free-models.json` using `-history`. The 0600 file
contains only model IDs and the training and zero-retention flags. Without a
file, history is process-local. Models removed before the first observation
remain unknown.

A fresh catalog must omit the requested ID entirely. Misspellings,
repricing, incomplete metadata, ordinary endpoint errors, cooldowns and
rate limits do not redirect a request. An explicit provider model-removal
404 or 410 may cause a catalog refresh and one retry on a replacement before
any response bytes are sent. There is no replay of a partial stream.

Any available Go ∞ model can replace a retired one, including contributor
models that permit training. The warning flags a new training permission
or a loss of zero retention. The gateway prefers the client's native protocol, then
no training, then zero retention, then alphabetical ID. A restored model
immediately regains priority. No suitable replacement returns 503.
Requests tied to a previous response ID, an item reference or opaque
reasoning return 409 on retirement. Send a portable history instead.

On fallback, the response headers `X-OpenCode-Requested-Model`,
`X-OpenCode-Served-Model` and `X-OpenCode-Warning` identify the change. The
gateway logs the two public model IDs. Ordinary assistant text includes a
warning after generation, including for SSE. Tool arguments and explicitly
structured output are untouched. For machine-readable output, set
`response_format` (Chat Completions) or `text.format` (Responses) explicitly.

### Model eligibility

The [Go page](https://opencode.ai/go) and public catalog on 2026-12-17 agreed on
Beam Contributor and Iceman Contributor Free (Chat Completions, training allowed)
and SubQ Savant 1.4 Free (Responses, no training, possible misuse review).
These promotions can change. Region and workspace restrictions apply. None of
these three advertised zero data retention.

Every minute the gateway requests the [Go inference catalog](https://opencode.ai/docs/console/api/models/)
with its upstream credential. It requires a chat model, an explicitly present
`go.monthly_usage: null`, zero input and output prices, no positive or unknown
price components, explicit privacy flags, and a supported API at the pinned Go
base URL. Null currently corresponds to ∞ in the Go table. Revalidate this
interpretation if the provider changes its schema. A name ending in `-free` is
neither required nor sufficient.

Discovery and direct requests use the same snapshot. Invalid discovery or a
snapshot aged two minutes returns 503. A valid empty catalog returns an empty
list. Unknown, metered or cooling IDs return 404. Unsupported protocol or
request options return 400. A 403, 404, 410 or 429 from inference temporarily
hides that model, honoring Retry-After or defaulting to one minute. Upstream
401/402 invalidates discovery. There is no redirect or paid fallback route. Existing admitted streams continue through catalog changes.

**Billing.** Only eligible IDs go to the Go endpoint. Check the workspace
[Use balance](https://opencode.ai/docs/console/go/) setting separately.
The usage endpoint does not expose it. Provider pricing can change between
refresh and inference.

Limits are four concurrent inference requests, 4 MiB of JSON per request and
256 client-executed function tools. Unknown top-level parameters, alternate
routes, hosted tools, compressed request bodies and WebSocket upgrades are
rejected. Native streams pass through directly.
Converted streams emit incremental events. Translation may accumulate text or
tool arguments for the final Responses event. Individual converted events
and non-streamed converted replies are capped at 8 MiB.
No prompts, keys, or upstream error bodies are logged.

## Isolated build and test

Run from the repository root with the project Go toolchain and local caches.

```sh
export TMPDIR="$PWD/.tmp"
mkdir -p "$TMPDIR"
./scripts/go-limited.sh test -race ./cmd/opencode-go-free
./scripts/go-limited.sh vet ./cmd/opencode-go-free
./scripts/go-limited.sh build -o "$TMPDIR/opencode-go-free-candidate" ./cmd/opencode-go-free
```

Tests use private temporary sockets and a fixture transport. They require no
real credentials, production router, active Serve endpoint or policy changes.

## Service setup

The [example systemd user unit](opencode-go-free.service.example) uses
Bubblewrap on Linux. Check the system paths for your distribution and replace
`@INSTALL_DIR@` with a private absolute installation path outside the source
and Docker build contexts. Use a short path without spaces to fit the Unix
socket path limit.

1. Create private directories `keys/`, `fallback/bin/`, `fallback/socket/` and
   `fallback/state/` under that directory, owned by the service user with
   mode 0700. Install the binary as `fallback/bin/opencode-go-free`.
2. Store a random client bearer key (at least 32 random bytes encoded in hex)
   in `keys/client.key` and an independent OpenCode Go key with model discovery
   and inference permissions in `keys/upstream.key`. Set both files to 0600.
   Only the client key belongs on client devices. Preserve the private state
   directory across upgrades and run only one writer to it.
3. Save the configured unit as `opencode-go-free.service`, verify it with
   `systemd-analyze --user verify`, then enable and start it in the user
   service manager. Check authenticated discovery through the Unix socket.
4. Review the existing Serve and Funnel configuration and access policy
   before exposing an unused port. For example, with `INSTALL_DIR` set to the
   installation path, use
   `tailscale serve --bg --https=8444 "unix:$INSTALL_DIR/fallback/socket/api.sock"`.
   Keep Funnel off. Confirm the full DNS name works over HTTPS, missing
   credentials return 401, and other services retain their original access.

## Restricting shared users

[Tailscale device sharing](https://tailscale.com/kb/1084/sharing) shares the
existing host with a recipient user. It can cover multiple
devices belonging to that user. The invitation itself does not restrict ports.
For same-tailnet devices use their intended identities directly without sharing.

Before issuing a share, evaluate both grants and legacy ACLs in the owning
tailnet. [Rules are additive](https://tailscale.com/kb/1337/acl-syntax).
An existing wildcard source includes shared users. An allow-all rule, a
matching group, a wildcard destination, or another overlapping grant can
expose other services on the host even with the narrow grant below. Preserve
existing member, tagged machine and router access when scoping broader rules.
If effective rules cannot be verified or safely narrowed, **do not share**.

Illustrative fragment only. Merge into existing policy after review. Replace
the placeholder address with the host's assigned Tailscale address. Cover
its Tailscale IPv6 address too if clients use IPv6. The alias is local to the
policy and does not change DNS. `autogroup:shared` includes all accepted share
recipients with access to this machine. Use explicit recipient selectors where
supported to narrow it further.

```json
{
  "hosts": { "gateway-host": "100.101.102.103" },
  "grants": [
    { "src": ["autogroup:shared"], "dst": ["gateway-host"], "ip": ["tcp:8444"] }
  ]
}
```

Test the effective policy for the recipient before sharing. Only TCP 8444
should be allowed to the host. Include denials for SSH, 443, 8443,
the existing router and management ports, and UDP. Check current authorized
clients still have their original access. Granting access to a shared user
does not bypass the gateway bearer key.
