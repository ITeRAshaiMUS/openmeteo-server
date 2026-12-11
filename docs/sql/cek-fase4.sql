-- Cek hasil Fase 4 (hanya membaca). Jalankan setelah voyage-backfill dan setelah collector
-- membangun tabel belajar (tiap malam, atau sekali saat start kalau masih kosong).

-- 1. Isi eta_speeds per level (nama level sama dengan etalearn.Level*). "terpakai" = cukup voyage
--    (etalearn.MinVoyages = 3) sehingga Predict mau memakainya.
SELECT CASE
         WHEN route <> '*' AND asset_id <> '*' AND wave_bin >= 0 THEN 'route-vessel-sea'
         WHEN route <> '*' AND wave_bin >= 0                     THEN 'route-sea'
         WHEN route <> '*' AND asset_id <> '*'                   THEN 'route-vessel'
         WHEN route <> '*'                                       THEN 'route'
         WHEN wave_bin >= 0                                      THEN 'vessel-sea'
         ELSE 'vessel'
       END AS level,
       count(*) AS baris, count(*) FILTER (WHERE voyages >= 3) AS terpakai,
       round(avg(median_kn)::numeric, 1) AS rata_median_kn, max(updated_at) AS diperbarui
FROM collection.eta_speeds GROUP BY 1 ORDER BY 1;

-- 2. Rute dengan minimal 3 voyage: rute yang sudah punya ETA belajar sendiri.
SELECT route, voyages, samples AS jendela_30mnt,
       round(p25_kn::numeric, 1) AS p25_kn, round(median_kn::numeric, 1) AS median_kn,
       round(p75_kn::numeric, 1) AS p75_kn
FROM collection.eta_speeds
WHERE route <> '*' AND asset_id = '*' AND wave_bin = -1 AND head_bin = -1 AND voyages >= 3
ORDER BY voyages DESC, route;

-- 3. Pelabuhan dengan antrean terlama (semua kapal), minimal 3 kunjungan (etalearn.MinWaits).
SELECT w.port_key, p.name, w.samples AS kunjungan,
       round(w.median_min::numeric) AS median_menit, round(w.p75_min::numeric) AS p75_menit
FROM collection.port_waits w
LEFT JOIN ports p ON p.key = w.port_key
WHERE w.asset_id = '*' AND w.samples >= 3
ORDER BY w.median_min DESC LIMIT 30;

-- 4. Rencana voyage yang masih terbuka.
SELECT COALESCE(a.name, vp.asset_id) AS kapal, vp.to_port_key, vp.to_name,
       round(vp.to_lat::numeric, 3) AS lat, round(vp.to_lon::numeric, 3) AS lon,
       vp.planned_depart_ts, vp.draft_m, vp.created_at
FROM collection.voyage_plans vp
LEFT JOIN ramus_assets_v a ON a.asset_id = vp.asset_id
WHERE vp.closed_at IS NULL
ORDER BY vp.created_at DESC;

-- 5. Jumlah prediksi per model: berapa sudah dinilai (kapal sudah tiba).
SELECT model, count(*) AS prediksi, count(actual_ts) AS dinilai,
       count(DISTINCT voyage_id) AS voyage, min(run_ts) AS pertama, max(run_ts) AS terakhir
FROM collection.eta_predictions GROUP BY model ORDER BY model;

-- 6. Error per model (menit, eta - tiba; negatif = tebakan terlalu cepat), per sisa waktu.
--    learned-v1 harus lebih kecil MAE-nya dari baseline.
SELECT model,
       CASE WHEN actual_ts - run_ts < interval '6 hours' THEN '0-6 jam'
            WHEN actual_ts - run_ts < interval '24 hours' THEN '6-24 jam'
            ELSE '>24 jam' END AS sisa_waktu,
       count(*) AS n, round(avg(abs(error_min))::numeric) AS mae_menit,
       round(avg(error_min)::numeric) AS bias_menit
FROM collection.eta_predictions WHERE error_min IS NOT NULL
GROUP BY 1, 2 ORDER BY 2, 1;

-- 7. Prediksi terakhir tiap voyage yang sedang jalan, per model.
SELECT DISTINCT ON (v.id, e.model)
       COALESCE(a.name, v.asset_id) AS kapal, f.port_name AS dari, v.depart_ts, e.model, e.run_ts,
       round(e.dist_to_go_nm::numeric, 1) AS sisa_nm, round(e.speed_kn::numeric, 1) AS kn,
       round(e.wait_min::numeric) AS antri_menit, e.eta_ts, e.details->>'level' AS level
FROM collection.voyages v
JOIN collection.eta_predictions e ON e.voyage_id = v.id
JOIN collection.port_calls f ON f.id = v.from_call_id
LEFT JOIN ramus_assets_v a ON a.asset_id = v.asset_id
WHERE v.status = 'underway'
ORDER BY v.id, e.model, e.run_ts DESC;
