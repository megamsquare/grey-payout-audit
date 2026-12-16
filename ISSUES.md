# Payout audit: issues and fixes

Line numbers refer to the starting commit `2acae26`, unless an entry says otherwise. Issues 7, 8 and 28 were introduced by the first hardening commit, `439a0fa`, so their line numbers refer to that commit.

Short file names used below:

- `main.go` is `apps/api/cmd/server/main.go`.
- `transfer.go`, `db.go`, `client.go`, `bus.go` and `quote_cache.go` are under `apps/api/internal/`.
- `SendMoneyPage.tsx` and `client.ts` are under `apps/web/src/`.

## Decisions

- X-User-Id is the authenticated user id, set by a trusted gateway.
- One wallet per currency per user.
- The payout provider is external and may not dedupe; a 504, 5xx or timeout = UNKNOWN, money held, no refund, no resend.

## Issues

### Critical

#### 1. Provider called before the debit was saved

- Where: `transfer.go`, `ExecuteTransfer` (lines 84-107)
- What was wrong: The provider was called inside an open database transaction. Any later error, or a 504 from the provider, undid the debit.
- Why it matters: A payout cannot be undone by a database rollback.
- What it could cause: A user sends $100. The provider pays out 158,050 NGN but replies 504. The wallet goes back to $1,000 and the money is lost.
- Fix: The debit and a PENDING transfer are committed first. The provider is called after that, outside any transaction. The result is saved in a second transaction.
- Commit: `439a0fa`

#### 2. No ownership check on wallets and recipients

- Where: `transfer.go`, `ExecuteTransfer` (lines 60 and 71)
- What was wrong: Wallets and recipients were looked up by id only. The user id was not checked.
- Why it matters: Anyone who knew a wallet id could spend from it.
- What it could cause: Ada sends $1,000 from Tunde's $5,000 wallet to her own recipient.
- Fix: Both lookups and the debit include `user_id`. No match returns 404.
- Commit: `439a0fa`

#### 3. Amount, fee and rate trusted from the request

- Where: `main.go`, `POST /api/transfers` (lines 189-191); `transfer.go`, `ExecuteTransfer` (lines 65 and 82)
- What was wrong: The server used the amount, fee and rate sent by the client. Negative amounts were accepted.
- Why it matters: The client could choose its own price, or add money to a wallet.
- What it could cause: A request for -$500 with no fee turns a $1,000 balance into $1,500.
- Fix: The amount must be above 0. The rate and fee come only from the stored quote.
- Commit: `439a0fa`

#### 4. Parallel sends could overdraw a wallet

- Where: `transfer.go`, `ExecuteTransfer` (lines 60-76)
- What was wrong: The balance was read first and debited later. Two requests could both pass the check.
- Why it matters: The wallet could go below zero.
- What it could cause: A wallet has $1,000. Two parallel $600 sends, each with a $7.50 fee, both pass. The balance ends at -$215.
- Fix: One atomic update checks the balance and debits it. No row changed returns 422.
- Commit: `439a0fa`

#### 5. Idempotency keys kept in memory

- Where: `transfer.go`, `processedKeys` and `ExecuteTransfer` (lines 37-50 and 122-126)
- What was wrong: Keys were saved only after the send finished, and were lost on restart. They were also shared between users.
- Why it matters: A repeated request could pay twice, and one user could receive another user's transfer details.
- What it could cause: Two parallel $100 requests with the same key are both sent. The wallet loses $205 instead of $102.50.
- Fix: Keys are stored in the `idempotency_keys` table, unique per user, and claimed before the debit. The same body returns the original transfer. A different body returns 409.
- Commit: `439a0fa`

#### 6. Webhook had no signature check

- Where: `main.go`, `POST /webhooks/payout` (lines 216-235)
- What was wrong: Anyone could call the webhook and set any status on any transfer.
- Why it matters: Transfer status decides whether money is treated as sent or failed.
- What it could cause: An attacker marks a failed $500 transfer as COMPLETED, so nobody looks into it.
- Fix: The webhook checks an HMAC-SHA256 signature of the raw body. A bad or missing signature returns 401. Final transfers cannot change.
- Commit: `439a0fa`, with the agreed header and secret name in `96323bb`

### High

#### 7. Provider status ignored

- Where: `transfer.go`, `ExecuteTransfer` (lines 147-158 in `439a0fa`)
- What was wrong: Every accepted payout was saved as SUBMITTED, even when the provider said COMPLETED.
- Why it matters: Finished transfers never looked finished.
- What it could cause: A $50 transfer is paid at once but shows as still processing. The user sends another $50.
- Fix: COMPLETED is saved as COMPLETED and QUEUED as SUBMITTED. Any other accepted reply is UNKNOWN.
- Commit: `acd0392`

#### 8. Wrong webhook header and secret name

- Where: `main.go`, `run` setup and webhook handler (lines 79 and 278 in `439a0fa`)
- What was wrong: The code read `X-Webhook-Signature` and `PAYOUT_WEBHOOK_SECRET`. The agreed names are `X-Signature` and `WEBHOOK_SECRET`.
- Why it matters: Every real webhook would be refused.
- What it could cause: The provider reports a $100 payout as FAILED and gets 401. The user's $102.50 is never refunded.
- Fix: The agreed names are used. Outside development, the API will not start without a secret.
- Commit: `96323bb` and `c2537c5`

#### 9. Retrying after a lost response could pay twice

- Where: `SendMoneyPage.tsx`, `handleSend` (lines 51-72)
- What was wrong: The page sent no idempotency key. If the response was lost, the user could only send again as a new request.
- Why it matters: A network problem does not mean the payout failed.
- What it could cause: A $50 send works but the response is lost. The user clicks again. Two payouts go out and the wallet loses $104 instead of $52.
- Fix: The key and quote are kept until the API gives a definite answer (2xx or 4xx). A retry uses the same key.
- Commit: `2d688c2`

#### 10. Database read errors ignored

- Where: `main.go`, the wallet, recipient and transfer lists (lines 73, 96 and 126)
- What was wrong: Errors from reading rows were thrown away.
- Why it matters: Wrong data looked like real data.
- What it could cause: A wallet with $1,000 fails to read and shows as $0.00.
- Fix: Every row read is checked, and so is the end of each list. A failure returns an error.
- Commit: `6e058c7`

#### 11. Raw database errors sent to clients

- Where: `main.go`, all handlers (lines 59, 82, 107, 171, 209 and 231)
- What was wrong: The text of internal errors was returned in the response.
- Why it matters: It shows outsiders how the system is built.
- What it could cause: A request with the user id `abc` returns a raw Postgres error about UUID syntax with a 500.
- Fix: Clients get a short, safe message. The full error is only in the log.
- Commit: `6e058c7`

#### 12. Wallet rules missing from the database

- Where: `db.go`, `MigrateAndSeed`, `wallets` table (lines 40-45)
- What was wrong: The table allowed negative balances and several wallets in the same currency.
- Why it matters: A bug anywhere else could save bad balances.
- What it could cause: A wrong script takes $1,100 from a $1,000 wallet and the database accepts -$100.
- Fix: Added `CHECK (balance_minor >= 0)` and `UNIQUE (user_id, currency)`.
- Commit: `3d85b62`

#### 13. Quotes were never checked

- Where: `transfer.go`, `ExecuteTransfer` (lines 42-130)
- What was wrong: The quote id was accepted but never looked up.
- Why it matters: Quotes expire after 30 seconds to protect against rate changes.
- What it could cause: A user gets a quote at 1,580.50, waits until the rate falls to 1,500, and still sends $100 at the old rate. Grey pays 8,050 NGN too much.
- Fix: The quote must exist, belong to the user, be unexpired and unused, and match the amount and both currencies. It can be used once.
- Commit: `439a0fa`

#### 14. Made-up rate for unknown currency pairs

- Where: `main.go`, `POST /api/quotes` (lines 157-160)
- What was wrong: If no rate was found, the code used 1,500.
- Why it matters: A missing rate must stop the quote, not invent a price.
- What it could cause: A $100 quote from USD to GBP offers 150,000 GBP.
- Fix: An unknown pair returns 400.
- Commit: `439a0fa`

#### 15. Failed payouts were not refunded

- Where: `main.go`, `POST /webhooks/payout` (lines 226-229)
- What was wrong: A FAILED webhook changed the status but did not return the money.
- Why it matters: The user paid for a transfer that never arrived.
- What it could cause: A $100 payout fails. The user stays $102.50 short.
- Fix: FAILED refunds the amount and fee in the same transaction, once only.
- Commit: `439a0fa`

#### 16. No timeout on provider calls

- Where: `client.go`, `SendPayout` (line 35)
- What was wrong: The HTTP client could wait forever, and each wait held a database connection.
- Why it matters: A slow provider could stop the whole API.
- What it could cause: The pool has 10 connections. Ten stuck sends use them all, and nobody can load their wallet.
- Fix: Calls time out after 10 seconds. The transfer becomes UNKNOWN and the money is held.
- Commit: `439a0fa`

#### 17. Money stored as decimals

- Where: `db.go`, `MigrateAndSeed` (lines 44, 68, 69 and 71)
- What was wrong: Balances and amounts used floating-point columns.
- Why it matters: Floating-point numbers cannot hold most decimal amounts exactly.
- What it could cause: Taking $0.10 from $1,000 ten times leaves 998.9999999999998, not 999. A later $999 debit is refused.
- Fix: Money is stored as whole minor units (cents) in BIGINT columns.
- Commit: `439a0fa`, with quotes completed in `1ff901b`

#### 18. Every transfer announced as completed

- Where: `transfer.go`, `ExecuteTransfer` (line 128)
- What was wrong: The `transfer.completed` event was published whatever the status was.
- Why it matters: Other systems would act on a result that had not happened.
- What it could cause: A $100 payout is only QUEUED, but the user gets a "money sent" message. The payout then fails.
- Fix: The event carries the real status and is published after the commit.
- Commit: `439a0fa`, with all statuses logged in `acd0392`

### Medium

#### 19. Webhook gave the wrong answer when nothing changed

- Where: `main.go`, `POST /webhooks/payout` (lines 226-234)
- What was wrong: An unknown transfer id still returned 200. The first hardening commit then returned 404 for both unknown and already final transfers.
- Why it matters: The provider needs to know whether its update was applied.
- What it could cause: A FAILED update for a $100 transfer has a wrong id. The provider gets 200, never retries, and the refund is missed.
- Fix: An unknown id returns 404. An already final transfer returns 409.
- Commit: `96323bb`

#### 20. Only the first wallet could be used

- Where: `SendMoneyPage.tsx`, `fetchQuote` and `handleSend` (lines 40, 54 and 59)
- What was wrong: The page always used the first wallet and always asked for a USD quote.
- Why it matters: Users can hold wallets in several currencies.
- What it could cause: The first wallet is GHS. A "$100" send takes 100 GHS from it but pays out as if it were $100.
- Fix: The page finds the user's USD wallet by its currency instead of taking the first one. Only USD is supported for now, so there is no wallet list.
- Commit: `2d688c2` and `e443942`

#### 21. One extra query per transfer

- Where: `main.go`, `GET /api/transfers` (lines 130-141)
- What was wrong: Each transfer in the list ran its own recipient query, and errors were hidden.
- Why it matters: The page gets slower and can silently lose details.
- What it could cause: A list of 25 transfers runs 26 queries instead of 1.
- Fix: One query joins transfers, wallets and recipients.
- Commit: `6e058c7`

#### 22. Fee and payout logic in the wrong place

- Where: `main.go`, `POST /api/quotes` (lines 161-162); `transfer.go`, `ExecuteTransfer` (line 82)
- What was wrong: The fee was worked out in the HTTP handler, and the payout was worked out in two places.
- Why it matters: The two results could drift apart, and fees were not rounded.
- What it could cause: A $10.50 send has a fee of $1.605, which is not a real amount of money.
- Fix: `CreateQuote` works out the fee and payout once, rounds half-up, and stores both. The transfer reuses them.
- Commit: `1ff901b`

#### 23. Logs could not be traced

- Where: `main.go` (line 241); `bus.go`, `GetBus` (line 25)
- What was wrong: Logs were plain text with no request id. Failed requests were not logged.
- Why it matters: Payment problems must be easy to trace.
- What it could cause: A user reports a failed $200 send, and the logs show nothing about it.
- Fix: Logs are JSON with the source line. Each failed request is logged once with its request id.
- Commit: `6e058c7`

#### 24. Errors did not say which step failed

- Where: `transfer.go`, `ExecuteTransfer` (lines 53-107)
- What was wrong: Errors were passed on without saying where they came from.
- Why it matters: It is hard to know whether money moved before the failure.
- What it could cause: A $100 send fails with "connection reset". Nobody can tell if it was the debit or the payout.
- Fix: Each error names the function and step, such as `ExecuteTransfer: debit wallet`.
- Commit: `6e058c7`

#### 25. Missing indexes

- Where: `db.go`, `MigrateAndSeed` (lines 34-75)
- What was wrong: There were no indexes for finding a user's wallets, quotes or transfers.
- Why it matters: These lookups slow down as the tables grow.
- What it could cause: With 1,000,000 transfers, showing one user's last 25 reads the whole table.
- Fix: Added indexes on transfers and quotes. The unique rule from issue 12 covers wallets.
- Commit: `6e058c7`, with a duplicate wallet index removed in `c2537c5`

#### 26. Any website could call the API

- Where: `main.go`, `withCORS` (line 20)
- What was wrong: The allowed origin was `*`.
- Why it matters: Only Grey's own web app should call the API from a browser.
- What it could cause: A page on another site reads a user's $1,000 balance if the user's browser can reach the API.
- Fix: One allowed origin is set with `CORS_ORIGIN`. The default is `http://localhost:3000`.
- Commit: `6e058c7`

#### 27. No type checking in the web build

- Where: `apps/web/package.json` (line 8); `SendMoneyPage.tsx` (lines 5-10)
- What was wrong: API data was typed as `any`, and the build did not check types.
- Why it matters: Mistakes in field names reach users.
- What it could cause: `quote.fees` is typed instead of `quote.fee`. The build passes and the page crashes when a $50 quote loads.
- Fix: API data has types, and `npm run build` runs the type check first.
- Commit: `2d688c2`

#### 28. A crash can leave a transfer PENDING

- Where: `transfer.go`, `reserveTransfer` (line 243 in `439a0fa`)
- What was wrong: The debit is saved before the provider is called. If the API stops in between, the transfer stays PENDING.
- Why it matters: The money is held until someone settles the transfer.
- What it could cause: The API crashes during a $100 send. The user's $102.50 stays held with no end date.
- Fix: Not fixed yet. A signed webhook can settle it. See Reconciliation below.
- Commit: none

#### 29. No limits on request size or time

- Where: `main.go`, the POST handlers (lines 152, 193 and 222) and server start (line 242)
- What was wrong: Request bodies had no size limit and the server had no timeouts.
- Why it matters: A few bad requests could use up the server.
- What it could cause: One 1 GB request body fills the memory and the API stops for everyone.
- Fix: Bodies are limited to 1 MB. The server has header, read, write and idle timeouts.
- Commit: `6e058c7`

#### 30. Missing user header acted as Ada

- Where: `main.go`, `getUserID` (lines 31-36)
- What was wrong: A request without `X-User-Id` was treated as the seeded user Ada.
- Why it matters: A gateway mistake would give access to a real account.
- What it could cause: The gateway drops the header, and any caller can see and spend Ada's $1,000.
- Fix: A missing or malformed header returns 401. The web app sends the header itself for local use.
- Commit: `6e058c7` (API) and `2d688c2` (web)

### Low

#### 31. Misleading cache code

- Where: `quote_cache.go`, `Set` and `Get` (lines 11 and 34-51)
- What was wrong: A timestamp was saved but never used. The code to remove old entries could never run.
- Why it matters: It looked as if rates expired, but they did not.
- What it could cause: A developer trusts the timestamp and adds live rates. A rate of 1,580.50 from yesterday is still used today.
- Fix: The unused parts were removed. The cache is now a simple list of fixed rates.
- Commit: `6e058c7`

#### 32. A slow quote could replace a newer one

- Where: `SendMoneyPage.tsx`, `fetchQuote` (lines 32-49)
- What was wrong: The page showed whichever quote arrived last. It also kept the old quote when the amount changed.
- Why it matters: The user could agree to the wrong figures.
- What it could cause: The user changes $50 to $500 but still sees 79,025 NGN instead of 790,250 NGN.
- Fix: Changing the recipient or amount clears the quote. Late replies are ignored.
- Commit: `2d688c2`

#### 33. Dollar signs on every amount

- Where: `SendMoneyPage.tsx` (lines 83, 116, 131, 132 and 157)
- What was wrong: The page always showed `$` and "USD".
- Why it matters: Amounts in other currencies were shown wrongly.
- What it could cause: A wallet with 500 GHS shows as $500.00.
- Fix: Each amount is shown in its own currency.
- Commit: `2d688c2`

## Still needs improving

### Reconciliation for UNKNOWN and PENDING

- Why it matters: These transfers hold the user's money until a webhook arrives. If none comes, the money stays held.
- What the fix would be: A regular job that asks the provider for the result and settles the transfer. The provider needs a status API for this.

### Alerts on stuck payouts

- Why it matters: Nobody is told when money is held for too long.
- What the fix would be: An alert when a transfer stays PENDING, SUBMITTED or UNKNOWN past a set time.

### Automated tests

- Why it matters: The checks below were run with temporary scripts. Nothing stops a later change from breaking them.
- What the fix would be: Go tests against a real Postgres for money, retries, parallel sends and webhooks, run on every pull request.

### Event outbox

- Why it matters: Events are sent after the commit. A crash in between loses the event.
- What the fix would be: Save each event in the same transaction as the status change, and send it from a separate worker.

### Double-entry ledger

- Why it matters: Balances are changed directly. There is no record to check them against.
- What the fix would be: Record every debit, fee and refund as matching ledger entries, and check balances against them.

### Migrations outside startup

- Why it matters: Schema changes and demo users run every time the API starts, in every environment.
- What the fix would be: Numbered migrations run as a deploy step, with demo data only in development.

### Splitting SendMoneyPage

- Why it matters: One file loads data, sends money and draws the page. That makes it hard to test.
- What the fix would be: Move the sending logic into a hook, and split the form, quote and transfer list into components.

### Provider 429 handling

- Why it matters: A 429 is refunded like any other clear 4xx. If the provider can still pay after a 429, money would be lost.
- What the fix would be: Confirm with the provider that a 429 never pays out. If it can, treat it as UNKNOWN.

## How it was checked

| Check | Result |
| --- | --- |
| Go build and vet, API and mock provider | Pass |
| Web build with type check | Pass |
| `APP_ENV=production` without a secret | Refuses to start, with a clear error |
| 1. Happy path | Pass: 1000.00 → 897.50 |
| 2. Bad amount, unknown pair, tampered fee | Pass: 400, 400, ignored |
| 3. Expired, used, mismatched, another user's quote | Pass: 400, 400, 400, 404 |
| 4. Another user's wallet or recipient | Pass: 404 |
| 5. Wallet currency differs from quote | Pass: 400 |
| 6. 10 parallel sends over the balance | Pass: 4 accepted, 6 got 422, $83.50 left |
| 7. 10 parallel, same key | Pass: 1 debit, 1 payout |
| 8. Same key, different body | Pass: 409 |
| 9. Provider 504 | Pass: `UNKNOWN`, money held, 1 payout, no resend |
| 10. 30s provider delay | Pass: returned in 10s, wallets still responded |
| 11. Webhook | Pass: 401, one refund from 5 calls, 409, 404 |
| UI in Chrome | Pass: USD wallet, quote, one request from two clicks, button disabled, real status, balance updated |
