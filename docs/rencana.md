# Mentari — penjelasan simpel: sekarang di mana, ke depan ke mana

_11 Des 2026 · ringkasan dari [desain-data.md](desain-data.md)_

## 1. Project ini apa (1 kalimat)

Mentari = web peta kapal + cuaca. Kapal (dari RAMUS) kirim posisi/RPM/BBM, server ambil cuaca dari Open-Meteo,
lalu web nampilin kapal di peta + hitung ETA (kapan kapal sampai).

## 2. Masalah sekarang

Semua jalan di **1 program**: melayani web, narik data kapal, narik cuaca, ngecek alert — campur jadi satu.
ETA juga masih bodoh: `jarak ÷ kecepatan`. Gak peduli angin, ombak, antri di pelabuhan.

## 3. Tujuan akhir

ETA yang **belajar dari perjalanan lama**. Syaratnya: data perjalanan lama harus disimpan rapi dan lengkap.
Jadi project dipecah jadi 3 bagian:

| Bagian        | Tugas                                                       | Analogi       |
| ------------- | ----------------------------------------------------------- | ------------- |
| **Collector** | Narik & simpan data (kapal, cuaca, pasang surut, pelabuhan) | Gudang        |
| **Alerts**    | Peringatan cuaca, alarm kapal, notifikasi                   | Satpam        |
| **Backend**   | Melayani web/user, cuma _baca_ dari gudang                  | Kasir/etalase |

## 4. Peta jalan (5 fase)

| Fase                 | Isi singkat                                                                                                | Status                            |
| -------------------- | ---------------------------------------------------------------------------------------------------------- | --------------------------------- |
| 1. Pisah             | Pecah 1 program jadi 3 (collector, alerts, backend)                                                        | Kode selesai, deploy belum |
| 2. Simpan rapi       | Database TimescaleDB, data kapal disimpan selamanya + dibersihkan, mulai rekam AIS (kapal lain)            | Kode selesai, deploy belum |
| 3. Voyage            | Otomatis potong data jadi "perjalanan" pelabuhan A → B, tiap titik diberi label "berapa menit lagi sampai" | Kode selesai                      |
| 4. ETA belajar       | Kecepatan rata-rata per rute + cuaca, tambah waktu antri pelabuhan                                         | **Kode selesai** ← kamu di sini |
| 5. Real-time + model | Data kapal tiap menit (MQTT), model ML, pindah ke server V5 Singapura                                      | Belum                             |

## 5. Posisi sekarang (Fase 1, branch `phase1-split`)

Sudah jadi:

- 1 program bisa jalan 4 mode: `MODE=all` (seperti dulu), `backend`, `collector`, `alerts`.
- Backend tidak punya jadwal lagi; nyuruh collector/alerts lewat HTTP internal.
- Backend dan Alerts baca data cuaca/kapal hanya lewat **Read API** collector (`/read/...`), dijaga test `TestBackendReadsOnlyThroughReadAPI`.
- Token internal (`INTERNAL_TOKEN`) antar service.
- Data RAMUS tidak dihapus lagi (`RAMUS_RETENTION_DAYS=0`).
- Golden test 44 route: hasil sama persis antara mode lama dan mode pecah.

Belum:

- Deploy beneran 3 service di Railway ([deploy.md](deploy.md)).
- Role database per service (`docs/sql/roles.sql`) belum dipasang.
- Repo terpisah.

## 6. Fase 2 (branch `phase2`)

Sudah jadi di kode:

- Data telat: tiap malam hari kemarin dan 7 hari lalu diambil ulang (`RAMUS_RECONCILE_DAYS`).
- `collection.positions`: posisi rapi per menit + tanda kualitas (`qc_flags`).
- `cmd/positions-backfill`: isi dari data lama.
- `collection.weather_snapshots`: riwayat angin, ombak, muka laut.
- Perekam AIS, **default mati**: aisstream.io tutup 31 Des 2026, provider pengganti belum dipilih.

Belum:

- Jalankan `positions-backfill` di produksi, lalu cek dengan `docs/sql/cek-fase2.sql`.
- Pindah database ke TimescaleDB ([timescale.md](timescale.md)).
- Pilih provider AIS.
- Kumpulkan 90+ hari data bersih per kapal.

## 6b. Fase 3 (kode di branch `phase2`)

Sudah jadi di kode:

- Voyage builder (`internal/voyage`): tiap 5 menit, dan jam 06.00 mengulang 9 hari terakhir.
- Tabel `collection.port_calls`, `voyages`, `voyage_points`, `routes`, `extra_ports`, `voyage_events`.
- API `GET /voyages`, `/voyages/{id}`, `/voyages/{id}/points`, `/voyages/stops`.
- Jetty yang tidak ada di data pelabuhan: dicatat "unknown", dikonfirmasi lewat `POST /voyages/stops/{id}/confirm`.
- Notifikasi kapal berangkat dan tiba.
- `cmd/voyage-backfill`: isi dari data lama.

Belum:

- Jalankan `positions-backfill` lalu `voyage-backfill` di produksi, cek dengan `docs/sql/cek-fase3.sql`.
- Konfirmasi jetty yang sering disinggahi (Morowali, Batulicin, dll).
- Cocokkan beberapa voyage dengan perjalanan nyata.
- Voyage dari AIS (menunggu provider), dan arus laut (belum dikumpulkan).

## 6c. Fase 4 (kode di branch `phase4`)

Sudah jadi di kode:

- Kecepatan belajar (`internal/etalearn`): kecepatan nyata sepanjang rute per rute + kapal + kondisi ombak/angin,
  dari potongan 30 menit voyage lama. Disimpan di `collection.eta_speeds`, dibangun ulang tiap malam.
  Level dipakai dari yang paling spesifik, minimal 3 voyage; kalau tidak ada, ETA lama tetap dipakai.
- Waktu antri pelabuhan (masuk zona → sandar) per pelabuhan dan kapal: `collection.port_waits`.
- Rencana voyage (kapal mau ke mana): `GET/POST /voyage-plans`, `DELETE /voyage-plans/{id}`, tabel `collection.voyage_plans`.
  Satu-satunya yang ditulis backend, lewat collector.
- Tiap ETA (baseline, belajar, AIS) disimpan ke `collection.eta_predictions`, dinilai setelah kapal tiba.
  Jadwalnya `ETA_LEARN_INTERVAL_MINUTES` (default 10 menit, 0 = mati).
- `GET /eta` dapat blok `learned` (ETA belajar + rentang cepat/lambat + antri); `GET /eta/accuracy` = error tiap model.
- `cmd/eta-eval`: uji di voyage lama (tiap voyage ditebak dari voyage lain), bandingkan error ETA lama vs belajar
  per jarak waktu dan per rute.
- Cek SQL: `docs/sql/cek-fase4.sql`.

Belum:

- Jalankan `voyage-backfill` lalu `eta-eval` di produksi; pastikan MAE belajar < baseline. Cek dengan `docs/sql/cek-fase4.sql`.
- Isi rencana voyage untuk perjalanan nyata.
- Antrean pelabuhan dari AIS dan pembanding ETA dari AIS: menunggu provider AIS dan `collection.vessel_links` terisi.
- Model ML dengan p10/p90: Fase 5.

## 7. Alur data: dulu, sekarang, nanti

### 7a. Dulu / production hari ini (`MODE=all`, 1 program)

```
 SUMBER                         1 PROGRAM MENTARI                    DATABASE (1 PostgreSQL)
 ─────────────────────────      ──────────────────────────────       ───────────────────────
 RAMUS Open API   (10 mnt) ──▶  job RAMUS ingest          ───────▶  ramus_readings (JSONB)
 Open-Meteo       (180 mnt) ─▶  job grid angin/ombak      ───────▶  field_points
 Open-Meteo marine(180 mnt) ─▶  job pasang surut          ───────▶  grid sea level
 (dari DB sendiri)(30 mnt)  ─▶  job cuaca di kapal        ───────▶  asset_weather
 Open-Meteo       (60 mnt)  ─▶  job cuaca kota            ───────▶  weather_readings
 Endpoint alarm kapal (60 s)▶  job alarm kapal           ───────▶  ship_alerts
 BMKG/GDACS/WMO   (10 mnt)  ─▶  job CAP                   ───────▶  cap_alerts
 (dari DB sendiri)(10 mnt)  ─▶  job aturan + zona         ───────▶  notifications

 Browser user  ◀──────────▶  API web (di program yang sama)  ◀──▶  baca semua tabel langsung
```

Contoh 1 titik posisi kapal:

1. Tiap 10 menit job RAMUS panggil API, ambil data per menit (15 menit terakhir diambil ulang buat data telat).
2. Disimpan ke `ramus_readings`: 1 baris JSONB per kapal, per bagian (GPS, mesin, BBM), per menit.
3. Tiap 30 menit job cuaca-di-kapal ambil grid `field_points`, dicampur di posisi kapal per jam → `asset_weather`.
4. Tiap 10 menit job aturan cek kapal/zona → bikin `notifications` (lonceng).
5. User buka peta → API baca DB langsung. ETA dihitung saat diminta: jarak rute ÷ kecepatan
   (kecepatan ketik manual, else SOG, else rata-rata 6 jam, else 10 knot).

### 7b. Sekarang (branch `phase1-split`, 3 proses, DB masih 1)

```
                 ┌─────────────── COLLECTOR :8091 ───────────────┐
 RAMUS API ────▶ │ RAMUS ingest, cuaca kota, grid, pasang surut, │ ── tulis ──▶ tabel data
 Open-Meteo ───▶ │ cuaca di kapal, import pelabuhan              │              (ramus_readings,
                 │ + Read API  GET /read/...                     │ ◀─ baca ──   field_points, ...)
                 └───────┬───────────────────────▲──────────────┘
          webhook        │                       │ GET /read/...  (baca data)
          "ramus-ingested"                       │ POST /collect-all, /ramus/sync ... (suruh kerja)
                         ▼                       │
                 ┌──── ALERTS :8092 ────┐   ┌────┴──── BACKEND :4000 ────┐
 CAP feeds ────▶ │ CAP, alarm kapal,    │   │ API publik, TANPA jadwal   │ ◀──▶ Browser user
 Alarm kapal ──▶ │ aturan, cek zona,    │◀──│ POST /cap/ingest,          │
                 │ notifikasi           │   │ /notifications/check ...   │
                 └──────┬───────────────┘   └────┬───────────────────────┘
                        │ tulis tabel alert       │ baca/tulis langsung HANYA tabel milik user:
                        │ + masih BACA tabel      │ lokasi, geofence, rules, settings, notifikasi
                        │ collector langsung (gap)│
                        ▼                         ▼
                    ─────────── 1 PostgreSQL yang sama ───────────
```

Bedanya dengan dulu:

- Sumber data sama, jadwal sama. Yang pindah cuma **siapa** yang menjalankan.
- Backend tidak lagi nyentuh tabel data (cuaca/kapal). Mau data → tanya Collector lewat `/read/...`.
- Backend mau "collect sekarang" → kirim POST ke Collector/Alerts, bukan jalankan sendiri.
- Setelah tarik RAMUS, Collector colek Alerts (webhook) biar cek zona. Kalau webhook hilang, Alerts tetap cek sendiri tiap 10 menit.
- Isi tabel masih sama persis (`ramus_readings` JSONB, dll). ETA masih rumus lama.

### 7c. Nanti (Fase 2–5)

```
 SUMBER                                  COLLECTOR (server sendiri, nanti Singapura)
 ──────────────────────────              ─────────────────────────────────────────────────────────
 RAMUS API (10 mnt)  ── fase 5 diganti ─▶ ┌───────────┐   ┌──────────────┐   ┌───────────────────┐
 EMQX/MQTT push (1/mnt)                   │  INGEST   │──▶│ CEK KUALITAS │──▶│ positions         │ per kapal/menit
 AIS aisstream.io (fase 2) ─────────────▶ │ baca per  │   │ (qc_flags)   │   │ ais_positions     │ kapal lain
 Open-Meteo grid (3 jam) ───────────────▶ │ nama field│   └──────────────┘   │ ais_vessels       │
 Pelabuhan GFW/UN-LOCODE/WPI ───────────▶ └─────┬─────┘                      │ weather_snapshots │ cuaca per jam
 Rencana voyage (dari Backend) ─────────▶       │                            │ ports             │
                                                ▼                            └─────────┬─────────┘
                                      Arsip mentah JSONL harian                        │
                                      (1 tahun, buat replay)                           ▼
                                                                     ┌──────────────────────────────┐
                                                                     │ VOYAGE BUILDER (tiap 5 mnt)  │
                                                                     │ masuk/keluar pelabuhan       │
                                                                     │ → port_calls → voyages       │
                                                                     │ → voyage_points (+label,     │
                                                                     │   +fitur cuaca/kecepatan)    │
                                                                     └──────────────┬───────────────┘
                                                                                    ▼
                                                                     ┌──────────────────────────────┐
                                                                     │ ETA                          │
                                                                     │ 1. kecepatan belajar per rute│
                                                                     │ 2. + waktu antri pelabuhan   │
                                                                     │ 3. model ML (p10/p90)        │
                                                                     │ → eta_predictions            │
                                                                     │   (dinilai setelah tiba)     │
                                                                     └──────────────┬───────────────┘
                                                                                    │
                       ┌────────────────────────────────────────────────────────────┤
                       ▼ Read API + DB read-only                                    ▼ event MQTT/webhook
              BACKEND Mentari / V5 ── peta, track, ETA ──▶ Browser        ALERTS (service sendiri)
              (satu-satunya tulis: voyage_plans)                           voyage/departed, arrived, gap
```

Perjalanan 1 titik posisi kapal nanti:

1. **Masuk.** Kapal kirim posisi per menit (awalnya tetap polling RAMUS, fase 5 push MQTT). Dibaca per nama field, bukan urutan kolom.
2. **Arsip.** Pesan mentah disimpan ke file JSONL harian. Kalau logika berubah, semua bisa diputar ulang.
3. **Cek kualitas.** Lat/lon 0, lompatan > 25 knot, jam device ngaco, GPS beku → diberi tanda di `qc_flags`, **tidak dihapus**. Data rusak total → dead-letter.
4. **Simpan.** Ke `positions` (1 baris per kapal per menit, kolom rapi bukan JSONB). Disimpan **selamanya**, dikompres setelah 7 hari.
5. **Potong jadi voyage.** Kapal masuk polygon pelabuhan + SOG < 1 knot ≥ 15 menit = sandar. Keluar > 3 knot = berangkat. Berangkat → sandar berikutnya = 1 `voyage`.
6. **Label.** Begitu kapal tiba, tiap titik di voyage itu dapat `time_to_go_min = jam tiba − jam titik`. Ini "kunci jawaban" buat belajar.
7. **Fitur.** Tiap titik ditempeli: sisa jarak sepanjang rute, rata-rata SOG 15/60 menit, RPM, angin/ombak/arus searah atau melawan kapal (dari `weather_snapshots` jam itu), jam lokal, kapal, rute.
8. **Prediksi.** Kapal yang sedang jalan → hitung ETA dari data belajar → simpan ke `eta_predictions`. Setelah tiba, prediksi dinilai; model baru dipakai hanya kalau error-nya lebih kecil.
9. **Keluar.** Backend baca lewat Read API. Alerts dapat event `voyage/departed`, `voyage/arrived`, `voyage/gap`.

AIS (kapal lain) jalan di jalur sama tapi tabel sendiri (`ais_positions`, `ais_vessels`), jadi tidak menimpa data sensor kapal RAMUS. Gunanya: lebih banyak voyage buat belajar, hitung antrean di pelabuhan, tebak tujuan dari field destination, dan pembanding ETA yang diketik kru.

### 7d. Ringkas: apa berubah

| Hal                | Dulu                   | Sekarang (Fase 1)                | Nanti                                                                |
| ------------------ | ---------------------- | -------------------------------- | -------------------------------------------------------------------- |
| Program            | 1                      | 3 proses, 1 repo                 | 3 service, repo & server terpisah                                    |
| Database           | 1, dipakai semua       | 1, backend tidak baca tabel data | Schema `collection` sendiri (TimescaleDB), cuma Collector yang tulis |
| Data kapal masuk   | Polling RAMUS 10 mnt   | sama                             | Push MQTT tiap menit + AIS                                           |
| Bentuk simpan      | `ramus_readings` JSONB | sama                             | `positions` kolom rapi + `qc_flags`                                  |
| Umur data kapal    | dulu 90 hari           | selamanya (`RETENTION_DAYS=0`)   | selamanya, dikompres                                                 |
| Cuaca              | grid + cuaca di kapal  | sama                             | `weather_snapshots` per jam, jadi fitur ETA                          |
| Backend ambil data | SQL langsung           | Read API `/read/...`             | Read API + role DB read-only                                         |
| Alert              | di program yang sama   | service Alerts                   | service Alerts, dapat event voyage                                   |
| ETA                | jarak ÷ kecepatan      | + belajar per rute, cuaca, antri | model ML (Fase 5), ada p10/p90                                       |

Gambar resmi arsitektur: [arsitektur.svg](arsitektur.svg).

## Pertanyaan terbuka yang perlu dijawab bos/tim

- Full armada (~60 kapal) atau sebagian dulu?
- Open-Meteo gratis = non-komersial; perlu langganan berbayar?
- Provider AIS pengganti aisstream.io (tutup 31 Des 2026): siapa, dan cukup di perairan Indonesia?
