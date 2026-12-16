package db

import (
	"database/sql"
	"fmt"
	"os"

	_ "github.com/lib/pq"
)

func Connect() (*sql.DB, error) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://grey@localhost:5432/grey_payouts?sslmode=disable"
	}

	conn, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("Connect: open: %w", err)
	}

	conn.SetMaxOpenConns(10)
	conn.SetMaxIdleConns(5)

	if err := conn.Ping(); err != nil {
		return nil, fmt.Errorf("Connect: ping: %w", err)
	}

	return conn, nil
}

func MigrateAndSeed(db *sql.DB) error {
	schema := `
	CREATE TABLE IF NOT EXISTS users (
		id UUID PRIMARY KEY,
		email TEXT UNIQUE NOT NULL,
		full_name TEXT NOT NULL
	);

	CREATE TABLE IF NOT EXISTS wallets (
		id UUID PRIMARY KEY,
		user_id UUID NOT NULL REFERENCES users(id),
		currency VARCHAR(3) NOT NULL,
		balance_minor BIGINT NOT NULL
	);

	CREATE TABLE IF NOT EXISTS recipients (
		id UUID PRIMARY KEY,
		user_id UUID NOT NULL REFERENCES users(id),
		bank_name TEXT NOT NULL,
		account_number TEXT NOT NULL,
		currency VARCHAR(3) NOT NULL
	);

	CREATE TABLE IF NOT EXISTS fx_quotes (
		id UUID PRIMARY KEY,
		from_currency VARCHAR(3) NOT NULL,
		to_currency VARCHAR(3) NOT NULL,
		rate DOUBLE PRECISION NOT NULL,
		expires_at TIMESTAMPTZ NOT NULL
	);

	ALTER TABLE fx_quotes
		ADD COLUMN IF NOT EXISTS user_id UUID REFERENCES users(id),
		ADD COLUMN IF NOT EXISTS amount_minor BIGINT,
		ADD COLUMN IF NOT EXISTS fee_minor BIGINT,
		ADD COLUMN IF NOT EXISTS payout_amount_minor BIGINT,
		ADD COLUMN IF NOT EXISTS used_at TIMESTAMPTZ;

	CREATE TABLE IF NOT EXISTS transfers (
		id UUID PRIMARY KEY,
		user_id UUID NOT NULL REFERENCES users(id),
		wallet_id UUID NOT NULL REFERENCES wallets(id),
		recipient_id UUID NOT NULL REFERENCES recipients(id),
		amount_minor BIGINT NOT NULL,
		fee_minor BIGINT NOT NULL,
		exchange_rate DOUBLE PRECISION NOT NULL,
		payout_amount_minor BIGINT NOT NULL,
		status VARCHAR(32) NOT NULL,
		provider_ref TEXT,
		created_at TIMESTAMPTZ DEFAULT NOW()
	);

	CREATE TABLE IF NOT EXISTS idempotency_keys (
		user_id UUID NOT NULL REFERENCES users(id),
		key TEXT NOT NULL,
		request_hash TEXT NOT NULL,
		transfer_id UUID NOT NULL REFERENCES transfers(id) DEFERRABLE INITIALLY DEFERRED,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		UNIQUE (user_id, key)
	);

	-- Upgrades databases created by earlier versions. Each block runs once.
	DO $$
	BEGIN
		IF EXISTS (SELECT 1 FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = 'wallets' AND column_name = 'balance') THEN
			ALTER TABLE wallets ALTER COLUMN balance TYPE BIGINT USING ROUND(balance::numeric * 100);
			ALTER TABLE wallets RENAME COLUMN balance TO balance_minor;
		END IF;

		IF EXISTS (SELECT 1 FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = 'transfers' AND column_name = 'amount') THEN
			ALTER TABLE transfers
				ALTER COLUMN amount TYPE BIGINT USING ROUND(amount::numeric * 100),
				ALTER COLUMN fee TYPE BIGINT USING ROUND(fee::numeric * 100),
				ALTER COLUMN payout_amount TYPE BIGINT USING ROUND(payout_amount::numeric * 100);
			ALTER TABLE transfers RENAME COLUMN amount TO amount_minor;
			ALTER TABLE transfers RENAME COLUMN fee TO fee_minor;
			ALTER TABLE transfers RENAME COLUMN payout_amount TO payout_amount_minor;
		END IF;

		IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'wallets_balance_not_negative') THEN
			ALTER TABLE wallets ADD CONSTRAINT wallets_balance_not_negative CHECK (balance_minor >= 0);
		END IF;
		IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'wallets_one_per_currency') THEN
			ALTER TABLE wallets ADD CONSTRAINT wallets_one_per_currency UNIQUE (user_id, currency);
		END IF;
	END $$;

	CREATE INDEX IF NOT EXISTS transfers_user_created_idx ON transfers (user_id, created_at DESC);
	CREATE INDEX IF NOT EXISTS wallets_user_idx ON wallets (user_id);
	CREATE INDEX IF NOT EXISTS fx_quotes_user_idx ON fx_quotes (user_id);`

	if _, err := db.Exec(schema); err != nil {
		return fmt.Errorf("MigrateAndSeed: migrate: %w", err)
	}

	seed := `
	INSERT INTO users (id, email, full_name) VALUES
		('11111111-1111-1111-1111-111111111111', 'ada@grey.co', 'Ada Okafor'),
		('22222222-2222-2222-2222-222222222222', 'tunde@grey.co', 'Tunde Bakare')
	ON CONFLICT (id) DO NOTHING;

	INSERT INTO wallets (id, user_id, currency, balance_minor) VALUES
		('aaaa1111-1111-1111-1111-111111111111', '11111111-1111-1111-1111-111111111111', 'USD', 100000),
		('bbbb2222-2222-2222-2222-222222222222', '22222222-2222-2222-2222-222222222222', 'USD', 500000)
	ON CONFLICT (id) DO NOTHING;

	INSERT INTO recipients (id, user_id, bank_name, account_number, currency) VALUES
		('cccc1111-1111-1111-1111-111111111111', '11111111-1111-1111-1111-111111111111', 'GTBank Nigeria', '0123456789', 'NGN'),
		('cccc2222-2222-2222-2222-222222222222', '11111111-1111-1111-1111-111111111111', 'Equity Bank Kenya', '9876543210', 'KES')
	ON CONFLICT (id) DO NOTHING;`

	if _, err := db.Exec(seed); err != nil {
		return fmt.Errorf("MigrateAndSeed: seed: %w", err)
	}
	return nil
}
