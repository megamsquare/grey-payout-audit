package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"grey-payout-api/internal/cache"
	"grey-payout-api/internal/events"
	"grey-payout-api/internal/payout"
)

type Transfer struct {
	ID           string  `json:"id"`
	UserID       string  `json:"user_id"`
	WalletID     string  `json:"wallet_id"`
	RecipientID  string  `json:"recipient_id"`
	Amount       float64 `json:"amount"`
	Fee          float64 `json:"fee"`
	ExchangeRate float64 `json:"exchange_rate"`
	PayoutAmount float64 `json:"payout_amount"`
	Status       string  `json:"status"`
	ProviderRef  string  `json:"provider_ref"`
}

type TransferInput struct {
	UserID         string
	SenderWalletID string
	RecipientID    string
	QuoteID        string
	AmountMinor    int64
	IdempotencyKey string
}

var (
	ErrInvalidInput      = errors.New("invalid input")
	ErrNotFound          = errors.New("not found")
	ErrInsufficientFunds = errors.New("insufficient funds")
	ErrKeyReused         = errors.New("Idempotency-Key was already used for a different request")
	ErrAlreadySettled    = errors.New("transfer status can no longer change")
)

const (
	StatusPending   = "PENDING"
	StatusSubmitted = "SUBMITTED"
	StatusUnknown   = "UNKNOWN"
	StatusCompleted = "COMPLETED"
	StatusFailed    = "FAILED"
)

// Keeps amount * rate well inside int64.
const maxAmountMinor = 1_000_000_000_000

// ToMinor rejects amounts that are not positive or have more than two decimals.
func ToMinor(amount float64) (int64, error) {
	minor := math.Round(amount * 100)
	if minor <= 0 || minor > maxAmountMinor || minor/100 != amount {
		return 0, fmt.Errorf("%w: amount must be greater than 0, within limits, with at most 2 decimals", ErrInvalidInput)
	}
	return int64(minor), nil
}

func ToMajor(minor int64) float64 {
	return float64(minor) / 100
}

type Quote struct {
	ID           string    `json:"quoteId"`
	Rate         float64   `json:"rate"`
	Fee          float64   `json:"fee"`
	PayoutAmount float64   `json:"payoutAmount"`
	ExpiresAt    time.Time `json:"expiresAt"`
}

// CreateQuote fixes the rate, fee and payout that a transfer using this quote will get.
func CreateQuote(db *sql.DB, rates *cache.QuoteCache, userID, fromCurrency, toCurrency string, amountMinor int64) (*Quote, error) {
	rate, ok := rates.Get(fromCurrency + ":" + toCurrency)
	if !ok {
		return nil, fmt.Errorf("%w: unsupported currency pair", ErrInvalidInput)
	}

	// The fee is 1% capped at 6.00, plus 1.50. Amounts are positive, so both roundings are half-up.
	feeMinor := min((amountMinor+50)/100, 600) + 150
	payoutMinor := int64(math.Round(float64(amountMinor) * rate))
	q := &Quote{
		ID:           uuid.NewString(),
		Rate:         rate,
		Fee:          ToMajor(feeMinor),
		PayoutAmount: ToMajor(payoutMinor),
		ExpiresAt:    time.Now().UTC().Add(30 * time.Second),
	}

	_, err := db.Exec(`
		INSERT INTO fx_quotes (
			id, user_id, from_currency, to_currency, rate, amount_minor, fee_minor, payout_amount_minor, expires_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		q.ID, userID, fromCurrency, toCurrency, rate, amountMinor, feeMinor, payoutMinor, q.ExpiresAt,
	)
	if err != nil {
		return nil, err
	}
	return q, nil
}

type quoteTerms struct {
	fromCurrency string
	toCurrency   string
	rate         float64
	feeMinor     int64
	payoutMinor  int64
}

func loadQuote(tx *sql.Tx, in TransferInput) (*quoteTerms, error) {
	var q quoteTerms
	var amountMinor int64
	var expiresAt time.Time
	err := tx.QueryRow(`
		SELECT from_currency, to_currency, rate, amount_minor, fee_minor, payout_amount_minor, expires_at
		FROM fx_quotes WHERE id = $1 AND user_id = $2`, in.QuoteID, in.UserID).
		Scan(&q.fromCurrency, &q.toCurrency, &q.rate, &amountMinor, &q.feeMinor, &q.payoutMinor, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("quote %w", ErrNotFound)
	}
	if err != nil {
		return nil, err
	}

	switch {
	case !time.Now().Before(expiresAt):
		return nil, fmt.Errorf("%w: quote expired", ErrInvalidInput)
	case amountMinor != in.AmountMinor:
		return nil, fmt.Errorf("%w: amount does not match quote", ErrInvalidInput)
	}
	return &q, nil
}

func (in TransferInput) validate() error {
	if in.IdempotencyKey == "" {
		return fmt.Errorf("%w: Idempotency-Key header is required", ErrInvalidInput)
	}
	for name, id := range map[string]string{
		"senderWalletId": in.SenderWalletID,
		"recipientId":    in.RecipientID,
		"quoteId":        in.QuoteID,
	} {
		if _, err := uuid.Parse(id); err != nil {
			return fmt.Errorf("%w: %s is missing or malformed", ErrInvalidInput, name)
		}
	}
	return nil
}

func (in TransferInput) hash() string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%d", in.SenderWalletID, in.RecipientID, in.QuoteID, in.AmountMinor)))
	return hex.EncodeToString(sum[:])
}

// ExecuteTransfer reports created as false when the key repeats an earlier identical request.
func ExecuteTransfer(db *sql.DB, in TransferInput) (t *Transfer, created bool, err error) {
	if err := in.validate(); err != nil {
		return nil, false, err
	}

	transferID, req, err := reserveTransfer(db, in)
	if err != nil {
		return nil, false, err
	}
	if req == nil {
		t, err = loadTransfer(db, transferID)
		return t, false, err
	}

	status, providerRef := StatusUnknown, ""
	res, err := payout.SendPayout(*req)
	switch {
	case errors.Is(err, payout.ErrRejected):
		log.Printf("transfer %s: %v", transferID, err)
		status = StatusFailed
	case err != nil:
		log.Printf("transfer %s: payout outcome unknown: %v", transferID, err)
	default:
		providerRef = res.ProviderRef
		switch res.Status {
		case "COMPLETED":
			status = StatusCompleted
		case "QUEUED":
			status = StatusSubmitted
		default:
			log.Printf("transfer %s: unexpected provider status %q", transferID, res.Status)
		}
	}

	t, err = UpdateStatus(db, transferID, status, providerRef, StatusPending)
	if errors.Is(err, ErrAlreadySettled) {
		// The provider's webhook settled the transfer first.
		t, err = loadTransfer(db, transferID)
	}
	return t, true, err
}

// reserveTransfer claims the key and quote, debits the wallet and stores a PENDING transfer.
// For a repeated key it returns the original transfer's ID and a nil request.
func reserveTransfer(db *sql.DB, in TransferInput) (string, *payout.PayoutRequest, error) {
	tx, err := db.Begin()
	if err != nil {
		return "", nil, err
	}
	defer tx.Rollback()

	transferID := uuid.NewString()
	originalID, err := claimKey(tx, in, transferID)
	if err != nil {
		return "", nil, err
	}
	if originalID != "" {
		return originalID, nil, nil
	}

	q, err := loadQuote(tx, in)
	if err != nil {
		return "", nil, err
	}

	var walletCurrency string
	err = tx.QueryRow("SELECT currency FROM wallets WHERE id = $1 AND user_id = $2", in.SenderWalletID, in.UserID).Scan(&walletCurrency)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, fmt.Errorf("wallet %w", ErrNotFound)
	}
	if err != nil {
		return "", nil, err
	}

	var recCurrency, recAccount string
	err = tx.QueryRow("SELECT currency, account_number FROM recipients WHERE id = $1 AND user_id = $2", in.RecipientID, in.UserID).Scan(&recCurrency, &recAccount)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, fmt.Errorf("recipient %w", ErrNotFound)
	}
	if err != nil {
		return "", nil, err
	}
	if walletCurrency != q.fromCurrency || recCurrency != q.toCurrency {
		return "", nil, fmt.Errorf("%w: currencies do not match quote", ErrInvalidInput)
	}

	use, err := tx.Exec("UPDATE fx_quotes SET used_at = NOW() WHERE id = $1 AND used_at IS NULL", in.QuoteID)
	if err != nil {
		return "", nil, err
	}
	used, err := use.RowsAffected()
	if err != nil {
		return "", nil, err
	}
	if used == 0 {
		return "", nil, fmt.Errorf("%w: quote already used", ErrInvalidInput)
	}

	debit, err := tx.Exec(
		"UPDATE wallets SET balance_minor = balance_minor - $1 WHERE id = $2 AND user_id = $3 AND balance_minor >= $1",
		in.AmountMinor+q.feeMinor, in.SenderWalletID, in.UserID,
	)
	if err != nil {
		return "", nil, err
	}
	debited, err := debit.RowsAffected()
	if err != nil {
		return "", nil, err
	}
	if debited == 0 {
		return "", nil, ErrInsufficientFunds
	}

	_, err = tx.Exec(`
		INSERT INTO transfers (
			id, user_id, wallet_id, recipient_id, amount_minor, fee_minor, exchange_rate, payout_amount_minor, status
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		transferID, in.UserID, in.SenderWalletID, in.RecipientID,
		in.AmountMinor, q.feeMinor, q.rate, q.payoutMinor, StatusPending,
	)
	if err != nil {
		return "", nil, err
	}

	if err := tx.Commit(); err != nil {
		return "", nil, err
	}
	return transferID, &payout.PayoutRequest{
		Reference:     transferID,
		Amount:        ToMajor(q.payoutMinor),
		Currency:      recCurrency,
		AccountNumber: recAccount,
	}, nil
}

// claimKey returns the original transfer's ID when the key was already used for the same request.
// A concurrent request with the same key waits here until the first one commits or rolls back.
func claimKey(tx *sql.Tx, in TransferInput, transferID string) (string, error) {
	res, err := tx.Exec(`
		INSERT INTO idempotency_keys (user_id, key, request_hash, transfer_id)
		VALUES ($1,$2,$3,$4) ON CONFLICT (user_id, key) DO NOTHING`,
		in.UserID, in.IdempotencyKey, in.hash(), transferID,
	)
	if err != nil {
		return "", err
	}
	inserted, err := res.RowsAffected()
	if err != nil || inserted == 1 {
		return "", err
	}

	var originalHash, originalID string
	err = tx.QueryRow("SELECT request_hash, transfer_id FROM idempotency_keys WHERE user_id = $1 AND key = $2", in.UserID, in.IdempotencyKey).
		Scan(&originalHash, &originalID)
	if err != nil {
		return "", err
	}
	if originalHash != in.hash() {
		return "", ErrKeyReused
	}
	return originalID, nil
}

// UpdateStatus moves a transfer to status only if it is in one of the from statuses,
// refunds the wallet when it fails, and publishes the change.
func UpdateStatus(db *sql.DB, transferID, status, providerRef string, from ...string) (*Transfer, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var walletID string
	var debitMinor int64
	err = tx.QueryRow(`
		UPDATE transfers SET status = $1, provider_ref = COALESCE(NULLIF($2, ''), provider_ref)
		WHERE id = $3 AND status = ANY($4)
		RETURNING wallet_id, amount_minor + fee_minor`,
		status, providerRef, transferID, pq.Array(from),
	).Scan(&walletID, &debitMinor)
	if errors.Is(err, sql.ErrNoRows) {
		var exists bool
		if err := tx.QueryRow("SELECT EXISTS (SELECT 1 FROM transfers WHERE id = $1)", transferID).Scan(&exists); err != nil {
			return nil, err
		}
		if exists {
			return nil, ErrAlreadySettled
		}
		return nil, fmt.Errorf("transfer %w", ErrNotFound)
	}
	if err != nil {
		return nil, err
	}

	if status == StatusFailed {
		if _, err := tx.Exec("UPDATE wallets SET balance_minor = balance_minor + $1 WHERE id = $2", debitMinor, walletID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	t, err := loadTransfer(db, transferID)
	if err != nil {
		return nil, err
	}
	events.GetBus().Publish("transfer."+strings.ToLower(status), t)
	return t, nil
}

func loadTransfer(db *sql.DB, id string) (*Transfer, error) {
	var t Transfer
	var amountMinor, feeMinor, payoutMinor int64
	err := db.QueryRow(`
		SELECT id, user_id, wallet_id, recipient_id, amount_minor, fee_minor, exchange_rate, payout_amount_minor, status, COALESCE(provider_ref, '')
		FROM transfers WHERE id = $1`, id).
		Scan(&t.ID, &t.UserID, &t.WalletID, &t.RecipientID, &amountMinor, &feeMinor, &t.ExchangeRate, &payoutMinor, &t.Status, &t.ProviderRef)
	if err != nil {
		return nil, err
	}
	t.Amount, t.Fee, t.PayoutAmount = ToMajor(amountMinor), ToMajor(feeMinor), ToMajor(payoutMinor)
	return &t, nil
}
