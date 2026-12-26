-- What the desktop clients and the website asked to buy. A client whose answer
-- was lost asks again, and either learns what became of its request or ends it
-- for good. A request that was ended could come through after all, so its row
-- stays for 90 days. The others are never deleted. An older server ignores this
-- table.
CREATE TABLE IF NOT EXISTS client_requests (
    tenant_id TEXT NOT NULL REFERENCES tenants(id),
    idem TEXT NOT NULL,
    -- The computer that asked, empty for the website.
    device_id TEXT NOT NULL DEFAULT '',
    -- What it asked for. The same number for anything else is refused.
    what TEXT NOT NULL DEFAULT '',
    -- One of the two, or neither if the request was ended.
    order_id TEXT NOT NULL DEFAULT '',
    topup_no TEXT NOT NULL DEFAULT '',
    -- The last order of all before a payment was made. An order for the same
    -- product since then means that the payment must not buy it again. Empty if
    -- the request found a payment that was there before.
    after_order INTEGER,
    created_at INTEGER NOT NULL,
    PRIMARY KEY(tenant_id, idem)
);
