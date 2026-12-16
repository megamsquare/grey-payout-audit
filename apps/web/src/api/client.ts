const API_BASE = 'http://localhost:4000/api';

// The gateway sets X-User-Id in production. Locally the UI acts as the seeded user Ada.
const USER_ID = import.meta.env.VITE_USER_ID || '11111111-1111-1111-1111-111111111111';

export interface Wallet {
  id: string;
  currency: string;
  balance: number;
}

export interface Recipient {
  id: string;
  bank_name: string;
  account_number: string;
  currency: string;
}

export interface Quote {
  quoteId: string;
  rate: number;
  fee: number;
  payoutAmount: number;
}

export interface Transfer {
  id: string;
  status: 'PENDING' | 'SUBMITTED' | 'UNKNOWN' | 'COMPLETED' | 'FAILED';
}

export interface TransferListItem extends Transfer {
  amount: number;
  currency: string;
  recipient: Pick<Recipient, 'bank_name'>;
}

// The API refused the request, so nothing was sent. Any other error leaves the outcome unknown.
export class RejectedError extends Error {}

export async function apiFetch<T>(path: string, options: RequestInit = {}): Promise<T> {
  const res = await fetch(`${API_BASE}${path}`, {
    ...options,
    headers: {
      'Content-Type': 'application/json',
      'X-User-Id': USER_ID,
      ...options.headers
    }
  });
  if (!res.ok) {
    const data: { error?: string } | null = await res.json().catch(() => null);
    const message = data?.error || `Request failed (${res.status})`;
    throw res.status < 500 ? new RejectedError(message) : new Error(message);
  }
  return res.json();
}
