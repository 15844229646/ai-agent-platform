-- +goose Up
-- 初始表结构。字段、索引、外键与级联规则严格对照 docs/database-design.md。
--
-- 全局约定：
--   · 主键 TEXT，UUIDv7（36 字符小写带连字符），时间有序
--   · 时间 TEXT，UTC，RFC3339 固定三位毫秒：2026-12-08T03:14:15.926Z
--   · 布尔 INTEGER 0/1
--   · 枚举 TEXT + CHECK 约束
--   · 凭据只存 SHA-256 十六进制，明文永不入库
--
-- 本文件从未在任何真实环境执行过，因此按设计文档最终形态重写，
-- 不采用「追加修正迁移」的方式（见 docs/database-design.md 4.2）。


-- ---------------------------------------------------------------------------
-- projects：被授权的本地代码仓库或 Git worktree
-- ---------------------------------------------------------------------------
CREATE TABLE projects (
    id             TEXT PRIMARY KEY,
    name           TEXT NOT NULL,
    description    TEXT NOT NULL DEFAULT '',
    root_path      TEXT NOT NULL,
    -- 规范化键（小写 + 正斜杠 + 去尾斜杠），用于唯一约束。
    -- 单独存而不依赖 COLLATE NOCASE：NOCASE 只处理 ASCII 大小写，
    -- 且无法同时把 / 与 \ 归一。
    root_path_key  TEXT NOT NULL,
    status         TEXT NOT NULL DEFAULT 'active'
                   CHECK (status IN ('active', 'paused', 'archived')),
    -- 空串 = 该项目不允许跑测试（不是「随便跑」）
    test_command   TEXT NOT NULL DEFAULT '',
    default_branch TEXT NOT NULL DEFAULT 'main',
    is_worktree    INTEGER NOT NULL DEFAULT 0 CHECK (is_worktree IN (0, 1)),
    -- Worker 验证后回填的实际 Git 顶层目录
    git_root       TEXT NOT NULL DEFAULT '',
    verified_at    TEXT,
    policy_version INTEGER NOT NULL DEFAULT 0,
    created_at     TEXT NOT NULL,
    updated_at     TEXT NOT NULL
);

CREATE UNIQUE INDEX ux_projects_root_key ON projects (root_path_key);
CREATE INDEX ix_projects_status ON projects (status, updated_at DESC);
-- 增量同步游标索引：(updated_at, id) 与 ORDER BY 完全一致
CREATE INDEX ix_projects_updated ON projects (updated_at ASC, id ASC);


-- ---------------------------------------------------------------------------
-- agents：Worker 实例身份
-- ---------------------------------------------------------------------------
CREATE TABLE agents (
    id                   TEXT PRIMARY KEY,
    name                 TEXT NOT NULL,
    agent_type           TEXT NOT NULL DEFAULT 'opencode'
                         CHECK (agent_type IN ('opencode')),
    machine_id           TEXT NOT NULL DEFAULT '',
    status               TEXT NOT NULL DEFAULT 'offline'
                         CHECK (status IN ('online', 'busy', 'offline', 'disabled')),
    -- SHA-256(agent_token)；停用/吊销时置空串
    token_hash           TEXT NOT NULL DEFAULT '',
    token_issued_at      TEXT,
    token_revoked_at     TEXT,
    -- 仅用于展示，无外键（避免「先写 agent 还是先写 task」的顺序耦合）
    current_task_id      TEXT,
    current_execution_id TEXT,
    capabilities_json    TEXT NOT NULL DEFAULT '{}',
    last_seen            TEXT,
    created_at           TEXT NOT NULL,
    updated_at           TEXT NOT NULL
);

CREATE UNIQUE INDEX ux_agents_name ON agents (name);
CREATE INDEX ix_agents_status ON agents (status, last_seen DESC);
-- 部分唯一索引：同一 Token 绝不能对应两个 Agent。
-- 只索引非空 hash，停用的 Agent（hash=''）不参与。
CREATE UNIQUE INDEX ux_agents_token ON agents (token_hash) WHERE token_hash != '';
CREATE INDEX ix_agents_updated ON agents (updated_at ASC, id ASC);


-- ---------------------------------------------------------------------------
-- enrollment_tokens：一次性配对凭据
-- ---------------------------------------------------------------------------
CREATE TABLE enrollment_tokens (
    id            TEXT PRIMARY KEY,
    label         TEXT NOT NULL DEFAULT '',
    token_hash    TEXT NOT NULL,
    status        TEXT NOT NULL DEFAULT 'active'
                  CHECK (status IN ('active', 'used', 'expired', 'revoked')),
    max_uses      INTEGER NOT NULL DEFAULT 1 CHECK (max_uses BETWEEN 1 AND 10),
    used_count    INTEGER NOT NULL DEFAULT 0 CHECK (used_count >= 0),
    expires_at    TEXT NOT NULL,
    last_used_at  TEXT,
    created_by    TEXT NOT NULL DEFAULT 'user:local',
    created_at    TEXT NOT NULL,
    updated_at    TEXT NOT NULL
);

CREATE UNIQUE INDEX ux_enrollment_token_hash ON enrollment_tokens (token_hash);
CREATE INDEX ix_enrollment_status ON enrollment_tokens (status, expires_at);


-- ---------------------------------------------------------------------------
-- enrollment_usages：谁用了哪条配对凭据（凭据与使用记录分离）
-- ---------------------------------------------------------------------------
CREATE TABLE enrollment_usages (
    id            TEXT PRIMARY KEY,
    enrollment_id TEXT NOT NULL REFERENCES enrollment_tokens (id) ON DELETE CASCADE,
    agent_id      TEXT NOT NULL,
    machine_id    TEXT NOT NULL DEFAULT '',
    client_ip     TEXT NOT NULL DEFAULT '',
    created_at    TEXT NOT NULL
);

CREATE INDEX ix_enrollment_usages_enrollment
    ON enrollment_usages (enrollment_id, created_at DESC);


-- ---------------------------------------------------------------------------
-- tasks：任务。注意本表没有 claim_token / lease_expires_at
-- 这两个概念属于「某一次执行」，权威在 task_executions。
-- ---------------------------------------------------------------------------
CREATE TABLE tasks (
    id                   TEXT PRIMARY KEY,
    project_id           TEXT NOT NULL REFERENCES projects (id) ON DELETE RESTRICT,
    agent_id             TEXT REFERENCES agents (id) ON DELETE SET NULL,
    -- 展示用冗余，权威关系在 task_executions.task_id（无外键）
    current_execution_id TEXT,
    title                TEXT NOT NULL,
    description          TEXT NOT NULL,
    priority             INTEGER NOT NULL DEFAULT 50 CHECK (priority BETWEEN 0 AND 100),
    status               TEXT NOT NULL DEFAULT 'pending'
                         CHECK (status IN ('pending', 'claimed', 'running',
                                           'waiting_approval', 'review',
                                           'completed', 'failed', 'cancelled')),
    approval_mode        TEXT NOT NULL DEFAULT 'pre_authorize'
                         CHECK (approval_mode IN ('pre_authorize', 'interactive')),
    result_summary       TEXT NOT NULL DEFAULT '',
    error_message        TEXT NOT NULL DEFAULT '',
    -- 机器可读的原因：timeout / max_attempts_exceeded / model_unavailable / ...
    error_code           TEXT NOT NULL DEFAULT '',
    -- 上一轮验收意见，拼进下一轮 prompt
    review_note          TEXT NOT NULL DEFAULT '',
    model                TEXT NOT NULL DEFAULT '',
    attempt_count        INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    max_attempts         INTEGER NOT NULL DEFAULT 3 CHECK (max_attempts BETWEEN 1 AND 10),
    cancel_requested     INTEGER NOT NULL DEFAULT 0 CHECK (cancel_requested IN (0, 1)),
    cancel_requested_at  TEXT,
    cancel_reason        TEXT NOT NULL DEFAULT '',
    claimed_at           TEXT,
    started_at           TEXT,
    finished_at          TEXT,
    created_at           TEXT NOT NULL,
    updated_at           TEXT NOT NULL
);

-- 领取队列：只包含 pending，索引体积与任务总数解耦
CREATE INDEX ix_tasks_queue ON tasks (status, priority DESC, created_at ASC, id ASC)
    WHERE status = 'pending';
CREATE INDEX ix_tasks_review ON tasks (status, updated_at DESC)
    WHERE status = 'review';
CREATE INDEX ix_tasks_agent ON tasks (agent_id, status);
CREATE INDEX ix_tasks_project ON tasks (project_id, created_at DESC, id DESC);
-- 复合游标增量同步：(updated_at, id) 与 ORDER BY 一致
CREATE INDEX ix_tasks_updated ON tasks (updated_at ASC, id ASC);


-- ---------------------------------------------------------------------------
-- task_executions：一次成功领取 = 一个执行轮次（核心表）
-- ---------------------------------------------------------------------------
CREATE TABLE task_executions (
    id               TEXT PRIMARY KEY,
    task_id          TEXT NOT NULL REFERENCES tasks (id) ON DELETE CASCADE,
    -- 等于领取时递增后的 tasks.attempt_count
    attempt_no       INTEGER NOT NULL CHECK (attempt_no > 0),
    agent_id         TEXT NOT NULL,
    -- 只有两个值，不把 tasks.status 复制进来
    status           TEXT NOT NULL DEFAULT 'active'
                     CHECK (status IN ('active', 'ended')),
    -- 仅在该轮结束时写入
    outcome          TEXT NOT NULL DEFAULT ''
                     CHECK (outcome IN ('', 'review', 'failed', 'cancelled', 'abandoned')),
    -- SHA-256(claim_token)，明文不落库
    claim_token_hash TEXT NOT NULL,
    model            TEXT NOT NULL DEFAULT '',
    lease_expires_at TEXT NOT NULL,
    started_at       TEXT,
    heartbeat_at     TEXT,
    ended_at         TEXT,
    end_reason       TEXT NOT NULL DEFAULT '',
    created_at       TEXT NOT NULL,
    updated_at       TEXT NOT NULL
);

-- 物理上禁止同一任务出现两个同一编号的尝试
CREATE UNIQUE INDEX ux_task_executions_attempt ON task_executions (task_id, attempt_no);

-- 核心不变式「同一任务同一时刻最多一个活跃 execution」的数据库级保证。
-- 部分唯一索引：只约束活跃行，多轮历史（ended）不受影响。
-- 实测（2026-12-08）：插入第二个 active 被拒；结束旧轮次后可插入新 active；
-- 多个 ended 轮次可共存；不同任务各自 active 允许。
--
-- 谓词与枚举绑定：tasks 处于 claimed / running / waiting_approval 时
-- execution 都是 'active'，因此 WHERE status='active' 已覆盖全部
-- 「占用执行权」的情形。
-- 若将来把 status 拆成 ('active','waiting','ended')，本谓词必须同步改为
-- WHERE status IN ('active','waiting')，否则 waiting 期间会允许第二个 execution。
CREATE UNIQUE INDEX ux_task_executions_one_active
    ON task_executions (task_id) WHERE status = 'active';

-- 租约清理的唯一扫描入口
CREATE INDEX ix_task_executions_active ON task_executions (lease_expires_at)
    WHERE status = 'active';
CREATE INDEX ix_task_executions_task ON task_executions (task_id, created_at DESC);
CREATE INDEX ix_task_executions_agent ON task_executions (agent_id, status);
-- 防止随机数碰撞产生两个可用凭据
CREATE UNIQUE INDEX ux_task_executions_claim ON task_executions (claim_token_hash);


-- ---------------------------------------------------------------------------
-- task_steps：轮次内的执行步骤
-- ---------------------------------------------------------------------------
CREATE TABLE task_steps (
    id           TEXT PRIMARY KEY,
    task_id      TEXT NOT NULL REFERENCES tasks (id) ON DELETE CASCADE,
    execution_id TEXT NOT NULL REFERENCES task_executions (id) ON DELETE CASCADE,
    -- 0 = Hub 写入的 claimed 步骤；Worker 从 1 开始
    step_index   INTEGER NOT NULL CHECK (step_index >= 0),
    step_name    TEXT NOT NULL,
    status       TEXT NOT NULL DEFAULT 'running'
                 CHECK (status IN ('pending', 'running', 'completed', 'failed', 'skipped')),
    result       TEXT NOT NULL DEFAULT '',
    started_at   TEXT,
    finished_at  TEXT
);

-- 唯一约束建在 execution 上，不是 task 上：
-- 否则第二轮执行的 step_index=0 会与第一轮冲突或被覆盖
CREATE UNIQUE INDEX ux_task_steps_execution_index ON task_steps (execution_id, step_index);
CREATE INDEX ix_task_steps_execution ON task_steps (execution_id, step_index);


-- ---------------------------------------------------------------------------
-- task_logs：时序日志
-- ---------------------------------------------------------------------------
CREATE TABLE task_logs (
    id           TEXT PRIMARY KEY,
    task_id      TEXT NOT NULL REFERENCES tasks (id) ON DELETE CASCADE,
    execution_id TEXT NOT NULL REFERENCES task_executions (id) ON DELETE CASCADE,
    seq          INTEGER NOT NULL CHECK (seq > 0),
    level        TEXT NOT NULL DEFAULT 'info'
                 CHECK (level IN ('debug', 'info', 'warn', 'error')),
    source       TEXT NOT NULL DEFAULT 'worker'
                 CHECK (source IN ('hub', 'worker', 'opencode', 'git', 'test')),
    content      TEXT NOT NULL,
    created_at   TEXT NOT NULL
);

-- (execution_id, seq) 唯一 → INSERT OR IGNORE 实现重传幂等，且不同轮次互不干扰
CREATE UNIQUE INDEX ux_task_logs_execution_seq ON task_logs (execution_id, seq);
CREATE INDEX ix_task_logs_execution ON task_logs (execution_id, seq);


-- ---------------------------------------------------------------------------
-- task_commands：命令审计（「审批不只是弹窗」的证据）
-- ---------------------------------------------------------------------------
CREATE TABLE task_commands (
    id                TEXT PRIMARY KEY,
    task_id           TEXT NOT NULL REFERENCES tasks (id) ON DELETE CASCADE,
    execution_id      TEXT NOT NULL REFERENCES task_executions (id) ON DELETE CASCADE,
    command_seq       INTEGER NOT NULL CHECK (command_seq > 0),
    tool              TEXT NOT NULL,
    command           TEXT NOT NULL DEFAULT '',
    working_directory TEXT NOT NULL DEFAULT '',
    exit_code         INTEGER,
    output_excerpt    TEXT NOT NULL DEFAULT '',
    started_at        TEXT,
    finished_at       TEXT,
    -- 关联审批；不加外键：审批可能先于命令写入失败，强外键会造成写入顺序耦合
    approval_id       TEXT,
    decision          TEXT NOT NULL DEFAULT 'allowed'
                      CHECK (decision IN ('allowed', 'approved', 'denied',
                                          'auto_rejected', 'not_executed')),
    created_at        TEXT NOT NULL
);

CREATE UNIQUE INDEX ux_task_commands_execution_seq
    ON task_commands (execution_id, command_seq);
CREATE INDEX ix_task_commands_execution ON task_commands (execution_id, command_seq);
CREATE INDEX ix_task_commands_denied ON task_commands (execution_id, decision)
    WHERE decision IN ('denied', 'auto_rejected');


-- ---------------------------------------------------------------------------
-- task_artifacts：产物（跨文件系统与数据库的两阶段操作，显式状态机）
-- ---------------------------------------------------------------------------
CREATE TABLE task_artifacts (
    id            TEXT PRIMARY KEY,
    task_id       TEXT NOT NULL REFERENCES tasks (id) ON DELETE CASCADE,
    execution_id  TEXT NOT NULL REFERENCES task_executions (id) ON DELETE CASCADE,
    artifact_type TEXT NOT NULL
                  CHECK (artifact_type IN ('git_diff', 'changed_files', 'test_result',
                                           'final_report', 'git_status', 'head_commit',
                                           'cancelled_snapshot')),
    -- 上传状态机：uploading → ready / failed；只有 ready 可读
    status        TEXT NOT NULL DEFAULT 'uploading'
                  CHECK (status IN ('uploading', 'ready', 'failed')),
    file_path     TEXT NOT NULL DEFAULT '',
    content       TEXT NOT NULL DEFAULT '',
    size_bytes    INTEGER NOT NULL DEFAULT 0,
    -- 客户端声明的期望值，用于幂等判定
    sha256        TEXT NOT NULL DEFAULT '',
    -- Hub 实算并校验通过的值，用于完整性校验
    stored_sha256 TEXT NOT NULL DEFAULT '',
    metadata_json TEXT NOT NULL DEFAULT '{}',
    error_message TEXT NOT NULL DEFAULT '',
    upload_started_at  TEXT NOT NULL,
    ready_at      TEXT,
    created_at    TEXT NOT NULL
);

CREATE INDEX ix_task_artifacts_execution
    ON task_artifacts (execution_id, artifact_type, created_at DESC);
CREATE INDEX ix_task_artifacts_task ON task_artifacts (task_id, created_at DESC);
-- 读取路径只走 ready
CREATE INDEX ix_task_artifacts_ready ON task_artifacts (execution_id, artifact_type)
    WHERE status = 'ready';
-- 崩溃清理扫描：超时仍停留在 uploading 的行
CREATE INDEX ix_task_artifacts_uploading ON task_artifacts (upload_started_at)
    WHERE status = 'uploading';


-- ---------------------------------------------------------------------------
-- task_approvals：危险操作审批（与代码验收彻底分离）
-- ---------------------------------------------------------------------------
CREATE TABLE task_approvals (
    id                  TEXT PRIMARY KEY,
    task_id             TEXT NOT NULL REFERENCES tasks (id) ON DELETE CASCADE,
    execution_id        TEXT NOT NULL REFERENCES task_executions (id) ON DELETE CASCADE,
    action              TEXT NOT NULL,
    description         TEXT NOT NULL DEFAULT '',
    risk_level          TEXT NOT NULL DEFAULT 'medium'
                        CHECK (risk_level IN ('low', 'medium', 'high')),
    status              TEXT NOT NULL DEFAULT 'pending'
                        CHECK (status IN ('pending', 'approved', 'rejected',
                                          'expired', 'cancelled')),
    source              TEXT NOT NULL DEFAULT 'opencode_permission'
                        CHECK (source IN ('opencode_permission', 'worker_scanner', 'hub')),
    -- OpenCode 的 permission request 标识，用于幂等；
    -- 空串表示非 OpenCode 发起的审批（如 Worker scanner 判定）
    external_request_id TEXT NOT NULL DEFAULT '',
    requested_by        TEXT NOT NULL DEFAULT '',
    decided_by          TEXT NOT NULL DEFAULT '',
    decision_note       TEXT NOT NULL DEFAULT '',
    decided_at          TEXT,
    -- 送达证据链：decided_at → delivered_at → reply_confirmed_at
    delivered_at        TEXT,
    reply_confirmed_at  TEXT,
    reply_status        TEXT NOT NULL DEFAULT ''
                        CHECK (reply_status IN ('', 'once', 'reject', 'unknown')),
    expires_at          TEXT NOT NULL,
    created_at          TEXT NOT NULL,
    updated_at          TEXT NOT NULL
);

-- 同一 execution 内同一个 permission request 只能有一条审批
CREATE UNIQUE INDEX ux_task_approvals_external
    ON task_approvals (execution_id, external_request_id)
    WHERE external_request_id != '';
CREATE INDEX ix_task_approvals_pending ON task_approvals (status, created_at DESC)
    WHERE status = 'pending';
CREATE INDEX ix_task_approvals_execution ON task_approvals (execution_id, created_at DESC);


-- ---------------------------------------------------------------------------
-- service_tokens：远程 MCP 凭据（V0.1 仅建表，不开放监听）
-- ---------------------------------------------------------------------------
CREATE TABLE service_tokens (
    id           TEXT PRIMARY KEY,
    name         TEXT NOT NULL,
    token_hash   TEXT NOT NULL,
    scopes_json  TEXT NOT NULL DEFAULT '[]',
    status       TEXT NOT NULL DEFAULT 'active'
                 CHECK (status IN ('active', 'revoked')),
    last_used_at TEXT,
    expires_at   TEXT,
    created_at   TEXT NOT NULL,
    updated_at   TEXT NOT NULL
);

CREATE UNIQUE INDEX ux_service_tokens_hash ON service_tokens (token_hash);
CREATE UNIQUE INDEX ux_service_tokens_name ON service_tokens (name);


-- ---------------------------------------------------------------------------
-- audit_events：不可变审计（append-only，不与任何表级联）
-- ---------------------------------------------------------------------------
CREATE TABLE audit_events (
    id           TEXT PRIMARY KEY,
    seq          INTEGER NOT NULL,
    action       TEXT NOT NULL,
    actor        TEXT NOT NULL,
    target_type  TEXT NOT NULL,
    target_id    TEXT NOT NULL DEFAULT '',
    -- 裸字符串，不加外键：任务删除后审计必须仍可查
    task_id      TEXT NOT NULL DEFAULT '',
    execution_id TEXT NOT NULL DEFAULT '',
    details_json TEXT NOT NULL DEFAULT '{}',
    request_id   TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL
);

CREATE INDEX ix_audit_created ON audit_events (created_at DESC, seq DESC);
CREATE INDEX ix_audit_task ON audit_events (task_id, created_at DESC);
CREATE INDEX ix_audit_execution ON audit_events (execution_id, created_at DESC);
CREATE INDEX ix_audit_action ON audit_events (action, created_at DESC);


-- ---------------------------------------------------------------------------
-- hub_settings：运行级设置（可通过 API 修改）
-- 注意：allowed_roots 不在此表。它是启动级安全边界，唯一权威是 configs/hub.json
-- ---------------------------------------------------------------------------
CREATE TABLE hub_settings (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL,
    updated_at TEXT NOT NULL
);


-- +goose Down
DROP TABLE hub_settings;
DROP TABLE audit_events;
DROP TABLE service_tokens;
DROP TABLE task_approvals;
DROP TABLE task_artifacts;
DROP TABLE task_commands;
DROP TABLE task_logs;
DROP TABLE task_steps;
DROP TABLE task_executions;
DROP TABLE tasks;
DROP TABLE enrollment_usages;
DROP TABLE enrollment_tokens;
DROP TABLE agents;
DROP TABLE projects;
