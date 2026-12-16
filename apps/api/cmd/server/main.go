package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/google/uuid"
	"grey-payout-api/internal/cache"
	"grey-payout-api/internal/db"
	"grey-payout-api/internal/service"
)

const maxBodyBytes = 1 << 20

var errUnauthorized = errors.New("unauthorized")

type requestIDKey struct{}

func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := uuid.NewString()
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id)))
	})
}

func withCORS(origin string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-User-Id, Idempotency-Key")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// handle limits the request body and turns a returned error into one log line and one response.
func handle(h func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		if err := h(w, r); err != nil {
			writeError(w, r, err)
		}
	}
}

// withUser passes on the user ID that the gateway sets in X-User-Id.
func withUser(h func(w http.ResponseWriter, r *http.Request, userID string) error) http.HandlerFunc {
	return handle(func(w http.ResponseWriter, r *http.Request) error {
		id, err := uuid.Parse(r.Header.Get("X-User-Id"))
		if err != nil {
			return &service.Error{Kind: errUnauthorized, Message: "X-User-Id is missing or malformed"}
		}
		return h(w, r, id.String())
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	status, message, level := http.StatusInternalServerError, "internal error", slog.LevelError

	var known *service.Error
	if errors.As(err, &known) {
		message, level = known.Message, slog.LevelWarn
		switch known.Kind {
		case service.ErrInvalidInput:
			status = http.StatusBadRequest
		case errUnauthorized:
			status = http.StatusUnauthorized
		case service.ErrNotFound:
			status = http.StatusNotFound
		case service.ErrConflict:
			status = http.StatusConflict
		case service.ErrInsufficientFunds:
			status = http.StatusUnprocessableEntity
		}
	}

	slog.Log(r.Context(), level, "request failed",
		"request_id", r.Context().Value(requestIDKey{}),
		"method", r.Method, "path", r.URL.Path, "status", status, "error", err)
	writeJSON(w, status, map[string]string{"error": message})
}

func parseJSON(body io.Reader, v any) error {
	if err := json.NewDecoder(body).Decode(v); err != nil {
		return fmt.Errorf("parse body: %w: %w", err, &service.Error{Kind: service.ErrInvalidInput, Message: "invalid JSON body"})
	}
	return nil
}

// validSignature expects the hex HMAC-SHA256 of the raw body.
func validSignature(body []byte, signature, secret string) bool {
	got, err := hex.DecodeString(signature)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{AddSource: true})))
	if err := run(); err != nil {
		slog.Error("server stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	webhookSecret := os.Getenv("WEBHOOK_SECRET")
	if webhookSecret == "" {
		if env := envOr("APP_ENV", "development"); env != "development" {
			return fmt.Errorf("WEBHOOK_SECRET must be set when APP_ENV is %q", env)
		}
		webhookSecret = "local-webhook-secret"
		slog.Warn("WEBHOOK_SECRET is not set, using the local default")
	}

	conn, err := db.Connect()
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := db.MigrateAndSeed(conn); err != nil {
		return err
	}

	quoteCache := cache.NewQuoteCache()
	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	mux.HandleFunc("GET /api/wallets", withUser(func(w http.ResponseWriter, r *http.Request, userID string) error {
		rows, err := conn.Query("SELECT id, user_id, currency, balance_minor FROM wallets WHERE user_id = $1 ORDER BY currency", userID)
		if err != nil {
			return fmt.Errorf("list wallets: query: %w", err)
		}
		defer rows.Close()

		type Wallet struct {
			ID       string  `json:"id"`
			UserID   string  `json:"user_id"`
			Currency string  `json:"currency"`
			Balance  float64 `json:"balance"`
		}
		wallets := []Wallet{}
		for rows.Next() {
			var wl Wallet
			var balanceMinor int64
			if err := rows.Scan(&wl.ID, &wl.UserID, &wl.Currency, &balanceMinor); err != nil {
				return fmt.Errorf("list wallets: scan: %w", err)
			}
			wl.Balance = service.ToMajor(balanceMinor)
			wallets = append(wallets, wl)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("list wallets: read rows: %w", err)
		}
		writeJSON(w, http.StatusOK, map[string]any{"wallets": wallets})
		return nil
	}))

	mux.HandleFunc("GET /api/recipients", withUser(func(w http.ResponseWriter, r *http.Request, userID string) error {
		rows, err := conn.Query("SELECT id, bank_name, account_number, currency FROM recipients WHERE user_id = $1", userID)
		if err != nil {
			return fmt.Errorf("list recipients: query: %w", err)
		}
		defer rows.Close()

		type Recipient struct {
			ID            string `json:"id"`
			BankName      string `json:"bank_name"`
			AccountNumber string `json:"account_number"`
			Currency      string `json:"currency"`
		}
		recs := []Recipient{}
		for rows.Next() {
			var rec Recipient
			if err := rows.Scan(&rec.ID, &rec.BankName, &rec.AccountNumber, &rec.Currency); err != nil {
				return fmt.Errorf("list recipients: scan: %w", err)
			}
			recs = append(recs, rec)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("list recipients: read rows: %w", err)
		}
		writeJSON(w, http.StatusOK, map[string]any{"recipients": recs})
		return nil
	}))

	mux.HandleFunc("GET /api/transfers", withUser(func(w http.ResponseWriter, r *http.Request, userID string) error {
		rows, err := conn.Query(`
			SELECT t.id, t.recipient_id, w.currency, t.amount_minor, t.fee_minor, t.exchange_rate, t.payout_amount_minor,
				t.status, COALESCE(t.provider_ref, ''), r.bank_name, r.account_number, r.currency
			FROM transfers t
			JOIN wallets w ON w.id = t.wallet_id AND w.user_id = t.user_id
			JOIN recipients r ON r.id = t.recipient_id AND r.user_id = t.user_id
			WHERE t.user_id = $1 ORDER BY t.created_at DESC LIMIT 25`, userID)
		if err != nil {
			return fmt.Errorf("list transfers: query: %w", err)
		}
		defer rows.Close()

		type TransferRecipient struct {
			BankName      string `json:"bank_name"`
			AccountNumber string `json:"account_number"`
			Currency      string `json:"currency"`
		}
		type TransferRow struct {
			ID           string            `json:"id"`
			RecipientID  string            `json:"recipient_id"`
			Currency     string            `json:"currency"`
			Amount       float64           `json:"amount"`
			Fee          float64           `json:"fee"`
			ExchangeRate float64           `json:"exchange_rate"`
			PayoutAmount float64           `json:"payout_amount"`
			Status       string            `json:"status"`
			ProviderRef  string            `json:"provider_ref"`
			Recipient    TransferRecipient `json:"recipient"`
		}
		list := []TransferRow{}
		for rows.Next() {
			var t TransferRow
			var amountMinor, feeMinor, payoutMinor int64
			if err := rows.Scan(&t.ID, &t.RecipientID, &t.Currency, &amountMinor, &feeMinor, &t.ExchangeRate, &payoutMinor,
				&t.Status, &t.ProviderRef, &t.Recipient.BankName, &t.Recipient.AccountNumber, &t.Recipient.Currency); err != nil {
				return fmt.Errorf("list transfers: scan: %w", err)
			}
			t.Amount, t.Fee, t.PayoutAmount = service.ToMajor(amountMinor), service.ToMajor(feeMinor), service.ToMajor(payoutMinor)
			list = append(list, t)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("list transfers: read rows: %w", err)
		}
		writeJSON(w, http.StatusOK, map[string]any{"transfers": list})
		return nil
	}))

	mux.HandleFunc("POST /api/quotes", withUser(func(w http.ResponseWriter, r *http.Request, userID string) error {
		var req struct {
			FromCurrency string  `json:"fromCurrency"`
			ToCurrency   string  `json:"toCurrency"`
			Amount       float64 `json:"amount"`
		}
		if err := parseJSON(r.Body, &req); err != nil {
			return err
		}
		amountMinor, err := service.ToMinor(req.Amount)
		if err != nil {
			return err
		}

		quote, err := service.CreateQuote(conn, quoteCache, userID, req.FromCurrency, req.ToCurrency, amountMinor)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, quote)
		return nil
	}))

	mux.HandleFunc("POST /api/transfers", withUser(func(w http.ResponseWriter, r *http.Request, userID string) error {
		var req struct {
			SenderWalletID string  `json:"senderWalletId"`
			RecipientID    string  `json:"recipientId"`
			QuoteID        string  `json:"quoteId"`
			Amount         float64 `json:"amount"`
		}
		if err := parseJSON(r.Body, &req); err != nil {
			return err
		}
		amountMinor, err := service.ToMinor(req.Amount)
		if err != nil {
			return err
		}

		transfer, created, err := service.ExecuteTransfer(conn, service.TransferInput{
			UserID:         userID,
			SenderWalletID: req.SenderWalletID,
			RecipientID:    req.RecipientID,
			QuoteID:        req.QuoteID,
			AmountMinor:    amountMinor,
			IdempotencyKey: r.Header.Get("Idempotency-Key"),
		})
		if err != nil {
			return err
		}

		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		writeJSON(w, status, map[string]any{"transfer": transfer})
		return nil
	}))

	mux.HandleFunc("POST /webhooks/payout", handle(func(w http.ResponseWriter, r *http.Request) error {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return fmt.Errorf("read webhook: %w: %w", err, &service.Error{Kind: service.ErrInvalidInput, Message: "unreadable body"})
		}
		if !validSignature(body, r.Header.Get("X-Signature"), webhookSecret) {
			return &service.Error{Kind: errUnauthorized, Message: "invalid signature"}
		}

		var req struct {
			TransferID  string `json:"transferId"`
			ProviderRef string `json:"providerRef"`
			Status      string `json:"status"`
		}
		if err := parseJSON(bytes.NewReader(body), &req); err != nil {
			return err
		}
		if err := service.SettleTransfer(conn, req.TransferID, req.Status, req.ProviderRef); err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, map[string]bool{"received": true})
		return nil
	}))

	port := envOr("PORT", "4000")
	server := &http.Server{
		Addr:              ":" + port,
		Handler:           withRequestID(withCORS(envOr("CORS_ORIGIN", "http://localhost:3000"), mux)),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		// Must stay above the 10s provider timeout, or slow sends lose their response.
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}
	slog.Info("Grey Go API listening", "port", port)
	return server.ListenAndServe()
}
