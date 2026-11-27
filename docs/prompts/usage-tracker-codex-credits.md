# Prompt: show the Codex credit ledger (arrivals and expiry) in usage-tracker

Work in the `levi-cm/usage-tracker` repository (`/DATA/AppData/usage-tracker` on
debdev; Go + SQLite, no frontend build step). Read `README.md`, `PRODUCT.md` and
`IMPLEMENTATION_PLAN.md` first. Their rules on read-only access,
unknown-stays-unknown, freshness and privacy apply unchanged. Plan before
editing, keep changes small, and do not deploy without the owner's explicit
go-ahead.

## Goal

Codex accounts receive credits automatically, as promotional grants, not as
purchases:

- **Credit balance grants:** the balance jumps, for example to 62,500 credits.
  The provider reports only the balance and never an expiry date. Automatic
  grants follow their offer's terms; OpenAI's published precedents are 30 days
  after the grant, so CLIProxy estimates 30 days unless the operator enters the
  real date.
- **Saved full resets** ("Full reset", `codex_rate_limits`): banked resets with
  an exact provider `expires_at`, about 30 days after `granted_at`. The tracker
  already shows the ones currently available. When one is redeemed or expires,
  it disappears from the inventory and the tracker loses it.

CLIProxy now keeps a durable **credit ledger**. It records every arrival, keeps
a FIFO estimate of what is left of each balance grant, and derives expiry
figures from those. Integrate them into the existing Codex views, so that at a
glance the owner can see:

1. when credits arrived on each account, how many, and of which kind;
2. when they expire, in days left, and whether that date is the provider's,
   the operator's or an estimate;
3. how many credits will expire unused at the current burn rate, and the daily
   burn that would use them in time;
4. the history of arrivals and of large sudden balance drops (likely expiries).

Integrate this into what exists: the Codex pool card, the credential table, the
per-account cards and their credit row, and the history charts. Do not bolt on
a separate dashboard.

## Terms

Keep these distinct in code, labels and docs:

- **Credits / credit balance:** the existing spendable balance. Its arrivals
  are **credit grants**.
- **Saved resets:** the existing banked full resets. They are not credits, even
  though the provider's endpoint is called `rate-limit-reset-credits`.
- **Estimated** expiry must always be labelled as an estimate ("≈ expires in 3
  days (estimate)"). The UI must never present an estimate as a provider date.

## Upstream contract (additive only)

Nothing existing changes. Every current key, field and endpoint keeps its
shape. CLIProxy builds with this feature add:

- a top-level `codex_credits` object to `GET /v8/management/account-policy/accounts`
  and `/diagnostics`;
- `GET /v8/management/account-policy/codex-credits`, which returns the same
  object.

Older builds omit both. If `codex_credits` is absent, hide the feature or show
"Not reported by CLIProxy", never 0. Every time and number field may be absent
or null, which means unknown. Ignore unknown fields and unknown enum values.

```jsonc
{
  "codex_credits": {
    "schema_version": 1,
    "available": true,              // false: ledger journal unreadable (see reason); figures below may be missing
    "reason": "",                   // journal_unavailable
    "evaluated_at": "2026-11-28T10:00:00Z",
    "grant_expiry_days": 30,        // estimate used for balance grants without a provider or operator date
    "accounts": {                   // keyed by RAW credential id, Codex accounts only
      "<raw credential id>": {
        "balance": 45409.24,        // latest observed balance; null when unknown
        "observed_at": "…",
        "tracked_since": "…",       // first observation in the ledger
        "burn_per_day": 812.4,      // average spend over the last up to 7 days of hourly samples; null until 6 h of samples
        "burn_window_hours": 41.0,  // hours the burn average covers
        "next_expiry": {            // earliest dated balance lot that still has credits left; absent when none
          "at": "…", "source": "estimate", "remaining": 45409.24, "days_left": 3.1
        },
        "expiring_7d": 45409.24,    // estimated remaining credits whose expiry is within 7 days
        "unknown_expiry": 0,        // remaining credits in lots with no expiry date
        "projected_unused": 30000,  // credits that would expire unused at burn_per_day; null when burn is unknown
        "needed_burn_per_day": 15000, // daily spend that would use every dated credit before it expires; null when nothing is dated
        "reset_credits": { "available": 4, "next_expires_at": "…", "expiring_7d": 2 }
      }
    },
    "lots": [                       // newest arrival first, at most 300
      {
        "id": "bal-3f9c0a1b2c4d",    // opaque, stable
        "credential_id": "<raw credential id>",
        "kind": "balance_grant",    // balance_grant | opening_balance | reset_credit
        "title": "",                // reset credits: provider title, e.g. "Full reset" (≤ 120 chars)
        "amount": 62500,            // balance_grant: credits added, a lower bound (spending between two observations is unseen)
                                    // opening_balance: the balance when tracking began; reset_credit: 1
        "remaining": 45409.24,      // balance lots: oldest-first (FIFO) estimate; reset_credit: 1 while available, else 0
        "balance_before": 0,        // balance lots only
        "balance_after": 62500,
        "arrived_after": "…",       // earliest possible arrival (previous observation); absent when unknown
        "arrived_at": "…",          // reset_credit: provider granted_at; balance_grant: the observation that first showed it;
                                    // opening_balance: when tracking began (arrived at or before), unless the operator set it
        "expires_at": "…",          // absent when unknown
        "expiry_source": "estimate",// provider | operator | estimate | unknown
        "days_left": 2.3,           // absent when expires_at is absent; negative once past
        "status": "active",         // balance lots: active | used | past_expiry
                                    // reset_credit: available | redeemed | expired | gone | other provider status
        "last_seen_at": "…",        // reset_credit: last inventory that listed it
        "promo": { },               // raw provider promo object seen at arrival, when present (≤ 4 KB); treat as untrusted text
        "note": ""                  // operator note (≤ 200 chars)
      }
    ],
    "drops": [                      // large sudden balance drops, newest first, at most 50
      {
        "credential_id": "<raw credential id>",
        "at": "…", "previous_at": "…",
        "amount": 40000, "balance_before": 45409.24, "balance_after": 5409.24,
        "expected_expiry": true     // a dated lot's expiry fell within a day of the drop
      }
    ]
  }
}
```

### How CLIProxy derives the figures (for wording and tooltips)

- A **balance grant** is any rise of at least 100 credits between two
  successful observations (every 1–5 minutes). Its estimate counts from the
  earlier observation (`arrived_after`), the earliest possible arrival. The
  30-day term is an assumption from OpenAI's promotional terms, so always
  label estimates as such.
- The **opening balance** is the balance when tracking began. Its arrival is
  unknown, so its expiry stays `unknown` until the operator sets the arrival or
  the expiry date.
- **Remaining** per balance lot assumes the provider spends the oldest credits
  first. The current balance fills the newest lots first. `projected_unused`
  and `needed_burn_per_day` use the same order, so older undated credits delay
  the dated ones behind them.
- Only a credential's current account is reported; lots and drops of a
  previous owner are hidden.
- A **drop** is a fall of at least 1,000 credits and at least 20% of the
  balance between two observations, which normal spending cannot explain.
- `projected_unused` and `needed_burn_per_day` include the protected 7,500
  credit floor. Expiring credits are lost whether they are reserved or not,
  so the UI should point this out when the floor is part of the loss.

## Server-side changes

1. **Parsing:** extend the raw accounts struct with `codex_credits`. Join
   `accounts`, `lots` and `drops` by raw credential ID before hashing. Raw
   IDs, emails and labels that contain them must never reach the browser;
   follow the existing `credentialID`/`label` sanitisation. Cap `title` and
   `note` at 120/200 chars. Never forward `promo` raw to the browser: show at
   most a sanitised short text field when one exists.
2. **Browser model:** per account, add a normalised `credit_ledger` object
   (next expiry with source and days left, expiring within 7 days, projected
   unused, needed burn per day, burn per day, reset-credit next expiry, last
   arrival). Add a fleet summary as well: totals, the earliest expiry, the
   total projected unused, and the total needed burn per day. When CLIProxy
   does not report the ledger, mark the section `available:false` with a reason.
3. **History (SQLite):** persist every lot (keyed by hashed account and lot
   ID; update its status, remaining and expiry on later reads) and every drop,
   so arrivals stay visible after CLIProxy trims its ledger. Use a new
   migration. Retention must match existing history.
4. **Caching:** reuse the existing 60-second accounts cache and freshness
   rules. Add no upstream polling, and never call OpenAI directly.

## UI

Follow the existing helpers, the tokens in `styles.css`, the quiet product tone,
keyboard focus and the mobile stacking rules. Add no dependencies or remote
assets.

1. **Codex pool card:** add a compact **Expiry** line: credits expiring within
   7 days, the earliest expiry with its source ("≈ in 3 days, estimate"), and
   the projected loss at the current pace ("~30k would expire unused at the
   last 7 days' pace; ~15k/day uses them"). If the loss is above zero, give the
   line the warning colour. Keep saved resets on their own line: "4 saved
   resets, next expires in 2 days".
2. **Credential table:** add an "Expires" column with the account's next
   credit expiry and source marker, plus the reset-credit next expiry.
3. **Per-account cards:** extend the existing credit row's details with burn per day,
   expiring within 7 days, projected unused, and the needed burn. Below it,
   list the account's balance lots (kind, amount, remaining, arrived,
   expires, source, status) and its saved resets, including the redeemed and
   expired ones from history. The app is read-only, so it gets no edit
   controls. A plain hint is enough: "Set the real expiry date in CLIProxy
   when the provider shows one".
4. **History:** add arrivals (grants, saved resets) and drops as event markers
   on the existing Codex credit/usage charts, plus a small table of the latest
   arrivals.
5. **Absent / unavailable:** if the key is absent, hide the section with one
   short note. If `available:false`, show "Credit ledger unavailable:
   <reason>".

## Tests and verification

- **Go unit tests:**
  - parser with the key present and absent, `available:false`, an unknown
    kind or status, and missing times and numbers;
  - join by raw ID with no raw ID leaking into browser JSON;
  - lot and drop persistence (insert, then status update), and retention.
- **JS tests:** extend `scripts/test-*.cjs` for days-left countdowns, the
  estimate labels, the projected-loss wording, and the unknown cases.
- **Browser smoke test:** extend the synthetic upstream in
  `scripts/verify-browser.cjs` with:
  - an account whose estimated expiry is within 3 days and has a projected loss;
  - an account with an opening balance of unknown expiry;
  - an account with available, redeemed and expired saved resets;
  - a drop with `expected_expiry: true`;
  - an old-CLIProxy fixture without `codex_credits`.

  Check desktop and mobile, no horizontal overflow, keyboard focus, and that no
  secret or raw credential ID appears in browser responses.
- **Checks:** `go test ./...`, `go vet ./...`, `docker compose config --quiet`.
- **Docs:** update `README.md` (read-only contract and display semantics) and
  `PRODUCT.md`.

## Also report (do not implement)

List up to eight other things that CLIProxy endpoints already expose, which the
tracker reads or could read but does not show yet, and that would help the
owner decide how to spend allowance and credits. For each, give the endpoint
and field, the view it belongs in, and a one-line value judgement.

## Out of scope

- Changing CLIProxy, routing or settings.
- Spending credits or editing ledger dates from the tracker.
- Adding upstream endpoints or extra polling.
- Deploying without approval.

Production CLIProxy may still run a build without `codex_credits` until the
owner deploys it, so the absent case must look right.
