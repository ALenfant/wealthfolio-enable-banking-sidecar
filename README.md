# Wealthfolio Enable Banking Sidecar

Sync bank accounts into a self-hosted [Wealthfolio](https://github.com/wealthfolio/wealthfolio) instance
through [Enable Banking](https://enablebanking.com) (2 500+ European banks, free personal use).

It works by running a small sidecar container next to your Wealthfolio server. It talks to Wealthfolio's REST API.

- **Imports transactions** into Wealthfolio accounts; pending transactions are supported and confirmed when the bank books them.
- **Balance check** against the bank after every sync, with an opening-balance suggestion.
- **Scheduled work** within the banks' daily limits,
- **Lightweight web UI**
- **Notifications**: ntfy, Telegram, e-mail, ...
- Handles **multiple Enable Banking accounts** since their ToS only allows you to link your personal accounts
- **Safe by default**:
  - **Never duplicates**: every activity carries a bank id; re-runs, lost databases and CSV
    imports of the same data are recognised.
  - **Never overwrites your edits**: activities you changed in Wealthfolio keep the data you set; differences are shown for you to
    decide.

> Not affiliated with Wealthfolio or Enable Banking.

## Contents

1. [How it works](#how-it-works)
2. [Requirements](#requirements)
3. [Installation](#installation)
4. [First run](#first-run)
5. [Day to day](#day-to-day)
6. [Settings](#settings)
7. [Command line](#command-line)
8. [Troubleshooting](#troubleshooting)
9. [Development](#development)

## How it works

You connect each bank once in Enable Banking then in the UI (consent valid up to 180 days, depending on the
bank), map each bank account to an existing Wealthfolio account, and the sidecar keeps them in
sync. All design details and the reasoning behind them are in [DESIGN.md](DESIGN.md).

## Requirements

- Wealthfolio **3.13.1 or later**, in server (Docker/web) mode. The desktop app has no API.
- One free **Enable Banking** account per account holder (see below).
- An HTTPS address for the sidecar **reachable from your browser** (a LAN-only hostname is fine).

## Installation

### 1. Create an Enable Banking application (each account holder)

Enable Banking is free for personal use in *restricted mode*. Its terms only allow you to access
**your own** accounts.

Note: if you have a partner and want to sync their accounts as well, they'll need to create their own
Enable Banking account and application, and you'll add both applications to the sidecar. Joint
accounts can be linked by either of you.

1. Sign up at [enablebanking.com](https://enablebanking.com) and open the **Control Panel**.
2. **Applications → Add application**, environment **Production**.
   - Redirect URL: `https://<sidecar address>/enablebanking/auth_callback`, matching
     `WFEB_PUBLIC_BASE_URL` (for example `https://bank-sync.home.example/enablebanking/auth_callback`).
     The sidecar's setup page shows the exact URL to copy.
     Enable Banking compares it **exactly**: same scheme (`https`), port, path, no trailing slash
     and no query string; only upper/lower case in the host name is ignored. Production
     applications refuse `http://` addresses; `https://localhost:<port>/…` is accepted.
   - Let the browser generate the key: it downloads `<application-id>.pem`. Keep it safe.
3. **Activate by linking accounts**: link **every** account you want to sync. In restricted mode
   the API only returns linked accounts; a bank connection with an account that was not linked
   shows **no accounts**.

Tip: to try things first, you can create a **Sandbox** application and connect "Mock ASPSP".

### 2. Run the sidecar

Use Docker Compose or plain Docker, whichever you run Wealthfolio with.

The containers run as their own users, so the secret files must be readable by everyone; the
`700` folder keeps other users of the machine out.

#### With Docker Compose

```sh
mkdir wealthfolio && cd wealthfolio
curl -O https://raw.githubusercontent.com/ALenfant/wealthfolio-enable-banking-sidecar/main/deploy/compose.yaml
curl -o .env https://raw.githubusercontent.com/ALenfant/wealthfolio-enable-banking-sidecar/main/deploy/.env.example
mkdir -p secrets && chmod 700 secrets
openssl rand -base64 32 > secrets/wf_secret_key           # Wealthfolio encryption key
printf '%s' 'your-wealthfolio-password' > secrets/wf_password
chmod 644 secrets/*
```

In `.env`, set:

- `WF_PUBLIC_URL` and the Argon2id hash of your Wealthfolio password
  (`printf 'your-wealthfolio-password' | argon2 "$(openssl rand -hex 8)" -id -e`);
- `WFEB_PUBLIC_BASE_URL`, the sidecar's HTTPS address as your browser reaches it;
- `WFEB_TIMEZONE`, the timezone you use in Wealthfolio;
- `WFEB_WEB_TRUSTED_PROXIES`, your reverse proxy's address (see below).

Already running Wealthfolio? Reuse your existing service and just add the `bank-sync` service,
network and secret from `compose.yaml`. Everything else (Enable Banking applications, schedule,
notifications) is set in the sidecar's web UI after it starts.

Check the environment and secret files, then start:

```sh
docker compose run --rm bank-sync check-config
docker compose up -d
```

#### With Docker

For a Wealthfolio started with `docker run --name wealthfolio …`, as in its documentation. Put
both containers on a shared network, so the sidecar can reach Wealthfolio by name:

```sh
docker network create wealthfolio-net
docker network connect wealthfolio-net wealthfolio
```

Create the password file and the sidecar's settings:

```sh
mkdir -p bank-sync/secrets && cd bank-sync
chmod 700 secrets
printf '%s' 'your-wealthfolio-password' > secrets/wf_password
chmod 644 secrets/wf_password
cat > bank-sync.env << 'EOF'
WFEB_PUBLIC_BASE_URL=https://bank-sync.home.example
WFEB_TIMEZONE=Europe/Paris
TZ=Europe/Paris
WFEB_WEALTHFOLIO_BASE_URL=http://wealthfolio:8088
WFEB_WEALTHFOLIO_PASSWORD_FILE=/run/secrets/wf_password
WFEB_WEB_TRUSTED_PROXIES=
EOF
```

In `bank-sync.env`, set `WFEB_PUBLIC_BASE_URL` to the sidecar's HTTPS address as your browser
reaches it, `WFEB_TIMEZONE` and `TZ` to the timezone you use in Wealthfolio, and
`WFEB_WEB_TRUSTED_PROXIES` to your reverse proxy's address (see below). If Wealthfolio listens on
another port than 8088, change it in `WFEB_WEALTHFOLIO_BASE_URL`.

Check the settings, then start:

```sh
docker run --rm --network wealthfolio-net --env-file bank-sync.env \
  --mount type=bind,source="$PWD/secrets/wf_password",target=/run/secrets/wf_password,readonly \
  ghcr.io/alenfant/wealthfolio-enable-banking-sidecar:latest check-config

docker run -d --name bank-sync --restart unless-stopped \
  --network wealthfolio-net --env-file bank-sync.env \
  --mount type=bind,source="$PWD/secrets/wf_password",target=/run/secrets/wf_password,readonly \
  -v bank-sync-data:/data \
  --read-only --cap-drop ALL --security-opt no-new-privileges:true --memory 256m --pids-limit 100 \
  ghcr.io/alenfant/wealthfolio-enable-banking-sidecar:latest
```

Your reverse proxy reaches the sidecar either way:

- **Proxy in a container**: connect it to the network (`docker network connect wealthfolio-net
  <proxy>`) and point it at `bank-sync:8080`. `WFEB_WEB_TRUSTED_PROXIES` is the proxy's address on
  `wealthfolio-net`.
- **Proxy on the host**: add `-p 127.0.0.1:8080:8080` to the second command and point the proxy at
  `127.0.0.1:8080`. The sidecar then sees it as the network's gateway, which is the address for
  `WFEB_WEB_TRUSTED_PROXIES`:
  `docker network inspect wealthfolio-net -f '{{(index .IPAM.Config 0).Gateway}}'`.

To upgrade, back up the `bank-sync-data` volume (database migrations are one-way), then
`docker pull ghcr.io/alenfant/wealthfolio-enable-banking-sidecar:latest`, `docker rm -f bank-sync`, and run
the second command again.

### 3. HTTPS and the bank redirect

After the bank login, Enable Banking sends your **browser** to
`<WFEB_PUBLIC_BASE_URL>/enablebanking/auth_callback`. Production applications require HTTPS, but only
your browser needs to reach that address: an internal hostname behind your usual reverse proxy
works. Example with Caddy:

```
bank-sync.home.example {
    reverse_proxy bank-sync:8080
}
```

Set `WFEB_WEB_TRUSTED_PROXIES` to your proxy's **own** address (one IP, or the small Docker network it
shares with the sidecar) so the sidecar sees the real client address.

The UI's only login is your Wealthfolio password.

If you don't want to set up a reverse proxy, the connection still works: when the redirect page fails to load, copy the full
URL from the address bar into **"The bank's redirect page didn't load?"** on the Connect page.

### 4. Sign in

Open the sidecar and sign in with your **Wealthfolio password**. The dashboard's *Getting
started* list takes you through the rest.

## First run

The dashboard's *Getting started* list walks you through these steps.

1. **Add your Enable Banking application**: its ID and `.pem` key.
   The sidecar will check if it work correctly right away.
2. **Connect a bank.** Sign in to the Enable Banking Control Panel first.!
3. **Map each bank account** to an existing Wealthfolio account in the (create it in Wealthfolio first).
   If that account already has transactions, start the import on a date after them.
4. **Preview, then import.** The preview shows what will be created and flags transactions that
   may already be in Wealthfolio.
5. **Opening balance**: for a cash account, the import adds it when the figure is reliable;
   otherwise the Accounts page shows the amount to add yourself.

## Day to day

- **Sync**: daily at 06:00 by default (*Settings → Sync schedule*).
- **Pending transactions** show as *pending* in Wealthfolio and become *posted* when the bank
  books them. If they disappear or the amount changes, the pending one is voided.
- **Your edits win**: once you change an imported activity (a field, a category, a split or an
  event), the sidecar no longer changes it. If the bank changes it later, *Issues* asks you.
- **Issues** are decisions only you can make: an unclear match, or a transaction the bank
  changed, moved or that can't be imported. The account waits until you decide.
- **Balance check**: after each sync, the bank's balance is compared with Wealthfolio's. A new
  difference becomes an issue. Nothing is corrected automatically.
- **Notifications** (failures, new issues, expiring consents): add any
  [Shoutrrr](https://shoutrrr.nickfedor.com/) URL in *Settings → Notifications*, for example
  `ntfy://ntfy.sh/topic`. Messages never contain amounts or account numbers.
- **Transfers between your accounts** (optional, *Settings → Transfers between your
  accounts*): a withdrawal and a deposit of the same amount on two synced accounts, within 3
  days, with a transfer word such as `VIR` or `TRANSFER` in both, become one linked transfer.
  `wfeb transfers` lists what it would find.
- **Consent** expires after up to 180 days: use *Re-authorise* on the dashboard when you're
  notified.

How each of these works, and why: [DESIGN.md](DESIGN.md).

## Settings

Settings come from two places:

- **Environment variables** (`WFEB_*`, set in `compose.yaml` / `.env`) for the deployment: what
  the sidecar needs before its UI can run. They are read at startup.
- **The web UI** (*Settings*) for everything else: Enable Banking applications, the schedule,
  notifications and the sync rules. Changes apply at once, without a restart, and are stored in
  the sidecar's database.

There is no configuration file: `WFEB_CONFIG` and `-config` are refused with a pointer here.

### Deployment (environment only)

| Variable | Default | Description |
|---|---|---|
| `WFEB_PUBLIC_BASE_URL` | (required) | HTTPS address of the sidecar as seen by your browser. |
| `WFEB_WEALTHFOLIO_BASE_URL` | (required) | E.g. `http://wealthfolio:8088`. |
| `WFEB_WEALTHFOLIO_PASSWORD_FILE` | | File with the Wealthfolio password; also the UI password. |
| `WFEB_TIMEZONE` | `UTC` | Time zone for schedules and dates. Use the one you use in Wealthfolio: its activity dates are read in this zone. |
| `WFEB_WEALTHFOLIO_ORIGIN` | | `Origin` header, only if Wealthfolio requires it. |
| `WFEB_WEB_TRUSTED_PROXIES` | | Reverse-proxy addresses (IP or CIDR, comma-separated) allowed to set `X-Forwarded-For`. |
| `WFEB_WEB_STATUS_TOKEN_FILE` | | File holding a bearer token for `GET /status` (monitoring). The endpoint answers 503 when no run happened yet, the last run failed or is older than 48 h, an account is paused (duplicate breaker, vanished activities, mapping problem, lost connection), or an account has not synced for 48 h. |
| `WFEB_WEB_SESSION_TTL` | `12h` | UI session length. |
| `WFEB_WEB_ALLOW_UNAUTHENTICATED` | `false` | Allow running without a Wealthfolio password (LAN-only setups). |
| `WFEB_LISTEN` / `WFEB_DATA_DIR` | `:8080` / `/data` | Set by the image. |
| `WFEB_LOG_FORMAT` | `json` | `json` or `text`. |

### In the UI

| Setting | Default | Variable that fixes it |
|---|---|---|
| Account holders (Enable Banking applications) | | (UI only) |
| Wealthfolio profile passwords, for lock-enabled profiles | | (UI only) |
| Sync schedule: times of day, or a cron line | `0 6 * * *` | `WFEB_SYNC_TIMES` (e.g. `06:00,18:00`) or `WFEB_SYNC_SCHEDULE` |
| Days re-read before the last sync | `10` | `WFEB_SYNC_OVERSCAN_DAYS` |
| Consent length requested (the bank may allow less) | `180` | `WFEB_ENABLE_BANKING_CONSENT_MAX_DAYS` |
| Banks that reject browser details | none | `WFEB_ENABLE_BANKING_PSU_HEADER_EXCLUDED_ASPSPS` |
| Pending ↔ booked matching window (days) | `7` | `WFEB_SYNC_PENDING_MATCH_WINDOW_DAYS` |
| Days before a vanished pending payment is voided | `10` | `WFEB_SYNC_PENDING_VANISH_AFTER_DAYS` |
| Allowed balance gap | `0.00` | `WFEB_RECONCILIATION_TOLERANCE` |
| Notification destinations | none | `WFEB_NOTIFICATIONS_URLS_FILE` (a file, one URL per line) |
| Consent expiry warnings (days) | `14, 3` | `WFEB_NOTIFICATIONS_CONSENT_WARNING_DAYS` |
| Log level | `info` | `WFEB_LOG_LEVEL` |
| Turn transfers between synced accounts into Wealthfolio transfers | off | `WFEB_TRANSFERS_LINK` |
| Transfer words | `VIR, VIREMENT, TRANSFER, TRANSFERT` | `WFEB_TRANSFERS_KEYWORDS` |
| Most days between a transfer's two sides | `3` | `WFEB_TRANSFERS_WINDOW_DAYS` |

A setting fixed by its variable shows as locked in the UI. Otherwise the value saved in the UI
is used, or the default when the field is left empty.

## Command line

```sh
docker compose exec bank-sync wfeb <command>   # Docker Compose
docker exec bank-sync wfeb <command>           # Docker
```

| Command | Purpose |
|---|---|
| `serve` | Web UI and scheduler (default). |
| `sync [-account ID] [-no-preview]` | One unattended sync; prints a JSON report. A first import needs the web preview unless `-no-preview`. Exit codes: 0 ok, 1 error, 2 partial, 75 already running, 78 configuration error. |
| `rebuild -account ID` | Recreate the local records of an account from Wealthfolio (partial recovery, see below). |
| `undo -account ID [-yes] [-include-edited]` | Roll back one bank account's imports: lists them, and with `-yes` deletes them from Wealthfolio and resets the account (its next import starts with a preview). Each activity is re-read just before it is deleted. Activities you edited, categorised, split or tagged, and those Spending does not list in an account it covers, are kept unless `-include-edited`; activities linked to others (e.g. a transfer) or retyped are always kept, because Wealthfolio deletes linked activities together; manual activities are never touched. |
| `transfers` | List the transfers between your synced accounts that the transfer rule finds among the imported transactions not linked yet, with the current transfer words. It ignores when linking was turned on and the wait for every account, so it can list pairs a sync does not convert yet. Read-only. |
| `check-config [-online]` | Validate the environment and secret files; `-online` also checks each Enable Banking application saved in the database (active, redirect URL registered). |
| `healthcheck` | Used by the Docker health check. |
| `version` | Version information. |

Account ids are shown on the dashboard.

## Troubleshooting

| Symptom | Cause and fix |
|---|---|
| Connected, but **0 accounts** | The accounts were not linked to your application in the Enable Banking Control Panel (restricted mode). Link them, then reconnect. |
| The page after the bank login does not load | Expected without HTTPS on `WFEB_PUBLIC_BASE_URL`: paste the URL into *The bank's redirect page didn't load?*. |
| Enable Banking asks you to sign in during the bank step | Sign in to the Control Panel first, then start the connection again. |
| Account **skipped (backfill)** after a first import returned nothing | The bank returned no transactions for the whole period (some banks do this instead of reporting that they keep less history). Reconnect the bank and run *Sync now* right away, or, if the account really has no transactions, confirm it on the *Issues* page. |
| **rate limited** | The bank refused more requests (often after about 4 background requests in a day). Nothing from that read was imported; the sidecar waits 6 hours and retries. *Sync now* from a public address is usually not limited. |
| **consent** / connection expired or revoked | *Re-authorise* on the dashboard. |
| `wealthfolio … is not supported` | Upgrade Wealthfolio to 3.13.0 or later. |
| `PROFILE_LOCKED` | Add the profile's password in *Settings → Wealthfolio profiles*. |
| A Wealthfolio account is missing from the mapping list | Only Cash and Credit-card accounts not tracked by holdings, active and not archived, are eligible. |
| A bank account appears twice after re-authorising the bank | The bank returned it under a new identity. On the Accounts page, open the new one and choose **Same account as …** (the old one): it keeps its history and mapping, and nothing is imported twice. Mapping the new one onto the same Wealthfolio account is refused for that reason, unless you confirm they are different accounts. |
| Duplicates after mapping an account that already had activities | Those activities have no bank id. Delete one copy in Wealthfolio; next time use the preview and a start date after the last existing activity. |
| Lost the sidecar's database | Restore it from the backup taken with Wealthfolio's. Without one, map the accounts again: records are rebuilt from Wealthfolio automatically (or `wfeb rebuild`), but excluded transactions and activities you deleted come back. Bank connections must be authorised again. |

## Development

Go 1.27, no CGO.

```sh
go test ./...                                    # unit, matrix, model and structural tests
WFEB_MODEL_CHECKS=5000 go test -run TestWriterModel ./internal/wealthfolio/wfwrite/   # longer model run
go test -tags contract ./internal/wealthfolio/...   # against a real Wealthfolio (Docker)
WFEB_EB_SANDBOX_APP_ID=… WFEB_EB_SANDBOX_KEY=secrets/….pem \
  go test -tags sandbox ./internal/enablebanking/   # live Enable Banking sandbox
go tool -modfile=tools/go.mod sqlc generate      # after changing internal/store/queries
set -a; . ./local.env.local; set +a; go run ./cmd/wfeb serve   # WFEB_* variables
```

The design, decisions and their evidence are in [DESIGN.md](DESIGN.md).

## License

[AGPL-3.0](LICENSE), like Wealthfolio.
