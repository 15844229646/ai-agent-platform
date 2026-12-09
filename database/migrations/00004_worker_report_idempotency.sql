-- +goose Up
-- Worker 上报的过程数据（logs / commands）需要可重试而不重复落库。
-- client_event_id 由 Worker 生成，只在同一 execution 内唯一；
-- 默认 '' 表示历史数据/非 Worker 写入，不参与唯一约束。
ALTER TABLE task_logs ADD COLUMN client_event_id TEXT NOT NULL DEFAULT '';
ALTER TABLE task_commands ADD COLUMN client_event_id TEXT NOT NULL DEFAULT '';

-- 部分唯一索引：只约束非空幂等键。
-- 冲突处理必须指定这两个索引，不能吞掉其他唯一/CHECK 错误。
CREATE UNIQUE INDEX ux_task_logs_execution_event
    ON task_logs (execution_id, client_event_id)
    WHERE client_event_id <> '';
CREATE UNIQUE INDEX ux_task_commands_execution_event
    ON task_commands (execution_id, client_event_id)
    WHERE client_event_id <> '';

-- +goose Down
DROP INDEX ux_task_commands_execution_event;
DROP INDEX ux_task_logs_execution_event;
ALTER TABLE task_commands DROP COLUMN client_event_id;
ALTER TABLE task_logs DROP COLUMN client_event_id;
