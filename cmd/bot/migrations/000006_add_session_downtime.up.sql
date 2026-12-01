-- seconds the bot was down while the session was live, excluded from its duration
ALTER TABLE sessions ADD COLUMN downtime INTEGER NOT NULL DEFAULT 0;
