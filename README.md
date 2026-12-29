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
│   └── migrations/          # PostgreSQL schema changes and seed catalog, applied in order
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
  - `StartPicking` uses an optimistic Compare-And-Swap update (`WHERE status = 'CREATED' AND expires_at > now()`) so concurrent pickers cannot claim the same order. The winner is saved as `picker_id`.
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

## Database Design

```mermaid
erDiagram
    orders ||--|{ order_items : contains
    products ||--o{ order_items : "is ordered as"

    products {
        text id PK
        text name
        text zone "DRY, PRODUCE, CHILLED, FROZEN"
        int aisle
        bigint price_cents "current price"
        int total "units on the shelf"
        int reserved "units held by open orders"
        boolean blocked
    }
    orders {
        text id PK
        text customer_id "who placed it"
        text picker_id "who picks it, null until started"
        text status "CREATED, PICKING, READY, CANCELLED"
        bigint total_cents
        timestamptz expires_at
        timestamptz created_at
        timestamptz updated_at
    }
    order_items {
        text id PK
        text order_id FK
        text product_id FK
        int qty
        bigint price_cents "price when ordered"
        text status "PENDING, PICKED, MISSING"
        int version "optimistic locking"
        timestamptz picked_at
    }
    actions {
        text actor_id PK
        text id PK "Idempotency-Key"
        text role
        text fingerprint "SHA-256 of the request"
        jsonb request
        jsonb result "saved response"
        timestamptz created_at
    }
```

### Relationships

- **An order has one or more items.** Each item belongs to exactly one order.
- **A product can appear in many orders, and an order can contain many products.** `order_items` connects the two and stores the quantity, price, and picking status. A product appears at most once per order (`UNIQUE (order_id, product_id)`).
- **`actions` stands alone.** It records requests so that retries return the saved response. It has no foreign key because it works the same way for every write operation.

### Why It Is Designed This Way

| Decision | Reason |
| :--- | :--- |
| Store `total` and `reserved`, and calculate `available` | Reserving stock locks and updates one product row instead of adding up every open order. `CHECK (reserved <= total)` blocks overselling even if the application has a bug. |
| Copy `price_cents` into `order_items` | Changing a product's price must not change existing orders. |
| Store money as integer cents | Avoids floating-point rounding errors. |
| Use `(actor_id, id)` as the `actions` primary key | Two users can send the same key without receiving each other's orders. |
| Keep `customer_id` and `picker_id` without a `users` table | User accounts are assumed to belong to a separate authentication system. |
| Index `orders(expires_at)` only where `status = 'CREATED'` | The expiry worker only searches unstarted orders, so the index stays small. |

## API Endpoints

| Method & Path | Allowed Roles | `Idempotency-Key` | Description |
| :--- | :--- | :---: | :--- |
| `GET /healthz` | Public | No | Liveness probe (`200 OK`) |
| `GET /readyz` | Public | No | Readiness probe verifying PostgreSQL connectivity |
| `GET /products` | `customer`, `picker`, `manager` | No | List catalog with `total`, `reserved`, and `available` stock |
| `POST /orders` | `customer` | Yes | Normalize cart, reserve stock, create `CREATED` order (`201 Created`) |
| `GET /orders/{id}` | `customer` (own orders), `picker`, `manager` | No | Fetch order with items sorted by picking zone and aisle |
| `POST /orders/{id}/start-picking` | `picker`, `manager` | Yes | Claim an unexpired `CREATED` order (`CREATED` → `PICKING`) and become its assigned picker |
| `POST /orders/{id}/items/{itemId}/pick` | `picker` (assigned), `manager` | Yes | Mark item `PICKED` and deduct `total` and `reserved` stock |
| `POST /orders/{id}/items/{itemId}/missing` | `picker` (assigned), `manager` | Yes | Mark item `MISSING` (`{"version": N}`), release reservation, recalculate total |
| `POST /orders/{id}/complete-picking` | `picker` (assigned), `manager` | Yes | Transition `PICKING` → `READY` once zero `PENDING` items remain |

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
On startup, the server automatically applies any new files in `backend/migrations/` and seeds five sample products (`rice`, `apple`, `milk`, `oat`, `ice`).

## End-to-End `curl` Walkthrough

With the server running on `:8080` using the default development Bearer tokens (`dev-customer-token`, `dev-picker-token`, `dev-manager-token`). To try the ownership checks with a second user, set `CUSTOMER2_TOKEN` or `PICKER2_TOKEN` before starting the server.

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