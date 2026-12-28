-- The tables and queues of docs/schema.md.
--
-- Do not add BEGIN or COMMIT: the whole file is sent at once, so PostgreSQL
-- already runs it as one transaction.

-- The database image installs TimescaleDB when it creates the database.
CREATE EXTENSION IF NOT EXISTS timescaledb;
CREATE EXTENSION pgmq;

CREATE TABLE users (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    login_name    text NOT NULL UNIQUE,
    password_hash text NOT NULL,
    created_at    timestamptz NOT NULL
);

CREATE TABLE sessions (
    token_hash text PRIMARY KEY,
    user_id    bigint NOT NULL REFERENCES users,
    created_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE INDEX ON sessions (expires_at);

CREATE TABLE sites (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id     bigint NOT NULL REFERENCES users,
    name        text NOT NULL,
    url         text NOT NULL,
    disabled_at timestamptz,
    created_at  timestamptz NOT NULL,
    UNIQUE (user_id, url)
);

CREATE TABLE site_states (
    site_id              bigint PRIMARY KEY REFERENCES sites,
    status               text NOT NULL CHECK (status IN ('pending', 'up', 'down')),
    consecutive_failures integer NOT NULL CHECK (consecutive_failures >= 0),
    first_failed_at      timestamptz,
    last_checked_at      timestamptz,
    next_check_at        timestamptz NOT NULL
);
CREATE INDEX ON site_states (next_check_at);

CREATE TABLE check_results (
    site_id      bigint NOT NULL REFERENCES sites,
    scheduled_at timestamptz NOT NULL,
    checked_at   timestamptz NOT NULL,
    outcome      text NOT NULL CHECK (outcome IN ('success', 'failure', 'unknown')),
    status_code  smallint,
    error_kind   text,
    PRIMARY KEY (site_id, scheduled_at)
);
SELECT create_hypertable('check_results', by_range('scheduled_at', INTERVAL '1 day'));
SELECT add_retention_policy('check_results', INTERVAL '35 days');

CREATE TABLE outages (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    site_id    bigint NOT NULL REFERENCES sites,
    started_at timestamptz NOT NULL,
    ended_at   timestamptz CHECK (ended_at >= started_at),
    cause      text NOT NULL,
    end_reason text CHECK (end_reason IN ('recovered', 'disabled')),
    CHECK ((ended_at IS NULL) = (end_reason IS NULL))
);
-- At most one open outage per site.
CREATE UNIQUE INDEX outages_one_open_per_site ON outages (site_id) WHERE ended_at IS NULL;

CREATE TABLE notifications (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    outage_id  bigint NOT NULL REFERENCES outages,
    kind       text NOT NULL CHECK (kind IN ('down', 'recovered')),
    channel    text NOT NULL CHECK (channel IN ('discord')),
    status     text NOT NULL CHECK (status IN ('pending', 'sent', 'failed')),
    created_at timestamptz NOT NULL,
    sent_at    timestamptz,
    UNIQUE (outage_id, kind, channel)
);

-- WITH NO DATA: filling the view is not allowed in a transaction. The policy
-- below fills it later.
CREATE MATERIALIZED VIEW hourly_stats WITH (timescaledb.continuous) AS
SELECT site_id,
       time_bucket(INTERVAL '1 hour', scheduled_at) AS hour,
       count(*) FILTER (WHERE outcome = 'success') AS success_count,
       count(*) FILTER (WHERE outcome = 'failure') AS failure_count
FROM check_results
GROUP BY site_id, hour
WITH NO DATA;

-- A result that arrives more than 3 days late is not counted (ADR 0002). Keep
-- start_offset below 35 days: refreshing hours whose results were already
-- removed would erase their statistics.
SELECT add_continuous_aggregate_policy('hourly_stats',
    start_offset => INTERVAL '3 days',
    end_offset => INTERVAL '1 hour',
    schedule_interval => INTERVAL '1 hour');
SELECT add_retention_policy('hourly_stats', INTERVAL '35 days');

SELECT pgmq.create('checks');
SELECT pgmq.create('notifications');
