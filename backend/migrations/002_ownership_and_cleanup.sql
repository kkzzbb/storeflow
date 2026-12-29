-- Record who placed and who picks each order. Orders created before this migration
-- have no known owner, so they are assigned to the placeholder user 'legacy'.
ALTER TABLE orders ADD COLUMN customer_id TEXT;
ALTER TABLE orders ADD COLUMN picker_id TEXT;

UPDATE orders SET customer_id = 'legacy';
UPDATE orders SET picker_id = 'legacy' WHERE status IN ('PICKING', 'READY');

ALTER TABLE orders ALTER COLUMN customer_id SET NOT NULL;
ALTER TABLE orders ADD CONSTRAINT picked_order_has_picker
	CHECK (status NOT IN ('PICKING', 'READY') OR picker_id IS NOT NULL);

-- Scope idempotency keys to the user who sent them.
ALTER TABLE actions ADD COLUMN actor_id TEXT;
UPDATE actions SET actor_id = 'legacy';
ALTER TABLE actions ALTER COLUMN actor_id SET NOT NULL;
ALTER TABLE actions DROP CONSTRAINT actions_pkey;
ALTER TABLE actions ADD PRIMARY KEY (actor_id, id);

-- An item has a picked time exactly when it is PICKED.
ALTER TABLE order_items ADD CONSTRAINT picked_at_matches_status
	CHECK ((status = 'PICKED') = (picked_at IS NOT NULL));

-- Redundant: UNIQUE (order_id, product_id) already provides an index that starts with order_id.
DROP INDEX idx_order_items_order_id;

-- Never written to or read from.
DROP TABLE stock_events;
