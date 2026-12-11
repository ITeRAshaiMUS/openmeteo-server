-- Ubah ramus_readings jadi hypertable TimescaleDB + kompresi. Sekali saja, sesudah pindah database
-- (docs/timescale.md). Tabel TERKUNCI selama konversi: matikan collector dulu.
--
--   psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -1 -f docs/sql/timescale-ramus-readings.sql

SELECT create_hypertable('ramus_readings', 'time', chunk_time_interval => interval '7 days', migrate_data => true);

ALTER TABLE ramus_readings SET (
  timescaledb.compress,
  timescaledb.compress_segmentby = 'asset_id, section',
  timescaledb.compress_orderby = 'time DESC'
);

-- 10 hari: job malam (RAMUS_RECONCILE_DAYS=1,7) masih menulis sampai 8 hari ke belakang.
SELECT add_compression_policy('ramus_readings', interval '10 days');
