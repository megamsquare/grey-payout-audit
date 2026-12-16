# Grey — Send Money & Local Payouts (PR #42)

## PR Summary
**feat(payouts): Send Money & Local Payouts MVP**

- Implemented multi-currency wallet debiting, FX quote generation, and upstream bank payout integration in Go.
- Added an internal `EventBus` and `QuoteCache` for future scalability.
- Built the React + TypeScript `SendMoneyPage` with live quote preview and recent transfer history.
- **Testing done:** Verified sending `$50 USD` to a seeded NGN bank account locally—wallet balance updated and transfer status shows `COMPLETED`.

## Local Setup

### Prerequisites
- Go 1.22+
- Node.js v20+
- Docker & Docker Compose

### Quick Start
```bash
# 1. Start PostgreSQL and the Mock Payout Provider
docker compose up -d

# 2. Start the Go API server (runs migrations & seeds on startup)
cd apps/api
go mod tidy
go run ./cmd/server

# 3. In a second terminal, start the React + TypeScript frontend
cd apps/web
npm install
npm run dev
```

### Settings

| Variable | Used by | Default |
|---|---|---|
| `APP_ENV` | API | `development` |
| `WEBHOOK_SECRET` | API | A local value in development. Required for any other `APP_ENV`, or the API will not start. |
| `CORS_ORIGIN` | API | `http://localhost:3000` |
| `VITE_USER_ID` | Web | The seeded user Ada |

### Request headers
- `X-User-Id`: required on every `/api` request. The gateway sets it in production; a missing or malformed value returns 401.
- `Idempotency-Key`: required on `POST /api/transfers`. Use one key per send and reuse it when retrying. The same key and body return the original transfer; a different body returns 409.
- `X-Signature`: required on `POST /webhooks/payout`. Hex HMAC-SHA256 of the raw body, using `WEBHOOK_SECRET`.

### Verification
- Web App: http://localhost:3000
- Go API Health: http://localhost:4000/health
- Mock Payout Provider: http://localhost:4005/health
