-- Which program each computer runs, as it says itself, and how its last update
-- went. Only for the console and for planning: anybody can claim any build.
CREATE TABLE IF NOT EXISTS client_devices (
    device_id TEXT PRIMARY KEY,
    build INTEGER NOT NULL DEFAULT 0,
    platform TEXT NOT NULL DEFAULT '',
    updates_itself INTEGER NOT NULL DEFAULT 0,
    seen_at INTEGER NOT NULL,
    -- The last result: updated, undone or failed, and for which build.
    result TEXT NOT NULL DEFAULT '' CHECK(result IN ('','updated','undone','failed')),
    result_build INTEGER NOT NULL DEFAULT 0,
    result_from INTEGER NOT NULL DEFAULT 0,
    reason TEXT NOT NULL DEFAULT '',
    result_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_client_devices_result ON client_devices(result_build,result);
