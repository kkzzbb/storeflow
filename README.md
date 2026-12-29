# StoreFlow

[![CI](https://github.com/kkzzbb/StoreFlow/actions/workflows/ci.yml/badge.svg)](https://github.com/kkzzbb/StoreFlow/actions/workflows/ci.yml)

StoreFlow is a Go and PostgreSQL backend service for dark-store grocery fulfillment, modeled on quick-commerce operations. It is built with Go's standard library (`net/http`, `database/sql`, `log/slog`) and explicit SQL via `pgx/v5/stdlib` to keep transaction boundaries, locking behavior, and HTTP error handling transparent.

## Architecture

```text
Client (Customer / Picker / Manager)
        │  HTTP + Bearer Auth + Idempotency-Key
        ▼
┌─────────────────────────────────────────────┐
│  internal/httpapi                           │
│  Go 1.22+ ServeMux routing, role auth,      │
│  strict JSON decoding, safe error mapping   │
└──────────────────────┬──────────────────────┘
                       ▼
┌─────────────────────────────────────────────┐
│  internal/app                               │
│  Pure domain rules (cart normalization,     │
│  zone sorting, totals) + transactional      │
│  services (Execute[T] idempotency, locking) │
└──────────────────────┬──────────────────────┘
                       ▼
┌─────────────────────────────────────────────┐
│  internal/db  -->  PostgreSQL 16            │
│  database/sql + pgx/v5/stdlib,              │
│  SQL migrations, CHECK constraints          │
└─────────────────────────────────────────────┘
```

### Project Layout

```text
StoreFlow/
├── backend/
│   ├── cmd/server/          # Entry point, config, graceful shutdown, slog setup
│   ├── internal/
│   │   ├── app/             # Domain models, pure validation, transactional services
│   │   ├── db/              # Connection pool setup and SQL migration runner
│   │   └── httpapi/         # HTTP router, Bearer RBAC middleware, JSON/error helpers
│   └── migrations/          # PostgreSQL schema and seed catalog (001_init.sql)
├── compose.yaml             # Local PostgreSQL 16 container with healthcheck
├── Makefile                 # Common dev/test commands
├── .env.example             # Environment variable template
├── DEVLOG.md                # Architecture decisions, trade-offs, and bug log
└── README.md
```

## Key Engineering Highlights

- **Zero-Oversell & Deadlock-Free Reservations (`CreateOrder`):** Product rows are locked using `SELECT ... FOR UPDATE` in deterministic ascending `product_id` order inside a single transaction, preventing concurrent carts from overselling stock or deadlocking on opposite lock orders.
- **Transactional Idempotency (`Execute[T]`):** Every mutating endpoint requires an `Idempotency-Key` header. Keys and SHA-256 request fingerprints are stored in the `actions` table within the same database transaction as the domain mutation. Retries return the cached result; reusing a key with a different payload returns `409 Conflict`.
- **Hybrid Concurrency Control in Picking:**
  - `StartPicking` uses an optimistic Compare-And-Swap update (`WHERE status = 'CREATED' AND expires_at > now()`) so concurrent pickers cannot claim the same order.
  - `PickItem` and `CompletePicking` use pessimistic `FOR UPDATE` row locks so an order cannot transition to `READY` while an item scan is still in progress. Picking atomically decrements both `total` and `reserved` stock.
  - `MarkItemMissing` uses optimistic item versioning (`order_items.version`), releases `reserved` stock, increments `version`, and recalculates `orders.total_cents`.
- **Defense-in-Depth Validation:** Enforced across three layers—HTTP (`http.MaxBytesReader` 1 MiB cap, `DisallowUnknownFields`, pointer fields to distinguish omitted values from `0`), pure domain logic (`NormalizeCart`, `SortOrderItems`, `RecalculateTotal`), and PostgreSQL `CHECK` constraints (`reserved <= total`, valid statuses).
- **Operational Readiness:** `/healthz` and `/readyz` probes, structured JSON logging (`log/slog`), explicit `http.Server` timeouts, and graceful shutdown on `SIGINT`/`SIGTERM` so in-flight transactions complete cleanly.

For detailed architectural reasoning and bugs encountered during development, see [`DEVLOG.md`](DEVLOG.md).

## Order & Picking Lifecycle

```text
Order:  CREATED ──(StartPicking)──▶ PICKING ──(CompletePicking, 0 PENDING items)──▶ READY
           └───────(expires after 15 min)─▶ CANCELLED  (reserved -= qty, released by a background worker)

Item:   PENDING ──(PickItem)─────────▶ PICKED   (total -= qty, reserved -= qty)
           └───────(MarkItemMissing)─▶ MISSING  (reserved -= qty, order total recalculated)
```

Items returned by order endpoints are automatically sorted for dark-store picking order: `DRY` → `PRODUCE` → `CHILLED` → `FROZEN`, then by `aisle` and item `id`.

## API Endpoints

| Method & Path | Allowed Roles | `Idempotency-Key` | Description |
| :--- | :--- | :---: | :--- |
| `GET /healthz` | Public | No | Liveness probe (`200 OK`) |
| `GET /readyz` | Public | No | Readiness probe verifying PostgreSQL connectivity |
| `GET /products` | `customer`, `picker`, `manager` | No | List catalog with `total`, `reserved`, and `available` stock |
| `POST /orders` | `customer` | Yes | Normalize cart, reserve stock, create `CREATED` order (`201 Created`) |
| `GET /orders/{id}` | `customer`, `picker`, `manager` | No | Fetch order with items sorted by picking zone and aisle |
| `POST /orders/{id}/start-picking` | `picker`, `manager` | Yes | Claim an unexpired `CREATED` order (`CREATED` → `PICKING`) |
| `POST /orders/{id}/items/{itemId}/pick` | `picker`, `manager` | Yes | Mark item `PICKED` and deduct `total` and `reserved` stock |
| `POST /orders/{id}/items/{itemId}/missing` | `picker`, `manager` | Yes | Mark item `MISSING` (`{"version": N}`), release reservation, recalculate total |
| `POST /orders/{id}/complete-picking` | `picker`, `manager` | Yes | Transition `PICKING` → `READY` once zero `PENDING` items remain |

## Quickstart

### Prerequisites
- Go 1.22+
- Docker & Docker Compose

### 1. Configure Environment and Start PostgreSQL
```bash
cp .env.example .env
make db-up
```

### 2. Run the Test Suite (Unit + Integration + Race Detector)
```bash
make test
```
`make test` runs `go test -v -race -p 1 ./...`. Packages run sequentially (`-p 1`) so integration test suites do not reset the shared Postgres test schema simultaneously, while `-race` verifies concurrency safety inside each package.

### 3. Run the API Server
```bash
set -a && . ./.env && set +a
export DATABASE_URL="postgres://storeflow:${POSTGRES_PASSWORD}@127.0.0.1:5432/storeflow?sslmode=disable"
cd backend && go run ./cmd/server
```
On startup, the server automatically runs `backend/migrations/001_init.sql` and seeds five sample products (`rice`, `apple`, `milk`, `oat`, `ice`).

## End-to-End `curl` Walkthrough

With the server running on `:8080` using the default development Bearer tokens (`dev-customer-token`, `dev-picker-token`, `dev-manager-token`):

```bash
# 1. Check readiness
curl -s http://localhost:8080/readyz

# 2. List catalog products
curl -s http://localhost:8080/products \
  -H "Authorization: Bearer dev-customer-token"

# 3. Create an order (note the returned order id and item ids)
curl -s -X POST http://localhost:8080/orders \
  -H "Authorization: Bearer dev-customer-token" \
  -H "Idempotency-Key: demo-order-1" \
  -H "Content-Type: application/json" \
  -d '{"lines":[{"product_id":"milk","qty":2},{"product_id":"apple","qty":1}]}'

# 4. Start picking (replace <ORDER_ID>)
curl -s -X POST http://localhost:8080/orders/<ORDER_ID>/start-picking \
  -H "Authorization: Bearer dev-picker-token" \
  -H "Idempotency-Key: demo-start-1"

# 5. Mark milk missing using version 0 (replace <ORDER_ID> and <MILK_ITEM_ID>)
curl -s -X POST http://localhost:8080/orders/<ORDER_ID>/items/<MILK_ITEM_ID>/missing \
  -H "Authorization: Bearer dev-picker-token" \
  -H "Idempotency-Key: demo-missing-1" \
  -H "Content-Type: application/json" \
  -d '{"version":0}'

# 6. Pick apple (replace <ORDER_ID> and <APPLE_ITEM_ID>)
curl -s -X POST http://localhost:8080/orders/<ORDER_ID>/items/<APPLE_ITEM_ID>/pick \
  -H "Authorization: Bearer dev-picker-token" \
  -H "Idempotency-Key: demo-pick-1"

# 7. Complete picking -> READY
curl -s -X POST http://localhost:8080/orders/<ORDER_ID>/complete-picking \
  -H "Authorization: Bearer dev-picker-token" \
  -H "Idempotency-Key: demo-complete-1"
```