# Mock ASPSP pending-lifecycle data

Three snapshots of one EUR current account ("Pending Lab") in the
[Mock ASPSP](https://enablebanking.com/docs/api/sandbox) upload format of
Enable Banking (`{"accounts":[{"info", "transactions", "balances"}]}`, as in
their `DK-Danske_Bank-synthetic-1.json` sample). They exercise every pending
rule of DESIGN.md §9 and are replayed automatically by
`TestMockASPSPPendingLifecycle` in `internal/syncer`.

| Scenario | Day 1 | Day 2 | Day 3 | Expected in Wealthfolio |
|---|---|---|---|---|
| A Cafe Lumiere −12.30 | pending, no reference | booked, new reference | booked | one activity, POSTED (paired) |
| B Hotel Aurora | pending −150.00 (pre-auth) | pending | booked −172.40 (final bill, new ref) | pre-auth VOID + final bill POSTED |
| C StreamFlix −9.99 | pending | gone | gone | VOID |
| D Fuel Station 12 | pending −80.00 | pending −62.45 (adjusted) | booked −62.45 | one activity, amount 62.45, POSTED |
| E Friend +25.00 | pending, ref IN-77 | booked, same ref | booked | one activity, POSTED |
| F Bakery Soleil −4.50 | — | pending | pending | PENDING |
| Salary +2000, rent −850 | booked | booked | booked | POSTED |

Bank balance after day 3: 927.85 EUR, equal to Wealthfolio's (no gap).

## Manual run against the sandbox

The three files are successive states of the **same** account: load only one at
a time. Importing several creates several identical accounts (same IBAN), which
the sidecar would treat as one account with several sources.

1. In the Enable Banking Control Panel (Sandbox application), open **Mock ASPSP**
   and import `1-day1.json` only.
2. Connect "Mock ASPSP" in the sidecar, map "Pending Lab" to an empty
   Wealthfolio cash account in EUR, start date `2026-11-01`, *Import pending* on.
   Sync.
3. Replace the account's data with `2-day2.json` and sync; then with
   `3-day3.json` and sync twice. If the Control Panel cannot replace an
   account's data, delete the account, import the next file and re-authorise
   the connection in the sidecar: the account keeps its identity (same IBAN),
   so the mapping and history carry over.
   The dates are fixed (1–19 November 2026): syncs never ask the bank for
   future dates, so day 3's bookings dated 19 November only appear from that
   day on.
4. For a quick test set `sync.pending.vanish_after_days: 1` in your local
   config: vanished pending rows are voided after two complete fetches and at
   least that many days since they were last seen.

Unverified: whether Mock ASPSP accepts uploaded `PDNG` rows and keeps rows
without `entry_reference` as they are. If it rejects them, the automated
replay test still covers the logic.
