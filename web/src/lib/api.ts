import {
  APIError,
  AcceptOfferResult,
  AuthSession,
  DelayResult,
  EvalActorsResponse,
  InvariantReport,
  MenuItemDTO,
  OfferDTO,
  OpsCustomerRow,
  OpsOrderSummary,
  OpsRiderRow,
  OrderDTO,
  ReadyResponse,
  RestaurantDTO,
  RestaurantSummaryDTO,
  RiderEarningsSummaryDTO,
  SupportAskResponse,
  SurgeCell,
  UserRole,
} from './types';

const BASE_URL_STORAGE_KEY = 'tomato_api_base_url';

export function getApiBaseUrl(): string {
  try {
    const saved = localStorage.getItem(BASE_URL_STORAGE_KEY);
    if (saved && saved.trim()) return saved.trim().replace(/\/+$/, '');
  } catch {
    // ignore
  }
  const envUrl = import.meta.env.VITE_API_BASE_URL as string | undefined;
  return envUrl ? envUrl.trim().replace(/\/+$/, '') : '';
}

export function setApiBaseUrl(url: string) {
  const cleaned = url.trim().replace(/\/+$/, '');
  if (!cleaned) {
    localStorage.removeItem(BASE_URL_STORAGE_KEY);
  } else {
    localStorage.setItem(BASE_URL_STORAGE_KEY, cleaned);
  }
}

export function apiUrl(path: string): string {
  const base = getApiBaseUrl();
  const normalizedPath = path.startsWith('/') ? path : `/${path}`;
  return `${base}${normalizedPath}`;
}

interface RequestOptions {
  method?: string;
  token?: string;
  body?: unknown;
  headers?: Record<string, string>;
  credentials?: RequestCredentials;
}

const tokenSuccessors = new Map<string, string>();
let refreshInFlight: Promise<string> | null = null;

function latestToken(token: string): string {
  let current = token;
  const visited = new Set<string>();
  while (tokenSuccessors.has(current) && !visited.has(current)) {
    visited.add(current);
    current = tokenSuccessors.get(current)!;
  }
  return current;
}

function tokenSubject(token: string): string | null {
  try {
    const payload = token.split('.')[1];
    if (!payload) return null;
    const normalized = payload.replace(/-/g, '+').replace(/_/g, '/');
    const decoded = JSON.parse(atob(normalized)) as { sub?: unknown };
    return typeof decoded.sub === 'string' ? decoded.sub : null;
  } catch {
    return null;
  }
}

async function refreshAccessToken(): Promise<string> {
  if (!refreshInFlight) {
    refreshInFlight = request<{ token: string }>('/api/auth/refresh', {
      method: 'POST',
      credentials: 'include',
    }, false).then(({ data }) => data.token);
  }
  try {
    return await refreshInFlight;
  } finally {
    refreshInFlight = null;
  }
}

async function request<T>(
  path: string,
  opts: RequestOptions = {},
  retryExpiredToken = true
): Promise<{ data: T; headers: Headers; status: number }> {
  const requestToken = opts.token ? latestToken(opts.token) : undefined;
  const headers: Record<string, string> = {
    Accept: 'application/json',
    ...(opts.headers || {}),
  };
  if (opts.body !== undefined) {
    headers['Content-Type'] = 'application/json';
  }
  if (requestToken) {
    headers['Authorization'] = `Bearer ${requestToken}`;
  }

  const res = await fetch(apiUrl(path), {
    method: opts.method || 'GET',
    headers,
    body: opts.body !== undefined ? JSON.stringify(opts.body) : undefined,
    credentials: opts.credentials,
  });

  const text = await res.text();
  let json: unknown = null;
  if (text) {
    try {
      json = JSON.parse(text);
    } catch {
      json = null;
    }
  }

  if (!res.ok) {
    const errObj = (json && typeof json === 'object' ? json : {}) as Record<string, unknown>;
    const nested = (errObj.error && typeof errObj.error === 'object' ? errObj.error : null) as Record<string, unknown> | null;
    const code = String(nested?.code || errObj.code || `HTTP_${res.status}`);
    const message = String(nested?.message || errObj.detail || errObj.message || errObj.title || res.statusText || 'Request failed');
    const requestId = String(nested?.request_id || res.headers.get('X-Request-Id') || '');
    if (code === 'TOKEN_EXPIRED' && requestToken && retryExpiredToken) {
      const nextToken = latestToken(requestToken);
      if (nextToken !== requestToken) {
        return request(path, { ...opts, token: nextToken }, false);
      }
      const refreshedToken = await refreshAccessToken();
      const expectedSubject = tokenSubject(requestToken);
      const refreshedSubject = tokenSubject(refreshedToken);
      if (!expectedSubject || expectedSubject !== refreshedSubject) {
        throw new APIError(401, 'UNAUTHENTICATED', 'Refresh session does not match the active account');
      }
      tokenSuccessors.set(requestToken, refreshedToken);
      window.dispatchEvent(new CustomEvent('tomato:access-token-refreshed', {
        detail: { id: expectedSubject, token: refreshedToken },
      }));
      return request(path, { ...opts, token: refreshedToken }, false);
    }
    throw new APIError(res.status, code, message, nested?.details ?? errObj.errors, requestId || undefined);
  }

  return { data: json as T, headers: res.headers, status: res.status };
}

export const healthApi = {
  async readyz(): Promise<ReadyResponse> {
    const { data } = await request<ReadyResponse>('/readyz');
    return data;
  },
};

export const authApi = {
  async login(email: string, password: string): Promise<AuthSession> {
    const { data } = await request<AuthSession>('/api/auth/login', {
      method: 'POST',
      body: { email, password },
      credentials: 'include',
    });
    return data;
  },

  async register(payload: {
    role: Exclude<UserRole, 'ADMIN'>;
    email: string;
    password: string;
    display_name: string;
    lat?: number;
    lng?: number;
    capacity?: number;
    prep_estimate_s?: number;
  }): Promise<AuthSession> {
    const { data } = await request<AuthSession>('/api/auth/register', {
      method: 'POST',
      body: payload,
      credentials: 'include',
    });
    return data;
  },

  async logout(): Promise<void> {
    try {
      await request<{ logged_out: boolean }>('/api/auth/logout', {
        method: 'POST',
        credentials: 'include',
      });
    } finally {
      tokenSuccessors.clear();
    }
  },

  async me(token: string): Promise<Omit<AuthSession, 'token'>> {
    const { data } = await request<Omit<AuthSession, 'token'>>('/api/auth/me', { token });
    return data;
  },
};

export const evalApi = {
  async createActors(payload: {
    riders: number;
    restaurants: number;
    customers: number;
    near?: { lat: number; lng: number };
    rider_capacity?: number;
  }): Promise<EvalActorsResponse> {
    const { data } = await request<EvalActorsResponse>('/api/eval/actors', {
      method: 'POST',
      body: payload,
    });
    return data;
  },
};

export const restaurantsApi = {
  async list(limit = 50): Promise<RestaurantDTO[]> {
    const { data } = await request<{ restaurants: RestaurantDTO[] }>(`/api/restaurants?limit=${limit}`);
    return data.restaurants || [];
  },

  async menu(restaurantId: string): Promise<MenuItemDTO[]> {
    const { data } = await request<{ items: MenuItemDTO[] }>(`/api/restaurants/${encodeURIComponent(restaurantId)}/menu`);
    return data.items || [];
  },

  async createMenuItem(
    token: string,
    restaurantId: string,
    payload: { name: string; price: number; available?: boolean }
  ): Promise<MenuItemDTO> {
    const { data } = await request<MenuItemDTO>(`/api/restaurants/${encodeURIComponent(restaurantId)}/menu`, {
      method: 'POST',
      token,
      body: payload,
    });
    return data;
  },

  async deleteMenuItem(token: string, restaurantId: string, itemId: string): Promise<{ deleted: boolean; id: string }> {
    const { data } = await request<{ deleted: boolean; id: string }>(
      `/api/restaurants/${encodeURIComponent(restaurantId)}/menu/${encodeURIComponent(itemId)}`,
      { method: 'DELETE', token }
    );
    return data;
  },

  async summary(token: string, restaurantId: string): Promise<RestaurantSummaryDTO> {
    const { data } = await request<RestaurantSummaryDTO>(
      `/api/restaurants/${encodeURIComponent(restaurantId)}/summary`,
      { token }
    );
    return data;
  },
};

export const paymentsApi = {
  async mockCheckout(orderId: string, outcome: 'succeeded' | 'failed' = 'succeeded'): Promise<{ queued: boolean; order_id: string }> {
    const { data } = await request<{ queued: boolean; order_id: string }>('/api/payments/mock/checkout', {
      method: 'POST',
      body: { order_id: orderId, outcome },
    });
    return data;
  },

  async sendSignedWebhook(
    signatureHeader: string,
    rawBody: string
  ): Promise<{ received: boolean; duplicate: boolean }> {
    const res = await fetch(apiUrl('/api/payments/webhook'), {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        Accept: 'application/json',
        'X-Signature': signatureHeader,
      },
      body: rawBody,
    });
    const text = await res.text();
    let json: unknown = null;
    if (text) {
      try {
        json = JSON.parse(text);
      } catch {
        json = null;
      }
    }
    if (!res.ok) {
      const errObj = (json && typeof json === 'object' ? json : {}) as Record<string, unknown>;
      const nested = (errObj.error && typeof errObj.error === 'object' ? errObj.error : null) as Record<string, unknown> | null;
      const code = String(nested?.code || errObj.code || `HTTP_${res.status}`);
      const message = String(nested?.message || errObj.detail || errObj.message || res.statusText || 'Webhook failed');
      const requestId = String(nested?.request_id || res.headers.get('X-Request-Id') || '');
      throw new APIError(res.status, code, message, nested?.details ?? errObj.errors, requestId || undefined);
    }
    return json as { received: boolean; duplicate: boolean };
  },
};

export const ordersApi = {
  async create(
    token: string,
    idempotencyKey: string,
    payload: {
      restaurant_id: string;
      items: Array<{ menu_item_id?: string; name: string; quantity: number; price: number }>;
      dropoff: { lat: number; lng: number };
    }
  ): Promise<{ order: OrderDTO; replayed: boolean }> {
    const { data, headers } = await request<OrderDTO>('/api/orders', {
      method: 'POST',
      token,
      headers: { 'Idempotency-Key': idempotencyKey },
      body: payload,
    });
    return { order: data, replayed: headers.get('Idempotent-Replayed') === 'true' };
  },

  async listMine(token: string, status?: string, limit = 50): Promise<OrderDTO[]> {
    const qs = new URLSearchParams({ limit: String(limit) });
    if (status) qs.set('status', status);
    const { data } = await request<{ orders: OrderDTO[] }>(`/api/orders?${qs.toString()}`, { token });
    return data.orders || [];
  },

  async get(token: string, orderId: string): Promise<OrderDTO> {
    const { data } = await request<OrderDTO>(`/api/orders/${encodeURIComponent(orderId)}`, { token });
    return data;
  },

  async updateStatus(token: string, orderId: string, status: string, reason?: string): Promise<OrderDTO> {
    const { data } = await request<OrderDTO>(`/api/orders/${encodeURIComponent(orderId)}/status`, {
      method: 'POST',
      token,
      body: reason ? { status, reason } : { status },
    });
    return data;
  },

  async listRestaurantOrders(token: string, restaurantId: string, status?: string, limit = 50): Promise<OrderDTO[]> {
    const qs = new URLSearchParams({ limit: String(limit) });
    if (status) qs.set('status', status);
    const { data } = await request<{ orders: OrderDTO[] }>(
      `/api/restaurants/${encodeURIComponent(restaurantId)}/orders?${qs.toString()}`,
      { token }
    );
    return data.orders || [];
  },
};

export const ridersApi = {
  async sendLocation(
    token: string,
    riderId: string,
    payload: { lat: number; lng: number; speed_mps?: number; heading?: number; accuracy_m?: number; ts?: string }
  ): Promise<Record<string, unknown>> {
    const { data } = await request<Record<string, unknown>>(`/api/riders/${encodeURIComponent(riderId)}/location`, {
      method: 'POST',
      token,
      body: payload,
    });
    return data;
  },

  async listOffers(token: string, riderId: string): Promise<OfferDTO[]> {
    const { data } = await request<{ offers: OfferDTO[] }>(`/api/riders/${encodeURIComponent(riderId)}/offers`, {
      token,
    });
    return data.offers || [];
  },

  async acceptOffer(token: string, riderId: string, offerId: string): Promise<AcceptOfferResult> {
    const { data } = await request<AcceptOfferResult>(
      `/api/riders/${encodeURIComponent(riderId)}/offers/${encodeURIComponent(offerId)}/accept`,
      { method: 'POST', token }
    );
    return data;
  },

  async rejectOffer(token: string, riderId: string, offerId: string): Promise<{ offer_id: string; status: string }> {
    const { data } = await request<{ offer_id: string; status: string }>(
      `/api/riders/${encodeURIComponent(riderId)}/offers/${encodeURIComponent(offerId)}/reject`,
      { method: 'POST', token }
    );
    return data;
  },

  async summary(token: string, riderId: string): Promise<RiderEarningsSummaryDTO> {
    const { data } = await request<RiderEarningsSummaryDTO>(
      `/api/riders/${encodeURIComponent(riderId)}/summary`,
      { token }
    );
    return data;
  },
};

export const supportApi = {
  async ask(token: string, question: string, orderId?: string): Promise<SupportAskResponse> {
    const { data } = await request<SupportAskResponse>('/api/support/ask', {
      method: 'POST',
      token,
      body: orderId ? { order_id: orderId, question } : { question },
    });
    return data;
  },
};

export const opsApi = {
  async invariants(token: string): Promise<InvariantReport> {
    const { data } = await request<InvariantReport>('/api/ops/invariants', { token });
    return data;
  },

  async delays(token: string, window = '1h'): Promise<{ summary: Record<string, number>; orders: DelayResult[] }> {
    const { data } = await request<{ summary: Record<string, number>; orders: DelayResult[] }>(
      `/api/ops/delays?window=${encodeURIComponent(window)}`,
      { token }
    );
    return { summary: data.summary || {}, orders: data.orders || [] };
  },

  async riders(token: string): Promise<OpsRiderRow[]> {
    const { data } = await request<{ riders: OpsRiderRow[] }>('/api/ops/riders', { token });
    return data.riders || [];
  },

  async customers(token: string): Promise<OpsCustomerRow[]> {
    const { data } = await request<{ customers: OpsCustomerRow[] }>('/api/ops/customers', { token });
    return data.customers || [];
  },

  async surge(token: string): Promise<SurgeCell[]> {
    const { data } = await request<{ cells: SurgeCell[] }>('/api/ops/surge', { token });
    return data.cells || [];
  },

  async orders(token: string, late = false): Promise<OpsOrderSummary[]> {
    const { data } = await request<{ orders: OpsOrderSummary[] }>(`/api/ops/orders?late=${late ? 'true' : 'false'}`, {
      token,
    });
    return data.orders || [];
  },

  async reassign(token: string, orderId: string, reason?: string): Promise<{ order_id: string; status: string }> {
    const { data } = await request<{ order_id: string; status: string }>(
      `/api/ops/orders/${encodeURIComponent(orderId)}/reassign`,
      { method: 'POST', token, body: { reason: reason || 'ADMIN_REASSIGN' } }
    );
    return data;
  },

  async getPricing(token: string): Promise<{ rate_per_km: number }> {
    const { data } = await request<{ rate_per_km: number }>('/api/ops/pricing', { token });
    return data;
  },

  async setPricing(token: string, ratePerKm: number): Promise<{ rate_per_km: number }> {
    const { data } = await request<{ rate_per_km: number }>('/api/ops/pricing', {
      method: 'PUT',
      token,
      body: { rate_per_km: ratePerKm },
    });
    return data;
  },
};
