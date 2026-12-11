-- Cek Fase 2: apakah collection.positions lengkap dan bersih? Hanya membaca.
--   psql "$DATABASE_URL" -f docs/sql/cek-fase2.sql

-- 1. Hari yang tidak lengkap: menit GPS di ramus_readings harus sama dengan positions + dead_letters.
--    Hasil kosong = lengkap. (dead_letters hanya disimpan 14 hari, jadi yang dicek 13 hari terakhir.)
SELECT * FROM (
  SELECT coalesce(r.asset_id, p.asset_id) AS asset_id, coalesce(r.day, p.day) AS day,
         coalesce(r.n, 0) AS gps_minutes, coalesce(p.n, 0) AS built
  FROM (SELECT asset_id, date_trunc('day', time) AS day, count(*) AS n FROM ramus_readings
        WHERE section = 'gps' AND time > now() - interval '13 days' GROUP BY 1, 2) r
  FULL JOIN (SELECT asset_id, date_trunc('day', ts) AS day, count(*) AS n
             FROM (SELECT asset_id, ts FROM collection.positions UNION ALL
                   SELECT asset_id, ts FROM collection.dead_letters) x
             WHERE ts > now() - interval '13 days' GROUP BY 1, 2) p
    ON p.asset_id = r.asset_id AND p.day = r.day
) d
WHERE gps_minutes <> built ORDER BY day, asset_id;

-- 2. Per kapal: berapa hari data, persen titik bertanda, dan jeda terpanjang.
--    qc_flags: 1 posisi tidak valid, 2 lompat, 4 jam device di depan, 8 GPS beku.
SELECT v.name, min(ts) AS first, max(ts) AS last, count(DISTINCT ts::date) AS days, count(*) AS points,
       round(100.0 * count(*) FILTER (WHERE qc_flags <> 0) / count(*), 2) AS flagged_pct,
       count(*) FILTER (WHERE qc_flags & 1 <> 0) AS invalid, count(*) FILTER (WHERE qc_flags & 2 <> 0) AS jump,
       count(*) FILTER (WHERE qc_flags & 4 <> 0) AS clock, count(*) FILTER (WHERE qc_flags & 8 <> 0) AS frozen,
       max(gap) AS longest_gap
FROM (SELECT *, ts - lag(ts) OVER (PARTITION BY asset_id ORDER BY ts) AS gap FROM collection.positions) p
LEFT JOIN ramus_assets_v v USING (asset_id)
GROUP BY p.asset_id, v.name ORDER BY v.name;

-- 3. Data telat per hari: titik yang diterima RAMUS lebih dari 15 menit setelah waktunya.
SELECT ts::date AS day, count(*) AS points, count(*) FILTER (WHERE received_ts > ts + interval '15 minutes') AS late,
       max(received_ts - ts) AS latest
FROM collection.positions GROUP BY 1 ORDER BY 1 DESC LIMIT 14;
