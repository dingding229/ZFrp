-- Access-end bind claims are checked in a SQLite immediate write transaction.
-- Different frpc instances on the same node can still bind the same socket.
CREATE INDEX idx_visitors_bind_port ON visitors (bind_port);
