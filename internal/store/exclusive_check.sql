-- What the server itself has seen of a computer's sign-in. A sign-in without a
-- row, or with a row for another version, waits to be looked at. An older server
-- ignores this table.
CREATE TABLE IF NOT EXISTS exclusive_login_checks (
    login_id TEXT PRIMARY KEY,
    card_id TEXT NOT NULL,
    version INTEGER NOT NULL,
    -- When OpenAI named this card's account for it, or 0.
    ok_at INTEGER NOT NULL DEFAULT 0,
    checked_at INTEGER NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    next_at INTEGER NOT NULL DEFAULT 0,
    -- OpenAI wants no question about this account before that.
    wait_until INTEGER NOT NULL DEFAULT 0
);
