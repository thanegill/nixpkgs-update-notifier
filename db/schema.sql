CREATE TABLE IF NOT EXISTS subscriptions (
  attr_path TEXT PRIMARY KEY REFERENCES packages(attr_path)
) STRICT;

CREATE TABLE IF NOT EXISTS packages (
  attr_path TEXT PRIMARY KEY,
  last_visited TEXT, -- "" if the next log is new, whatever its date
  listed INTEGER NOT NULL DEFAULT TRUE -- whether the log site still has it
) STRICT;

CREATE TRIGGER IF NOT EXISTS ensure_packages_last_visited_set BEFORE INSERT ON subscriptions
  BEGIN
    SELECT CASE
      WHEN (SELECT last_visited FROM packages WHERE attr_path = NEW.attr_path) IS NULL THEN
        RAISE(ABORT, 'Insert aborted: last_visited is NULL')
      END;
  END;

CREATE TABLE IF NOT EXISTS apprise_queue (
  attr_path TEXT NOT NULL,
  log_date TEXT NOT NULL,
  url TEXT NOT NULL,
  version TEXT NOT NULL,
  excerpt TEXT NOT NULL,
  queued_at INTEGER NOT NULL, -- unix time
  PRIMARY KEY (attr_path, log_date)
) STRICT;
