-- Pause flag for AI auto-reply on a conversation.
-- 0: AI may auto-reply. 1: a human has taken over, or an agent paused AI
-- from the 「AI 自动回复」 card.
-- IF NOT EXISTS so a host that already added this column can still apply
-- this migration. Postgres runs the statement as written. SQLite has no
-- ADD COLUMN IF NOT EXISTS; sqlstore.Migrate rewrites it and ignores a
-- duplicate column.

ALTER TABLE livechat_conversations ADD COLUMN IF NOT EXISTS ai_paused SMALLINT NOT NULL DEFAULT 0;
