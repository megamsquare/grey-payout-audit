package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"time"

	"github.com/google/uuid"
	"grey-payout-api/internal/cache"
	"grey-payout-api/internal/db"
	"grey-payout-api/internal/service"
)

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-User-Id, Idempotency-Key")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func getUserID(r *http.Request) string {
	if id := r.Header.Get("X-User-Id"); id != "" {
		return id
	}
	return "11111111-1111-1111-1111-111111111111"
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeServiceError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, service.ErrInvalidInput):
		status = http.StatusBadRequest
	case errors.Is(err, service.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, service.ErrKeyReused):
		status = http.StatusConflict
	case errors.Is(err, service.ErrInsufficientFunds):
		status = http.StatusUnprocessableEntity
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

// validSignature expects the hex HMAC-SHA256 of the raw body. Without a secret nothing is valid.
func validSignature(body []byte, signature, secret string) bool {
	got, err := hex.DecodeString(signature)
	if err != nil || secret == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

func main() {
	conn := db.Connect()
	defer conn.Close()
	db.MigrateAndSeed(conn)

	webhookSecret := os.Getenv("PAYOUT_WEBHOOK_SECRET")
	if webhookSecret == "" {
		log.Print("PAYOUT_WEBHOOK_SECRET is not set: all payout webhooks will be rejected")
	}

	quoteCache := cache.NewQuoteCache()
	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	mux.HandleFunc("GET /api/wallets", func(w http.ResponseWriter, r *http.Request) {
		rows, err := conn.Query("SELECT id, user_id, currency, balance_minor FROM wallets WHERE user_id = $1", getUserID(r))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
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
			_ = rows.Scan(&wl.ID, &wl.UserID, &wl.Currency, &balanceMinor)
			wl.Balance = service.ToMajor(balanceMinor)
			wallets = append(wallets, wl)
		}
		writeJSON(w, http.StatusOK, map[string]any{"wallets": wallets})
	})

	mux.HandleFunc("GET /api/recipients", func(w http.ResponseWriter, r *http.Request) {
		rows, err := conn.Query("SELECT id, bank_name, account_number, currency FROM recipients WHERE user_id = $1", getUserID(r))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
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
			_ = rows.Scan(&rec.ID, &rec.BankName, &rec.AccountNumber, &rec.Currency)
			recs = append(recs, rec)
		}
		writeJSON(w, http.StatusOK, map[string]any{"recipients": recs})
	})

	mux.HandleFunc("GET /api/transfers", func(w http.ResponseWriter, r *http.Request) {
		rows, err := conn.Query(`
			SELECT id, recipient_id, amount_minor, fee_minor, exchange_rate, payout_amount_minor, status, COALESCE(provider_ref, '')
			FROM transfers WHERE user_id = $1 ORDER BY created_at DESC LIMIT 25`, getUserID(r))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		defer rows.Close()

		type TransferRow struct {
			ID           string            `json:"id"`
			RecipientID  string            `json:"recipient_id"`
			Amount       float64           `json:"amount"`
			Fee          float64           `json:"fee"`
			ExchangeRate float64           `json:"exchange_rate"`
			PayoutAmount float64           `json:"payout_amount"`
			Status       string            `json:"status"`
			ProviderRef  string            `json:"provider_ref"`
			Recipient    map[string]string `json:"recipient,omitempty"`
		}
		list := []TransferRow{}
		for rows.Next() {
			var t TransferRow
			var amountMinor, feeMinor, payoutMinor int64
			_ = rows.Scan(&t.ID, &t.RecipientID, &amountMinor, &feeMinor, &t.ExchangeRate, &payoutMinor, &t.Status, &t.ProviderRef)
			t.Amount, t.Fee, t.PayoutAmount = service.ToMajor(amountMinor), service.ToMajor(feeMinor), service.ToMajor(payoutMinor)
			list = append(list, t)
		}

		for i := range list {
			var bankName, accNum, curr string
			err := conn.QueryRow("SELECT bank_name, account_number, currency FROM recipients WHERE id = $1", list[i].RecipientID).
				Scan(&bankName, &accNum, &curr)
			if err == nil {
				list[i].Recipient = map[string]string{
					"bank_name":      bankName,
					"account_number": accNum,
					"currency":       curr,
				}
			}
		}

		writeJSON(w, http.StatusOK, map[string]any{"transfers": list})
	})

	mux.HandleFunc("POST /api/quotes", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			FromCurrency string  `json:"fromCurrency"`
			ToCurrency   string  `json:"toCurrency"`
			Amount       float64 `json:"amount"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}

		amountMinor, err := service.ToMinor(req.Amount)
		if err != nil {
			writeServiceError(w, err)
			return
		}

		rate, ok := quoteCache.Get(req.FromCurrency + ":" + req.ToCurrency)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported currency pair"})
			return
		}
		feeMinor := int64(math.Min(math.Round(float64(amountMinor)*0.01), 600)) + 150
		quoteID := uuid.NewString()
		expiresAt := time.Now().UTC().Add(30 * time.Second)

		_, err = conn.Exec(
			"INSERT INTO fx_quotes (id, user_id, from_currency, to_currency, rate, amount_minor, fee_minor, expires_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)",
			quoteID, getUserID(r), req.FromCurrency, req.ToCurrency, rate, amountMinor, feeMinor, expiresAt,
		)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"quoteId":      quoteID,
			"rate":         rate,
			"fee":          service.ToMajor(feeMinor),
			"payoutAmount": service.ToMajor(service.PayoutMinor(amountMinor, rate)),
			"expiresAt":    expiresAt,
		})
	})

	mux.HandleFunc("POST /api/transfers", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SenderWalletID string  `json:"senderWalletId"`
			RecipientID    string  `json:"recipientId"`
			QuoteID        string  `json:"quoteId"`
			Amount         float64 `json:"amount"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}

		amountMinor, err := service.ToMinor(req.Amount)
		if err != nil {
			writeServiceError(w, err)
			return
		}

		transfer, created, err := service.ExecuteTransfer(conn, service.TransferInput{
			UserID:         getUserID(r),
			SenderWalletID: req.SenderWalletID,
			RecipientID:    req.RecipientID,
			QuoteID:        req.QuoteID,
			AmountMinor:    amountMinor,
			IdempotencyKey: r.Header.Get("Idempotency-Key"),
		})
		if err != nil {
			writeServiceError(w, err)
			return
		}

		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		writeJSON(w, status, map[string]any{"transfer": transfer})
	})

	mux.HandleFunc("POST /webhooks/payout", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			TransferID  string `json:"transferId"`
			ProviderRef string `json:"providerRef"`
			Status      string `json:"status"`
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if !validSignature(body, r.Header.Get("X-Webhook-Signature"), webhookSecret) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid signature"})
			return
		}
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if _, err := uuid.Parse(req.TransferID); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "transferId is missing or malformed"})
			return
		}
		if req.Status != service.StatusCompleted && req.Status != service.StatusFailed {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported status"})
			return
		}

		_, err = service.UpdateStatus(conn, req.TransferID, req.Status, req.ProviderRef,
			service.StatusPending, service.StatusSubmitted, service.StatusUnknown)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"received": true})
	})

	port := os.Getenv("PORT")
	if port == "" {
		port = "4000"
	}
	log.Printf("Grey Go API listening on http://localhost:%s", port)
	log.Fatal(http.ListenAndServe(":"+port, withCORS(mux)))
}
