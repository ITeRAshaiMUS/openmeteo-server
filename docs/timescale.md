# Pindah database produksi ke TimescaleDB (Fase 2, langkah terakhir)

Postgres bawaan Railway tidak punya TimescaleDB, jadi perlu service database baru. Kode **tidak wajib** TimescaleDB: tanpa itu tabel `collection.*` jadi tabel biasa. Dengan itu, `Migrate` otomatis mengubahnya jadi hypertable yang dikompresi setelah 10 hari.

Gunanya: `ramus_readings` tumbuh ±7 MB per kapal per hari. Pada salinan data asli, kompresi mengecilkannya dari 176 MB jadi 20 MB.

**Coba di staging dulu, termasuk restore dari backup.**

## 1. Siapkan

```sh
psql "$OLD_URL" -c 'SHOW server_version'     # image baru harus versi mayor yang sama
psql "$OLD_URL" -c "SELECT count(*), max(time) FROM ramus_readings"
```

Buat service database baru di Railway dengan image **yang versinya dipatok**, misalnya `timescale/timescaledb:2.32.3-pg16` (jangan `latest`). Pasang volume di `/var/lib/postgresql/data` dan nyalakan backup. Kalau muncul "no space left on device", set `RAILWAY_SHM_SIZE_BYTES`.

## 2. Pindah (ada downtime)

1. Hentikan `collector`, `alerts`, lalu `backend`, supaya tidak ada yang menulis ke DB lama. Data kapal tidak hilang: cursor RAMUS melanjutkan dari titik terakhir.
2. Salin:

   ```sh
   psql "$NEW_URL" -c 'CREATE EXTENSION IF NOT EXISTS timescaledb'
   pg_dump "$OLD_URL" -Fc --no-owner --no-acl > mentari.dump
   pg_restore -d "$NEW_URL" --no-owner --no-acl --exit-on-error mentari.dump
   ```

3. Bandingkan jumlah baris DB lama dan baru: `ramus_readings`, `weather_readings`, `geofences`, `notifications`, `collection.positions`.
4. Ubah `ramus_readings` (tabel terkunci selama konversi):

   ```sh
   psql "$NEW_URL" -v ON_ERROR_STOP=1 -1 -f docs/sql/timescale-ramus-readings.sql
   ```

5. Ganti `DATABASE_URL` di ketiga service, nyalakan `collector`, lalu `alerts`, lalu `backend`.

## 3. Cek

```sh
psql "$NEW_URL" -c "SELECT hypertable_name, num_chunks, compression_enabled FROM timescaledb_information.hypertables"
psql "$NEW_URL" -f docs/sql/cek-fase2.sql
```

Harus ada `positions`, `weather_snapshots`, `ais_positions`, dan `ramus_readings`. Kalau satu tabel `collection` gagal diubah, log berisi `stays a plain table`; server tetap jalan.

## Batal

Kembalikan `DATABASE_URL` ke DB lama. **Jangan hapus DB lama** minimal 2 minggu. Data yang masuk ke DB baru sejak pindah tidak ikut kembali; data kapal terisi lagi dari RAMUS.
