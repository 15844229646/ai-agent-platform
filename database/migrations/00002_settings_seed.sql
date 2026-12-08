-- +goose Up
-- 运行级设置初始值（可通过 API 修改，即时生效）。
--
-- 注意：allowed_roots 不在这里。它是启动级安全边界，
-- 唯一权威是 configs/hub.json，允许 API 修改等于给了
-- 一个「把 Agent 写权限扩大到整块磁盘」的输入框。
INSERT INTO hub_settings (key, value, updated_at) VALUES
    ('lease_seconds', '300', strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    ('task_timeout_seconds', '1800', strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    ('log_retention_days', '30', strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    ('cancel_grace_seconds', '60', strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    ('heartbeat_interval_seconds', '10', strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    ('approval_timeout_seconds', '600', strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    ('lease_sweep_interval_seconds', '30', strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));

-- +goose Down
DELETE FROM hub_settings WHERE key IN (
    'lease_seconds', 'task_timeout_seconds', 'log_retention_days',
    'cancel_grace_seconds', 'heartbeat_interval_seconds',
    'approval_timeout_seconds', 'lease_sweep_interval_seconds'
);
