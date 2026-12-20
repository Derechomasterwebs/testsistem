-- Seguimiento exacto del punto de lectura por usuario y documento
ALTER TABLE user_read_progress ADD COLUMN scroll_pct INTEGER NOT NULL DEFAULT 0;
ALTER TABLE user_read_progress ADD COLUMN last_anchor TEXT NOT NULL DEFAULT '';
ALTER TABLE user_read_progress ADD COLUMN completed INTEGER NOT NULL DEFAULT 0;
