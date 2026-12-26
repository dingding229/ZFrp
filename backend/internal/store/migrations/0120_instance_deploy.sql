-- 下发排队与命令关联。

ALTER TABLE instances ADD COLUMN deploy_requested_at INTEGER;                 -- 非空：有改动尚未生成修订
ALTER TABLE instances ADD COLUMN deploy_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE instances ADD COLUMN deploy_note TEXT NOT NULL DEFAULT '';        -- 暂时不能下发的原因
ALTER TABLE instances ADD COLUMN deploy_failed INTEGER NOT NULL DEFAULT 0;      -- 登记的改动没能生成修订（渲染失败、取不到安装包等），区别于等待
ALTER TABLE instances ADD COLUMN deploy_result_at INTEGER;                    -- 最近一次没有生成修订就改变结论（失败、转为等待，或内容未变）的时间
ALTER TABLE instances ADD COLUMN deploy_request INTEGER NOT NULL DEFAULT 0;     -- 每次登记加一；较早的登记得出的结论不能用于后来的
ALTER TABLE instances ADD COLUMN restored INTEGER NOT NULL DEFAULT 0;           -- 曾经恢复备份：没有修订也不能说明设备上没有它
ALTER TABLE instances ADD COLUMN remove_command_id TEXT NOT NULL DEFAULT '';
ALTER TABLE instances ADD COLUMN control_command_id TEXT NOT NULL DEFAULT ''; -- 最近一条还没有结果的启停命令
ALTER TABLE instances ADD COLUMN observed_seq INTEGER NOT NULL DEFAULT 0;     -- 已采用的状态上报对应的命令序号，更旧的上报不再采用
ALTER TABLE orphan_instances ADD COLUMN remove_command_id TEXT NOT NULL DEFAULT '';
ALTER TABLE orphan_instances ADD COLUMN name TEXT NOT NULL DEFAULT '';        -- 解除管理前的名称
ALTER TABLE orphan_instances ADD COLUMN detached_at INTEGER;                  -- 非空：已解除管理，设备尚未再次出现
CREATE INDEX idx_instances_deploy ON instances (deploy_requested_at) WHERE deploy_requested_at IS NOT NULL;

ALTER TABLE config_revisions ADD COLUMN command_id TEXT NOT NULL DEFAULT '';
ALTER TABLE config_revisions ADD COLUMN link_key TEXT NOT NULL DEFAULT '';    -- 见 instance.Rendered.LinkKey
CREATE INDEX idx_config_revisions_command ON config_revisions (command_id) WHERE command_id <> '';
