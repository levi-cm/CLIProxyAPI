# Optional account policy

This module owns provider observations, deadline evaluation, reset-credit
selection and the durable redemption state machine. It imports neither the
proxy config package nor SDK auth/API code. Integration adapters are separate
`account_policy_*.go` files in the SDK and API; see
[the integration map and update procedure](../../docs/account-policy-upstream-updates.md).

## Immediate exhaustion rule

With policy enabled and `automation: auto_expiring`, fresh ordinary **weekly**
exhaustion immediately selects the earliest eligible credit whose expiry is
strictly before the next normal weekly refresh. It requires neither queued work
nor proximity to expiry. A credit with 11 hours remaining is spent now if weekly
allowance is exhausted and normal renewal occurs after that expiry. Credits
expiring at or after normal renewal stay saved. Short-window denial alone does
not establish weekly exhaustion; provider `allowed` is an aggregate scope flag,
not evidence that both windows are exhausted. Explicit permission also prevents
interpreting a rounded displayed 100% as exhaustion.

The expiry-minus-guard safety deadline remains an independent fallback when
covered allowance has already been used but is not exhausted. Nonexpiring
credits are excluded from `auto_expiring`; `auto_all_saved` is a separate explicit
authorization with demand, complete-inventory and saved-credit reserve rules.
`off`/`notify` never automatically redeem. An explicit operator schedule or
selected manual redemption is distinct from automatic mode.

All writes still require verified account/workspace ownership, supported type
and scope, unexpired known credit details, fresh usage and inventory, durable
journal availability, and an idle account reservation. Holds stop automatic
redemption; read-only mode stops provider writes. Unknown expiry, purchased
balances and unsupported classes never become guessed expiring resets.

## Success and recovery

Journal the selected credit and request UUID before submission. Uncertain
responses retain that UUID; read-only discovery can reconcile a consumed credit
and recovered allowance without submitting again. Distinguish `reset`,
`already_redeemed`, `nothing_to_reset` and `no_credit`. Repeated unchanged evidence
must not create new logical operations. Schedules retain their original upstream
owner so credential re-registration cannot redirect an approved write.

After redemption, reread usage and selected inventory, verify allowance recovery
and credit consumption, and publish the new weekly refresh time. The SDK recovery
adapter clears only affected older quota cooldowns and persists repairs before
publishing. Newer failures, authentication blocks and unrelated model cooldowns
survive. Routing evaluates the refreshed snapshot on the next selection; it does
not splice an in-flight stream or move an unsafe conversation continuation.

Use fake clocks in tests. Relevant passive quota events request a coalesced fresh
provider observation; successful requests that merely advance SDK result
generation must not trigger per-request discovery polling. Native lifecycle
continues independently of the browser. No live provider writes are needed to
run the regression suite.

## State and rollout

Use one protected local state directory and writer instance. Journal locking
fails closed on unsupported platforms. Disable the policy and automation in YAML
for rollback, retaining credentials and pending operation state. YAML disabled/
off is the restart authorization ceiling for persisted operator settings.
Malformed contract/identity failures inhibit automatic writes while preserving
uncertain operations for read reconciliation; repair the provider contract and
review pending state before explicitly restoring write authority.

Deployment, tailnet/operator boundaries and staged activation are documented in
[the deployment guide](../../docs/account-policy-deployment.md). Production
services and remote-device ACL verification are operator provisioning tasks, not
claims made by the fixture tests.

## Credit balance spending

`credit-spending` is separate from saved reset credits. The Codex usage response
reports an account credit balance (`credits.balance`, a decimal string). Upstream
draws that balance only after the account's included allowance is exhausted;
there is no request option to spend credits earlier.

When enabled, an account whose ordinary allowance is exhausted stays eligible
while its balance is fresh (`max-balance-age-seconds`) and above
`floor-credits + margin-credits`. Fresh, eligible Codex allowance takes priority
regardless of its renewal time. Held and excluded accounts, authentication or
identity failures, spend controls, model-specific limits, and stale or unknown
balances cannot authorize credit spending.

The floor is never spent automatically. A per-account
`credit-reserve-unlocked-until` (at most 24 hours ahead) temporarily lowers the
floor to zero; the margin still applies. `credit-value-usd` and `usd-to-eur` only
drive estimated value displays. Burn rates come from the last two hours of
in-memory balance observations and reset on restart. Nothing here purchases,
reloads or redeems anything. Zero numeric values select the defaults, so a zero
floor or guard cannot be configured; use the manual unlock instead. The `allowance-guard-hours`
setting (`allowance_guard_hours` in the API) sets the credit deadline for
comparisons with other providers. Eligible Codex allowance takes priority
within the Codex pool.

When another eligible Codex account has fresh allowance for the request model,
a conversation whose owner is spending credits does not continue there.
Self-contained work moves to that account under the same conditions as a
`deadline_at_boundary` migration: no account-bound state, no parent, fork or
pin, and an idle owner. Every other request receives HTTP 409
`account_policy_owner_on_credits`. Start a new conversation with a plain-text
handoff to use the other account. Without fresh allowance elsewhere, an
eligible owner can continue spending down to its protected floor. An
account-bound continuation whose owner has reached that floor receives HTTP 409
`account_policy_owner_credit_floor`.

Known limitations of credit avoidance:
- A plain-input or turn-state-only request whose owner cannot be resolved
  follows cold ranking and can select an account with allowance. This covers a
  model the session has never used, and a request with no session or thread id
  whose input misses the prompt-prefix match. Other-model owner recovery
  requires account-specific continuation state recognized by the selector.
  Codex CLI always sends `Session-Id`/`Thread-Id`, so its conversations resolve.
- A native duplex follow-up frame on a socket opened without the
  required-upstream-WebSocket flag counts an HTTP-only allowance account as an
  alternative. This only matters when Codex accounts differ in WebSocket
  support.

Under `auto_all_saved`, saved non-expiring resets are deferred while the account
is serving on credits and resume their previous timing once the floor is
reached. Expiring resets keep their existing timing.

The floor controls new routing decisions. In-flight requests may finish after
a later poll shows the floor reached, and the margin absorbs that spending. If upstream answers a credit-served
request with `usage_limit_reached` (429), the existing credential cooldown applies
until the provider's reset time and other accounts take over. A credit top-up
does not clear that cooldown.

Journals written before this feature adopt `credit-spending` from the startup
configuration once. Afterwards the journal is authoritative, like other operator
settings; change it through the dashboard or management API, or a configuration
hot reload.

## Codex credit ledger

The provider reports a credit balance but never when credits arrived or expire.
The ledger (`codex-credits.json` in the state directory, separate from
`state.json`) records this from every successful Codex observation. It is
read-only toward the provider and routing: it purchases, redeems and reroutes
nothing.

- **Opening balance:** the balance at the first observation. Its arrival is
  unknown, so its expiry stays `unknown` until the operator sets one.
- **Balance grant:** a rise of at least 100 credits between two observations.
  Its estimated expiry is `grant_expiry_days` (default 30) after the earlier
  observation (`arrived_after`), the earliest possible arrival. Only the arrival
  side is conservative. The term is an assumption: automatic grants follow
  their offer's terms, and OpenAI's published promotional terms use 30 days.
  Record the real date when the provider shows one. The provider's `promo`
  object (≤ 4 KB) is kept in the ledger only; snapshots never carry it.
- **Saved resets:** each inventory credit becomes a lot with the provider's
  `granted_at` and `expires_at`. When it leaves a complete inventory, it is
  marked `redeemed` (a confirmed policy redemption), `expired` (past
  `expires_at`) or `gone`.
- **Drops:** a fall of at least 1,000 credits and 20% of the balance between two
  observations. `expected_expiry` marks drops within a day of a dated lot's
  expiry.

Remaining credits per lot assume oldest-first spending: the balance fills the
newest lots. Each observation is classified as spend, grant or drop. Burn per
day averages the spend of up to 7 days of hourly buckets (14 days are kept).
`projected_unused` spends all lots oldest first at that burn, so undated older
credits delay the dated ones behind them. `needed_burn_per_day` is the rate at
which every dated lot, and everything older, is spent before that lot
expires. Both include the protected floor, because expiring credits are lost
whether reserved or not. Lots whose estimated expiry passed while their
credits remain count as `unknown_expiry`.

The view is the `codex_credits` key of `/accounts` and `/diagnostics`, and
`GET /v8/management/account-policy/codex-credits`. Corrections from the
provider's usage page:

```bash
# Real expiry (or arrival, which drives the estimate) of one lot; null clears.
PATCH /v8/management/account-policy/codex-credits/lots/<lot_id>
{"expires_at": "2026-12-01T00:00:00Z", "note": "Settings → Usage"}
{"arrived_at": "2026-11-01T00:00:00Z"}
# Estimate for undated grants, 1–730 days.
PATCH /v8/management/account-policy/codex-credits  {"grant_expiry_days": 30}
```

Saved resets keep their provider dates; only their note can change. Only the
instance holding the owner lock writes the ledger, and it reloads the file when
it takes ownership. Replicas and read-only instances keep observations in
memory and reject changes. An unreadable ledger is reported as `available:
false, reason: journal_unavailable` and left untouched. A credential that moves
to another account starts a new opening balance, and the view hides the
previous account's lots and drops.

Known limitations: remaining credits per lot are an oldest-first estimate. A
drop is not attributed to the lot that expired, so if an operator dates a newer
lot to expire before an older one, the allocation after that drop can be
wrong. Spend during downtime is classified as one step when observations
resume.

## Claude weekly deadlines and focus mode

Claude subscription accounts have no policy snapshot. Their weekly reset and
utilization come passively from the `Anthropic-Ratelimit-Unified-7d-*` response
headers each account returns. New Claude conversations go to the account whose
weekly allowance resets first. Until every eligible Claude account has been
observed (for example after a restart), the configured fallback selects instead,
so unobserved accounts are not starved. A reset that has passed is projected
forward by whole weeks for ordering only.

Accounts that routing keeps idle would otherwise go stale. Every five minutes,
each enabled Claude account whose last observation is at least four minutes
old reads `GET https://api.anthropic.com/api/oauth/usage` (the read-only
endpoint behind Claude Code's `/usage`; no model request, no allowance used).
The result is stored as the same unified headers, so usage dashboards and the
deadline evidence stay fresh, and the evidence exists shortly after a restart.
A failed read keeps the previous observation, and a response observed after the
read started is never overwritten. Only the passive observation changes.

Running conversations normally keep their account. Focus mode moves them only
when the earliest-resetting account resets within 48 hours and, at its own
utilization pace over the trailing 24 hours (at least one hour of observations,
measured up to now), would otherwise reach its reset with at least 10 percentage
points unused. Focus stays on while any leftover is still projected. A move
happens at the conversation's next turn and costs one prompt-cache rebuild on
the focus account. Only model families whose thinking stays valid across
accounts move (Opus, Fable, Mythos). Sonnet 5.5 and Haiku 5.5 thinking is
account-bound and would be dropped, so those conversations stay. Requests that
reference workspace-scoped state (Files API sources, code-execution containers,
server tool results) also stay. Set `claude_focus` to `off` through the settings
API to disable moves. Transitions are logged as `claude focus changed`, and each
move is recorded as decision `claude_focus_migration_from_<credential>`.

A replayable Claude turn whose bound account became unavailable moves without
waiting for that account to become idle, because Claude requests carry their
full history and no account-local continuation state. The bound credential's
provider decides this, not the route namespace: the manager routes every
request under `mixed`. A turn that references workspace-scoped state (Files API
sources, code-execution containers, server tool results) cannot succeed on
another account and keeps its 409. Sonnet 5.5 and Haiku 5.5 turns do move:
another account drops their earlier thinking instead of refusing the request.
Codex keeps its stricter rule.

### 5-hour and Fable windows

Two narrower windows can refuse a Claude account before its weekly allowance
is used up. The 5-hour session window (`Anthropic-Ratelimit-Unified-5h-*`)
refuses every model. The Fable-scoped weekly window (`...-7d_oi-*`) refuses
Fable only, and Anthropic reports it on Fable responses only. The selector keeps
the last reported state of both windows per account. It learns them from every
response, including the 429 refusal, and from the usage poller (the `session`
limit and the `weekly_scoped` limit for model "Fable").

A window is full when its status is `rejected` or its utilization reaches 1.0.
Results are observed when they complete, so a long stream can deliver headers
older than another result's. Because resets only move forward and utilization
never falls within one window, an observation of an earlier window, or an open
reading of a window already seen full, is ignored. Results for accounts the
manager no longer holds are ignored.
Until its reset passes, a full 5-hour window takes the account out of Claude
routing, and a full Fable window takes it out of Fable routing only, so Opus
keeps using the focus account. New conversations then go to the earliest weekly
reset among accounts with an open window (an account without a 5-hour window
is always open), and bound conversations move as above. A full window without
a known reset, or every account full at once, leaves the decision to upstream
and the reactive cooldown. Transitions are logged as `claude limit window full`
and `claude limit window open`.

## Lent accounts

A lent account is one that another person also uses. A named profile says how
much of it stays free for that person. Accounts without a profile are the
operator's own and behave as before, with their fixed `reserve_percent`. On a
lent account the profile replaces `reserve_percent`; the stored value stays, so
an older binary still protects the account after a rollback.

| Profile field | `friend` | `partner` | Meaning |
|---|---|---|---|
| `always_percent` | 15 | 10 | kept until the last day before the weekly reset |
| `per_workday_percent` | 7 | 2 | kept on top per workday left until the reset |
| `floor_percent` | 5 | 3 | never used by the router |
| `release_hours` | 3 | 3 | hours before the reset at which only the floor is kept |
| `five_hour_percent` | 50 | 0 | share of each 5-hour window left free; 0 = no rule |
| `max_parallel` | 2 | 0 | requests served at the same time; 0 = no limit |

Settings (`PATCH /v8/management/account-policy/settings`, merged per key):

```json
{"accounts": {"<credential-id>": {"lent_profile": "partner"}}}
{"lent_emails": {"friend@example.com": "friend"}}
{"lent_profiles": {"partner": {"always_percent": 12}}}
{"accounts": {"<credential-id>": {"paused_until": "2027-01-04T08:00:00+01:00"}}}
```

- `lent_emails` prepares a profile for an address before the account exists. It
  applies from the first request and after a new login under another file name.
  An empty name removes it. A `lent_profile` on the credential ID wins;
  `"none"` there marks an own account in spite of its address.
- `lent_profiles` changes only the named fields. A new name starts from the
  `friend` values. `null` removes the stored values.
- `paused_until` starts nothing new; running conversations go on.
  `use_more_until` keeps only the floor. Both end by themselves, at most 90 days
  ahead. A past time ends them now.
- `holiday_region` accepts `DE-BY` only.

**Kept share.** `always + per_workday × workdays left until the weekly reset`,
counting the rest of today as a fraction. Workdays are Monday to Friday in the
policy time zone, except Bavarian public holidays and 24 and 31 December. In
the last 24 hours it falls in a straight line to the floor. It is compared with
the account's total use, whoever caused it, and for Fable models also with the
Fable weekly window.

**Two limits.** New conversations need use below `100 - kept`. Running ones go
on until `100 - floor`. At the floor a self-contained turn moves by the usual
rules; others get `409 account_policy_kept_share` and need a new thread. When
the account opens again, only new conversations go to it, and Claude focus mode
never moves work to it. A subagent that starts now counts as a new conversation.

**5-hour window.** Nothing new starts once only the free share is left. Running
conversations may use half of that share.

**Margins.** Use is only known after an answer. For each running request the
limit for new work is assumed to be 0.5 points of the week (at most 2) and 2
points of the 5-hour window (at most 10) nearer. Running conversations stop one
such step early at most. Without a fresh weekly reading (Codex:
`freshness_seconds`, Claude: 15 minutes) nothing new starts.

**Parallel limit.** The place is taken at selection, so a burst cannot exceed
it. New work prefers other open accounts and waits up to 5 minutes only when
none is open. A running conversation waits for a place; after 20 seconds it
moves if its turn is self-contained and another account is open, and after 5
minutes it fails with `503 account_policy_lent_busy`. A Codex WebSocket counts
as one request while it is connected.

**Overrides.** A forced account and the temporary routing overrides ignore the
kept share, never the floor, the 5-hour rule, a pause or unknown use.

**Credits and resets.** Credits of a lent account are never spent. Its saved
resets are redeemed only when they would otherwise expire: `auto_expiring` with
its expiry guard works as on every account, and a Claude grant is spent only
at its last call. A lent Claude account never counts as capacity when deciding
whether own accounts need a grant, also not while it is open. Otherwise an
account that opens and closes would hold back resets the own accounts need.

`GET /accounts` lists the profiles and the state of each lent account under
`lent`.

## Claude reset grants

Claude Max accounts hold reset grants in Anthropic's `cedar_ember` program: a
monthly full reset that clears the weekly and the Fable weekly window, and Fable
resets that clear only the Fable window. A grant may name further windows (the
December 2026 full reset does); they are ignored, and only a grant that restores
neither of these two windows is left alone as unsupported.
`sdk/cliproxy/auth/claude_reset_controller.go` spends them automatically. The decision rules live in `internal/claudereset`.
Anthropic lists the program only to Claude Code clients, so these calls identify
as the Claude CLI.

A grant adds value only when the fleet would otherwise refuse demand.
Allowance that renews unused is lost, and spending a grant early only moves
consumption onto the restored allowance. A grant is therefore spent in these
cases:

- **Weekly need.** The open weekly allowance across healthy, unheld accounts is
  below 5 points (100 points is one account's week), and a refused request
  needed it within the last 15 minutes. Need is a request on a Claude route
  that finally failed with a refusal (including one delivered in a stream),
  and either:
  - one of its attempts was refused with rate-limit headers marking the weekly
    window `rejected` (or a rejected aggregate whose representative claim is
    `seven_day` while the weekly status is absent, as the executor reads it) (attributed by the attempt's resolved model, so alias
    routes count); an attempt refused while another account served the
    retry does not count; or
  - it was refused locally because no credential could serve (all cooling
    down, possibly beside logged-out ones, or no account the policy allows,
    such as a forced account on cooldown), while every account the request
    could use when it started was blocked by its weekly window or by a
    verified 5-hour window with a known renewal more than 30 minutes away.
    It is judged at refusal time from fresh verified inventory of the window running now (not renewed since it was read). At
    least one account must be weekly-exhausted: a fleet blocked only by 5-hour
    windows is not need, because no grant reopens a 5-hour window. An
    active cooldown counts only when its deadline cannot also be the Fable
    window's: the two usually renew together, and a Fable refusal can block a
    whole credential while weekly allowance remains. Later fleet changes cannot
    give an earlier refusal a weekly cause.
  Successful traffic, 5-hour, entitlement and request-scoped refusals are not
  need. A refusal wakes the controller at once. A weekly grant
  is spent on an exhausted account (≥ 95% used), choosing the grant that gains
  the most from being spent now rather than kept:
  - A refill counts only for the time left before the account renews; one
    account needs about 48 hours to use a full week at the pace its 5-hour
    window allows.
  - Kept, a grant that ends before its account renews is worth only the
    refill it gives at its last call; one that lasts through the next week
    can restore a whole later week; one that ends during the next week can
    clear only what that week used by its last call.
  - An account renewing within 12 hours is not a target unless its grant
    ends first: the renewal refills it, and the grant can restore the whole
    next week.
  - Ties go to the account that renews last.
- **Fable need.** The same check for the Fable window (`7d_oi`), with a
  refused Fable request. Only Fable grants are spent, on a Fable-exhausted
  account that has weekly allowance left right now, because Fable also draws
  the weekly window. Weekly allowance is the scarcer one, so it prefers
  weekly allowance renewing within 48 hours (the soonest first, as routing
  does), which would partly go unused anyway; otherwise the account with the
  most weekly allowance left.
- **Expiry.** An expiring grant waits for its **last call**, the final 20
  minutes before it ends, so open allowance is used first. The last call
  reads the account every minute and claims each due grant until 2 minutes
  before the end, whatever the account's local state (health, holds,
  force-account, usage, backoff); only the provider's own conditions, or an
  unresolved claim on that grant, stop it. Inventory reads speed up 24 hours
  ahead.
- **Early expiry.** A grant whose window is used up now (≥ 95% on a fresh
  verified read; a provider exhaustion flag alone is not enough) and renews only after the grant ends is spent at once,
  without fleet need, when kept for its last call its refill would last under
  about 14 hours (it gains at least 0.7 of a refill by going now). An account
  at 75% or more is read every 5 minutes for it. Grants whose last-call
  refill would still be useful are kept: spending them early moves load off
  accounts whose own expiring grants then clear less. A last-call or
  early-expiry claim goes before a need claim.

These rules are checked by ten scenarios in
`internal/claudereset/scenarios_test.go` and by a simulator
(`simulate_test.go`) that plays every possible choice forward under light,
heavy, bursty and quiet-then-heavy demand, including 5-hour limits. The chosen
decision must have the smallest worst-case loss. On random fleets
(`deployed_test.go`) the rules serve more than the rules they replaced, which
spent on the account that renews last and spent an expiring grant as soon as
its account was fully used.

**Safety rules:**
- While routing is forced to one credential (`force-account`), no other
  account counts as serving.
- Decisions use only inventory read with the credential's current, verified
  token. Response headers and the usage poller only decide when to read early.
- An account whose last claim may have spent a reset counts as restored until
  its recovery confirmed the reset from a verified read; a read right after the
  claim may still show the old usage. One reset never justifies another on
  stale evidence.
- Each window is judged on its own observation time. A window without evidence
  from the last 15 minutes, or renewing within 30 minutes, counts as open, so
  stale data never spends.
- An account with a known-full 5-hour window is not a target for any trigger,
  however soon it renews.
- Need claims that spent or may have spent a reset (pending or unresolved)
  are at least 10 minutes apart and capped at 3 per 24 hours.
- Need is bound to the routing pool its request started under: the accounts
  that could serve its route then (enabled, not terminally unauthorized, with
  an unexpired access token, offering the requested model without a
  model-support block, as selection requires; not held; not excluded by
  `force-account`), each keyed by credential, account and organization. Quota
  cooldowns keep an account in the pool, because a reset restores them. The
  scope's headroom and targets count only that pool: an account that cannot
  serve the refused route adds no allowance and receives no reset. It counts only while
  that pool is unchanged, so a hold or override change cannot hand one pool's
  refusal to accounts that served all along. The pool is computed when the
  request starts, together with a routing revision that advances on every
  hold or force-account change. A refusal counts only if the pool and the
  revision are the same when the request fails and when the claim is decided,
  so a change during the request (which may have caused the refusal), or a
  hold followed by a release, retires it. A need claim, or its resend, is
  sent only if both are still unchanged after it is journaled; a local
  refusal also needs evidence for every account of the starting pool.
- One refusal justifies one reset: a new need claim requires a refusal after
  the last need claim, which may already have met that shortage. A resend of
  a pending claim keeps the refusal that started it.
- A claim on an account needs an inventory read taken after that account's
  previous claim.
- A refused claim pauses that account for one hour.

**The claim itself:**
- **Fence.** Journal writes and claims happen only under the account-policy
  `redemption.lock`, which is the deployment runner's fence, and with the writer
  gate re-checked inside it. Shutdown drains the controller before it cancels
  the run context that keeps writer ownership.
- **Identity.** Inventory is decision-grade only when read with a token whose
  provider profile matches the credential's stored account and organization.
  The claim is sent with that same token, registration and identity, right
  after a fresh read and a repeated decision.
- **Journal.** Each attempt is journaled in `claude-resets.json`, in the policy
  state directory, before it is sent. The journal is reloaded from disk under
  the lock before every decision.
- **Re-checks.** After the attempt is journaled, the gate, the credential, the
  read's age (at most 90 seconds) and the resend window are checked again. The
  request is bounded by that window. A first attempt that fails these checks is
  settled as `not_sent`, without a pause.
- **Busy accounts.** A claim never waits for its account to go idle: requests
  and streams already running on it continue untouched. Only new selections
  of that account wait while the claim and its local recovery run (normally a
  second or two, at most the 30-second call timeouts), so no request that
  started before the reset can re-arm a cooldown the reset cleared.
- **Unknown outcome.** An unresolved claim always starts from a fresh verified
  read of the journaled identity, and fewer resets left settles it as spent. It
  is resent with the same request ID only within 9 minutes, which Anthropic
  treats as idempotent (`already_used`), and only if the decision still selects
  that grant for the same trigger. A refused resend proves nothing about an earlier attempt whose
  outcome was lost, so it leaves the claim pending. After the window, an
  unchanged count settles it as unspent. A vanished
  grant counts as spent only when a cleared window is reported, its usage fell,
  and it has not renewed.
- **Reconciliation reads.** Settling a claim from a verified read ignores
  holds and `force-account`, which only restrict where claims are sent.
- **Quarantine.** An unresolved claim quarantines its logical account (account
  UUID, whatever the credential is called), which counts as restored for need
  decisions. It settles as `unresolved` after one hour and still counts against
  the cap.

**After a spent reset:**
- Recovery first records the execution watermark, so results of executions
  dispatched before then cannot apply cooldowns while it runs. Then it takes a
  verified inventory read.
- Each cleared window recovers on its own evidence. A window that was
  exhausted at claim time needs its usage to fall clearly below the pre-claim
  baseline; any other window only needs to be open.
- The execution fence is taken once per reset, and each routing recovery step
  runs once, so later passes keep evidence from requests dispatched after the
  reset.
- Fable models recover in the pass where every window they draw is first
  confirmed, checking both cleared deadlines.
- The selector forgets the Fable window up to the start of the verified read
  that confirmed the reset. That supersedes a lagging post-claim read that
  still showed the window full with the same reset time, and newer evidence
  stays.
- The operation counts as recovered only once every cleared window is
  confirmed. Until then the account counts as restored for need decisions, and
  no other claim is made on it.
- `RecoverClaudeReset`, modeled on the Codex recovery, clears only quota
  cooldowns that end at a cleared window's renewal time (plus fuzz), whose
  window that read shows open, and that were recorded before the read. The
  credential-wide cooldown is decided by the read alone, because passive reads
  advance its timestamp. A refusal of several windows sets it to the latest
  deadline, so it is repaired by whichever cleared window that deadline
  belongs to, Fable included. The recovery fence covers every model, so a
  stale credential-scoped refusal cannot re-apply it. Model states that the
  refusal wrapped in the same cooldown (`credential_quota`) are released too,
  and an independent cooldown kept below the wrapper is reinstated. A Fable cooldown also needs the weekly window open. A
  deadline that also matches a still-full 5-hour window, or an unknown cause,
  stays.
- It persists the credential and the cooldown store before publishing.
- It records the execution-sequence watermark, so results of earlier
  dispatches cannot re-apply cooldowns or quota headers.
- The selector forgets the Fable window when the grant clears it, for that
  registration only, fenced against older observations. A reset can reopen a
  window without moving its reset time, which the staleness rule would
  otherwise ignore. A manual "clear cooldown" forgets every window the same
  way.
- The recovery is journaled only after it succeeded. Until then it is retried,
  across restarts, until the cleared windows would have renewed anyway. Then a
  fresh usage reading is published.
- The usage poller stamps its readings with when the read began, so a read
  started before a reset cannot pass the reset's fence.

**Reads and claims:**
- Inventory is read hourly, and every 5 minutes while a trigger is near.
- Reads always happen. Claims happen only while this instance holds the
  account-policy owner lock, the policy is enabled and not read-only, and
  `claude_resets` is not `off`.
- Journals written before this setting existed adopt the startup value.
- Isolated deploy fixtures have no network, and the compose dry run has no
  credentials.

`GET /v8/management/account-policy/accounts` and `/diagnostics` report the
state as `claude_resets`: the mode and gate, both need triggers with their
reasons, the planned claim, each account's windows and grants, and recent
operations. Request and organization identifiers are omitted. The status never
calls the provider.

**Known limitations.** These can only cause a missed reset, never a double
spend, a wrong-account spend or a routing outage, and they were left out to
keep the request path simple:
- On a Fable route, accounts exhausted in different windows (one out of weekly
  allowance, another out of Fable allowance with weekly left) can keep
  Fable requests refused until a window renews, even when a full reset
  could reopen the route.
- A model-support cooldown later wrapped by a credential-wide quota cooldown
  keeps that credential out of the route until the wrapper ends.
- Each scope keeps only its latest refusal; a refusal on a different route
  (for example another Fable version) replaces it.
- A refusal on a narrow route does not schedule an early inventory read of
  that route's accounts; the regular refresh picks them up.
- Any hold, force-account or credential change while a request runs discards
  its refusal; the next refusal counts again.
- The value model assumes a 5-hour window serves about a tenth of a week and
  that a reset does not move the window's renewal time. When several accounts'
  grants interact, spending one can keep another account from running out
  before its own grant expires; in about 10% of simulated runs this loses up
  to about one account's week compared with the replaced rules (they win in
  about 22%, and on average the new rules serve about 11 points more).
