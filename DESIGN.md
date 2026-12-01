# wealthfolio-enable-banking-sidecar — Design

Status: **implemented (M0–M4)**, see §20 for what changed while building · Updated: 2026-11-18 ·
License: AGPL-3.0

A self-hosted sidecar that pulls bank transactions and balances from
[Enable Banking](https://enablebanking.com) (PSD2 account information) and writes them into an
**unpatched**, self-hosted [Wealthfolio](https://github.com/wealthfolio/wealthfolio) server
(≥ 3.13.0) through its REST API.

Source references of the form `wf:path:line` point into `inspirations/wealthfolio`
(`main` at commit `a176b46`, a few commits after the v3.13.0 release). Where the released 3.13.0
image differs, the contract tests (`internal/wealthfolio/wfwrite/contract_test.go` and `internal/wealthfolio/wfcontract`, run against
`wealthfolio/wealthfolio:3.13.0`) are authoritative. Other inspirations are cloned under `inspirations/` (git-ignored).

---

## 1. Goals and non-goals

### Goals
- Unattended, scheduled sync of bank **cash movements** (current accounts, savings, cards) into
  existing Wealthfolio cash / credit-card accounts.
- Works with a **stock Wealthfolio** server image (web/Docker mode). No forks, no patches, no add-on.
- **One instance per household**, with several account holders, each with their own Enable Banking
  application (required by Enable Banking's terms, see §5.1).
- Correctness first: no duplicates, no silent data loss, no silent truncation, no automatic
  "fix-up" entries. When unsure, **flag** and let the user decide.
- Small operational footprint: one static Go binary, one SQLite file, one container.
- Publishable open-source quality: docs, tests, reproducible releases.

### Non-goals
- Multi-tenant hosting (several unrelated users on one instance).
- Payment initiation (PIS). Read-only AIS only.
- Creating Wealthfolio accounts (users map to **existing** accounts only).
- Transfer pairing without a certain match: only unambiguous pairs between synced accounts are
  converted, and only when the user turns it on (§7.4).
- Automatic balance correction (reconciliation is flag-only).
- Securities / brokerage holdings.
- Supporting the Wealthfolio desktop (Tauri) app, which exposes no REST API.

---

## 2. Architecture

```
                          ┌────────────────────────── docker compose (homelab) ─────────────────────────┐
  Browser ──HTTPS──► reverse proxy (Caddy/Traefik/nginx, LAN or public)                                │
     │                 │                         │                                                     │
     │                 ▼                         ▼                                                     │
     │        ┌──────────────────┐     ┌──────────────────────────────────────────────┐              │
     │        │ Wealthfolio      │◄────│ wealthfolio-enable-banking-sidecar           │              │
     │        │ server :8088     │ REST│  ┌────────┐ ┌──────────┐ ┌───────────────┐   │              │
     │        └──────────────────┘     │  │ Web UI │ │Scheduler │ │ Sync engine   │   │              │
     │                                 │  └───┬────┘ └────┬─────┘ └──┬─────────┬──┘   │              │
     │                                 │      │           │          │         │      │              │
     │                                 │  ┌───▼───────────▼──────────▼─┐  ┌────▼───┐  │              │
     │                                 │  │ SQLite store (state.db)    │  │Notifier│──┼──► Shoutrrr  │
     │                                 │  └────────────────────────────┘  └────────┘  │   (ntfy, …)  │
     │                                 │  ┌─────────────┐  ┌───────────────┐          │              │
     │                                 │  │ EB client   │  │ WF client     │          │              │
     │                                 │  └──────┬──────┘  └───────────────┘          │              │
     │                                 └─────────┼────────────────────────────────────┘              │
     │                                           │ HTTPS (JWT RS256)                                  │
     └────── bank login (SCA) ──► bank ◄── Enable Banking API (api.enablebanking.com) ◄──┘            │
                                                                                                      │
  └────────────────────────────────────────────────────────────────────────────────────────────────────┘
```

Components (Go packages):

| Package | Responsibility |
|---|---|
| `cmd/wfeb` | Entrypoint: `serve` (UI + scheduler), `sync --once`, `check-config`, `version`. |
| `internal/config` | YAML + env loading, validation (unknown keys rejected), secret-file loading. |
| `internal/store` | SQLite access (sqlc-generated queries), embedded migrations. |
| `internal/enablebanking` | EB API client: JWT, ASPSPs, auth/sessions, accounts, balances, transactions, typed errors, pagination. |
| `internal/wealthfolio` | WF read client: login/session, profiles, accounts, activity search, Spending reads, app info. Its `internal/transport` holds the connection. |
| `internal/wealthfolio/wfwrite` | The only writer: intents, ownership table, checks, journal, activity state (§8.3). |
| `internal/sync` | Fetch → normalise → identify → plan → write → reconcile. Pending lifecycle. |
| `internal/scheduler` | gocron jobs: sync runs, consent-expiry checks, housekeeping. Global run lock. |
| `internal/notify` | Event → message formatting → Shoutrrr senders; de-duplication of repeated alerts. |
| `internal/web` | `net/http` ServeMux handlers, `html/template` + htmx 4 views, session auth, CSRF. |

Process model: a single process. Sync runs are serialised by an in-process mutex **and** a
SQLite-backed lease (so `docker exec … wfeb sync --once` cannot overlap the scheduler).

---

## 3. Technology stack

Go 1.27, `CGO_ENABLED=0`, static binary, distroless image.

| Concern | Choice | Notes |
|---|---|---|
| HTTP routing | stdlib `net/http.ServeMux` | Method + wildcard patterns (Go ≥ 1.22). |
| CSRF | stdlib `http.CrossOriginProtection` | Sec-Fetch-Site / Origin based (Go ≥ 1.25). |
| SQLite | `modernc.org/sqlite` | Pure Go. WAL mode, `busy_timeout`. |
| Migrations | Embedded `.sql` files + `PRAGMA user_version` | No dependency; forward-only. |
| Queries | `sqlc` (build-time) over `database/sql` | Generated code committed. |
| Scheduler | `github.com/go-co-op/gocron/v2` | Cron expressions, singleton mode. |
| JWT | `github.com/golang-jwt/jwt/v5` | RS256 signing only. |
| Config | `go.yaml.in/yaml/v4` + env overrides | `gopkg.in/yaml.v3` is archived. |
| Decimals | `github.com/shopspring/decimal` | Never `float64` for money. |
| Logging | `log/slog` (JSON or text) | |
| Notifications | `github.com/nicholas-fedor/shoutrrr` | Maintained fork; `containrrr/shoutrrr` is dormant. |
| UI | `html/template` + **htmx 4.x** (vendored) | Everything embedded via `embed.FS`; no JS build. |
| Tests | `testing`, `httptest`, `testcontainers-go` | Contract tests against a real Wealthfolio container. |

---

## 4. Configuration

Two layers, and no configuration file:

1. **Environment** (`WFEB_*`, read once at startup): the deployment — what the sidecar needs before
   its UI can run, or what draws a security boundary. The variable name is the upper-cased key
   path joined with `_` (`wealthfolio.base_url` → `WFEB_WEALTHFOLIO_BASE_URL`); lists are
   comma-separated. Unknown `WFEB_*` variables are refused, as are `WFEB_CONFIG` and `-config`.
2. **SQLite** (`/data/state.db`): everything edited from the UI — Enable Banking applications with
   their private keys, Wealthfolio profile passwords, the editable settings (`settings` table, one
   JSON value per key that differs from its default, plus the internal `transfers.since`), bank
   connections, account mappings, ledger,
   run history.

| Environment only | Edited in the UI (env variable fixes it) |
|---|---|
| `public_base_url`, `listen`, `timezone`, `data_dir` | `sync.schedule` or `sync.times` (1–4 `HH:MM`), `sync.overscan_days` |
| `wealthfolio.base_url`, `.password_file`, `.origin` | `sync.pending.match_window_days`, `.vanish_after_days` |
| `web.trusted_proxies`, `.session_ttl`, `.allow_unauthenticated`, `.status_token_file` | `enable_banking.consent_max_days`, `.psu_header_excluded_aspsps` |
| `log.format` | `reconciliation.tolerance`, `log.level` |
| | `notifications.urls` (or `notifications.urls_file` from env), `.consent_warning_days` |
| | `transfers.link`, `.keywords`, `.window_days` |
| | applications and profile passwords: UI only |

**Precedence** per editable setting: a `WFEB_*` variable wins and the UI shows the field locked
("Set by `WFEB_…`"); otherwise the stored value; otherwise the built-in default. Saving an empty
field deletes the row. `config.Effective` does the merge; one table of keys (`settingKeys`) drives
the merge, validation (`Settings.Validate`, one message per field) and the settings page.

**Live apply**: saving validates, writes the changed keys in one transaction and pushes the values
to the running components — the sync engine's tunables (swapped atomically; a run reads each value
when it needs it), the notifier's destinations, the consent length for new connections, the log
level (`slog.LevelVar`), the scheduler (`gocron` job updated in place) and the Enable Banking
client registry (applications added, re-keyed or removed). No restart.

**Why no file**: one place per setting. Deployment values belong next to the rest of the compose
setup; values a user tunes belong where they can be changed and checked at once (the wizard checks
an application against Enable Banking before keeping it). A file would be a third source, with
locks to explain.

**Secrets**: the Wealthfolio password and the status token stay in files named by env (Docker
secrets). Enable Banking private keys, notification URLs and profile passwords are stored in SQLite
(§13).

---

## 5. Enable Banking integration

### 5.1 Household model and Enable Banking terms

- Each **account holder** creates their own Enable Banking Control Panel account and a
  **Production application activated in restricted mode** ("activate by linking accounts").
- EB Terms (updated 2026-01-09): use is *"free of charge"*; restricted production use is
  *"limited to Linked Accounts and … solely for … the personal use of private individuals"*; it does
  not grant the right to access *"account information that does not belong to the Control Panel user
  who associated the Linked Accounts with the application"*. The number of linked accounts per
  application *"may be limited"* (no figure published).
  ⇒ A partner's own accounts must be linked to **the partner's** application. The sidecar therefore
  supports **N applications**, each labelled with an owner.
- **Joint accounts** may be linked by either co-holder (or both). Accounts are identified by the pair
  **(`identification_hash`, currency)**: EB documents the hash as stable across sessions and PSUs,
  and the currency is added defensively because the hash appears to derive from the IBAN only, so
  currency sub-accounts sharing an IBAN could share a hash (the reference add-on keys accounts the
  same way). The same joint account seen through two applications becomes **one** `bank_account` with
  several sources.
- **An account can still come back under a new identity** (e.g. an IBAN-less card whose hash is
  built from a per-consent resource id; the hash format also changed in May 2026). Mapped to the
  same Wealthfolio account, it would import its whole history again, since record IDs, source ids
  and idempotency keys are all scoped by the identity. Guards (second readiness review): mapping a
  bank account onto a Wealthfolio account that holds another bank account's imports (known
  ledgers, or `eb:` source ids of another account in Wealthfolio) is refused unless the user confirms
  they are different bank accounts (a checkbox shown on that refusal only); the preview flags another account's imports as overlaps;
  and **Same account as X** attaches the new connection to X (sources moved, the new identity
  stored in `bank_account_aliases` so later connections land on X directly, the new row deleted),
  keeping X's identity, history and mapping. The sync uses the healthiest source (authorised, latest `valid_until`); the other
  is a fallback. For an account reported in currency `XXX`, the key uses the currency chosen in the
  mapping (§6.5).
- In restricted mode only accounts linked in the Control Panel are returned; others are stripped
  (empty list). The setup guide must insist: **link every account you intend to sync** (the most
  common failure reported by Actual Budget users).

### 5.2 Application registration (setup guide summary)

1. Control Panel → Applications → *Production* → generate key in browser (downloads `<app-id>.pem`).
2. Allowed redirect URL: `https://<public_base_url>/enablebanking/auth_callback` (HTTPS required in production; the
   URL only has to be reachable **from the user's browser**, so a LAN-only hostname behind the
   reverse proxy is fine).
3. If privacy/terms links are filled in, they must start with `https://`.
4. "Activate by linking accounts": link **all** accounts.
5. Mount the PEM as a Docker secret; add the app to `enable_banking.apps`.
6. The sidecar validates each app at startup with `GET /application`.

### 5.3 JWT

Per request (cheap) or cached for ≤ 5 min:

```
header  { "typ": "JWT", "alg": "RS256", "kid": "<app_id>" }
payload { "iss": "enablebanking.com", "aud": "api.enablebanking.com",
          "iat": now-30s, "exp": now+3600 }
```
Max TTL accepted by EB is 86 400 s. Keys: PKCS#1 or PKCS#8 PEM, RSA ≥ 2048 bits (validated at load).
App ID is trimmed and validated as a UUID (Actual users hit a leading-space bug).

### 5.4 Authorisation flow

```
UI "Connect bank" (owner = app)        sidecar                         Enable Banking / bank
  │ choose country, bank ─────────────► GET /aspsps?country=XX&psu_type=personal&service=AIS
  │ choose consent length (≤ max)      POST /auth { access.valid_until, access.balances/transactions,
  │                                         aspsp{name,country}, state, redirect_url, psu_type }
  │                                    store auth_state(state, app, aspsp, expires=+1h)
  │ ◄──────── redirect to EB url ──────
  │ bank login + consent (SCA) ──────────────────────────────────────────────► bank
  │ ◄──────────────── 302 https://…/enablebanking/auth_callback?code=…&state=… ─────────────────
  │ GET /enablebanking/auth_callback ────────────────► validate state (exists, unused, unexpired, same app)
  │                                    POST /sessions { code } → session_id, accounts[], aspsp, access
  │                                    upsert accounts by identification_hash; remap uid
  │ ◄──── "connected, map accounts" ── optionally start initial backfill now (§6.1, PSU headers)
```

- `valid_until = now + min(aspsp.maximum_consent_validity, consent_max_days × 86 400) − 60 s`, all
  in **seconds** (`maximum_consent_validity` from `/aspsps` is in seconds; `consent_max_days` is in
  days).
- `state`: 32 random bytes, stored in SQLite with a 1 h TTL, single use. Survives restarts.
- Callback errors: `error` / `error_description` query params (e.g. `access_denied`,
  "Cancelled by user") are shown in the UI.
- **Paste fallback**: if the callback URL is not reachable from the browser, the UI offers a text box
  to paste the full redirected URL; it is parsed and validated exactly like the callback.
- The bank URL returned by `POST /auth` is opened in the same tab (no popups needed).

### 5.5 Session lifecycle

- Stored per session: app, aspsp, `session_id`, `status`, `valid_until`, created/authorised times,
  linked account uids.
- Daily housekeeping job: `GET /sessions/{id}`; statuses `AUTHORIZED`, `EXPIRED`, `REVOKED`
  ("revoked by the end-user"), `CLOSED`, `CANCELLED`, `INVALID`, `PENDING_AUTHORIZATION`,
  `RETURNED_FROM_BANK`. Non-authorised ⇒ connection marked *needs re-authorisation* + notification.
- **Error codes, not HTTP status**, drive logic (EB FAQ): `EXPIRED_SESSION`, `REVOKED_SESSION`,
  `CLOSED_SESSION` ⇒ needs re-auth. Sessions can end early (bank allows one session per PSU, yearly KYC,
  certificate migration).
- Re-authorisation creates a new session and **new account uids**; accounts are re-matched by
  (`identification_hash`, currency) (fallback: `identification_hashes` fuzzy match → user
  confirmation).
- "Disconnect" calls `DELETE /sessions/{id}` (closes the bank consent where possible).
- Expiry warnings at `consent_warning_days` (default 14 and 3 days) and on expiry.

### 5.6 Error model

EB errors are `{ "message", "code" (HTTP status), "error" (code string), "detail" }`. Mapped to typed
Go errors:

| EB `error` | Handling |
|---|---|
| `EXPIRED_SESSION`, `REVOKED_SESSION`, `CLOSED_SESSION` | Mark connection *needs re-auth*, notify, skip its accounts. |
| `ASPSP_RATE_LIMIT_EXCEEDED` (429) | Stop calling that account; back off **6 h** (EB recommendation); notify once. |
| `ASPSP_ERROR` | Retry schedule 1 min → 1 h → 2 h → 4 h (EB FAQ), then fail the account for this run. |
| `PSU_HEADER_NOT_PROVIDED` / `PSU_HEADER_INVALID` (422) | Retry once **without** PSU headers if headers were sent; add bank to exclusion hint. |
| `WRONG_TRANSACTIONS_PERIOD` | Shrink window to the last 90 days and retry once; flag. |
| `WRONG_CONTINUATION_KEY` | Fail the account for this run (never import partial pages). |
| 5xx / network | Exponential backoff, max 3 attempts per call. |

Successful response bodies are never logged. **Error** bodies are: Enable Banking's `error` code,
`message` and `detail` (or the raw body when it is not JSON), each capped at 500 characters, appear
in full in logs, run reports, the UI and notifications (§20).

---

## 6. Fetching

### 6.1 Windows and strategy

- Each mapped account has a **user-chosen start date** (§10.2).
- **First sync** (backfill), while `mappings.backfill_done_at` is null:
  - window `[start date, today]`, **not** clamped to the 90-day horizon; if the start date is more
    than 90 days ago, `strategy=longest` (EB returns everything from the earliest available
    transaction, ignores `date_to`); rows before the start date are dropped and counted;
  - full history is usually only available for **about one hour after authorisation**, so the
    backfill is **attended by default**: it runs from the browser right after connecting (or with
    "Sync now"), sending PSU headers (§6.4) so the background limit does not apply;
  - if the bank's required PSU headers cannot be sent (e.g. no usable client IP), the UI warns and
    lets the user start an **unattended** backfill anyway; if the bank refuses it (rate limit),
    nothing is written (§6.4) and the account stays in *needs backfill*;
  - scheduled runs skip accounts in *needs backfill* (status `skipped: backfill`) — they never start
    a backfill themselves;
  - `backfill_done_at` is set only after a complete backfill whose rows are all resolved or pinned;
    later runs use the incremental window.
- **Incremental syncs**: `strategy=default`, `date_to = today`, and
  `date_from = max(start date, horizon, min(checkpoint − overscan_days, oldest open pending row's date))`,
  where `horizon = today − 89 days` (many banks only serve 90 days after the first hour). Including
  the oldest open pending row keeps every pending row inside the fetched window, which the
  pending-void rule needs (§9.3).
- **Weekly deep re-read**: banks sometimes add transactions weeks after their booking date
  (reported up to ~2 months), outside the incremental window. Once a week a run re-reads the full
  window `max(start date, horizon)`. If a deep read fails (for example the bank's rate limit),
  nothing is written, the attempt is recorded and normal windows are used for 20 hours before
  retrying; user-present runs always do a due deep read. A complete backfill counts as a deep read.
- Dates are UTC on EB's side (`date_from`/`date_to` inclusive).
- Every fetch records its **coverage**: `[date_from, date_to]` plus `complete = true` only when all
  pages were read without error (§6.2). Partial fetches write nothing (§6.4).

### 6.1.1 Checkpoint rule

The checkpoint is the last date up to which everything is resolved:

```
checkpoint := min(date_to, (oldest unresolved record's date) − 1 day)   -- after a complete fetch
```

- A record is **unresolved** while its ledger state is `invalid` (failed pre-flight validation, e.g.
  currency mismatch), `conflict`, or `write_failed`. Unresolved records **pin** the checkpoint so they
  are fetched and retried after the cause is fixed (e.g. mapping corrected).
- States that release the pin: `written`, `confirmed`, `skipped_by_user` (the user chose "skip" on
  the Issues page), `deleted_in_wf`, `voided`, and statuses skipped by policy (§6.3).
- The formula is evaluated over **all** unresolved ledger entries of the account after every
  complete fetch — including empty ones and including unresolved entries the response no longer
  contains. With no unresolved entries, the checkpoint advances to `date_to`.
- An incomplete or skipped fetch never moves the checkpoint.
- Each ledger entry stores its **normalised record** (`record_json`, §14), so unresolved entries are
  retried from the ledger (e.g. after the mapping is fixed) even when the bank no longer returns
  them. Retries happen at the start of each account's PLAN step (§15).
- If the checkpoint (pinned or not, e.g. after a long consent lapse) falls behind the 90-day
  horizon, the fetch window is clamped to the horizon and a `gap_possible` issue (once while open)
  names the dates that could not be read: check the statement and enter them manually; resolve or
  skip the record that pinned it, if any. (Not built: offering a fresh backfill.)
- A first import asking for history older than the horizon that gets nothing older than
  horizon − 7 days back raises a `history_short` issue (the bank probably serves 90 days only;
  re-authorise and import within the first hour). The backfill still counts as done.
- Such a first import that returns **no transactions at all** is not marked done: some banks
  (BBVA, reported by another Enable Banking add-on) answer a too-old `date_from` with an empty
  list instead of `WRONG_TRANSACTIONS_PERIOD`. "Empty" means the raw response held no
  transactions at all (unreadable rows are `skipped_rows`, not an empty history). A
  `history_empty` issue explains it; the account is reported skipped with reason
  `history_empty`, a paused reason (run partial, `/status` unhealthy at once, no last success),
  and scheduled runs keep skipping it (reason `backfill`) until *Sync now* returns data or the
  user confirms the account really has no transactions, which marks the backfill done. An empty
  first import inside the horizon, or after a `WRONG_TRANSACTIONS_PERIOD` clamp to the horizon,
  is believable (90 quiet days) and counts as done.
- Every first import (not a preview) that completes records the start asked for, the earliest transaction the
  bank returned (none when empty) and when; the Accounts page shows it. Forgetting or undoing the
  account clears it (schema v7).

### 6.2 Pagination

- All parameters stay identical across pages; only `continuation_key` changes.
- An **empty page with a continuation key** means "keep going".
- Guard: a set of seen keys plus a 500-page cap. A repeated key or the cap ⇒ **error for the account**
  (nothing from this fetch is written). Never truncate silently. (Actual's guard only compared with
  the previous key and broke out silently; see §16.)
- Every page is a bank request (§6.4).

### 6.3 Transaction statuses

| EB `status` | Treatment |
|---|---|
| `BOOK` | Imported as `POSTED`. |
| `PDNG` | Imported as `PENDING` (default on, per-account opt-out; §9). |
| `HOLD`, `SCHD`, `CNCL`, `RJCT`, `OTHR` | Skipped, counted in the run report. |

We request without `transaction_status` filter (one call returns both BOOK and PDNG) when pending is
enabled for the account, otherwise `transaction_status=BOOK`.

### 6.4 Bank request limits and PSU headers

- Many banks allow **4 background (unattended) fetches per day** per account (PSD2 RTS art. 36(5)).
  EB decides "background" vs "online" by the **absence/presence of PSU headers**.
- **No local budget** (as built, §20): the sidecar does not count or refuse its own requests. It
  relies on the bank's answer: `ASPSP_RATE_LIMIT_EXCEEDED` (or HTTP 429 without a code) skips the
  account with reason `rate_limited`, sets a **6 h back-off** and notifies. Pagination is
  all-or-nothing (§6.2), so a refusal in the middle of a read imports nothing and the checkpoint
  stays. Each request is still logged in `api_calls` (kind, attended) for diagnosis.
- **Scheduled runs send no PSU headers** (EB FAQ: *"If the application itself triggers data fetching
  … no PSU headers should be provided"*).
- **User-triggered runs** ("Sync now", preview, import) count as user-present **only when the
  browser has a public IP** (typically behind a public reverse proxy). On a home LAN or `localhost`
  the client IP is private, so the request is unattended for the bank. When a public IP is
  available, they forward the real user's headers:
  `Psu-Ip-Address` (from `X-Forwarded-For` via `web.trusted_proxies`; private IPs are not sent),
  `Psu-User-Agent`, `Psu-Accept`, `Psu-Accept-Language`, `Psu-Accept-Encoding`. Banks listed in
  `psu_header_excluded_aspsps` (case-insensitive ASPSP name) never get them. A bank that answers
  `PSU_HEADER_NOT_PROVIDED` / `PSU_HEADER_INVALID` is retried **once without headers** and a
  `psu_rejected` issue suggests adding it to the list. (Not built: matching the bank's
  `required_psu_headers`, and preferring IPv4 — the client's address is sent as seen.)
- `WRONG_TRANSACTIONS_PERIOD` on a start date older than the 90-day horizon: retried once from
  the horizon (strategy `default`), with a `history_short` issue; a preview limited this way can
  still be imported.
- Default schedule: **once a day**. With a small window (checkpoint − `overscan_days`), most banks
  return a single page, so a run typically costs 2 requests (1 page + 1 balance), within the usual
  limit; the weekly deep re-read (§6.1) may cost a few more and simply runs when due.
- Resuming a fetch later with a saved `continuation_key` is **out of scope**: EB documents the key as
  "only valid in current session" with no lifetime guarantee.

### 6.5 Balances

- `GET /accounts/{uid}/balances`, preference order **CLBD > ITBD > ITAV > CLAV > XPCD > others**,
  restricted to the mapped account currency.
- Account currency `XXX` (multi-currency or unknown): pick balances per currency; the UI requires the
  user to choose which currency maps to the Wealthfolio account. That chosen currency becomes part of
  the bank-account key (§5.1); transactions in other currencies are skipped by policy and counted
  (they do not pin the checkpoint). For a single-currency account, a transaction in another
  currency is `invalid` (unexpected, pins the checkpoint, §6.1.1).
- A balance failure never blocks transaction import; reconciliation is then skipped for that run.

---

## 7. Transaction identity and mapping

### 7.1 Identity

1. With an `entry_reference`: `r:<entry_reference>:<booking date>` (the record date for pending rows),
   plus an occurrence suffix (`-2`, `-3`, …) when the same reference appears twice on the same day.
   **Banks reuse `entry_reference` across different transactions**: in the Enable Banking sandbox
   data, 6 references cover 130 distinct transactions (recurring standing orders, e.g. the same
   reference for a 1 500 DKK debit at every month end). The booking date is part of the ID so every
   occurrence is kept, and the ID never depends on the rest of the response (a recurring payment
   seen alone in a small incremental window gets the same ID as during the backfill). A changed
   amount on a known booked row keeps its ID and is still detected as a conflict. A pending row's ID
   changes when it books; the booked↔pending pairing (§9.2) links them.
2. Otherwise a **derived ID** (Actual-style): `d:` + first 32 hex chars of
   `sha256(account_hash | transaction_date ?? value_date ?? booking_date | amount | currency |
   indicator | counterparty name | counterparty IBAN | remittance joined | reference_number)`,
   **excluding `status`** and using `booking_date` last, so the ID usually survives pending→booked.
   Collisions inside one response get an occurrence suffix `-2`, `-3`, … (ordered booked-first, then by
   original order).
3. **Never** `transaction_id` (EB: *"may change if the list of transactions is retrieved again"*).

**Position-shaped references are not identities.** A reference that is only a date, or a date and
the row's position in that day (`2026-11-24T00:00:00-0`, `<date>-<n>`, `<date>.<n>`), is
renumbered whenever the bank inserts, removes or moves a row, so an old ID then points at another
transaction. Such rows get a derived ID (2); the reference is kept for display. One trial bank
sends them; Firefly III issue #13115 and Actual issue #8701 report the same pattern.

Known limitations of derived IDs (also documented in Actual's
`enablebanking-service.ts:213-233`), handled by the planner (§15):
- a change of amount, counterparty or remittance between two fetches changes the ID (typical for
  pending pre-authorisations whose amount is adjusted) → **pending amount-change pairing** (§9.2);
- if one of several same-day rows stops being returned (the window moved past it), or the bank
  reorders them, the occurrence suffixes shift or swap → a booked record whose ID points at an
  entry with different economics is matched to the **sibling** entry with the same base ID and the
  same fingerprint (no issue); only when no sibling fits is it a `changed` conflict. Matching runs
  in three passes (exact IDs, siblings, the rest) so it does not depend on record order; a record
  whose ID entry a sibling match claimed is a **new** transaction that took a shifted ID and gets a
  fresh unused occurrence ID (its own would collide with the other activity's idempotency key);
- a bank that changes the fields on booking yields a new ID → **booked↔pending pairing** (§9.2);
- a renamed reference or a renumbered day leaves a known transaction under an unknown ID, or a
  known ID on another transaction → **content pairing** (§15, R1): such a booked record is paired
  with the posted entry of the same date, amount, currency, direction and description (remittance
  and counterparty), identical rows by count, before anything is created or reported as changed;
  its ID becomes an alias. An entry whose own ID came back in the same read stays with that record
  (a change to report, not a row to give away), and a record without description is never paired
  by content (no evidence beyond its economics). Entries rebuilt from Wealthfolio have no description: they pair by
  economics only when every unmatched record of those economics reads the same and the
  counterparties do not differ. A row still to retry keeps its own ID (its idempotency key);
- a booked row the bank moves to another day, up to `RedateWindowDays` (3) → **re-date pairing**
  (§15, R2): its activity moves to the new day when that is certain, otherwise a `redate` issue
  asks the user.

`sourceRecordId` written to Wealthfolio = `eb:<account label>:<id>`, where the account label is the
first 12 hex characters of `sha256(identification_hash + "|" + currency)` (scoped to the bank
account, opaque, short enough for readability).

An **economics fingerprint** (`sha256(date | amount | currency | indicator)`) is stored per record. If
a known ID returns with different economics for a booked row ⇒ **conflict**: flagged in the UI and
notified, never overwritten automatically.

### 7.2 Field mapping

| Wealthfolio field | Source |
|---|---|
| `accountId` | Mapped Wealthfolio account. |
| `activityType` | See table below. |
| `activityDate` | `booking_date` → `value_date` → `transaction_date` (`YYYY-MM-DD`). Pending rows: `transaction_date` → `value_date`. Wealthfolio stores a bare date at the later of UTC midnight and local midnight (`wf:crates/core/src/utils/time_utils.rs:136-143`), so it shows the same day in UTC and in the user's timezone. |
| `amount` | `abs(transaction_amount.amount)` as a decimal string; direction from `credit_debit_indicator`. |
| `currency` | `transaction_amount.currency` (must equal the WF account currency, otherwise rejected + flagged). |
| `status` | `POSTED` (BOOK) or `PENDING` (PDNG). |
| `notes` | `<counterparty> · <remittance lines joined> [eb:<short id>]` (truncated to a safe length). Counterparty = **debtor** for credits, **creditor** for debits. SEPA prefixes (`EREF+`, `SVWZ+`, …) stripped. With neither a counterparty nor remittance text: the bank transaction code's `description`, else the transaction `note`, else `To/From account …<last 4 of the other IBAN>` (display only; never part of the ID or fingerprint). |
| `sourceSystem` | `"ENABLE_BANKING"` |
| `sourceRecordId` | §7.1 |
| `idempotencyKey` | §8.2 |
| `metadata` | Sent as a **JSON-encoded string** (`NewActivity.metadata: Option<String>`, `wf:crates/core/src/activities/activities_model.rs:424`; same on update, `:765`); search returns it decoded as an object (`:1226`). Content: `{ "enableBanking": { "v": 1, "bankAccount": "<hash12>", "recordId": "<id>", "recordIds": ["<id>", …], "fingerprint": "<hex>", "bankTxCode": "…", "mcc": "…", "direction": "CRDT\|DBIT", "counterparty": "<normalised name>" } }` — enough to rebuild the ledger (§8.4) |
| `fxRate`, `fee`, `tax`, `quantity`, `unitPrice`, `asset` | Not set (pure cash rows have no asset: `wf:crates/core/src/activities/activities_model.rs:154`). |

Activity type by Wealthfolio account type (`wf:crates/core/src/activities/activities_service.rs:1536-1565`
rejects DEPOSIT on credit cards):

| WF account type | CRDT (money in) | DBIT (money out) |
|---|---|---|
| `CASH` | `DEPOSIT` | `WITHDRAWAL` |
| `CREDIT_CARD` | `CREDIT` (refunds and repayments) | `WITHDRAWAL` |

Zero amounts are skipped and counted. Transfers between synced accounts are imported this way
too, then converted into linked transfers when the user turns that on (§7.4).

### 7.3 Account-type hint

EB `cash_account_type` → suggested WF type shown in the mapping UI only: `CARD` → `CREDIT_CARD`;
`CACC`, `SVGS`, `CASH` → `CASH`; `LOAN`/`OTHR` → warning "not supported". A mismatch between the hint
and the chosen WF account is a warning, not an error.

### 7.4 Transfers between synced accounts

Off by default (`transfers.link`). The banks tried so far send **no counterparty IBAN or name**,
so a transfer is recognised from the two imported rows:

- a DBIT and a CRDT entry on two different bank accounts, mapped to two different Wealthfolio
  **cash** accounts of one profile, same currency and amount, booked at most
  `transfers.window_days` (default 3) days apart;
- both descriptions (remittance lines) contain one of `transfers.keywords` as a **whole word**,
  ignoring case (default `VIR, VIREMENT, TRANSFER, TRANSFERT`). Without this check a monthly fee
  and its refund, or a card payment the day after a transfer, pair up;
- each side is the other's **only** possible match among every unlinked entry with a transfer word,
  including pending ones (then the pair waits) and entries older than the start;
- both entries were first seen after linking was first turned on (`transfers.since`, stored once
  in `settings`): rows imported earlier are never converted. A rebuilt entry, or one recorded
  again for an activity already in Wealthfolio (after its history was forgotten), takes its
  transaction day as first seen. A stored start that is not a time is replaced by now;
- an entry with no stored description (rebuilt ones) counts as a possible competitor but is never
  converted;
- every enabled cash account of the profile has a complete bank read up to both sides' dates
  plus `window_days`, since a competitor may be dated that much later: an account that failed,
  lags or was not synced cannot hide one, and a pair usually converts `window_days` after it
  happened. A bank that books a matching row later than that remains an accepted risk (undo with
  *Unlink*).

After every run that is not a dry run, the certain pairs of the last 60 days are converted with
`POST /api/v1/activities/convert-to-transfer` (Wealthfolio **3.13.1+**), which retypes both rows
to `TRANSFER_OUT`/`TRANSFER_IN` and links them (shared `sourceGroupId`,
`metadata.flow.is_external = false`) in one transaction, keeping the `enableBanking` metadata.
Converting after import means a row is never a transfer without its other side: Wealthfolio
withholds returns that depend on an unlinked transfer that is not marked external.
Both rows are re-read first; a row the user edited, deleted or linked, or that is no longer in
its mapped account, is left alone (counted as skipped); a row Wealthfolio could not read is
retried next run (`retry`). A refusal raises one `transfer_link` issue, and the pair waits until
it is hidden ("Hide and retry on the next sync").
The entry's `transfer_linked_at` and the new `updatedAt` are recorded.

Afterwards: Wealthfolio refuses to retype a linked row, so updates keep the type of any linked
activity (§8.3); undo keeps linked rows; a rebuild marks them converted. A wrong pair is undone in
Wealthfolio with *Unlink*. `wfeb transfers` lists, read-only, the pairs the rule finds among the
imported rows not linked yet, ignoring the start and the wait for every account, to try the rule
on past data.

---

## 8. Writing to Wealthfolio

### 8.1 Session, profiles and version

- **Login** at the start of each run: `POST /api/v1/auth/login {"password":…}`. The JWT comes only
  in `Set-Cookie: wf_session=…` (`wf:apps/server/src/auth.rs:386-422`); the client extracts it and
  sends `Authorization: Bearer <jwt>` (accepted first by `extract_token`, `auth.rs:533-570`).
- The server refreshes the cookie after 50 % of the TTL (default 60 min,
  `wf:apps/server/src/config.rs:97`); the client keeps the newest one, and re-logs in once on 401.
- Login is rate-limited to a burst of 5, then 1 per 12 s, per IP (`wf:apps/server/src/auth.rs:55-79`).
  The sidecar logs in at most once per run.
- **Profiles**: `POST /api/v1/profiles/get_profile_state` lists profiles; `POST
  /api/v1/profiles/unlock_profile {"profileId", "proof"?}` returns a `scopeId`; requests carry
  `x-wf-profile-scope: <scopeId>` (`wf:crates/core/src/profiles/mod.rs:19`,
  `wf:apps/server/src/profiles.rs:663-700`). The grant is tied to the login session: re-unlock after
  each login; lock-enabled profiles also idle out after 5 min. Wealthfolio keeps **one grant per
  login session** (`wf:crates/core/src/profiles/sessions.rs:31-55`): unlocking another profile
  replaces the previous grant, so a run processes mappings **grouped by profile** and the client
  re-unlocks once on 423. Each mapping stores its target
  **profile id**; with a single unlocked profile no header is needed.
- **Version check**: `GET /api/v1/app/info` → `version ≥ 3.13.0` (`wf:apps/server/src/api/settings.rs:294`),
  else the run aborts with a clear error.
- `GET /api/v1/healthz` (no auth) is used for a readiness hint in the UI.

### 8.2 Single write path: `POST /api/v1/activities`

All creates go through `POST /api/v1/activities` (one request per row) so that:
- `sourceSystem` can be `ENABLE_BANKING` (the import endpoint forces `"CSV"`,
  `wf:crates/core/src/activities/activities_model.rs:2393`);
- `status: "PENDING"` is possible (import only yields POSTED/DRAFT, `activities_model.rs:2327`).

The single-create path performs **only** the idempotency-key check; Wealthfolio's value-based
duplicate detection (`activities_service.rs:3913-3953`) runs on import paths only. A posted `id` is
ignored (the server assigns a UUID).

Request (`metadata` is a **JSON-encoded string**):
```json
{
  "accountId": "<wf-account-uuid>",
  "activityType": "WITHDRAWAL",
  "activityDate": "2026-11-15",
  "amount": "42.50",
  "currency": "EUR",
  "status": "POSTED",
  "notes": "GROCERY SHOP · CB 14/11 [eb:3f9a…]",
  "sourceSystem": "ENABLE_BANKING",
  "sourceRecordId": "eb:9c1d2e3f4a5b:ER123456",
  "idempotencyKey": "<hex sha256>",
  "metadata": "{\"enableBanking\":{\"v\":1,\"recordId\":\"ER123456\",\"fingerprint\":\"…\"}}",
  "needsReview": false
}
```

**Idempotency key** = `hex(sha256("source-record\x1f" + accountId + "\x1f" + sourceRecordId))` — the
exact format Wealthfolio uses for imports carrying a `sourceRecordId`
(`wf:crates/core/src/activities/idempotency.rs:130-137`), so a CSV import of the same rows would also
be recognised. An explicit key is preserved as-is (`activities_service.rs:5187-5197`) and enforced
by a unique index on `activities.idempotency_key` (unique across the whole profile database, all
accounts).

**Existence check and 409 recovery** (`POST /api/v1/activities/import/check-duplicates`,
`wf:apps/server/src/api/activities.rs:463-482,606-609`):
- Request `{"idempotencyKeys": [...]}`, response `{"duplicates": {"<key>": "<activityId>"}}`, only
  for keys that exist. Profile-scoped (`x-wf-profile-scope`); default 2 MB body limit, so keys are
  sent in chunks of 500.
- **Before creating**, the planner batch-checks the keys of all planned creates. A hit is re-read
  with `activityIdFilter` (§8.5): same account → ledger state `confirmed` with that activity id (no
  create). Different or archived account → `conflict` issue (only possible through manual key reuse
  or a collision).
- A duplicate key during the create (race with a concurrent writer) is reported by **3.13.0 as HTTP
  400 `internal_error`** (verified by the contract tests); **409 `DUPLICATE_ACTIVITY`** only arrives
  with the next release (upstream commit `c739cfc`, 2026-11-15). Neither body carries the id
  (`wf:apps/server/src/error.rs:485-500`). The client therefore resolves **any 4xx on a keyed
  create** through `check-duplicates`; a hit becomes a duplicate result carrying the existing id,
  and the same verification applies.

Rules:
- **Pre-flight validation in Go** (no batch validation endpoint on this path): allowed type per
  account type, currency match, non-zero amount, date sanity. Invalid rows are not sent; they become
  `invalid` ledger entries and pin the checkpoint (§6.1.1).
- **Never set `sourceGroupId`**: `DELETE` cascades to every row sharing it
  (`wf:crates/storage-sqlite/src/activities/repository.rs:117-119`).
- Rows are written in date order; per-account failures do not stop other accounts. A failed write
  becomes `write_failed` (retried next run, pins the checkpoint).

### 8.3 Updates, voids and deletes: the writer

**Rule.** The sidecar never overwrites what the user set in Wealthfolio, unless the user asks for it
in Issues, field by field. Every change to Wealthfolio goes through one package,
`internal/wealthfolio/wfwrite`, built so that this holds for future code too.

**Wealthfolio facts it relies on** (3.13.1; each one is a contract scenario in
`internal/wealthfolio/wfcontract`, run against the real server and the fake):
- `PUT /api/v1/activities` needs `id, accountId, activityType, activityDate, currency`. Omitted
  `notes` are **cleared**; every other omitted field (amount, status, needsReview, subtype,
  metadata, quantity, prices, fields added later) is **kept**; unknown keys are ignored;
  `metadata` is shallow-merged by top-level key.
- Every PUT, the sidecar's own included, moves `updatedAt` and sets `isUserModified`.
- Changing the amount **text** ("25" to "25.00" counts), the type, the account or the group
  **deletes the row's category splits**; notes, date and status do not.
- Categories (each with a source: `manual`, `import` or `rule`), splits and event tags live
  outside the row and **do not move `updatedAt`**. They are readable only for accounts covered by
  Spending (cash search with `activityIds`; outside Spending the search is simply empty).
- A **split review** (`/activities/split-effects`, `/activities/convert-to-transfer/split-effects`)
  sent back with the write makes it conditional: Wealthfolio refuses it if the row, its splits or
  its categories changed since, or if the write's effect differs from the reviewed one. For one
  side of a linked transfer the review lists both sides. A write without a review is accepted.
- A PUT on one side of a linked transfer also writes the other side: status and review-flag
  changes and a new amount travel; when either side comes from a bank, the other keeps its own
  date and notes. Retyping a linked side is refused. A conversion retypes both sides and clears
  their spending and income categories. `DELETE` removes the whole linked group and has no
  condition.

**Structure.**
- `internal/wealthfolio/internal/transport` holds the connection (login, cookies, profile grant,
  retries) with `Get`, `Query` (POSTs that only read) and `Mutate`. Go's `internal` rule lets
  only the read client (`internal/wealthfolio`, which never calls `Mutate`) and the writer use it.
- The writer exposes **intents**, never raw writes: `Create` (bank rows, the opening balance),
  `Adopt`, `Update` with `BookPending`, `UpdatePending`, `MoveDate`, `VoidFromBank`,
  `UserBankFigures`, `UserMoveDate`, `UserVoid`, `MarkUserKept`, `ConvertTransfer`, `UndoCheck` and
  `DeleteForUndo`, and the read-only `Touched`.
- `internal/archtest` fails the tests when code outside these packages addresses Wealthfolio's
  API, when the read client writes, when the writer sends from anywhere but its guarded functions,
  or when anything else records the writer's state.

**Touched.** An activity is the user's (*touched*) when:
- it carries a durable mark (`wf_activity_state.touched_at`, set once, never cleared; a trigger
  refuses any change);
- the sidecar has no proven baseline for it;
- its `updatedAt` differs from the baseline;
- its content differs at the same `updatedAt`, compared on the keys the baseline holds, so a field
  added by a newer Wealthfolio is not an edit;
- or Spending shows a category the user chose (not a rule's), a split or an event tag.

A finding is recorded for good. A baseline is stored only after the sidecar's own confirmed write,
or an adoption with proof (below). A touched activity's linked other side protects it too: a pair
is one unit.

**Field ownership** (`ownership.go`), what each intent may change:

| Intent | Untouched activity | Touched activity |
|---|---|---|
| bank: booking, pending update | notes, date, amount, type, status | status only, under rule S |
| bank: move date, void | notes, date, amount, type, status | nothing (an issue instead) |
| Issues: use the bank's figures | notes, date, amount, type, status | date, amount, status |
| Issues: move to the bank's day | notes, date | date |
| Issues: void | status | status |

The type never changes on a linked side. Deleting splits needs the user's confirmation in Issues.
**Rule S**: on a touched activity the bank changes the status only from the last status the sidecar
itself wrote and confirmed, and only to book a pending row or revive a row the sidecar voided. A
status the user set, an adopted one, or one after an unproven write is kept.

**Each update** re-reads the activity (and the other side of a pair), decides *touched*, and builds a
**minimal request**: the required fields and the notes as re-read (`clearedWhenOmitted` lists the
fields resent this way), plus each permitted change; the amount only when its value changes; the
date string byte for byte unless the day changes. Every other field, unknown ones included, is
omitted and so kept. Then:
1. it takes Wealthfolio's split review for every affected row;
2. it refuses a split deletion the user has not confirmed;
3. it checks the request independently of the code that built it;
4. it journals the write (`wf_write_journal`, with an operation id also written into
   `metadata.enableBanking.op`);
5. it sends the write with the review;
6. it re-reads every affected row and checks that only the fields the request changed did change
   (on the other side of a pair: the status and amount Wealthfolio carries over);
7. only then does it store the baselines.

A change beyond that is journaled as `post_violation` and makes the rows touched.

**Lost responses.** An unanswered write stays open in the journal, and the activity gets no other
write until the entry is resolved, which happens on its next read:
- **ours:** the row carries the operation id, shows what was asked, and nothing else changed;
- **not applied:** no operation id, and no `updatedAt` moved;
- **otherwise:** the user's for good, and the sidecar forgets its last status.

**Adoption** (re-import after a forgotten history or a lost database, rebuild, a pair found linked
already, a lost create): what the writer knows wins. Without a record, an activity is untouched only
with proof: the sidecar's own create (operation id and content), or `isUserModified` false with
nothing the user set outside the row. So after a lost database every activity the sidecar ever
updated counts as the user's, and bank corrections on it become issues.

**Spending off.** Updates go ahead (split deletions are still caught by the review). Wealthfolio
refuses categories, splits and event tags on an account outside Spending (a contract scenario pins
this), so an activity there is taken to have none: conversions and undo deletes go ahead. In an
account in Spending, an activity the cash search does not list is unknown: the conversion is
skipped, and undo keeps the row unless `-include-edited`.

**Voids.** `PUT {…, "status": "VOID"}`; VOID rows never affect balances and stay visible. A
vanished pending row the user touched is kept (`pending_kept` issue), never voided by the bank.

**Deletes** are used only by `wfeb undo`, through `DeleteForUndo`. It re-reads each row immediately
before deleting it, and keeps linked or retyped rows always; it keeps touched, categorised or
unknown rows unless `-include-edited`.

### 8.4 Source of truth and ledger

- **Wealthfolio is the source of truth.** The SQLite ledger is a cache that maps
  `(bank_account, record id)` → WF activity id, fingerprint, status, state, last-written `updatedAt`.
- The ledger can be **rebuilt** from Wealthfolio with the paginated reader (§8.5) per mapped account,
  keeping rows whose `sourceSystem == "ENABLE_BANKING"` (client-side filter) and reading
  `sourceRecordId`, `status` and `metadata.enableBanking` (including the `recordIds` alias set,
  §9.2). The UI exposes "Rebuild ledger from Wealthfolio"; it also runs
  automatically when the DB is new but mappings are restored. Each rebuilt or restored activity is
  adopted through the writer (§8.3): one it cannot prove untouched stays the user's.
- Even without a ledger, keys + `check-duplicates` prevent duplicates.

### 8.5 Reading from Wealthfolio

`POST /api/v1/activities/search` (`wf:apps/server/src/api/activities.rs:38-127`,
`crates/storage-sqlite/src/activities/repository.rs:860-1049`) is wrapped in one paginated reader:

```json
{ "page": 0, "pageSize": 200, "accountIdFilter": ["<id>"],
  "dateFrom": "2026-10-01", "dateTo": "2026-11-17",
  "sort": { "id": "date", "desc": false }, "includeCashBalances": false }
```
- `page` is 0-based and `pageSize` is required and unclamped; the reader loops until it has read
  `meta.totalRowCount` rows. Only the `date` sort (activity_date, created_at, id) is a total order,
  so it is always used.
- No server-side `sourceSystem`/`status` filters: both are filtered client-side.
- `dateFrom`/`dateTo` are interpreted in the **Wealthfolio user timezone** setting
  (`activities.rs:99-106`); the reader widens the range by one day on each side and filters on the
  returned `date` client-side.
- The response row exposes notes as **`comment`**, plus `status`, `isUserModified`, `updatedAt`,
  `sourceSystem`, `sourceRecordId`, `idempotencyKey`, `metadata` (object, or null if not valid JSON)
  and, when requested, `cashBalance`, `cashBalanceCurrency`, `cashBalanceScope`
  (`activities_model.rs:1190-1238`).
- `activityIdFilter` fetches specific rows (re-reads before updates, 409 verification).
- Archived accounts are always excluded, so mapped accounts must not be archived (§10.1).

---

## 9. Pending transactions

Enabled **by default**, with a per-account opt-out. Inspired by Actual Budget, with the gaps found in
its implementation fixed (Actual never updates the amount on a match, never removes vanished pending
rows, and lets one existing row absorb several incoming rows in its ID phase).

### 9.1 Principles

- Pending rows are created with `status: "PENDING"`. Wealthfolio ignores non-POSTED rows for cash
  balances, holdings and valuations (`wf:crates/core/src/activities/compiler.rs:39-40`,
  `cash_balances.rs:125-137`), so they never double-count.
- A pending row is **promoted in place** (`PUT status: POSTED`) when its booked version arrives,
  which keeps the Wealthfolio activity id and the user's category/notes.
- A pending row that disappears is **voided** (`status: VOID`), never deleted.
- **Booked wins**: once a ledger row is POSTED, any pending copy of it in a later (or the same)
  response is ignored.
- **VOID revival**: if a voided row's identity (ID or alias) later comes back as **booked**, the
  existing activity is restored in place to `POSTED` with the booked values (same activity id; its
  idempotency key is preserved by Wealthfolio, so creating a new row would collide anyway). If the
  user edited it, the user-edit rule applies (§8.3). A voided row that comes back as **pending** is
  restored to `PENDING`.
- **Identity aliases**: every bank ID that has been paired to a ledger entry (booked↔pending,
  pending amount change) is recorded as an alias in `ledger_aliases` (§14) **and** in the activity's
  `metadata.enableBanking.recordIds` array (written with the same PUT), so it is recognised in
  phase 1 of every later run and survives a ledger rebuild. Aliases are many-to-one. Exception: an
  ID linked by content pairing (§7.1, §15 R1) is recorded in `ledger_aliases` only, so unchanged
  rows get no Wealthfolio write; after a ledger rebuild they are paired by content again.

### 9.2 Matching (see §15 for the full planner)

1. **Booked by ID**: a booked record whose ID (or alias) is a known ledger row ⇒ promote if that row
   is PENDING, restore it if VOID, otherwise no-op / conflict check.
2. **Booked ↔ pending pairing**: an unmatched booked record and an unmatched open pending ledger row
   with the same direction and the **same amount**, dated within ±`match_window_days` (default 7)
   ⇒ promote; the booked ID becomes an alias (above) so it is never created twice. Several
   candidates: closest date, then equal normalised counterparty; still ambiguous ⇒ `conflict`
   issue holding the booked record (no create; pins the checkpoint until the user picks the match
   or chooses "create as new").
3. **Pending by ID**: a pending record whose ID is a known open pending row ⇒ update amount/date if
   they changed. If its ledger row was already consumed by a booked record ⇒ ignored (superseded).
4. **Pending amount-change pairing** (derived IDs change when a pre-authorisation amount is
   adjusted): within one **complete** fetch, an open pending ledger row whose ID was not returned and
   exactly one new pending record with the same direction, currency, non-empty normalised
   counterparty and date ±2 days, and no other candidate on either side ⇒ same row, update its
   amount and record the new ID as an alias. Ambiguous ⇒ `conflict` issue holding the new records:
   nothing is created and none of the candidate pending rows is voided until the user decides
   (pick a match, or "create as new").
5. Everything left over ⇒ create (booked as POSTED, pending as PENDING).

A booked amount that differs from its pending amount (hotel, fuel, tips) does not pair in step 2:
the booked row is created and the pending row is later voided.

### 9.3 Void rule (vanished pending)

An open pending row is voided only when **all** hold:
- it was absent from **2 consecutive complete fetches** whose coverage (§6.1) included its date
  (the fetch window always includes the oldest open pending date, so this is normally every run);
- at least `vanish_after_days` (default 10) have passed since it was last seen;
- it was not edited by the user (§8.3). Otherwise the row is **kept** (`kept_at`): one
  `pending_kept` issue (offering *Delete this pending activity*), no further void attempts, and it no longer widens the
  fetch window; it is tracked again if the bank lists it again (a deep re-read reaches it).

Incomplete, failed or skipped fetches never count as absences. A pending row older than the
90-day horizon cannot be re-checked: a `pending_stale` issue (once per row) asks the user to *Void
it* or *Keep it as pending*. (Before 2026-11-19 the `pending_kept` issue only fired when the void
rule first applied at exactly the second missed fetch, i.e. never with the default 10 days, and the
stale issue did not exist.)

---

## 10. Reconciliation and onboarding of existing accounts

Reconciliation is **flag-only**: the sidecar never writes balancing entries.

### 10.1 Mapping validation and balance check

Mapping validation (UI and every run): the Wealthfolio account must be `CASH` or `CREDIT_CARD`,
`trackingMode` `TRANSACTIONS` or `NOT_SET` (not `HOLDINGS`), not archived, same currency as the
bank account. Wealthfolio only computes per-row running balances for such accounts, and only when
their posted history holds no securities (`wf:crates/core/src/activities/cash_balances.rs:113-140`).

Balance check (each run, if a balance was fetched):
- Bank side: the preferred **booked** balance (§6.5) and its reference date, signed using the
  balance's `credit_debit_indicator` when present (`DBIT` ⇒ negative).
- Wealthfolio side: a dedicated query, independent of the sync window — the reader (§8.5) with
  `accountIdFilter`, `dateTo` = reference date, `sort: {id: "date", desc: true}`,
  `includeCashBalances: true`, paging until the first **POSTED** row; its running `cashBalance` is
  used. No POSTED row at all ⇒ Wealthfolio balance 0. It is the
  balance *after* that row, computed over the whole history (`activities_service.rs:6857-6926`).
  Used only when `cashBalanceScope == "ROW"` and `cashBalanceCurrency` equals the account
  currency; otherwise the account shows "reconciliation unavailable".
- Credit cards: Wealthfolio reports the amount owed as **negative** (`cash_balances.rs:439-466`),
  matching the usual bank convention for a card balance. A setup check compares both signs on the
  first sync and asks the user to confirm the convention once if the gap is closer with the sign
  flipped. `/valuations/latest` is not a fallback: it excludes `CREDIT_CARD` accounts.
- `gap = bank − wealthfolio`. If `|gap| > tolerance`, the account shows the gap. The first gap is
  the opening balance (no issue). A different gap raises a `balance_gap` issue (notified) only when
  the next sync sees it again (`pending_gap`): a bank balance often counts a row a day before the
  row is listed. A change is measured from `accepted_gap`. An open gap issue closes by itself when
  the gap returns to the value it started from (with every later gap issue), and all of them
  close once the balances agree.
  Forgetting an account's history clears both values.
- **Opening balance** (when the preview's box, ticked by default, asks for it; the preview runs the
  same checks and only offers the box when they pass, otherwise it shows why): the preview of a
  first import into a `CASH` account also reads the bank balances, right after the transactions
  (one more attended request), so balance and imported rows describe the same moment. After the
  import, one activity brings Wealthfolio's balance to that bank balance, only if it is a closing
  booked balance (`CLBD`: an intraday `ITBD` or an opening `OPBD` does not cover all of its day's
  rows) or, when the bank gives no `CLBD` in the currency, an expected balance (`XPCD`), with its
  own `reference_date` no older than the opening date; nothing of the period was
  excluded, unreadable (invalid amount, no date, other currency, no direction), invalid, held or
  failed; every row of the target is this account's import; and no opening exists yet. It is a
  `DEPOSIT` (a `WITHDRAWAL` when the gap is negative) of `|gap|` at the reference date, `POSTED`,
  dated the day before the earliest imported `POSTED` transaction, under `eb:<short>:opening`
  (idempotency key as usual), outside the ledger; its id and `updatedAt` are kept on the mapping
  (schema v8) so `undo` keeps it when the user edited it, unless `-include-edited`. `rebuild` skips
  it. The regular balance check runs after it with a fresh balance, so a transaction booked since
  the preview shows as a gap until the next sync imports it. When asked but not created, the run
  report says why (`opening_skipped`); credit cards are never handled. The preview shows the
  balance used and the activity it would create. From an `XPCD` balance the box is offered
  **unticked**, with a warning: an expected balance may count pending card payments the bank
  does not list, so the opening can be off by them until the user corrects it (the next balance
  check shows the gap). Some banks return only `XPCD`.

### 10.2 Onboarding existing accounts

Because mappings target **existing** Wealthfolio accounts, older manual/CSV rows have no
`sourceRecordId` and will not be deduplicated, and money held before the start date is missing.
Safeguards:

- The mapping screen shows the account's **last existing activity date** and suggests
  `start date = next day` (choosing the target fills it in). An earlier date is refused, and the
  refusal, on that account's card with the typed values kept, offers the confirmation checkbox;
  it is not shown before.
- **Dry-run preview, required** before an account's first write (decided 2026-11-19): lists what
  would be created, and highlights *likely overlaps* (same direction and amount within ±2 days on a
  row without an EB `sourceRecordId`). Only **unambiguous** overlaps are pre-selected: the
  bank row and the existing activity must be each other's unique closest match, by days apart,
  then by the words their descriptions share (lower case, accents removed). Identical bank rows
  (same day, amount, direction and words) are interchangeable: as many are pre-selected as there
  are matching activities. Wealthfolio dates are compared and shown as the local day (its UI and
  CSV import store local midnight in UTC). The user can exclude individual rows (stored as
  `skipped_by_user` in the ledger).
- *Import* (the preview's button, which counts the rows to import) imports the **preview's own fetch** (kept in memory, at most 1 h
  old, same window, Wealthfolio account, currency and pending setting as when previewed), so the
  bank is called once. Exclusions are recorded only once the engine accepts the preview. A sync on an account that still
  needs its first import is skipped as `preview_required`; *Import without preview* (dashboard,
  confirmation checkbox) and `wfeb sync -no-preview` are the explicit bypasses.
- The overlap warning on the mapping screen ignores activities the sidecar imported itself (they
  have bank ids), so it only appears for real manual history.
- After the first sync, the UI shows the **suggested opening-balance amount**
  (`bank balance − Wealthfolio balance`) with instructions to enter it manually in Wealthfolio
  (e.g. one DEPOSIT dated the day before the start date).
- The setup guide documents these steps.

### 10.3 Detecting user changes

Wealthfolio emits no events for activity changes (`/events/stream` only carries market, portfolio,
asset and broker-sync events). Each run reads the account's window with the paginated reader (§8.5)
and compares it with the ledger:
- ledger row missing in Wealthfolio ⇒ `deleted_in_wf`; the sidecar **does not re-create it**;
- the writer decides whether the user touched a row, from its own state, `updatedAt`, content and
  the categories, splits and event tags Spending shows (§8.3). On a touched row, later bank changes
  move only the status (rule S); economic differences and voids become issues (§9.3).

Two guards keep a broken target from looking like mass deletions (§20, readiness review):
- **Target check**, before any bank request: the mapped account must still exist, be active, not
  archived (archived accounts are excluded from search), keep its type and not be tracked by
  holdings. Otherwise the account is skipped (`mapping_invalid` issue, deduplicated).
- **Vanish guard**: when search returns no row at all, or at least 5 and at least 50 % of the
  tracked activities vanish at once, nothing is marked deleted and the account is skipped
  (`vanish_guard` issue). The user confirms ("Yes, I deleted them"), which sets a one-shot
  override used by the next sync. Fewer deletions are honoured as before.
- `rebuild` also restores entries wrongly marked `deleted_in_wf` whose activity still exists.
- **Ledger ownership**: a bank account's ledger belongs to the Wealthfolio account it was imported
  into (`bank_accounts.ledger_wf_account_id`). Mapping it to another account is refused, mapped or
  not (unmapping keeps the history); syncs skip such a mapping (`mapping_moved`). *Unlink and forget
  history* (under Advanced) clears the ledger (activities stay in Wealthfolio) and allows it.

---

## 11. Web UI

Server-rendered `html/template` pages enhanced with htmx 4 (partial updates) and one small script,
`static/ui.js` (busy buttons, confirmations before destructive actions, filling the start date,
the preview's live count and filter). The CSP allows no inline script or style, and every page
works without JavaScript. No external assets; everything embedded. Tables stack on narrow
screens. The look follows Wealthfolio's Classic theme, in light and dark.

### 11.1 Authentication

- Login form asks for the **Wealthfolio password**. Verification options considered:
  - default: constant-time comparison with the password in `WFEB_WEALTHFOLIO_PASSWORD_FILE` (no round-trip,
    no consumption of Wealthfolio's 5/min login limit);
  - the password is also verified against `POST /api/v1/auth/login` at startup so a wrong secret is
    detected early.
- If Wealthfolio runs with `WF_AUTH_REQUIRED=false` (no password), the UI refuses to start unless
  `WFEB_WEB_ALLOW_UNAUTHENTICATED=true` is set explicitly (documented: LAN-only / proxy auth).
- Sidecar session: random 256-bit ID in an `HttpOnly; Secure; SameSite=Lax` cookie, stored in SQLite,
  TTL `web.session_ttl`. Local login rate limit (5/min per client IP, trusted-proxy aware).
- CSRF: `http.CrossOriginProtection` on all non-GET routes. No mutating endpoint is reachable
  without a session, except `/enablebanking/auth_callback` (which only accepts a valid, unused `state`).

### 11.2 Pages

| Page | Content / actions |
|---|---|
| **Dashboard** | Getting-started list until the first import is done; open-issue banner; per account: Wealthfolio target, synced-up-to date, balance check in words, consent badge, first-import preview or Sync. "Sync now". |
| **Banks & owners** | Connections per application; Connect / Re-authorise / Disconnect; consent expiry. |
| **Connect wizard** | Owner → country → bank (searchable) → consent length → redirect; callback result; paste-URL fallback; offer immediate backfill. |
| **Account mapping** | Each bank account (+ joint-account sources) → Wealthfolio profile + account (existing only; validated: CASH/CREDIT_CARD, trackingMode TRANSACTIONS/NOT_SET, not archived, same currency), start date (with suggestion), pending on/off, type hint, currency choice for `XXX`. |
| **Preview** | Dry-run of the next/first sync with overlap highlighting and per-row exclude. |
| **Runs** | History with per-account counts (created, confirmed, updated, moved to the bank's new date, relinked under new ids, deleted, skipped by status, conflicts, errors), duration; transfers linked, left alone, to retry or refused. |
| **Issues** | Conflicts, balance gaps, invalid/failed rows pinning the checkpoint (with **Skip** to release it), ambiguous pairings (**pick the match** or **create as new**), rows the bank may have moved to another day (**pick the imported row** or create as new), bank-vs-user economic differences on edited rows, vanished pending rows not voided because edited or too old; decisions first; hide/skip. |
| **Settings** | Account holders (status from Enable Banking, check again, replace key, remove when no connection uses it); sync schedule (times of day or cron line, next runs, a warning above 4 a day); sync rules; transfers between synced accounts (on/off, transfer words, window); notification destinations (count and services only) and test; Wealthfolio profile passwords (names only); deployment values with the variable that set each, secrets shown as "a file is set". Locked fields are disabled; errors show in their section with the typed values kept. |
| **Add an account holder** | Wizard: how to create the application, the exact redirect URL with a copy button, owner + application ID + key file (or pasted key); checked with `GET /application` on submit: rejected → not kept; inactive or redirect URL missing → kept with the fix shown; unreachable → kept, "not checked". The dashboard checklist and the connect page point to it while there is no application. |

---

## 12. Scheduling, notifications, observability

### 12.1 Scheduler

- gocron v2 jobs, singleton mode:
  - `sync` — `sync.times` (daily at each time) or `sync.schedule` (cron); default 06:00 local
    time, once a day; updated in place when the setting changes;
  - `consent-check` — daily: session status + expiry warnings;
  - `housekeeping` — daily: prune auth states, old sessions, run history (> 180 days).
- Per-account isolation: one account failing never aborts others. Run status: `ok`, `partial`,
  `error`, `skipped` (reason: `rate_limited`, `consent`, `backoff`, `backfill`, …). A read cut
  short by the bank never writes a partial import (§6.4).
- CLI `wfeb sync --once [--account …]` for cron/ops; exit codes: 0 ok, 1 error, 2 partial,
  75 already running, 78 config error.

### 12.2 Notifications (Shoutrrr)

| Event | Default |
|---|---|
| Consent expires in N days (14, 3) / expired / revoked | on |
| Sync failed for an account (after retries) | on |
| Rate limited (429) | on (once per back-off period) |
| Account skipped: bank rate limit reached (6 h pause) | on (once per day) |
| Row pinning the checkpoint (invalid / conflict / write failed) | on |
| Balance gap appeared / changed | on |
| Conflict detected | on |
| Pending row kept for review | off |
| Sync succeeded | off |

Messages contain account labels and counts only — no amounts, IBANs or counterparties — plus a link to
the relevant UI page (`public_base_url`). Repeated identical alerts are suppressed
(`notifications_sent` table).

### 12.3 Health and logs

- `GET /healthz` → `200 ok` when the process is up and SQLite is writable (used by Docker HEALTHCHECK).
- `GET /status` (UI session, or `Authorization: Bearer <web.status_token_file>` for monitoring) →
  JSON: version, last run, per mapped account its last status/reason, checkpoint and consent expiry,
  and the number of open issues (no amounts), plus per account `paused` and `last_success`.
  HTTP 503 (`healthy: false`) when there is no run yet, the last run failed at run level or
  finished more than 48 h ago, an enabled account is **paused** (skipped for `breaker`,
  `vanish_guard`, `mapping_invalid`, `mapping_moved` or `consent`: such a skip also makes the
  run `partial`), or an enabled account completed no sync for **48 h** (rate limit, back-off, a first
  import waiting for its preview; a new mapping counts from its creation).
- `log/slog` structured logs. **Never** amounts, IBANs, names, remittance text or raw bodies.
- The run report holds counts only (per account also `rekeyed` and `redated`); transfer linking
  adds `transfers: {linked, skipped, retry, failed, unsupported}`.
- A run that fails before reaching any account (Wealthfolio unreachable, wrong password,
  unsupported version) sends a `Bank sync failed` notification, once a day.

---

## 13. Security

- The Wealthfolio password and status token come from files. Enable Banking private keys,
  notification URLs and profile passwords are stored in SQLite: write-only in the UI (never
  rendered, echoed in errors or logged; `ListEBApps` does not select the key), and the database,
  its `-wal` and `-shm` files are 0600 (tested). Backups of `/data` therefore hold the keys.
- SQLite file permissions 0600; container runs as non-root (`65532`), read-only root FS, only
  `/data` writable; `cap_drop: [ALL]`, `no-new-privileges`.
- Wealthfolio on an internal Docker network; the sidecar talks HTTP internally. If Wealthfolio sets
  `WF_CORS_ALLOW_ORIGINS`, the configured `origin` header is sent.
- OAuth-like `state` is random, single-use, TTL-bound and bound to the application.
- Callback validates: single `state`, single `code`, `error` param handling, session's `aspsp` equals
  the bank chosen in the wizard.
- CSRF protection; session cookies `HttpOnly; Secure; SameSite=Lax`; strict CSP (`default-src 'self'`).
- Supply chain: pinned module versions, `govulncheck` in CI, image pinned by digest, SBOM attached to
  releases.

---

## 14. Data model (SQLite)

```sql
-- schema v1 (migrations/0001_init.sql); timestamps are RFC 3339 UTC text
CREATE TABLE eb_apps (            -- Enable Banking applications, added in the UI (v10: key in the row)
  app_id TEXT PRIMARY KEY, owner TEXT NOT NULL, validated_at TEXT, last_error TEXT,
  name TEXT, environment TEXT, private_key_pem TEXT, created_at TEXT);
CREATE UNIQUE INDEX eb_apps_owner ON eb_apps (owner COLLATE NOCASE); -- v11: one application per owner

CREATE TABLE settings (           -- v10: UI-edited settings that differ from their default, and the
                                  -- internal transfers.since (§7.4); value is JSON
  key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TEXT NOT NULL);

CREATE TABLE wf_profile_passwords ( -- v10: lock passwords of Wealthfolio profiles
  profile_name TEXT PRIMARY KEY, password TEXT NOT NULL, updated_at TEXT NOT NULL);

CREATE TABLE auth_states (
  state TEXT PRIMARY KEY, app_id TEXT NOT NULL, aspsp_name TEXT NOT NULL, aspsp_country TEXT NOT NULL,
  psu_type TEXT NOT NULL, valid_until TEXT NOT NULL, created_at TEXT NOT NULL, expires_at TEXT NOT NULL,
  used_at TEXT);

CREATE TABLE eb_sessions (
  session_id TEXT PRIMARY KEY, app_id TEXT NOT NULL, aspsp_name TEXT NOT NULL, aspsp_country TEXT NOT NULL,
  status TEXT NOT NULL, valid_until TEXT NOT NULL, authorized_at TEXT, closed_at TEXT,
  required_psu_headers TEXT, last_checked_at TEXT, last_error TEXT);

CREATE TABLE bank_accounts (       -- one row per real account: (identification_hash, currency), §5.1
  id INTEGER PRIMARY KEY, identification_hash TEXT NOT NULL, currency TEXT NOT NULL, -- chosen currency if EB reports XXX
  display_name TEXT, iban_masked TEXT, cash_account_type TEXT, product TEXT,
  UNIQUE (identification_hash, currency));

CREATE TABLE bank_account_sources ( -- joint accounts: one per (session, account)
  bank_account_id INTEGER NOT NULL REFERENCES bank_accounts(id), session_id TEXT NOT NULL
  REFERENCES eb_sessions(session_id), account_uid TEXT, psu_status TEXT,
  PRIMARY KEY (bank_account_id, session_id));

CREATE TABLE mappings (
  bank_account_id INTEGER PRIMARY KEY REFERENCES bank_accounts(id),
  wf_profile_id TEXT, wf_account_id TEXT NOT NULL, wf_account_type TEXT NOT NULL, currency TEXT NOT NULL,
  start_date TEXT NOT NULL, import_pending INTEGER NOT NULL DEFAULT 1, enabled INTEGER NOT NULL DEFAULT 1,
  checkpoint_date TEXT, backfill_done_at TEXT,  -- null ⇒ needs backfill (§6.1)
  last_pages_needed INTEGER,                    -- §6.4 pre-flight estimate
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
  -- later versions add the reconciliation, deep-read, history and opening columns, and
  -- v13: accepted_gap, pending_gap (§10.1)

CREATE TABLE ledger_entries (
  id INTEGER PRIMARY KEY, bank_account_id INTEGER NOT NULL REFERENCES bank_accounts(id),
  record_id TEXT NOT NULL,                 -- §7.1 id that created the entry
  wf_activity_id TEXT, source_record_id TEXT NOT NULL, status TEXT NOT NULL, -- PENDING|POSTED|VOID
  state TEXT NOT NULL,   -- resolved: written|confirmed|skipped_by_user|deleted_in_wf|voided
                         -- unresolved (pin the checkpoint, §6.1.1): invalid|conflict|write_failed
  fingerprint TEXT NOT NULL, tx_date TEXT NOT NULL, amount TEXT NOT NULL, direction TEXT NOT NULL,
  counterparty_norm TEXT,                  -- for pending amount-change pairing (§9.2)
  first_seen_at TEXT NOT NULL, last_seen_at TEXT NOT NULL,
  missed_complete_fetches INTEGER NOT NULL DEFAULT 0, -- void rule (§9.3)
  record_json TEXT NOT NULL,               -- latest normalised record, for retries (§6.1.1)
  kept_at TEXT,                            -- v6: a vanished pending row the user edited, kept
  transfer_linked_at TEXT,                 -- v12: converted into one side of a linked transfer (§7.4)
  UNIQUE (bank_account_id, record_id));

CREATE TABLE ledger_aliases (      -- every bank id paired to an entry (§9.1, §15 R1); many-to-one
  bank_account_id INTEGER NOT NULL, record_id TEXT NOT NULL,
  ledger_entry_id INTEGER NOT NULL REFERENCES ledger_entries(id),
  PRIMARY KEY (bank_account_id, record_id));

CREATE TABLE fetch_coverage (      -- one row per fetch attempt (§6.1)
  id INTEGER PRIMARY KEY, bank_account_id INTEGER NOT NULL, run_id INTEGER NOT NULL,
  date_from TEXT NOT NULL, date_to TEXT NOT NULL, complete INTEGER NOT NULL, pages INTEGER NOT NULL,
  attended INTEGER NOT NULL, error TEXT);

CREATE TABLE api_calls (           -- log of bank requests (diagnosis)
  bank_account_id INTEGER NOT NULL, at TEXT NOT NULL, kind TEXT NOT NULL, attended INTEGER NOT NULL);

CREATE TABLE backoffs (
  bank_account_id INTEGER PRIMARY KEY, until TEXT NOT NULL, reason TEXT NOT NULL);

CREATE TABLE runs (
  id INTEGER PRIMARY KEY, trigger TEXT NOT NULL, started_at TEXT NOT NULL, finished_at TEXT,
  status TEXT, report_json TEXT);

CREATE TABLE issues (
  id INTEGER PRIMARY KEY, kind TEXT NOT NULL, bank_account_id INTEGER, ledger_entry_id INTEGER,
  detail_json TEXT, created_at TEXT NOT NULL, acknowledged_at TEXT);

CREATE TABLE notifications_sent (dedupe_key TEXT PRIMARY KEY, sent_at TEXT NOT NULL);
CREATE TABLE web_sessions (id TEXT PRIMARY KEY, created_at TEXT NOT NULL, expires_at TEXT NOT NULL);
CREATE TABLE run_lease (id INTEGER PRIMARY KEY CHECK (id = 1), holder TEXT, expires_at TEXT);
```

---

## 15. Sync algorithm (per run)

```
acquire run lease
load + validate config; login WF; check version ≥ 3.13.0
for each enabled mapping (deterministic order):
  validate mapping (§10.1); if backoff active / consent invalid → skipped(backoff|consent)
  if backfill_done_at is null and run is scheduled → skipped(backfill)            -- §6.1
  unlock profile if needed; source := healthiest session for the bank account
  window := backfill ? [start, today] (strategy longest if start < today − 90d)
                     : [max(start, horizon, min(checkpoint − overscan, oldest open pending date)), today]

  FETCH  transactions page by page (pagination guard, each page logged)
         → on guard error / rate limit / EB error: record coverage(complete=false),
           write nothing for this account, keep checkpoint, continue with next account
         record coverage(complete=true); then balance (best effort)

  NORMALISE records {id, status, economics, counterparty_norm, fields};
            drop outside window; policy-skip unsupported statuses / foreign currency on XXX (§6.3, §6.5)
            order: booked before pending, then date, amount, id (deterministic)

  LOAD   ledger rows for the account (open pending rows + rows in window)
         WF rows in window via paginated reader (§8.5) → detect deleted_in_wf; the writer decides touched rows (§8.3, §10.3)

  PLAN   (consumed sets on both sides: records and ledger rows; each matched at most once;
          ids resolved through ledger_entries.record_id and ledger_aliases)
    P0 retry unresolved ledger entries (invalid / write_failed) from record_json
    P1 booked by id/alias:
         ledger PENDING → promote; ledger VOID → restore POSTED; ledger POSTED same fingerprint → noop;
         ledger POSTED different fingerprint → conflict; deleted_in_wf/skipped_by_user → noop
         (touched targets: status only under rule S, §8.3)
    R1 booked records with a description, not matched by id or whose id points at another
         transaction: paired with a posted entry whose own id did not come back in this read, of
         the same fingerprint and description (remittance + counterparty),
         identical rows by count → alias only (written/confirmed, held, deleted, skipped entries)
         or retry under the entry's own id (invalid/write_failed); entries rebuilt from Wealthfolio
         pair by fingerprint when every such record reads the same; then the sibling rule (§7.1),
         then a known id whose entry differs → conflict, or a fresh occurrence id
    R2 (complete fetch) re-dates: remaining booked records vs unused posted entries of the same
         direction and amount 1–3 days away (RedateWindowDays); strong link = the record's own
         entry, or the same non-empty description with the entry inside the read; groups of
         linked records and entries are applied only when every link is strong, no open pending
         row could be the record, and the group is 1:1 or identical rows (by count) → move the
         activity's date (touched: unchanged + economics issue); otherwise held: own-id
         record → `changed` conflict, other → `redate` conflict listing the candidates
    P2 booked ↔ open pending pairing (same direction & amount, ±match_window_days,
         closest date, then counterparty) → promote + alias; ambiguous → conflict (no create)
    P3 pending by id/alias: ledger row consumed by P1/P2 → ignore (booked wins);
         open pending → update amount/date if changed; VOID → restore PENDING; POSTED → noop
    P4 pending amount-change pairing (complete fetch only, §9.2 rule 4) → update amount + alias;
         ambiguous → conflict holding the records (no create, candidates excluded from P6)
    P5 remaining booked → create POSTED, unless it is a lookalike: identical (date, amount,
         currency, direction; the counterparty is ignored since banks rewrite it) to a POSTED
         entry inside the coverage whose own record this fetch did not return ⇒ held as a `lookalike` conflict (the bank changed its id);
         the user answers Same (alias, no write) or New (create).
         Remaining pending (if enabled) → create PENDING
    P6 open pending ledger rows not consumed: if date ∈ coverage → missed_complete_fetches += 1,
         else unchanged; void if §9.3 holds (touched → issue instead)
    seen rows → last_seen_at = now, missed_complete_fetches = 0

  BREAKER (not on backfills) planned creates dated in the period earlier complete fetches
          covered, ending 2 days before its end: ≥ 5 and ≥ 20 % of the fetched records of that
          period ⇒ write nothing, keep the checkpoint, `breaker` issue + notification; the user's
          "Import anyway" sets a one-shot override for the next run
  VALIDATE planned creates/updates (type per account type, currency, non-zero) → invalid
  PRECHECK check-duplicates for all planned create keys → confirmed (same account) / conflict (§8.2)
  EXECUTE in date order: creates (409 → resolve via check-duplicates), then promotions/updates/voids,
          each update preceded by an activityIdFilter re-read (§8.3); failures → write_failed
  CHECKPOINT  min(date_to, oldest unresolved date − 1 day) over all unresolved entries  -- §6.1.1
              (backfill: set backfill_done_at when the backfill fetch was complete)
  RECONCILE   if balance fetched: query latest POSTED row ≤ reference date (§10.1);
              scope ROW + same currency → gap issue when a changed gap is seen on two syncs
  store last_pages_needed
record run report; send notifications; release lease
```

---

## 16. Inspirations review

| Project | Shape | Does well (borrowed) | Does less well (avoided) |
|---|---|---|---|
| **kdamiani/wealthfolio-sync** (Python, MIT) | Docker sidecar for EU brokers | Matches by provider id not name; validate-then-import with exact accounting of results; WF re-read as source of truth; secrets from files; logs without amounts; file lock; status file; hardened compose; CI contract tests against a real Wealthfolio. | Re-reads whole history every run; fixed schedule; no notifications; per-source code rather than config. |
| **michaelgriscom/wealthfolio-simplefin-sidecar** (TS, MIT) | Docker sidecar, holdings snapshots | Minimal container shape; daily scheduler + `--once`; `/status` returning 500 on failure; config reload per run; per-account failure isolation. | Drops negative cash; unauthenticated `POST /sync`; no retries; holdings only. |
| **Infinitihub/wealthfolio-snaptrade-sync** (TS, no license) | CLI + systemd | Ledger advanced only after confirmed import; `import/check` first; BigInt decimals; "flag, don't fix" drift checks; distinct exit codes. | `forceImport: true` + ledger ⇒ duplicates after partial failures; name-based account matching; hard-coded TZ/currency. *(No license: ideas only, no code reuse.)* |
| **2manyvcos/enable-actual** (TS, MIT) | EB → Actual sidecar | Docker + web UI shape; checkpoint + overscan window; checkpoint only on success; uid remapping via `identification_hash`; ntfy expiry alerts; run reports. | No tests; plaintext key in state; unbounded pagination; float amounts; no balances; no PSU/429 handling; in-memory auth state; no UI auth. |
| **actualbudget/actual** native EB (TS, MIT) | Server-side provider | PSU header forwarding for user-triggered syncs (IPv4 fallback, exclusions); derived IDs stable across pending→booked; pending import with fuzzy reconciliation; typed errors; sensitive-log channel. | Callback `state` not checked against issued states; in-memory auth maps; consent capped at 90 d; pagination guard breaks silently; `transaction_id` fallback; float balances. |
| **atsamour/wealthfolio-enable-banking-addon** (TS, no license) | WF add-on (needs patched WF) | Best data-integrity logic: strict decimal parsing, seen-key pagination guard that throws, `strategy=longest`, bindings by `identification_hash`, conflict detection, privacy-aware errors, excellent EB setup guide. | Requires patching Wealthfolio; manual-only; no pending; no scheduling. *(No license: ideas only.)* |
| **open-banking-io/wealthfolio-openbanking-io-sync** (TS, MIT) | WF add-on via paid aggregator | Balance-type preference list; "needs reconnect" state. | No dedupe (tag written, never checked); swapped counterparty names; single page fetch; name-based account matching. |
| **orangeboyChen/wealthfolio-connect-self-hosted** (Go, AGPL) | Fake Wealthfolio Connect backend | Clean Go layering; documents WF's broker sync data shapes. | Emulates a private contract (fragile); synthetic auth; frontend auth URL is build-time in current WF; brokers only. |
| **Xavava/wealthfolio-enable-banking-sync** (TS, MIT) | WF add-on, no patch (3.13.1 network broker) | Empty `strategy=longest` answer kept as not-synced (BBVA returns `[]`, not `WRONG_TRANSACTIONS_PERIOD`; adopted as `history_empty`); `GET /application` redirect check (adopted); notes fallback to bank description/note/masked IBAN (adopted); "history given" display (adopted); own-account transfers by IBAN (to try, IDEAS.md). | Manual sync only; reference IDs without occurrence suffix (same-reference collisions) and `transaction_id` fallback; no ledger, pending, budget or PSU headers; state check skipped for a pasted bare code; one connection per bank. |
| **wealthfolio/wealthfolio** v3.13.0 | Target | `sourceRecordId` idempotency, running cash balances, profiles, `/app/info`. | No API tokens for `/api/v1`; import forces `sourceSystem=CSV` and cannot create PENDING; no activity change events. |

### 16.1 Could this be a Wealthfolio add-on? (checked against v3.13.1, 2026-11-21)

Wealthfolio 3.13.1 removed the original reason for a sidecar: add-ons can now call allow-listed
HTTPS hosts through a host broker (`crates/core/src/addons/network.rs`), in desktop and web
(`apps/server/src/api/addon_network.rs`) modes, with the bearer token injected from add-on
secrets (encrypted `secrets.json` under `WF_SECRET_KEY` on the server, OS keychain on desktop).
The sidecar stays, for these reasons:

**Blocking**
1. **No unattended execution.** Add-on code runs only in an open Wealthfolio window (iframe;
   eager add-ons at load, routed ones on first visit). There is no server-side runtime or
   scheduler, so no daily sync, no notifications, no `/status`. "Sync when Wealthfolio opens"
   is the best available; not opening it for ~90 days loses history beyond the bank horizon.
2. **No mutual exclusion.** Every open window or paired device runs its own copy, and add-on
   storage replicates between devices with lag and no transactions or locks: the lease and
   transactional ledger (§9, §15) have no equivalent, so concurrent syncs could double-import.

**Workable but costly**
3. **Duplicate-protection fields are untyped.** SDK `ActivityCreate` lacks `sourceSystem`,
   `sourceRecordId` and `idempotencyKey`, and search filters lack `dateFrom`/`dateTo`/
   `activityIds`/`includeCashBalances`. In 3.13.1 they still reach the backend (the host passes the
   object and positional arguments through to the same commands as `/api/v1`), but that is
   undocumented and would need contract tests on every Wealthfolio version. `import()` forces
   `sourceSystem=CSV` and cannot create PENDING rows.
4. **Ledger in key-value storage:** ≤ 250 KB per value, replicated, no transactions; the ledger
   (~1 KB per row) must be sharded, and crash recovery would lean on rebuild-from-Wealthfolio.
5. **Full rewrite** of ~8.5k lines of Go and ~6.8k lines of tests in TypeScript (RS256 via
   WebCrypto works; decimals need a library).
6. **PSU headers** are allowed by the broker, but the sandboxed add-on cannot see the user's IP
   (only an IP-echo host through the broker); otherwise every call is unattended (§6.4).
7. Requires Wealthfolio ≥ 3.13.1.

**Not blocking:** HTTPS-only, 2 MB response and 120 s timeout limits suit Enable Banking; add-on
routes receive the query string, so the bank can redirect to `https://<wealthfolio>/addons/<id>`
(the desktop app needs a pasted code instead); deletes via `saveMany({deleteIds})`; transfer
linking via `linkTransfer`.

**Hybrid (add-on UI over the sidecar):** the broker refuses private, loopback, link-local and
`.local` addresses (`is_blocked_ip`), so an add-on could reach the sidecar only through a public
HTTPS hostname, not the Docker network or LAN. Kept as an idea (IDEAS.md, idea I).


---

## 17. Testing strategy

- **Unit tests** (table-driven, fixtures in `testdata/`):
  - EB normalisation: amounts/sign, counterparty direction, SEPA prefix stripping, dates, `XXX` currency;
  - identity: `entry_reference`, derived IDs, collision suffixes, stability pending→booked;
  - pagination: repeated key, cyclic keys (A→B→A), empty pages with keys, page cap;
  - planner: every branch of §15 — consumed sets (two records claiming one ledger row in the ID
    phase), booked and pending copies of the same transaction in one response, booked↔pending
    pairing incl. ambiguity, pending amount-change pairing, coverage-gated VOID (incomplete fetch,
    out-of-window pending, touched), conflicts, aliases, deleted-in-WF;
  - checkpoint: pinned by invalid/conflict/write_failed (also when absent from the response),
    released by skip, empty complete window, retry from `record_json`, pin behind the 90-day horizon;
  - backfill: longest window kept beyond 90 days, scheduled runs skip *needs backfill*, null page
    estimate;
  - VOID revival (booked and pending), alias persistence across runs and ledger rebuild, ambiguous
    pairings held without create/void, status-only promotion of touched rows;
  - reconciliation reference row outside the fetch window;
  - bank rate limit: a read cut short writes nothing and pauses the account;
  - 409 → check-duplicates resolution, cross-account key hit → conflict;
  - reconciliation: ROW vs DAY scope, currency mismatch, credit-card sign;
  - consent duration unit conversion (seconds vs days);
  - mapping per account type (CREDIT_CARD never emits DEPOSIT);
  - idempotency key compatibility with Wealthfolio's Rust implementation (golden vectors);
  - JWT claims; PSU header all-or-none; error-code mapping.
- **HTTP fakes**: `httptest` servers for EB and WF. The WF fake (`internal/wealthfolio/wffake`)
  models the behaviours of §8.3, and its own tests run the same contract scenarios and response
  shapes as the real server, so it cannot drift.
- **Edit-protection tests** (§8.3):
  - a **matrix**: every kind of user edit (each field, VOID, needs-review, manual / imported /
    rule categories, splits with Spending on and off, event tags, a field from a newer
    Wealthfolio) × every write trigger (booking, pending update, re-date, bank and Issues void,
    Issues accept, keep, conversion on either side, undo with and without `-include-edited`);
    then more syncs;
  - lost history, lost database, rebuild and lost responses;
  - the matrices and their neighbours run on the fake in every test run, and on the real server
    in the contract run (`internal/syncer/matrix_contract_test.go`): one container and one login
    (Wealthfolio allows five a minute) for the run, fresh accounts per test, and the user's edits
    made through the API as Wealthfolio's screens make them (`internal/wealthfolio/wfreal`). Only what needs
    an injected fault (a lost response, an edit at the instant of a write) or what the API cannot
    do (an imported category, a field of a newer version) stays fake-only;
  - a **model-based test** (`pgregory.net/rapid`, 200 sequences by default, `WFEB_MODEL_CHECKS`
    for more): random sequences of edits, Spending switches, server changes, faults and writes,
    checked after each write against the ground truth with its own copy of the ownership table;
  - **structural tests** (`internal/archtest`);
  - writer unit tests, each guard checked by removing it.
- **Contract tests** (CI, `testcontainers-go`): start the official Wealthfolio 3.13.x image with a
  password, create a profile and accounts, run create/update/search/409 paths, verify running
  balances with PENDING vs POSTED vs VOID, `check-duplicates` returning ids, PUT semantics (notes
  cleared when omitted, metadata shallow merge, `is_user_modified`, `updatedAt` changes, category
  splits dropped on amount change), metadata as JSON string in / object out, search pagination and
  user-timezone date filters. The §8.3 facts, a schema snapshot of every response shape
  (`testdata/wf-schema/<version>.json`) and the writer's main cases run against the real server too.
  `versions.txt` lists the verified versions; `make wf-check WF_IMAGE=…` runs it all against a
  candidate image, and a weekly CI job runs it against `:latest`. An unverified version syncs with a
  warning (run report, `/status`, dashboard, one issue per version).
- **EB sandbox** (manual / optional CI with secrets): Mock ASPSP (pages of 10, custom uploaded data
  including PDNG rows) to exercise auth, pagination and pending lifecycle end-to-end.
- **Static checks**: `go vet`, `staticcheck`, `govulncheck`, `sqlc vet`.

---

## 18. Milestones

| Milestone | Scope | Exit criteria | Status |
|---|---|---|---|
| **M0 — Skeleton** | Repo layout, config loading, SQLite + migrations, WF client (login, profiles, app info, accounts, activities CRUD/search), contract tests, Dockerfile. | Contract tests green against WF 3.13; M0 verification items of §19 resolved. | ✅ Done |
| **M1 — Connect & first sync** | EB client (JWT, ASPSPs, auth, sessions, accounts, balances, transactions, errors, pagination guard), multi-app config, connect wizard + paste fallback, mapping UI, booked-only manual sync, ledger. | Sandbox bank connected; booked rows land once in WF; re-runs create nothing. | ✅ Done (611/611 sandbox transactions, idempotent) |
| **M2 — Unattended** | Scheduler, run lease, checkpoint/overscan, PSU headers, backoffs, pending lifecycle, user-change detection, ledger rebuild. | Two weeks of real-bank runs with no duplicates; pending rows correctly promoted/removed. | ✅ Built; real-bank soak **pending** (sandbox data has no pending rows) |
| **M3 — Trust & UX** | Dry-run preview, onboarding safeguards, reconciliation, issues page, notifications, run history, consent warnings. | Gap and conflict flows tested; notifications received. | ✅ Done |
| **M4 — Release** | Docs (setup guide, EB registration, compose example), hardened image, SBOM, release automation, v1.0.0. | Fresh-install walkthrough by a second person succeeds. | ✅ Built; walkthrough and first release **pending** |

---

## 19. Open questions and risks

**Verified in M0 by the contract tests against `wealthfolio/wealthfolio:3.13.0`:** login with a
Secure cookie over plain HTTP, version check, profile selection, PENDING creates excluded from
running balances, metadata string in / object out, `comment` naming, idempotency key identical to
Wealthfolio's import key, duplicate detection via `check-duplicates` (3.13.0 answers 400, not 409),
PUT semantics (omitted amount kept, omitted notes cleared, metadata shallow merge, `updatedAt`
changes, `isUserModified` set, key preserved), VOID excluded from balances and VOID → POSTED
revival, credit-card rules (DEPOSIT rejected, CREDIT accepted, owed amount negative), date filters
and the descending reference query, delete freeing the key.

Verified since against 3.13.1: the facts of §8.3 (split deletion by amount text, categories and
their sources, event tags, split reviews, linked-pair propagation, conversion and group delete).

**Still to verify:** `profiles/unlock_profile` proof semantics for lock-enabled profiles.

Resolved by code reading: the single-create path has no value-based duplicate check (only the
idempotency key), so pre-existing manual rows are never auto-matched — overlaps are handled by the
onboarding safeguards (§10.2); `check-duplicates` returns the existing activity id (§8.2).

**Enable Banking:**
- Whether banks count the 4/day unattended limit per endpoint or per account, and whether each
  continuation page is a separate bank call (EB keeps no cache; design assumes every call and page
  counts, §6.4).
- Whether `identification_hash` is unique across currency sub-accounts sharing an IBAN (design keys
  by hash + currency defensively, §5.1).
- Whether `https://localhost/...` redirect URLs are accepted for production restricted apps
  (reported to work by one project; not documented).
- JWT clock-skew tolerance (undocumented; we back-date `iat` by 30 s).
- Mock ASPSP passing through uploaded PDNG rows (likely, untested).
- Linked-account cap per restricted application (unpublished).
- Joint accounts under the terms: our reading is that a co-holder may link them; not explicitly stated.
- Terms may change (free restricted use is a policy, not a contract).

**Wealthfolio:**
- The REST API is internal and unversioned; breaking changes are possible between minor versions.
  Mitigation: version check, contract tests per WF release, supported-version matrix in README.
- Login rate limit is per IP; the sidecar shares nothing with the browser, but repeated misconfigured
  runs could lock it out for a minute.
- **Deletes have no condition**: an edit or a new link made in the milliseconds between undo's
  re-read and its `DELETE` can be lost. It needs the user to edit during an undo run.
- **Event tags** are not covered by the split review; they are checked just before each write.
- **An account taken out of Spending** keeps the categories, splits and event tags it had, but the
  sidecar can no longer see them. A conversion then clears such a category (splits are still
  protected: the conversion's review would remove them, and the sidecar refuses that), and undo
  deletes the activity with them.
- **After a lost response**, a user edit that the user then reverted to exactly what the lost write
  left cannot be told from that write (the sidecar never saw the write's `updatedAt`). The row then
  holds only what the sidecar wrote, so nothing is lost, but it is not marked as the user's.
- **After a lost database** every activity the sidecar ever updated counts as the user's (no seal):
  bank corrections on them become issues.
- A future Wealthfolio could keep user data the API does not expose, or change what an omitted field
  does. The omission scenarios and the weekly job catch the second; only a check before upgrading
  prevents it.
- Idempotency keys are unique across the whole profile database; a key hit in another account is
  reported as a conflict, never reused.
- Search date filters use the Wealthfolio user-timezone setting; the reader widens and re-filters
  (§8.5).

**Product decisions to revisit later:**
- UI login verifies the password locally against the configured Wealthfolio password (§11.1); an
  alternative is verifying against Wealthfolio's login endpoint on each UI login.
- Default notification set (§12.2) and default schedule (once a day since 2026-11-19).
- Default pending windows (`match_window_days` 7, `vanish_after_days` 10, 2 consecutive complete
  fetches, amount-change pairing date tolerance ±2 days).
- Credit-card sign confirmation on first sync (§10.1).

---

## 20. As built: deviations and findings

What changed while implementing, and why. Sections above have been updated where noted.

**Found in real data or real servers**
- **`entry_reference` is not unique** (sandbox sample data: 6 references for 130 transactions,
  recurring standing orders). Using it alone silently dropped 130 of 611 transactions. Record IDs
  are `r:<entry_reference>:<booking date>` plus an occurrence suffix (§7.1).
- **Wealthfolio 3.13.0 reports a duplicate idempotency key as HTTP 400 `internal_error`**; 409
  `DUPLICATE_ACTIVITY` is unreleased. Any 4xx on a keyed create is resolved through
  `check-duplicates`, which returns the existing id (§8.2).
- **One profile grant per Wealthfolio login session**: syncs process mappings grouped by profile,
  and the UI uses its own Wealthfolio client (separate session) so it never steals the sync's
  grant (§8.1).
- `WF_COOKIE_SECURE` accepts `auto|true|false`; with authentication on, Wealthfolio refuses to
  start unless `WF_CORS_ALLOW_ORIGINS` is explicit (contract tests, compose example).
- Signing in to the Enable Banking control panel in the middle of a Mock ASPSP authorisation
  loses the authorisation; users must sign in first (README).
- The image sets `WFEB_CONFIG`, which the strict environment override check rejected: reserved
  `WFEB_*` names are now excluded (found by booting the example stack).

**Decisions taken during implementation (with the user)**
- Callback path `/enablebanking/auth_callback` (as registered in the sandbox application).
- *Sync now* is user-present (PSU headers, no background limit) **only with a public client IP**;
  on a LAN it is unattended for the bank (§6.4).
- Reconciliation: the **first** gap after the initial import is the opening balance (shown with
  instructions, no issue); later changes raise a `balance_gap` issue. Credit-card sign convention
  is a per-account setting instead of a first-sync prompt (§10.1).
- Issue kinds: `ambiguous` (held record: match / create / skip), `changed` (bank changed an
  imported row: accept / keep), `economics` and `pending_kept` (user edits preserved),
  `invalid` and `conflict` (skip), `balance_gap`. Issues link the ledger entry they concern.
- The first-import preview is kept in memory for 30 minutes (amounts are never persisted);
  overlapping rows are pre-selected for exclusion (since 2026-11-19: only unambiguous 1-to-1 ones).
- Activity metadata also stores `direction` and the normalised `counterparty`, so a ledger
  rebuilt from Wealthfolio still pairs pending rows.
- Extra CLI commands: `rebuild -account ID`, `healthcheck` (Docker health check without a shell),
  `undo -account ID [-yes] [-include-edited]` (2026-11-19: full rollback of one bank account —
  deletes its imported activities, keeps those the user edited unless asked, always keeps those
  linked to others (`sourceGroupId`: Wealthfolio deletes a linked group together, e.g. both sides
  of a transfer — contract-tested) or retyped by the user, never touches manual ones, and resets the account so the next import starts with a preview).
- Notifications use Shoutrrr's one-shot `SendContext`; its `logger://` service therefore prints
  nothing and is not suitable for testing (use a `generic://` webhook).

**Pre-production hardening (readiness review, 2026-11-19)**

Codex, opencode and a Claude reviewer assessed readiness for real banks; each finding was
reproduced with a test before being fixed (red-green). Decisions taken with the user:
- Archived or missing Wealthfolio targets skip the account; a vanish guard (empty search, or
  ≥ 5 and ≥ 50 % of tracked activities vanishing at once) waits for the user's confirmation
  before marking anything deleted (§10.3).
- Duplicate protection against banks changing transaction ids (§15): a per-row **lookalike hold**
  (answers: Same / New only) plus a run-level **breaker** at ≥ 5 and ≥ 20 % new rows dated in an
  already-read period. New rows dated after the last sync (outages) never trip it; backfills are
  exempt.
- Bank-specific errors (§6.4): `psu_header_excluded_aspsps` is honoured, rejected PSU headers fall
  back to one unattended retry, and `WRONG_TRANSACTIONS_PERIOD` clamps the start to the 90-day
  horizon with a `history_short` issue.
- Hardening: redirect messages are signed (no text injection through crafted links), the login
  limiter forgets expired addresses, web session ids are stored as SHA-256 hashes (existing
  sessions end once), the bank's error text was kept out of logs and run reports (code only; reversed below), and
  `check-config` parses the private keys.
- Re-authorising a bank supersedes the older session of the same application and bank when the
  new one covers all its accounts: it is marked `SUPERSEDED`, closed at Enable Banking, and no
  longer reported as a lost connection. The compose file pins the image version (`WFEB_VERSION`).
- Codex review of these fixes found, and tests now cover: a kept pending row could be paired with
  another payment of the same amount (kept rows now match only by their own id); two accounts of
  the same connection could be merged, overwriting one's bank link (refused, and not offered);
  `/status` read only the latest run, so a single-account run hid another account's pause (each
  account's latest report is used); a `pending_kept` issue stayed open after the bank listed the
  row again (closed, and Void refused); a reset kept `last_success_at`.
- Docs: a tested backup/restore procedure (both databases, stopped, archived inside a container to
  keep the uid-65532 ownership), `trusted_proxies` limited to the proxy's own address, and a VPN or
  proxy-authentication recommendation for internet-exposed UIs.
- `/status` and the run status reflect paused accounts at once and accounts without a completed
  sync for 48 h (§12.3).
- Pending rows the user edited and the bank dropped are **kept** (no repeated void attempts, no
  90-day windows), with one `pending_kept` issue; open pending rows older than the horizon raise a
  `pending_stale` issue with Void / Keep (§9.3).
- Rows the bank sent but that cannot be read (unreadable amount, no date, another currency on a
  multi-currency account) raise a `skipped_rows` issue with the counts; cancelled, rejected or
  held statuses stay silent (second readiness review).
- A transaction without a credit/debit indicator is only imported when its amount is negative
  (debit); a positive one is skipped with a `no_direction` issue instead of being guessed.
- Final Codex review of these changes (2026-11-19) found, and tests now cover: a new transaction
  taking a shifted occurrence ID was dropped; preview exclusions were saved before the preview was
  validated; a preview could be imported into a different target; "Same transaction" did not check
  the target activity still exists; `/status` answered 200 with no run.
- Same-day occurrence suffixes that swap or shift are matched by sibling (same base ID, same
  economics) instead of raising false `changed` conflicts (§7.1).
- Short history and checkpoint jumps beyond the bank's horizon are reported (`history_short`,
  `gap_possible`) instead of being silent (§6.1.1).
- An empty first import over a period older than the horizon stays pending with a
  `history_empty` issue instead of being marked done (§6.1.1).
- Notes fall back to the bank's transaction-code description, its note, or the other side's
  masked IBAN when a row has no counterparty or remittance text (idea from the Xavava add-on).
  Rows already imported keep their notes: notes are only resent when a row is updated anyway (§7.2).
- The Accounts page shows how much history the bank gave on the first import (§6.1.1).
- The API contract tests pass unchanged on Wealthfolio 3.13.1; CI runs them on 3.13.1 only,
  and the example compose file uses 3.13.1. 3.13.0 stays the accepted minimum (owner's choice),
  untested in CI since. The redirect URL check ignores case in the
  host name only, as Enable Banking does.
- **No local request budget** (§6.4): the sidecar no longer counts its unattended requests or
  refuses runs, previews or balance reads by itself, and a due weekly re-read always runs; the
  bank's own rate-limit answer pauses the account for 6 h. The local count blocked a preview the
  user ran from `localhost`, where no PSU headers can be sent, although the bank answered.
  `sync.unattended_calls_per_day` is ignored with a startup warning; open `deep_read_due` issues
  are closed (schema v9); `api_calls` is kept as a log.
- The opening balance can be created by the first import (§10.1), offered on the preview with
  the box ticked; previously it was always left to the user.
- The opening balance may also come from an expected balance (`XPCD`) when the bank gives no
  closing booked one (some banks return only `XPCD`): offered unticked, with the amount and a warning
  (§10.1), rather than refused.
- Preview overlaps: equal date distances are broken by shared words, and identical bank rows
  are matched as a group (§10.2), because same-amount payments on the same day were left for
  manual review, and a history imported from CSV can hold fewer identical rows than the bank.
- Wealthfolio activity dates are read as the local day everywhere (preview, suggested start date,
  balance at a date, dates resent on update or void, rebuild, undo range): the first 10
  characters of the stored UTC time gave the previous day east of UTC, and resending them moved
  user-edited dates.
- Enable Banking error text is shown in full (code, message, detail or raw body, capped) in logs,
  run reports, the UI and notifications, for troubleshooting; this reverses the earlier code-only
  rule. It may repeat bank text with names or account numbers, and notifications carry it
  through external services.
- The deploy compose file defaults to the `latest` image (`${WFEB_VERSION:-latest}`), the
  owner's choice over a required pin; the README warns that any pull may upgrade and migrate,
  and `WFEB_VERSION` still pins an exact version or a minor line (`0.1`), both published by
  the release workflow.
- The application check (`GET /application`, at startup and with `check-config -online`) also
  fails when the callback URL derived from `public_base_url` is not among the application's
  registered redirect URLs (exact match), and records its name and environment for the
  dashboard. `check-config -online` does not open the database; a rejected request (HTTP 4xx
  other than 429: app id, key or clock) is an error, a network failure or outage a warning.
- `GET /status` is implemented (token or session; 503 when unhealthy) and whole-run failures are
  notified; the never-implemented `log.sensitive_debug` option was removed (§12.3).
- A ledger cannot be moved to another Wealthfolio account, even after unmapping; forgetting the
  imported history is the explicit way out (§10.3).
- The first-import preview is **required** (explicit bypass available), the import reuses the
  preview's fetch, and only unambiguous one-to-one overlaps are pre-selected (§10.2).
- Default schedule **once a day** (balance included) (§6.4). (A local request budget, with a
  rolling 24 h − 15 min window and page estimates, was built here, then removed: see below.)

**Dependencies**
- `nicholas-fedor/shoutrrr` doubles the binary size (≈ 26 MB, image ≈ 20 MB) because it bundles
  every notification service.
- `go-co-op/gocron/v2` depends on `robfig/cron/v3` (unmaintained since 2021) for cron parsing only.
- `sqlc` lives in a separate `tools/` module; v1.31 mis-numbers SQLite parameters when positional
  `?` and `sqlc.arg()` are mixed in one list (avoided, documented in the queries).

- **UI pass (2026-11-22)**: plain-language labels throughout (run summaries such as "3 new, 1
  pending now booked", skip reasons and statuses in words, the balance gap as "Wealthfolio is X
  lower than the bank", consent as active / ending in N days / expired); a getting-started list on
  the dashboard; open issues as a banner and a navigation count; mapping errors shown on the
  account's card with the form kept, and the overlap and shared-account confirmations shown only
  on the refusal that needs them; destructive actions (disconnect, forget history) styled as such
  and confirmed; Issues sorted with decisions first, each resolution confirmed in words.

- **Settings in SQLite (2026-11-23)**: the YAML file is gone. Deployment values come from
  `WFEB_*` variables; everything else is edited on a Settings page and applied without a
  restart; an env variable still fixes a setting and locks it in the UI (§4). Account holders are
  added through a wizard that checks the application with Enable Banking before keeping it;
  private keys, notification URLs and profile passwords live in the database, write-only in the
  UI (§13). The sync schedule accepts times of day as well as a cron line. `check-config` now
  checks the environment and secret files; `-online` reads the applications from the database
  (when there is one) instead of the config.

- **Own-account transfers (2026-11-23)**: idea D planned to match the counterparty IBAN, but the
  real banks send none (no `creditor_account`, `debtor_account`, `creditor` or `debtor` on any
  transaction of the trial). Pairs are found from amount, date window and a transfer word in both
  descriptions, unique on both sides: on the trial data this found the transfers with no wrong or
  ambiguous pair, where amount and date alone gave many wrong pairs. Conversion uses
  Wealthfolio's own convert-to-transfer (3.13.1), after import, for new rows only (§7.4). The
  contract tests now run against 3.13.1.

- **Review of transfers and the first days of real data (2026-11-28)**:
  - A pair now waits until every cash account is read up to its date plus `window_days`: reads
    end today, so a pair dated today converted before a competitor dated the next days could be
    read. Re-recorded rows keep their age, each activity must still be in its mapped account,
    and a damaged `transfers.since` is replaced instead of stopping the sidecar.
  - One bank sends `entry_reference` as the booking date plus the row's position in the day
    (`2026-11-24T00:00:00-0`). When it moved two booked rows to the next day, every id of the day
    shifted: two false `changed` issues and the moved pair imported twice. Others report the same
    pattern (Firefly III #13115, Actual #8701; whisper-money treats such references as no id).
    Position-shaped references are now no identity (§7.1), booked rows the ledger does not know by
    id are paired by content before anything is created (R1), and rows moved up to 3 days are
    moved in Wealthfolio (R2; Wealthfolio 3.13.1 accepts a new date on a linked transfer side).
    The ids already stored are kept: the first sync after the upgrade pairs them by content and
    writes nothing to Wealthfolio. A changed row whose activity the user deletes is settled.
  - A bank balance counted a row a day before the row was listed: the gap moved for one sync and
    back, leaving two issues. A changed gap is now reported when two syncs see it, and its issue
    closes when the gap returns (§10.1).

**Edit protection, rebuilt 2026-11-29.** An audit found ways the sidecar could lose or forget a
user's edits. Rebuild, re-import, already-linked pairs and Issues voids took the current state as a
baseline. Categories, splits and event tags were invisible, because they do not move `updatedAt`.
Issues "Use the bank's version" overwrote notes and type. Undo deleted rows without a record, and
an edited opening on a second run. A status the user set could be revived. Nothing guarded the
milliseconds between re-read and write, and a lost run lease did not stop the run. The ledger's
baseline (`wf_updated_at`) was replaced by the writer of §8.3 (schema v14 adds its state and
journal; v15 drops the old columns). A lost lease now cancels the run. The model-based test then
found four further gaps, fixed before release: a lost response proven ours could adopt a later
user edit; the review flag hid behind the status; an unproven write left a stale last status; a
field added by an upgrade looked like an edit.

**Enable Banking behaviour, investigated 2026-11-18** (live probes against the sandbox,
`internal/enablebanking/probe_test.go`; documentation; other projects' issue trackers)

| Question | Finding | Evidence |
|---|---|---|
| Is each transactions page a bank request? | Yes: the continuation key is a signed payload wrapping the bank connector's own cursor (account id, dates, bank continuation key); Enable Banking "does not store, cache" data. Each page is one bank request (§6.4). | live probe, EB FAQ and CTO blog |
| Per-endpoint or per-account counting of the 4/day limit | Bank-specific (e.g. BBVA limited transactions while balances still worked); no rate-limit headers exist; only `ASPSP_RATE_LIMIT_EXCEEDED`, which pauses the account (§6.4). | community issues; live headers |
| Does `GET /sessions/{id}` reach the bank? | No (the bank-touching calls are `/accounts/*`). The daily consent check costs nothing. | EB API reference, community |
| `continuation_key` lifetime | Reusable for at least 3 minutes, returns the same page; any other parameter change gives `WRONG_CONTINUATION_KEY`. Lifetime of the bank cursor is unknown: resuming across runs stays out of scope. | live probe |
| Redirect URL matching | Exact: scheme, port, path, query string and trailing slash all matter; host case is ignored. Production refuses `http`; `https://localhost:<port>` works. | live probe, community |
| JWT | `aud` must be a string (an array is rejected); `iat` 60 s ahead accepted, 5 min ahead rejected ("can not be issued in the future"); TTL ≤ 86 400 s exactly; no leeway after `exp`. `iat` is now back-dated by 2 min. | live probe |
| `identification_hash` | Format `<base64 field list>.<digest>`: IBAN + currency when an IBAN exists (since May 2026), otherwise bank + country + bank resource id. **Not unique**: a card can share its current account's IBAN, currency wallets can share one IBAN. Accounts sharing (hash, currency) within a session now get a key extended with a distinguishing alternative hash; the current account keeps the plain hash; all hashes are stored (schema v3). | live probe, EB changelog, community |
| Booked transaction stability | Amount, direction and booking date of booked rows stay constant; other fields may change (matches the fingerprint). Some banks return encrypted `entry_reference` tokens over 255 characters. | EB CTO blog, community |
| Late arrivals | Transactions have been seen appearing about 2 months after their booking date, outside the incremental window. | community (one report) |
| Restricted mode | Only the linking user's own accounts; the number of linked accounts "may be limited" (no figure); re-linking after renewal undocumented. | EB terms |

**Still open**
- Real-bank soak (M2 exit criterion) and pending lifecycle against a real bank.
- Fresh-install walkthrough by a second person, first tagged release.
- Late-arriving transactions: decided — weekly deep re-read (§6.1).
- Known limitation, accepted: two accounts of one connection that are identical in everything
  Enable Banking returns (same IBAN, currency, type, product, name and alternative hashes) get the
  same key and would be merged. Not seen with real data (cards carry their own masked card number,
  IBAN-less accounts are hashed from the bank's resource id); only reproduced by importing the same
  Mock ASPSP file several times. Not worth special handling.
- Linked-account cap; whether linked accounts survive a consent renewal; pending rows in Mock ASPSP.

