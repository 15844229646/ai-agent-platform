-- +goose Up
-- Worker 身份复用 agents 表（Claim 已经以 agent_id 作为执行者身份），
-- 这里只补身份展示与轮换所需字段，避免出现第二套 Worker 主键。
ALTER TABLE agents ADD COLUMN platform TEXT NOT NULL DEFAULT '';
ALTER TABLE agents ADD COLUMN hostname TEXT NOT NULL DEFAULT '';
ALTER TABLE agents ADD COLUMN token_version INTEGER NOT NULL DEFAULT 0;

-- 一次性配对凭证：只存 SHA-256 哈希，消费是带条件的单条 UPDATE。
-- 配对成功后才创建 agents 行；这张表同时保存待创建 Worker 的展示信息。
CREATE TABLE worker_pairing_tokens (
    id                 TEXT PRIMARY KEY,
    name               TEXT NOT NULL,
    platform           TEXT NOT NULL DEFAULT '',
    hostname           TEXT NOT NULL DEFAULT '',
    token_hash         TEXT NOT NULL,
    expires_at         TEXT NOT NULL,
    consumed_at        TEXT,
    consumed_worker_id TEXT,
    created_at         TEXT NOT NULL
);

CREATE UNIQUE INDEX ux_worker_pairing_hash
    ON worker_pairing_tokens (token_hash);
CREATE INDEX ix_worker_pairing_expiry
    ON worker_pairing_tokens (expires_at);

-- +goose Down
DROP INDEX ix_worker_pairing_expiry;
DROP INDEX ux_worker_pairing_hash;
DROP TABLE worker_pairing_tokens;
ALTER TABLE agents DROP COLUMN token_version;
ALTER TABLE agents DROP COLUMN hostname;
ALTER TABLE agents DROP COLUMN platform;
