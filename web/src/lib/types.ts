export type UserRole = 'CUSTOMER' | 'RESTAURANT' | 'RIDER' | 'ADMIN';

export type OrderStatus =
  | 'PLACED'
  | 'ACCEPTED'
  | 'READY'
  | 'PICKED_UP'
  | 'DELIVERED'
  | 'CANCELLED';

export type DispatchStatus = 'NOT_STARTED' | 'SEARCHING' | 'OFFERED' | 'ASSIGNED';

export type PaymentStatus = 'PENDING' | 'PAID' | 'FAILED' | 'REFUND_PENDING';

export interface GeoPoint {
  lat: number;
  lng: number;
}

export interface AuthSession {
  id: string;
  role: UserRole;
  email?: string;
  display_name: string;
  token: string;
  savedAt?: string;
}

export interface OrderItemDTO {
  menu_item_id?: string;
  name: string;
  quantity: number;
  unit_price: number;
}

export interface RiderSummaryDTO {
  id: string;
  lat?: number;
  lng?: number;
  last_seen_at?: string;
}

export interface ETADTO {
  seconds: number;
  at: string;
  phase: string;
  distance_m?: number;
  confidence: string;
}

export interface TimelineEventDTO {
  kind: string;
  from?: string;
  to?: string;
  at: string;
  actor?: string;
  data?: Record<string, unknown>;
}

export interface OrderDTO {
  id: string;
  status: OrderStatus;
  total: number;
  currency: string;
  subtotal: number;
  delivery_fee: number;
  tax?: number;
  tax_rate?: number;
  surge_multiplier: number;
  payment_status: PaymentStatus;
  dispatch_status: DispatchStatus;
  customer_id: string;
  restaurant_id: string;
  rider_id?: string;
  cancel_reason?: string;
  items: OrderItemDTO[];
  pickup: GeoPoint;
  dropoff: GeoPoint;
  rider?: RiderSummaryDTO;
  eta?: ETADTO;
  promised_delivery_at: string;
  prep_estimate_s: number;
  timeline: TimelineEventDTO[];
  created_at: string;
  paid_at?: string;
  accepted_at?: string;
  ready_at?: string;
  assigned_at?: string;
  picked_up_at?: string;
  delivered_at?: string;
  cancelled_at?: string;
  updated_at: string;
}

export interface OfferDTO {
  offer_id: string;
  order_id: string;
  status: string;
  round: number;
  restaurant_name?: string;
  pickup?: GeoPoint;
  dropoff?: GeoPoint;
  pickup_distance_m: number;
  pickup_eta_s?: number;
  delivery_distance_m?: number;
  delivery_eta_s?: number;
  total_distance_m?: number;
  total_eta_s?: number;
  rate_per_km?: number;
  delivery_price?: number;
  batch_with_order_id?: string;
  surge_level?: string;
  stops?: unknown[];
  expires_at: string;
  created_at: string;
}

export interface AcceptOfferResult {
  offer_id: string;
  order_id: string;
  status: string;
  order: OrderDTO;
}

export interface DelayReason {
  code: string;
  message?: string;
  weight?: number;
  [key: string]: unknown;
}

export interface DelayResult {
  order_id: string;
  is_late: boolean;
  at_risk: boolean;
  minutes_late: number;
  primary_reason?: string | null;
  reasons: DelayReason[];
  classified_at?: string;
}

export interface ToolCallLog {
  name: string;
  [key: string]: unknown;
}

export interface SupportAskResponse {
  order_id?: string;
  intent: string;
  answer: string;
  facts?: Record<string, unknown>;
  delay?: DelayResult;
  tool_calls: ToolCallLog[];
  mode: 'llm' | 'deterministic' | string;
  grounded: boolean;
}

export interface InvariantReport {
  ok: boolean;
  checked_at?: string;
  i1?: unknown[];
  i2?: unknown[];
  i3?: unknown[];
  i4?: unknown[];
  i5?: unknown[];
  i6?: unknown[];
  [key: string]: unknown;
}

export interface OpsRiderRow {
  id: string;
  capacity: number;
  active_load: number;
  presence: 'ONLINE' | 'OFFLINE' | string;
  lat?: number;
  lng?: number;
  last_seen_at?: string;
}

export interface OpsCustomerRow {
  id: string;
  display_name: string;
  email?: string;
  total_orders: number;
  active_orders: number;
  delivered_orders: number;
  cancelled_orders: number;
  total_spent: number;
  created_at: string;
}

export interface OpsOrderSummary {
  id: string;
  status: OrderStatus;
  dispatch_status: DispatchStatus;
  payment_status: PaymentStatus;
  rider_id?: string;
  promised_delivery_at: string;
  created_at: string;
}

export interface SurgeCell {
  geohash: string;
  demand?: number;
  supply?: number;
  ratio?: number;
  level?: string;
  multiplier?: number;
  [key: string]: unknown;
}

export interface EvalActorsResponse {
  riders: Array<{ id: string; token: string; capacity: number; lat: number; lng: number }>;
  restaurants: Array<{ id: string; token: string; lat: number; lng: number }>;
  customers: Array<{ id: string; token: string; lat: number; lng: number }>;
}

export interface SavedRestaurant {
  id: string;
  name: string;
  lat?: number;
  lng?: number;
}

export interface RestaurantDTO {
  id: string;
  name: string;
  lat: number;
  lng: number;
  prep_estimate_s: number;
}

export interface MenuItemDTO {
  id: string;
  restaurant_id: string;
  name: string;
  price: number;
  available: boolean;
}

export interface RestaurantSummaryDTO {
  restaurant_id: string;
  total_orders: number;
  active_orders: number;
  delivered_orders: number;
  cancelled_orders: number;
  orders_24h: number;
  total_revenue: number;
  delivered_revenue: number;
  revenue_24h: number;
}

export interface RiderEarningsSummaryDTO {
  rider_id: string;
  total_rides: number;
  completed_rides: number;
  active_rides: number;
  cancelled_rides: number;
  rides_24h: number;
  distance_24h_m: number;
  total_distance_m: number;
  rate_per_km: number;
  earnings_24h: number;
  total_earnings: number;
}

export interface APIErrorPayload {
  error?: {
    code?: string;
    message?: string;
    details?: unknown;
    request_id?: string;
  };
  title?: string;
  detail?: string;
  code?: string;
  message?: string;
}

export class APIError extends Error {
  status: number;
  code: string;
  details?: unknown;
  requestId?: string;

  constructor(status: number, code: string, message: string, details?: unknown, requestId?: string) {
    super(message);
    this.name = 'APIError';
    this.status = status;
    this.code = code;
    this.details = details;
    this.requestId = requestId;
  }
}

export interface ReadyResponse {
  ready: boolean;
  checks: {
    postgres: string;
    redis: string;
  };
}
