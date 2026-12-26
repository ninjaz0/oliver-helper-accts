-- What the server itself has seen of a computer's sign-in. A sign-in without a
-- row, or with a row for another version, waits to be looked at. An older server
-- ignores these tables.
CREATE TABLE IF NOT EXISTS exclusive_login_checks (
    login_id TEXT PRIMARY KEY,
    version INTEGER NOT NULL,
    -- When OpenAI named this card's account for it, or 0.
    ok_at INTEGER NOT NULL DEFAULT 0,
    checked_at INTEGER NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    next_at INTEGER NOT NULL DEFAULT 0
);

-- Orders whose first card was replaced because a computer could not sign in.
CREATE TABLE IF NOT EXISTS shop_first_replacements (
    order_id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    card_id TEXT NOT NULL,
    at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_first_replacements_tenant ON shop_first_replacements(tenant_id,at);
