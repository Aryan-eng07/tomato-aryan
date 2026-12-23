-- +goose Up
-- +goose StatementBegin

CREATE EXTENSION IF NOT EXISTS pgcrypto;

CREATE TABLE users (
  id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  role          text NOT NULL CHECK (role IN ('CUSTOMER','RESTAURANT','RIDER','ADMIN')),
  email         text UNIQUE,                 -- NULL for eval actors
  password_hash text,                        -- NULL for eval actors (tokens are minted directly)
  display_name  text NOT NULL,
  created_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE restaurants (
  id              uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  lat             double precision NOT NULL CHECK (lat BETWEEN -90 AND 90),
  lng             double precision NOT NULL CHECK (lng BETWEEN -180 AND 180),
  prep_estimate_s int NOT NULL DEFAULT 900 CHECK (prep_estimate_s > 0)
);

CREATE TABLE menu_items (
  id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  restaurant_id uuid NOT NULL REFERENCES restaurants(id) ON DELETE CASCADE,
  name          text NOT NULL,
  price_paise   bigint NOT NULL CHECK (price_paise > 0),
  available     boolean NOT NULL DEFAULT true,
  created_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX menu_items_by_restaurant ON menu_items(restaurant_id) WHERE available = true;

CREATE TABLE customers (
  id          uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  default_lat double precision CHECK (default_lat IS NULL OR default_lat BETWEEN -90 AND 90),
  default_lng double precision CHECK (default_lng IS NULL OR default_lng BETWEEN -180 AND 180)
);

CREATE TABLE riders (
  id                  uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  capacity            int  NOT NULL CHECK (capacity BETWEEN 1 AND 10),
  active_load         int  NOT NULL DEFAULT 0,
  presence            text NOT NULL DEFAULT 'OFFLINE' CHECK (presence IN ('ONLINE','OFFLINE')),
  presence_changed_at timestamptz,
  CONSTRAINT rider_load_within_capacity CHECK (active_load >= 0 AND active_load <= capacity)
);

CREATE TABLE orders (
  id                   uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  customer_id          uuid NOT NULL REFERENCES customers(id),
  restaurant_id        uuid NOT NULL REFERENCES restaurants(id),
  status               text NOT NULL DEFAULT 'PLACED'
    CHECK (status IN ('PLACED','ACCEPTED','READY','PICKED_UP','DELIVERED','CANCELLED')),
  payment_status       text NOT NULL DEFAULT 'PENDING'
    CHECK (payment_status IN ('PENDING','PAID','FAILED','REFUND_PENDING')),
  dispatch_status      text NOT NULL DEFAULT 'NOT_STARTED'
    CHECK (dispatch_status IN ('NOT_STARTED','SEARCHING','OFFERED','ASSIGNED')),
  dispatch_round       int  NOT NULL DEFAULT 0,
  rider_id             uuid REFERENCES riders(id),
  subtotal_paise       bigint NOT NULL CHECK (subtotal_paise >= 0),
  delivery_fee_paise   bigint NOT NULL DEFAULT 0 CHECK (delivery_fee_paise >= 0),
  surge_multiplier     numeric(3,2) NOT NULL DEFAULT 1.00 CHECK (surge_multiplier >= 1.00),
  total_paise          bigint NOT NULL CHECK (total_paise > 0),
  currency             char(3) NOT NULL DEFAULT 'INR',
  dropoff_lat          double precision NOT NULL CHECK (dropoff_lat BETWEEN -90 AND 90),
  dropoff_lng          double precision NOT NULL CHECK (dropoff_lng BETWEEN -180 AND 180),
  prep_estimate_s      int NOT NULL CHECK (prep_estimate_s > 0),
  promised_delivery_at timestamptz NOT NULL,
  idempotency_key      text NOT NULL,
  cancel_reason        text,
  created_at   timestamptz NOT NULL DEFAULT now(),
  paid_at      timestamptz,
  accepted_at  timestamptz,
  ready_at     timestamptz,
  assigned_at  timestamptz,
  picked_up_at timestamptz,
  delivered_at timestamptz,
  cancelled_at timestamptz,
  updated_at   timestamptz NOT NULL DEFAULT now(),
  version      int NOT NULL DEFAULT 0,
  UNIQUE (customer_id, idempotency_key),
  -- A rider is set if and only if the order is assigned.
  CONSTRAINT rider_iff_assigned   CHECK ((rider_id IS NOT NULL) = (dispatch_status = 'ASSIGNED')),
  -- No order gets past PLACED without payment.
  CONSTRAINT paid_before_accepted CHECK (status IN ('PLACED','CANCELLED') OR payment_status = 'PAID')
);

CREATE TABLE order_items (
  order_id         uuid NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
  line_no          int  NOT NULL,
  menu_item_id     uuid,
  name             text NOT NULL,
  unit_price_paise bigint NOT NULL CHECK (unit_price_paise > 0),
  quantity         int NOT NULL CHECK (quantity BETWEEN 1 AND 100),
  PRIMARY KEY (order_id, line_no)
);

CREATE TABLE dispatch_offers (
  id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  order_id            uuid NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
  rider_id            uuid NOT NULL REFERENCES riders(id),
  status              text NOT NULL
    CHECK (status IN ('PENDING','ACCEPTED','EXPIRED','REJECTED','CANCELLED','RELEASED')),
  round               int  NOT NULL,
  pickup_distance_m   int  NOT NULL CHECK (pickup_distance_m >= 0),
  batch_with_order_id uuid,
  surge_level         text,
  created_at          timestamptz NOT NULL DEFAULT now(),
  expires_at          timestamptz NOT NULL,
  responded_at        timestamptz,
  close_reason        text
);

-- Core dispatch correctness guarantees enforced by PostgreSQL.
CREATE UNIQUE INDEX offers_one_pending_per_order  ON dispatch_offers(order_id) WHERE status = 'PENDING';
CREATE UNIQUE INDEX offers_one_pending_per_rider  ON dispatch_offers(rider_id) WHERE status = 'PENDING';
CREATE UNIQUE INDEX offers_one_accepted_per_order ON dispatch_offers(order_id) WHERE status = 'ACCEPTED';
CREATE INDEX offers_pending_expiry ON dispatch_offers(expires_at) WHERE status = 'PENDING';
CREATE INDEX offers_by_order       ON dispatch_offers(order_id, created_at);
CREATE INDEX offers_by_rider_recent ON dispatch_offers(rider_id, order_id, responded_at) WHERE status IN ('EXPIRED','REJECTED');

CREATE TABLE order_events (
  id          bigserial PRIMARY KEY,
  order_id    uuid NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
  kind        text NOT NULL,
  from_status text,
  to_status   text,
  actor_role  text,
  actor_id    uuid,
  data        jsonb NOT NULL DEFAULT '{}'::jsonb,
  created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX order_events_by_order ON order_events(order_id, id);

CREATE TABLE payments (
  id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  order_id          uuid NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
  provider_event_id text NOT NULL,
  amount_paise      bigint NOT NULL CHECK (amount_paise > 0),
  status            text NOT NULL CHECK (status IN ('SUCCEEDED','FAILED','REFUND_PENDING')),
  created_at        timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX payments_one_success_per_order ON payments(order_id) WHERE status = 'SUCCEEDED';
CREATE INDEX payments_by_order ON payments(order_id, created_at DESC);

CREATE TABLE webhook_events (
  event_id    text PRIMARY KEY,
  type        text NOT NULL,
  order_id    uuid,
  outcome     text NOT NULL,
  signature_t bigint NOT NULL,
  payload     jsonb NOT NULL,
  received_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX webhook_events_by_order ON webhook_events(order_id) WHERE order_id IS NOT NULL;

CREATE TABLE idempotency_keys (
  user_id         uuid NOT NULL,
  endpoint        text NOT NULL,
  key             text NOT NULL,
  request_hash    bytea NOT NULL,
  response_status int,
  response_body   jsonb,
  created_at      timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (user_id, endpoint, key)
);
CREATE INDEX idempotency_keys_created ON idempotency_keys(created_at);

CREATE TABLE order_delays (
  order_id       uuid PRIMARY KEY REFERENCES orders(id) ON DELETE CASCADE,
  is_late        boolean NOT NULL,
  at_risk        boolean NOT NULL,
  minutes_late   int NOT NULL DEFAULT 0,
  primary_reason text,
  reasons        jsonb NOT NULL DEFAULT '[]'::jsonb,
  classified_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX order_delays_late ON order_delays(classified_at DESC) WHERE is_late = true OR at_risk = true;

CREATE INDEX orders_waiting         ON orders(ready_at) WHERE status = 'READY' AND rider_id IS NULL;
CREATE INDEX orders_by_rider_active ON orders(rider_id) WHERE status IN ('READY','PICKED_UP');
CREATE INDEX orders_by_customer     ON orders(customer_id, created_at DESC);
CREATE INDEX orders_by_restaurant   ON orders(restaurant_id, status, created_at DESC);
CREATE INDEX orders_unpaid_placed   ON orders(created_at) WHERE status = 'PLACED' AND payment_status = 'PENDING';
CREATE INDEX orders_active_tracking ON orders(status) WHERE status NOT IN ('DELIVERED','CANCELLED');

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS order_delays;
DROP TABLE IF EXISTS idempotency_keys;
DROP TABLE IF EXISTS webhook_events;
DROP TABLE IF EXISTS payments;
DROP TABLE IF EXISTS order_events;
DROP TABLE IF EXISTS dispatch_offers;
DROP TABLE IF EXISTS order_items;
DROP TABLE IF EXISTS orders;
DROP TABLE IF EXISTS riders;
DROP TABLE IF EXISTS customers;
DROP TABLE IF EXISTS menu_items;
DROP TABLE IF EXISTS restaurants;
DROP TABLE IF EXISTS users;
-- +goose StatementEnd
