CREATE TABLE products (
	id					TEXT PRIMARY KEY,
	name				TEXT NOT NULL,
	zone				TEXT NOT NULL CHECK (zone IN ('DRY', 'PRODUCE', 'CHILLED', 'FROZEN')),
	aisle				INT NOT NULL CHECK (aisle > 0),
	price_cents BIGINT NOT NULL CHECK (price_cents BETWEEN 0 AND 1000000),
	total				INT NOT NULL CHECK (total BETWEEN 0 AND 1000000),
	reserved		INT NOT NULL DEFAULT 0 CHECK (reserved >= 0),
	blocked			BOOLEAN NOT NULL DEFAULT false,
	
	CONSTRAINT reserved_within_total CHECK (reserved <= total)
);

CREATE TABLE orders (
	id					TEXT PRIMARY KEY,
	status			TEXT NOT NULL DEFAULT 'CREATED'
		CHECK (status IN ('CREATED', 'PICKING', 'AWAITING_SUBSTITUTION','READY', 'CANCELLED')),
	total_cents	BIGINT NOT NULL CHECK (total_cents >= 0),
	expires_at	TIMESTAMPTZ NOT NULL,
	created_at	TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at 	TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE order_items (
	id									TEXT PRIMARY KEY,
	order_id						TEXT NOT NULL REFERENCES orders(id),
	original_product_id	TEXT NOT NULL REFERENCES products(id),
	product_id					TEXT NOT NULL REFERENCEs products(id),
	qty									INT NOT NULL CHECK (qty BETWEEN 1 AND 100),
	price_cents					BIGINT NOT NULL CHECK (price_cents >= 0),
	status			TEXT NOT NULL DEFAULT 'PENDING'
		CHECK (status IN ('PENDING', 'PICKED', 'MISSING', 'PROPOSED')),
	proposed_product_id TEXT REFERENCES products(id),
	version							INT NOT NULL DEFAULT 0 CHECK (version >= 0),
	picked_at						TIMESTAMPTZ,

	UNIQUE (order_id, original_product_id)
);

CREATE TABLE substitute_pairs (
	original_product_id 	TEXT NOT NULL REFERENCES products(id),
	substitute_product_id TEXT NOT NULL REFERENCES products(id),
	PRIMARY KEY (original_product_id, substitute_product_id),
	CHECK (original_product_id <> substitute_product_id)
);

CREATE TABLE actions (
	id										TEXT PRIMARY KEY,
	role									TEXT NOT NULL,
	fingerprint						TEXT NOT NULL,
	request								JSONB NOT NULL,
	result								JSONB NOT NULL,
	created_at						TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE stock_events (
	id										BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	product_id						TEXT NOT NULL REFERENCES products(id),
	delta									INT NOT NULL,
	reason								TEXT NOT NULL,
	action_id							TEXT NOT NULL,
	created_at						TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_order_items_order_id ON order_items(order_id);

CREATE INDEX idx_orders_expires_at_created ON orders(expires_at)
	WHERE status = 'CREATED';

INSERT INTO products (id, name, zone, aisle, price_cents, total) VALUES
	('rice', 'Rice', 'DRY', 1, 250, 30),
	('apple', 'Apple', 'PRODUCE', 2, 300, 30),
	('milk', 'Whole Milk', 'CHILLED', 3, 180, 30),
	('oat', 'Oat Milk', 'CHILLED', 3, 220, 30),
	('ice', 'Ice Cream', 'FROZEN', 4, 450, 30);

INSERT INTO substitute_pairs (original_product_id, substitute_product_id) VALUES
	('milk', 'oat');