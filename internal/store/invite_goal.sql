-- Rewards for inviting friends. An older server ignores these tables, so nothing
-- here may keep it from deleting a user.

-- The administrator changes a step, but its number stays: whoever has got the
-- reward of a step does not get it again, whatever it asks for or pays later.
CREATE TABLE IF NOT EXISTS invite_steps (
    step INTEGER PRIMARY KEY CHECK(step BETWEEN 1 AND 4),
    -- So many friends, for so much in fen. Both are 0 for a step that is not used.
    need INTEGER NOT NULL CHECK(need>=0),
    amount INTEGER NOT NULL CHECK(amount>=0),
    CHECK((need=0)=(amount=0))
);
INSERT INTO invite_steps(step,need,amount) SELECT column1,column2,column3 FROM (VALUES(1,1,500),(2,3,1000),(3,5,2000),(4,10,5000))
 WHERE NOT EXISTS(SELECT 1 FROM invite_steps);

-- A friend counts once in a lifetime, and for good.
CREATE TABLE IF NOT EXISTS invite_counts (
    friend_id TEXT PRIMARY KEY REFERENCES tenants(id) ON DELETE CASCADE,
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    order_id TEXT NOT NULL,
    at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_invite_counts ON invite_counts(tenant_id);

-- What was paid, under the terms of that time. The money is in wallet_entries.
CREATE TABLE IF NOT EXISTS invite_rewards (
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    step INTEGER NOT NULL,
    need INTEGER NOT NULL,
    amount INTEGER NOT NULL CHECK(amount>0),
    at INTEGER NOT NULL,
    -- 1 once the user has seen it.
    told INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(tenant_id, step)
);

-- Who does not want to hear again that one friend is missing to a step.
CREATE TABLE IF NOT EXISTS invite_quiet (
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    step INTEGER NOT NULL,
    PRIMARY KEY(tenant_id, step)
);
