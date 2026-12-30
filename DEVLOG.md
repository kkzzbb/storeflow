# StoreFlow Development Log

## Architecture and Key Decisions

### 1. Go Standard Library + Explicit SQL (`database/sql` + `pgx/v5/stdlib`)

- **Decision:** I chose Go's standard `net/http` package (using Go 1.22+ method-based routing) and wrote SQL queries directly instead of using a web framework or ORM.
- **Why:** This gives me more control over database transactions, row-level locking with `FOR UPDATE`, and how database errors are translated into HTTP responses. It also makes the behaviour easier to follow, especially when handling concurrent requests.
- **Trade-off:** Writing SQL and scanning rows manually requires more code, but I accepted that extra work in exchange for having clear and predictable database behaviour.

### 2. Validation at Multiple Layers

I added validation at different layers so that invalid data is caught as early as possible, while the database still protects important rules.

- **HTTP layer:** `http.MaxBytesReader` limits request bodies to 1 MiB to prevent excessively large payloads from consuming too much memory. `DisallowUnknownFields()` also rejects unexpected JSON fields, helping catch typos instead of silently ignoring them.
- **Domain layer:** `NormalizeCart` is a pure function that merges duplicate SKUs, sorts items in a consistent order, and checks the maximum number of cart lines and quantity limits. It does this without needing a database connection.
- **Database layer:** `CHECK` constraints enforce important rules, such as `total >= reserved` and valid order and item statuses. This provides an additional layer of protection if a bug gets past the application-level checks.

### 3. Concurrency and Idempotency

Handling concurrent requests safely was one of the main design considerations, particularly for inventory updates and the picking workflow.

- **Order creation (`CreateOrder`):** Before reserving stock, the application locks the requested product rows using `SELECT ... FOR UPDATE`. Products are always locked in ascending `product_id` order. This prevents two requests from reserving the same stock at the same time, and overlapping carts cannot deadlock by locking products in opposite orders.
- **Idempotency (`Execute[T]`):** The application stores each `Idempotency-Key` together with a SHA-256 fingerprint of the request, in the same database transaction as the actual operation. When a client retries a request, the application can return the previously stored result instead of performing the operation again. However, if the same key is reused with a different request payload, the API returns `409 Conflict`. Each request takes a transaction-level advisory lock on its key before checking it, so a retry that arrives while the first request is still running waits for the saved result instead of failing with a false stock conflict.
- **Picking workflow:** `StartPicking` uses a conditional `UPDATE` statement as a Compare-And-Swap operation. The order can only be claimed if its status is still `CREATED` and it has not expired (`expires_at > now()`). For `PickItem`, `MarkItemMissing`, and `CompletePicking`, I use `SELECT ... FOR UPDATE` to lock the order while updating an item or completing the order. This prevents the order from being marked as `READY` while another item update is still in progress.

### 4. Simplifications for the MVP

I kept some parts of the system deliberately simple to focus on the core inventory, ordering, and picking workflows.

- **Authentication:** Instead of implementing JWT or OIDC, I use static Bearer tokens, each mapped to one user ID and one of three roles: `customer`, `picker`, or `manager`.
- **Order expiry:** `StartPicking` rejects expired orders using `expires_at > now()`. A background worker in the server process also runs every minute, cancels expired `CREATED` orders, and releases their reserved stock in the same transaction. It locks orders with `FOR UPDATE SKIP LOCKED`, so several server instances can run it safely. Stock can therefore stay reserved for up to about a minute after an order expires.
- **Idempotency cleanup:** The same worker deletes `actions` rows older than 24 hours, so the table does not grow forever. A key sent again after that is treated as a new request, so clients should finish retrying within that time. There is no index on `created_at`, so each cleanup scans the whole table. That is fine at this size, but a larger system would need an index.

### 5. Ownership and Schema Cleanup (`002_ownership_and_cleanup.sql`)

- **Order ownership:** Tokens originally identified only a role, so any customer who knew an order ID could read that order. Orders now store `customer_id`, and another customer's order returns `404` so the response does not confirm that it exists.
- **Assigned picker:** `StartPicking` stopped two pickers from claiming the same order, but it did not record who won. Orders now store `picker_id`. Only the assigned picker can continue the order, while a manager can take over if the picker has to stop.
- **Idempotency keys per user:** The `actions` primary key changed from `id` to `(actor_id, id)`. Clients generate the keys, so a key shared by two users must not return one user's order to the other.
- **Cleanup:** I removed the unused `stock_events` table and an `order_items(order_id)` index that duplicated the one created by `UNIQUE (order_id, product_id)`. I also added a `CHECK` so `picked_at` is set exactly when an item is `PICKED`.
- **Trade-off:** Orders and idempotency records created before this migration have no known user, so they are assigned to the placeholder `legacy`. Only managers can finish orders that were already being picked.

### 6. Out-of-Stock Handling and Scope Control

- **Optimistic item versioning (`order_items.version`):** When marking an item as `MISSING`, `MarkItemMissing` locks the order and item rows, then compares the caller's expected `version` with the current one. The locks prevent simultaneous updates, while the version rejects a request based on outdated item data. I used a pointer (`*int`) in the request struct so the API can distinguish a missing JSON field (`400 Bad Request`) from an explicit `0`. Once validated, the transaction releases the item's `reserved` stock, increments `version`, and recalculates `orders.total_cents`.
- **Deliberate scope decision:** I initially planned a full multi-step product substitution workflow (`substitute_pairs`, `AWAITING_SUBSTITUTION`, `PROPOSED`), but removed its unused tables and statuses to keep the MVP schema and state machine small. Substitutions are listed under Limitations and Future Work in `README.md`.

### 7. Operational Readiness (Graceful Shutdown and Structured Logging)

- **Graceful shutdown:** `cmd/server/main.go` listens for `SIGINT` and `SIGTERM` using `signal.NotifyContext` and runs `http.Server.Shutdown` with a 10-second timeout so in-flight database transactions can complete before the connection pool closes. The expiry worker is also stopped before the pool closes.
- **Safe concurrent startup:** Migrations run in one transaction that first takes a PostgreSQL advisory lock. If several servers start together, one applies the migrations while the others wait and then find nothing left to do. Without the lock, two servers starting on an empty database tried to create the same tables and one of them failed.
- **Explicit server timeouts:** Configured `ReadHeaderTimeout`, `ReadTimeout`, `WriteTimeout`, and `IdleTimeout` on `http.Server` to guard against slow-client resource exhaustion.
- **Structured logging:** Switched from standard `log.Printf` to `log/slog` JSON output so startup, shutdown, and internal server errors are machine-parseable.

## Real Bugs I Found and Fixed

### 1. Integration Tests Interfering with Each Other

When I ran `go test ./...`, Go executed the `internal/app` and `internal/httpapi` test packages concurrently. Both packages used the same PostgreSQL `public` schema, so one package could reset the schema while the other was still running its tests.

I fixed this by running the test packages sequentially with `-p 1`. I kept the race detector enabled with `-race` and added the command to the `Makefile`, so the same test setup can be used consistently with `make test`.

### 2. A Database Constraint Caught an Incorrect Order Status

I initially had `CompletePicking` update an order's status to `PICKED` instead of `READY`.

PostgreSQL rejected the update because `PICKED` was not one of the allowed order statuses, returning `SQLSTATE 23514` (a check constraint violation).

The error handling at the HTTP boundary logged the actual database error on the server, while returning a generic `500 Internal Server Error` to the client. This kept the internal database details out of the API response while still making the problem easier to debug.

### 3. Small Formatting Mistakes in HTTP Routing and Authentication

I ran into two small but important issues while implementing the HTTP API:

- **Route patterns:** I initially missed the space in method-based route patterns, writing `"GET/readyz"` instead of `"GET /readyz"`. This caused the readiness endpoint to return `404`.
- **Bearer token parsing:** I also had an issue with removing the `"Bearer "` prefix because the expected whitespace was missing. As a result, valid authentication tokens were not being recognised, leading to `401` responses.

Both problems were caught by end-to-end tests using `httptest`, which helped me verify the complete request flow rather than testing individual functions in isolation.

### 4. Expired Orders Never Released Their Stock

`StartPicking` correctly rejected an order after its 15-minute window, but nothing returned the stock that order had reserved. The order stayed in `CREATED` and its units stayed in `reserved`, so abandoned orders slowly reduced the available stock. Eventually, a product could appear sold out while its units were still on the shelf.

I fixed this with a background worker that runs every minute. In one transaction, it locks expired `CREATED` orders, releases their reserved stock, and changes their status to `CANCELLED`. Because both changes commit together, the same stock cannot be released twice.

Integration tests check that only expired `CREATED` orders are affected, that orders locked by another transaction are skipped, and that concurrent workers release each reservation only once.
