-- timeseries/0002_enable_hypertable.sql
--
-- Converts drift_metrics (0001) into a TimescaleDB hypertable on
-- window_start. This is the ONLY timeseries migration that requires the
-- TimescaleDB extension; on plain PostgreSQL it fails at CREATE EXTENSION.
--
-- Time-only partitioning with the default chunk interval (ADR-0003, R7):
-- EDD §15.3's "partitioned/sharded by tenant_id + time range" is met on a
-- single node by the time hypertable plus the tenant-leading unique index
-- from 0001. Tenant space-partitioning / sharding is deferred to the
-- Phase 5 scale work. No retention, compression or downsampling policies
-- are created here (Phase 4/6).
--
-- if_not_exists makes the call safe to repeat; migrate_data allows the
-- conversion even if rows were written while only 0001 was applied.

CREATE EXTENSION IF NOT EXISTS timescaledb;

SELECT create_hypertable(
    'drift_metrics',
    'window_start',
    if_not_exists => TRUE,
    migrate_data  => TRUE
);
