-- Revisions survive deletion and a downgrade. References are opaque IDs, never
-- foreign keys to accounts (a deletion must not erase or block accounting).
CREATE TABLE IF NOT EXISTS finance_records (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    id TEXT NOT NULL,
    version INTEGER NOT NULL,
    kind TEXT NOT NULL,
    account_id TEXT NOT NULL,
    payload TEXT NOT NULL,
    current INTEGER NOT NULL CHECK(current IN (0,1)),
    UNIQUE(id,version)
);
CREATE UNIQUE INDEX IF NOT EXISTS finance_latest ON finance_records(id) WHERE current=1;
CREATE INDEX IF NOT EXISTS finance_account ON finance_records(account_id,kind) WHERE current=1;
