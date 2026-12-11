-- Cek hasil Fase 3 (hanya membaca). Jalankan setelah positions-backfill lalu voyage-backfill.

-- 1. Jumlah voyage per status, dan berapa yang layak dipakai belajar.
SELECT status, count(*) AS voyage, count(*) FILTER (WHERE usable) AS layak,
       count(*) FILTER (WHERE unusable_reason = 'unknown_port') AS pelabuhan_tak_dikenal,
       count(*) FILTER (WHERE unusable_reason = 'same_port') AS pelabuhan_sama,
       count(*) FILTER (WHERE unusable_reason = 'gap') AS data_bolong
FROM collection.voyages GROUP BY status ORDER BY status;

-- 2. Voyage terbaru per kapal: cocokkan dengan perjalanan yang kamu tahu.
SELECT COALESCE(a.name, v.asset_id) AS kapal, f.port_name AS dari, t.port_name AS ke,
       v.depart_ts, v.arrive_ts, round(v.distance_nm::numeric, 1) AS nm, v.status, v.usable, v.unusable_reason
FROM collection.voyages v
JOIN collection.port_calls f ON f.id = v.from_call_id
LEFT JOIN collection.port_calls t ON t.id = v.to_call_id
LEFT JOIN ramus_assets_v a ON a.asset_id = v.asset_id
ORDER BY v.depart_ts DESC LIMIT 50;

-- 3. Stop di luar zona yang paling sering: kandidat jetty untuk dikonfirmasi
--    (POST /voyages/stops/<call_id>/confirm).
SELECT round(lat::numeric, 2) AS lat, round(lon::numeric, 2) AS lon, count(*) AS kali,
       count(DISTINCT asset_id) AS kapal, max(id) AS call_id
FROM collection.port_calls WHERE kind = 'unknown'
GROUP BY 1, 2 ORDER BY kali DESC LIMIT 30;

-- 4. Harus 0: label salah (negatif, atau titik di luar rentang voyage).
SELECT count(*) AS label_salah
FROM collection.voyage_points p JOIN collection.voyages v ON v.id = p.voyage_id
WHERE p.time_to_go_min < 0 OR p.ts < v.depart_ts OR p.ts > v.arrive_ts;

-- 5. Harus 0: kunjungan satu kapal yang waktunya tumpang tindih.
SELECT count(*) AS tumpang_tindih
FROM collection.port_calls a JOIN collection.port_calls b
  ON a.asset_id = b.asset_id AND a.id <> b.id
 AND a.arrived_ts < b.arrived_ts AND (a.departed_ts IS NULL OR a.departed_ts > b.arrived_ts);

-- 6. Kelengkapan fitur: berapa titik punya sisa jarak dan cuaca.
SELECT count(*) AS titik, count(dist_to_go_nm) AS ada_jarak,
       count(features->>'wind_kn') AS ada_angin, count(features->>'wave_m') AS ada_ombak
FROM collection.voyage_points;
