import { useEffect, useRef, useState } from 'react';
import { apiFetch, Quote, Recipient, RejectedError, Transfer, TransferListItem, Wallet } from '../api/client';

const formatMoney = (amount: number, currency: string) =>
  amount.toLocaleString('en-US', { style: 'currency', currency });

const statusLabel = (status: Transfer['status']) => {
  if (status === 'COMPLETED') return 'Completed';
  if (status === 'FAILED') return 'Failed';
  return 'Processing';
};

const errorMessage = (e: unknown) => (e instanceof Error ? e.message : String(e));

export function SendMoneyPage() {
  const [wallets, setWallets] = useState<Wallet[]>([]);
  const [recipients, setRecipients] = useState<Recipient[]>([]);
  const [transfers, setTransfers] = useState<TransferListItem[]>([]);
  const [walletId, setWalletId] = useState('');
  const [recipientId, setRecipientId] = useState('');
  const [amount, setAmount] = useState('50');
  const [quote, setQuote] = useState<Quote | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [success, setSuccess] = useState<string | null>(null);
  const [sending, setSending] = useState(false);
  const [unconfirmed, setUnconfirmed] = useState(false);
  const attemptKey = useRef<string | null>(null);
  const latestQuoteRequest = useRef(0);

  const wallet = wallets.find((w) => w.id === walletId);
  const recipient = recipients.find((r) => r.id === recipientId);

  const loadData = async () => {
    const [w, r, t] = await Promise.all([
      apiFetch<{ wallets: Wallet[] }>('/wallets'),
      apiFetch<{ recipients: Recipient[] }>('/recipients'),
      apiFetch<{ transfers: TransferListItem[] }>('/transfers')
    ]);
    setWallets(w.wallets);
    setRecipients(r.recipients);
    setTransfers(t.transfers);
    setWalletId((current) => current || w.wallets[0]?.id || '');
    setRecipientId((current) => current || r.recipients[0]?.id || '');
  };

  useEffect(() => {
    loadData().catch((e) => setError(errorMessage(e)));
  }, []);

  const clearQuote = () => {
    latestQuoteRequest.current++;
    attemptKey.current = null;
    setQuote(null);
    setUnconfirmed(false);
  };

  const fetchQuote = async () => {
    if (!wallet || !recipient) return;
    setError(null);
    setSuccess(null);
    clearQuote();
    const request = latestQuoteRequest.current;
    try {
      const q = await apiFetch<Quote>('/quotes', {
        method: 'POST',
        body: JSON.stringify({
          fromCurrency: wallet.currency,
          toCurrency: recipient.currency,
          amount: Number(amount)
        })
      });
      if (request === latestQuoteRequest.current) setQuote(q);
    } catch (e) {
      if (request === latestQuoteRequest.current) setError(errorMessage(e));
    }
  };

  const handleSend = async () => {
    if (!wallet || !quote) return;
    setError(null);
    setSuccess(null);
    setSending(true);
    attemptKey.current ??= crypto.randomUUID();
    try {
      const { transfer } = await apiFetch<{ transfer: Transfer }>('/transfers', {
        method: 'POST',
        headers: { 'Idempotency-Key': attemptKey.current },
        body: JSON.stringify({
          senderWalletId: wallet.id,
          recipientId,
          quoteId: quote.quoteId,
          amount: Number(amount)
        })
      });
      clearQuote();
      if (transfer.status === 'FAILED') {
        setError('Failed: the payout was refused and your wallet was refunded.');
      } else if (transfer.status === 'COMPLETED') {
        setSuccess('Completed: your money was sent.');
      } else {
        setSuccess('Processing: we are waiting for the bank to confirm. Please do not send it again.');
      }
    } catch (e) {
      if (e instanceof RejectedError) {
        clearQuote();
        setError(e.message);
      } else {
        setUnconfirmed(true);
        setError('We could not confirm this transfer. Press Retry: it will not be sent twice.');
      }
    }
    await loadData().catch((e) => setError((current) => current ?? errorMessage(e)));
    setSending(false);
  };

  return (
    <div style={{ maxWidth: 720, margin: '40px auto', padding: 24, background: '#fff', borderRadius: 12, boxShadow: '0 2px 8px rgba(0,0,0,0.06)' }}>
      <h1 style={{ marginTop: 0 }}>Grey — Send Money</h1>

      {wallet && (
        <div style={{ padding: 16, background: '#f1f5f9', borderRadius: 8, marginBottom: 24 }}>
          <div style={{ fontSize: 13, color: '#64748b' }}>Available Balance ({wallet.currency})</div>
          <div style={{ fontSize: 28, fontWeight: 700 }}>{formatMoney(wallet.balance, wallet.currency)}</div>
        </div>
      )}

      {error && (
        <div style={{ padding: 12, background: '#fee2e2', color: '#991b1b', borderRadius: 8, marginBottom: 16, whiteSpace: 'pre-wrap' }}>
          {error}
        </div>
      )}

      {success && (
        <div style={{ padding: 12, background: '#dcfce7', color: '#166534', borderRadius: 8, marginBottom: 16 }}>
          {success}
        </div>
      )}

      <div style={{ display: 'grid', gap: 12, marginBottom: 24 }}>
        <label>
          From wallet
          <select
            value={walletId}
            disabled={sending}
            onChange={(e) => {
              setWalletId(e.target.value);
              clearQuote();
            }}
            style={{ display: 'block', width: '100%', padding: 10, marginTop: 4 }}
          >
            {wallets.map((w) => (
              <option key={w.id} value={w.id}>
                {w.currency} — {formatMoney(w.balance, w.currency)}
              </option>
            ))}
          </select>
        </label>

        <label>
          Recipient
          <select
            value={recipientId}
            disabled={sending}
            onChange={(e) => {
              setRecipientId(e.target.value);
              clearQuote();
            }}
            style={{ display: 'block', width: '100%', padding: 10, marginTop: 4 }}
          >
            {recipients.map((r) => (
              <option key={r.id} value={r.id}>
                {r.bank_name} ({r.account_number}) — {r.currency}
              </option>
            ))}
          </select>
        </label>

        <label>
          Amount{wallet && ` (${wallet.currency})`}
          <input
            type="number"
            value={amount}
            disabled={sending}
            onChange={(e) => {
              setAmount(e.target.value);
              clearQuote();
            }}
            style={{ display: 'block', width: '100%', padding: 10, marginTop: 4, boxSizing: 'border-box' }}
          />
        </label>

        <button onClick={fetchQuote} disabled={sending || unconfirmed} style={{ padding: 10, cursor: 'pointer' }}>
          Get Live FX Quote
        </button>

        {quote && wallet && recipient && (
          <div style={{ padding: 12, border: '1px solid #cbd5e1', borderRadius: 8 }}>
            <div>Rate: 1 {wallet.currency} = {quote.rate} {recipient.currency}</div>
            <div>Fee: {formatMoney(quote.fee, wallet.currency)}</div>
            <div>Recipient Gets: <strong>{formatMoney(quote.payoutAmount, recipient.currency)}</strong></div>
            <button
              onClick={handleSend}
              disabled={sending}
              style={{ marginTop: 12, width: '100%', padding: 12, background: '#0f172a', color: '#fff', border: 'none', borderRadius: 6, cursor: 'pointer' }}
            >
              {sending ? 'Sending…' : unconfirmed ? 'Retry' : 'Confirm & Send'}
            </button>
          </div>
        )}
      </div>

      <h2>Recent Transfers</h2>
      <table style={{ width: '100%', borderCollapse: 'collapse', fontSize: 14 }}>
        <thead>
          <tr style={{ textAlign: 'left', borderBottom: '1px solid #e2e8f0' }}>
            <th style={{ padding: 8 }}>Recipient</th>
            <th style={{ padding: 8 }}>Amount</th>
            <th style={{ padding: 8 }}>Status</th>
          </tr>
        </thead>
        <tbody>
          {transfers.map((t) => (
            <tr key={t.id} style={{ borderBottom: '1px solid #f1f5f9' }}>
              <td style={{ padding: 8 }}>{t.recipient.bank_name}</td>
              <td style={{ padding: 8 }}>{formatMoney(t.amount, t.currency)}</td>
              <td style={{ padding: 8 }}>{statusLabel(t.status)}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
