-- 调度所需字段单独保存，挑选待发命令时不必在写事务内解密内容。
ALTER TABLE node_commands ADD COLUMN instance_id TEXT NOT NULL DEFAULT '';   -- 空表示不属于某个实例
