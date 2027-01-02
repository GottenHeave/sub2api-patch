-- The part of output_tokens that the upstream reports as reasoning. NULL when it
-- reports none, which is kept apart from a reported 0. Billing ignores it.
-- A nullable column without a default does not rewrite the table; the lock
-- timeout keeps a busy table from queueing every later statement behind it.
SET LOCAL lock_timeout = '5s';
ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS reasoning_tokens INTEGER;
