-- Asking the AI about events is opt-in: every event is a paid request, and a
-- camera in a room people use makes hundreds a day. It used to be on for
-- everyone without being asked for, so it is switched off once here; Settings
-- → AI switches it on again.
UPDATE user_settings SET value = 'false' WHERE key = 'ai_help';
