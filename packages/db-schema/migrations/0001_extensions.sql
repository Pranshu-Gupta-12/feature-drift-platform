-- 0001_extensions.sql
--
-- Enables pgcrypto for gen_random_uuid(), used as the default for every
-- primary key in this schema. Explicit extension rather than assuming a
-- built-in, for portability across the PostgreSQL versions this schema
-- may run against.

CREATE EXTENSION IF NOT EXISTS pgcrypto;
