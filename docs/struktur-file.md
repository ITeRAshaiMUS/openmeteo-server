# Struktur file: tiap file buat apa?

Versi detail dari [codebase.md](codebase.md). Baca itu dulu kalau belum tahu gambaran besarnya.

Cara baca:

- **Route** (misalnya `GET /ramus/assets`) ditulis tanpa `/api`. Dari web, tambahkan `/api` di depan.
- **Tabel** artinya tabel PostgreSQL yang dibaca/ditulis file itu.
- File berakhiran `_test.go` berisi test, tidak ikut jalan di server.
- Folder `testdata/` berisi data contoh untuk test. "Golden" = jawaban benar yang dibandingkan dengan hasil kode.

Isi:
[Root](#1-root) ·
[cmd](#2-cmd--program-tambahan) ·
[handlers](#3-handlers--alamat-api-untuk-web) ·
internal: [penyalaan](#4-internal--penyalaan-dan-alat-umum), [data kapal](#5-internal--data-kapal), [cuaca](#6-internal--cuaca-dan-laut), [peringatan](#7-internal--peringatan-dan-notifikasi), [zona & pelabuhan](#8-internal--zona-dan-pelabuhan), [ETA](#9-internal--eta-dan-rute-kapal), [jalur data antar service](#10-internal--jalur-data-antar-service) ·
[deploy, docs, scripts](#11-deploy-docs-scripts)

## 1. Root

```
openmeteo-server/
├── main.go             Titik awal program. Baca setting, lalu jalankan sesuai MODE
│                       (all / backend / collector / alerts) lewat internal/app.
├── go.mod              Versi Go dan daftar library yang dipakai.
├── go.sum              Sidik jari tiap library. Dibuat otomatis, jangan diedit.
├── .env.example        Contoh semua setting. Salin jadi .env lalu isi.
├── .gitignore          Daftar file yang tidak ikut ke git (.env, hasil build, cache).
├── .dockerignore       Daftar file yang tidak ikut ke image Docker (test, docs, .env).
├── Dockerfile          Resep image: build server Go + ambil dan build web dari repo
│                       open-meteo-app. Satu image dipakai untuk semua MODE.
├── server              Binary hasil build yang ikut tersimpan di git.
│                       Bukan kode sumber, tidak perlu dibuka.
├── bench-report-20261208-163113.md
│                       Hasil tes kecepatan Go vs TypeScript untuk endpoint history.
│
├── cmd/                Program kecil tambahan           → bagian 2
├── handlers/           Alamat API yang dipanggil web    → bagian 3
├── internal/           Logika utama                     → bagian 4-10
├── deploy/             Setting deploy                   → bagian 11
├── docs/               Dokumentasi                      → bagian 11
└── scripts/            Script bantu                     → bagian 11
```

## 2. `cmd/` — program tambahan

```
cmd/
├── ports-import/
│   └── main.go         Impor pelabuhan Indonesia ke database secara manual. Aman diulang.
│                       Database harus sudah punya tabel (nyalakan server dulu sekali).
├── positions-backfill/
│   └── main.go         Isi collection.positions dari data kapal yang sudah tersimpan. Aman diulang.
├── voyage-backfill/
│   └── main.go         Isi voyage dari collection.positions. Jalankan setelah positions-backfill.
├── eta-eval/
│   ├── main.go         Uji ETA belajar di voyage lama (tiap voyage ditebak dari voyage lain),
│   │                   bandingkan dengan ETA lama. Hanya membaca. Jalankan setelah voyage-backfill.
│   ├── eval.go         Hitungannya (tanpa database): error per jarak waktu, per rute, waktu antri.
│   └── eval_test.go    Test dengan voyage buatan.
└── tiles-seed/
    └── main.go         Unduh gambar peta laut lebih awal untuk satu area dan zoom,
                        supaya nanti peta cepat dibuka.
```

## 3. `handlers/` — alamat API untuk web

Satu file biasanya satu kelompok route. Logika beratnya ada di `internal/`.

### 3a. Route

```
handlers/
├── locations.go        Kota yang dipantau dan cuacanya, plus route dasar.
│                         GET /health                      cek server hidup
│                         GET /geocode                     cari nama kota
│                         GET, POST /locations             daftar / tambah kota
│                         DELETE /locations/{id}           hapus kota
│                         POST /locations/{id}/collect     ambil cuaca satu kota sekarang
│                         POST /collect-all                ambil cuaca semua kota sekarang
│                         GET /locations/{id}/readings, /daily, /current, /runs
│                         GET /map                         cuaca semua kota di satu waktu
│                         GET /point                       cuaca di satu titik peta
│                         Tabel: locations
│
├── history.go          Cuaca hari-hari lampau.
│                         POST /history       ambil cuaca sekitar satu tanggal, simpan bila belum ada
│                         GET /history/days   tanggal mana saja yang sudah punya data
│                         Tabel: locations, weather_readings
│
├── field.go            Angin, ombak, dan pasang surut di peta.
│                         GET /field/{type}/{step}/{tx}/{ty}   satu kotak data angin/ombak
│                         POST /field/collect                  ambil data grid sekarang
│                         GET /field/stats, /tides/stats       seberapa lengkap datanya
│                         GET /tides, /locations/{id}/tides    perkiraan pasang surut
│
├── ramus.go            Data kapal.
│                         GET /ramus/status                  status pengambilan data RAMUS
│                         POST /ramus/sync                   ambil data RAMUS sekarang
│                         GET /ramus/assets                  posisi semua kapal di peta
│                         GET /ramus/assets/{id}             detail satu kapal
│                         GET /ramus/assets/{id}/readings    data sensor (GPS, RPM, dll)
│                         GET /ramus/assets/{id}/track       jejak perjalanan
│                         Tabel: ship_alerts (alarm yang ditempel ke tiap kapal)
│
├── shipalerts.go       Alarm yang dikirim kapal.
│                         GET /ship-alerts            daftar alarm, bisa difilter
│                         GET /ship-alerts/facets     pilihan filter (kapal dan jenis alarm)
│                         Tabel: ship_alerts
│
├── alerts.go           Peringatan cuaca resmi (CAP: BMKG dll).
│                         GET /alerts, /alerts/{id}          daftar / detail peringatan
│                         GET /alerts/feeds                  kondisi tiap sumber
│                         GET, PUT /alerts/countries         negara yang dipantau
│                         POST /alerts/ingest                ambil peringatan sekarang
│                         Tabel: cap_alerts, cap_feeds
│
├── notifications.go    Lonceng notifikasi dan aturannya.
│                         GET, POST, DELETE /notifications   daftar / tambah / hapus
│                         DELETE /notifications/{id}         hapus satu
│                         POST /notifications/{id}/read, /read-all   tandai sudah dibaca
│                         POST /notifications/check          cek aturan sekarang
│                         GET, PUT /notifications/settings   pengaturan
│                         /notifications/rules               buat/ubah/hapus aturan
│                         Tabel: notifications, alert_rules, notify_seen
│
├── geofences.go        Zona yang digambar di peta.
│                         GET, POST /geofences               daftar / buat zona
│                         PATCH, DELETE /geofences/{id}      ubah / hapus zona
│                         GET /geofences/status              peringatan, kota, kapal di tiap zona
│                         GET /geofences/{id}/log            riwayat kejadian satu zona
│
├── ports.go            Pelabuhan di peta.
│                         GET /ports, /ports/{id}            daftar / detail
│                         POST /ports/{id}/zone              jadikan pelabuhan sebagai zona
│                         Tabel: geofences (zona milik tiap pelabuhan)
│
├── eta.go              Perkiraan kapal tiba.
├── voyages.go          Daftar perjalanan, dan konfirmasi jetty.
│                         GET /eta                           rute, jarak, waktu tiba (+ blok `learned`)
│                         GET /eta/ports?q=                  cari pelabuhan tujuan
│                         GET /eta/accuracy                  error ETA tiap model setelah kapal tiba
├── voyageplans.go      Rencana voyage: kapal mau ke mana.
│                         GET, POST /voyage-plans            daftar / buat rencana
│                         DELETE /voyage-plans/{id}          batalkan rencana
│                         Tabel: collection.voyage_plans
│
├── datalog.go          Halaman Data log (tabel data kapal dan cuaca, bisa ekspor CSV).
│                         GET /datalog/sources               pilihan sumber data
│                         GET /datalog/{source}/entities     daftar kapal atau kota
│                         GET /datalog/{source}/rows         isi tabel
│
├── measurements.go     Garis ukur jarak yang disimpan user di peta (/measurements).
│                       Juga tempat HTTPError dan handle(), pembungkus error yang
│                       dipakai hampir semua file di folder ini.
│                         Tabel: measurements
│
└── tiles.go            Gambar peta laut (kedalaman, rambu), lewat cache di server.
                          GET /tiles                         daftar layer
                          GET /tiles/{layer}/{z}/{x}/{y}     satu potong gambar
```

### 3b. Pendukung

```
handlers/
├── db.go               Koneksi database (MustDBPool) dan pembuatan SEMUA tabel (Migrate).
│                       Mau tambah tabel atau kolom? Di sini.
├── httpx.go            Alat bantu: baca angka/tanggal dari URL, jalankan query jadi JSON.
├── mount.go            Memasang sekelompok route di bawah satu awalan, misalnya /history.
├── static.go           Menyajikan web hasil build (client/dist), kalau foldernya ada.
├── jobs.go             Handler siap pakai untuk API internal Collector dan Alerts,
│                       supaya isinya sama dengan route publik.
├── servicejobs.go      Penentu tugas dijalankan di mana: di program ini sendiri (LocalJobs)
│                       atau dititipkan ke Collector/Alerts lewat HTTP (RemoteJobs).
└── servicereader.go    Penentu data dibaca dari mana: langsung dari database, atau lewat
                        Collector (RemoteReader, dengan cache untuk daftar kapal).
```

### 3c. Test

```
handlers/
├── assetnames_test.go      Nama kapal di alarm dan aturan, termasuk saat nama gagal dibaca.
├── datalog_test.go         Data log saat datanya dari Collector: CSV dan error.
├── eta_test.go             ETA: validasi input, kecepatan, daftar pelabuhan, rute golden.
├── field_test.go           Route field dan tides tidak saling bentrok.
├── geofences_test.go       Validasi bentuk, nama, dan warna zona.
├── locations_test.go       Konversi angka dari input.
├── notifications_test.go   Notifikasi dengan database asli (NOTIFY_TEST_DATABASE_URL).
├── ports_test.go           Ringkasan info pelabuhan dan format sel CSV.
├── ports_remote_test.go    Pelabuhan, ETA, dan statistik saat datanya dari Collector.
├── ramus_test.go           Ambil data RAMUS sampai route, database asli (RAMUS_TEST_DATABASE_URL).
├── ramus_remote_test.go    Data kapal dari Collector, termasuk saat Collector mati.
├── servicejobs_test.go     Tugas diteruskan ke Collector/Alerts dengan benar.
├── servicereader_test.go   Cache daftar kapal dan error dari Collector.
├── shipalerts_test.go      Filter alarm kapal; sebagian butuh database asli.
├── tiles_test.go           Route gambar peta.
├── weather_read_test.go    Penggabungan cuaca dari Collector dengan daftar kota.
└── testdata/eta_ports.json   Golden daftar pelabuhan untuk ETA.
```

## 4. `internal/` — penyalaan dan alat umum

```
internal/
├── app/                        Menyalakan server. MULAI BACA KODE DARI SINI.
│   ├── app.go                  Berisi RunAll, RunBackend, RunCollector, RunAlerts:
│   │                           buka database, pasang route, nyalakan jadwal otomatis.
│   ├── golden_test.go          Jawaban API publik harus persis sama dengan testdata/golden.
│   │                           Jalan hanya dengan -tags golden.
│   ├── golden_remote_test.go   Golden yang sama, tapi data lewat Collector.
│   ├── alertparity_test.go     Data untuk Alerts harus sama, dari database atau Collector.
│   ├── readguard_test.go       Penjaga: gagal kalau kode Backend/Alerts membaca tabel milik
│   │                           Collector langsung.
│   └── testdata/golden/        fixtures.sql = isi database contoh,
│                               *.golden = jawaban API yang benar.
│
├── config/                     Setting.
│   ├── config.go               Membaca semua variabel .env dan nilai default-nya.
│   └── config_test.go          Test pemilihan port tiap service.
│
├── sched/
│   └── sched.go                Penjadwal "jalankan tiap X menit" dan "tiap hari jam X". Tidak menumpuk kalau yang
│                               lama belum selesai, dan error parah tidak mematikan server.
│
└── geo/                        Matematika peta.
    ├── geo.go                  Jarak, luas, titik di dalam area, bentuk tumpang tindih.
    ├── jsnum.go                Pembulatan angka persis seperti JavaScript, supaya hasilnya
    │                           sama dengan server TypeScript lama.
    ├── geo_test.go             Hasil dibandingkan dengan versi TypeScript.
    └── testdata/ts_gold.json   Golden dari versi TypeScript.
```

## 5. `internal/` — data kapal

```
internal/
├── positions/                  Posisi kapal yang rapi, dibuat dari ramus_readings.
│   ├── parse.go                Baca GPS, RPM, dan BBM per nama field.
│   ├── qc.go                   Cek kualitas: posisi salah, lompat, jam ngaco, GPS beku.
│   │                           Data ditandai, tidak dihapus.
│   └── build.go                Simpan hasilnya, plus bangun ulang 8 hari terakhir tiap jam 05.00.
│                                 Tabel: collection.positions, collection.dead_letters
├── voyage/                     Potong jejak kapal jadi perjalanan antar pelabuhan.
│   ├── voyage.go               Tipe data bersama.
│   ├── detect.go               Aturan tiba dan berangkat (tanpa database).
│   ├── zones.go                Baca batas pelabuhan.
│   ├── build.go                Simpan kunjungan, voyage, dan event. Jadwal 5 menit + jam 06.00.
│   ├── route.go                Rute acuan per pasangan pelabuhan.
│   ├── features.go             Label dan fitur tiap titik (sisa jarak, cuaca, kecepatan).
│   ├── confirm.go              Jadikan stop tak dikenal sebagai pelabuhan.
│   └── export.go               Zona, rute, sisa jarak, dan cuaca untuk ETA belajar (etalearn).
│                                 Tabel: collection.port_calls, voyages, voyage_points, routes,
│                                 extra_ports, voyage_events
├── ais/                        Perekam kapal lain (AIS). Mati selama AIS_PROVIDER kosong.
│   ├── ais.go                  Saring, maksimal 1 posisi/menit per kapal, simpan.
│   │                             Tabel: collection.ais_positions, collection.ais_vessels
│   └── stream.go               Sambungan WebSocket format aisstream.
├── ramus/                      Semua yang berhubungan dengan data kapal.
│   ├── client.go               Bicara dengan API RAMUS: token, halaman, error, hitung request.
│   ├── ingest.go               Ambil data kapal sesuai jadwal (default 10 menit), lanjut dari
│   │                           data terakhir, jaga kuota, terapkan ganti nama kapal.
│   │                             Tabel: ramus_assets, ramus_devices, ramus_readings,
│   │                             ramus_runs, ramus_sync_state, ramus_renames
│   ├── reconcile.go            Tiap jam 03.00, ambil ulang kemarin dan 7 hari lalu supaya data
│   │                           yang telat masuk tidak hilang (RAMUS_RECONCILE_DAYS).
│   ├── weather.go              Hitung cuaca di posisi kapal tiap jam dari 4 titik grid terdekat.
│   │                             Tabel: baca ramus_readings, isi asset_weather
│   ├── fencewatch.go           Cek kapal masuk/keluar zona, lalu buat notifikasi.
│   │                             Tabel: asset_fence_state
│   ├── shipalerts.go           Ambil alarm kapal (SHIP_ALERTS_URL), cocokkan dengan nama kapal,
│   │                           alarm baru yang cukup parah jadi notifikasi.
│   │                             Tabel: ship_alerts
│   ├── assetrules.go           Daftar hal yang bisa dijadikan aturan kapal: kecepatan, offline,
│   │                           RPM, angin, gust, ombak.
│   ├── jsvalue.go              Konversi nilai dari JSON seperti cara JavaScript.
│   ├── ramus_test.go           Client dan ingest: pembagian hari, halaman, error.
│   ├── weather_test.go         Cuaca di kapal dibandingkan golden.
│   ├── fencewatch_test.go      Kalimat notifikasi zona.
│   ├── shipalerts_test.go      Pencocokan nama kapal dan aturan pengumuman alarm.
│   ├── alertreads_test.go      Pembacaan kapal dan posisi untuk alarm.
│   ├── e2e_test.go             Test alur penuh dengan RAMUS asli (RAMUS_E2E_DATABASE_URL).
│   └── testdata/weather_gold.json   Golden cuaca di kapal.
│
└── datalog/                    Isi halaman Data log.
    ├── types.go                Bentuk umum sumber data: entitas, kolom, baris, halaman.
    ├── ramus.go                Sumber "kapal": data sensor bertingkat diratakan jadi kolom tabel.
    ├── weather.go              Sumber "cuaca kota".
    ├── jsonjs.go               Baca JSON tanpa mengubah urutan kolomnya.
    ├── datalog_test.go         Hasil dibandingkan dengan versi TypeScript.
    ├── values_test.go          Data tidak berubah setelah bolak-balik lewat JSON.
    └── testdata/ts_gold.json   Golden dari versi TypeScript.
```

## 6. `internal/` — cuaca dan laut

```
internal/
├── openmeteo/                  Penghubung ke Open-Meteo.
│   ├── openmeteo.go            Panggil API cuaca dan pencarian kota, batasi jumlah request
│   │                           per menit, jeda dulu kalau ditolak (429).
│   └── openmeteo_test.go       Test batas request dan pembacaan jawaban.
│
├── collector/                  Cuaca per kota.
│   ├── collector.go            Ambil cuaca per jam tiap kota sesuai jadwal.
│   │                             Tabel: weather_readings, collection_runs
│   └── collector_test.go       Test kode cuaca.
│
├── field/                      Grid angin, ombak, dan tinggi laut untuk animasi peta.
│   ├── field.go                Ambil dan simpan cuaca per titik grid, sajikan per kotak peta.
│   │                           Data lama tetap disajikan sambil diperbarui.
│   │                             Tabel: field_points
│   ├── field_test.go           Kotak peta dibandingkan dengan versi TypeScript.
│   └── testdata/ts_gold.json   Golden dari versi TypeScript.
│
├── tides/                      Pasang surut.
│   ├── tides.go                Cari titik laut terdekat, ambil tinggi air per 15 menit,
│   │                           hitung jam pasang dan surut.
│   │                             Tabel: tide_series, tide_sea_points
│   ├── tides_test.go           Hasil dibandingkan dengan versi TypeScript.
│   └── testdata/ts_gold.json   Golden dari versi TypeScript.
│
└── tiles/                      Gambar peta laut.
    ├── tiles.go                Unduh gambar dari EMODnet, Seascape, OpenSeaMap, lalu simpan
    │                           di disk (TILE_CACHE_DIR) supaya tidak diunduh berulang.
    └── tiles_test.go           Test cache dan permintaan bersamaan.
```

## 7. `internal/` — peringatan dan notifikasi

```
internal/
├── cap/                        Peringatan cuaca resmi (format CAP).
│   ├── feeds.go                Daftar sumber: BMKG, GDACS (siklon), dan feed resmi tiap negara
│   │                           dari daftar WMO. Menyimpan pilihan negara di app_settings.
│   ├── ingest.go               Ambil sumber yang sudah waktunya, simpan peringatan baru,
│   │                           terapkan pembaruan dan pembatalan.
│   │                             Tabel: cap_alerts, cap_feeds, cap_seen_urls
│   ├── parse.go                Ubah peringatan CAP jadi data rapi, termasuk area di peta.
│   ├── xml.go                  Pembaca XML yang tahan terhadap file yang kurang rapi.
│   ├── parse_test.go           Test pembacaan RSS, Atom, GDACS, dan CAP.
│   └── testdata/               Contoh feed: alert.xml, atom.xml, gdacs.xml, rss.xml.
│
├── notify/                     Pembuat notifikasi.
│   ├── notify.go               Cek peringatan baru dan semua aturan (kota, zona, kapal) tiap
│   │                           10 menit. Kondisi yang sama tidak diumumkan berulang.
│   │                             Tabel: alert_rules, notifications, notify_seen
│   ├── format.go               Format angka, satuan, dan waktu di teks notifikasi.
│   ├── notify_test.go          Test teks dan aturan.
│   ├── store/
│   │   ├── store.go            Simpan notifikasi, tandai yang sudah diumumkan, dan pengaturan.
│   │   │                       Dipisah supaya bisa dipakai paket lain (zona, alarm kapal).
│   │   │                         Tabel: notifications, notify_seen, app_settings
│   │   └── store_test.go       Test pengaturan dan pemotongan teks.
│   └── testdata/ts_gold.json   Golden dari versi TypeScript.
│
└── alertsrc/                   Sumber data untuk Alerts.
    ├── alertsrc.go             Penentu: baca dari database (MODE=all) atau lewat Collector
    │                           (MODE=alerts).
    └── alertsrc_test.go        Test penentuannya.
```

## 8. `internal/` — zona dan pelabuhan

```
internal/
├── geofence/                   Zona di peta.
│   ├── geofence.go             Baca zona, lalu cek peringatan, kota, dan kapal di dalamnya.
│   │                             Tabel: geofences, cap_alerts, cap_feeds, locations, asset_fence_state
│   ├── store.go                Buat, ubah, hapus zona. Zona pelabuhan tidak dihapus,
│   │                           tapi dikembalikan ke layer Pelabuhan.
│   │                             Tabel: geofences, dan data terkait zona itu
│   └── geofence_test.go        Test bentuk zona dan isinya.
│
├── zone/                       Cuaca di dalam zona.
│   ├── zone.go                 Ambil titik cuaca di dalam zona dan cek apakah aturan terpenuhi,
│   │                           misalnya "ombak di zona ini lebih dari 2 m".
│   ├── zone_test.go            Test pemilihan titik dan pengecekan aturan.
│   └── testdata/ts_gold.json   Golden dari versi TypeScript.
│
└── ports/                      Impor pelabuhan Indonesia.
    ├── import.go               Proses impornya. Jalan otomatis kalau tabel pelabuhan kosong.
    │                             Tabel: ports, port_imports, wpi_ports, geofences
    ├── sources.go              Baca data mentah: GFW, UN/LOCODE, World Port Index.
    ├── match.go                Gabungkan titik yang berdekatan dan cocokkan nama pelabuhan
    │                           antar sumber.
    ├── js.go                   Konversi teks/angka seperti JavaScript, urutan kolom terjaga.
    ├── ports_test.go           Hasil dibandingkan dengan versi TypeScript.
    ├── data/                   Data bawaan, ikut masuk ke binary.
    │   ├── gfw-anchorages-idn-public.csv   Titik labuh kapal di Indonesia (Global Fishing Watch).
    │   └── unlocode-id.csv                 Kode pelabuhan Indonesia (UN/LOCODE).
    └── testdata/               ts_gold.json = golden; wpi-fixture.csv/.json = contoh data WPI.
```

## 9. `internal/` — ETA dan rute kapal

`eta` memakai dua pencari rute: `waterrouter` untuk jarak dekat (detail, hindari daratan) dan
`searoute` untuk jarak jauh (jalur pelayaran).

```
internal/
├── eta/                        Perencana rute.
│   ├── eta.go                  Pilih dan gabungkan dua pencari rute, perbaiki bagian yang kena
│   │                           daratan, haluskan, simpan hasilnya 30 menit.
│   ├── eta_test.go             Tiap tahap rute dibandingkan golden.
│   └── testdata/gen_real.mts   Pembuat golden dari kode TypeScript dengan peta asli.
│
├── etalearn/                   ETA belajar (Fase 4): kecepatan nyata per rute, kapal, dan cuaca,
│   │                           plus waktu antri di pelabuhan, dari voyage lama.
│   ├── etalearn.go             Hitungan tanpa database: kelas ombak/angin, jendela 30 menit,
│   │                           rangkum jadi tabel, tebak ETA dari level paling spesifik (Predict).
│   ├── load.go                 Baca tabel belajar dan voyage yang sedang jalan.
│   ├── train.go                Baca voyage lama dan bangun ulang tabel tiap malam.
│   ├── job.go                  Jadwal: simpan prediksi tiap ETA_LEARN_INTERVAL_MINUTES, nilai setelah tiba.
│   └── score.go                Nilai prediksi dengan jam tiba sebenarnya.
│                                 Tabel: collection.eta_speeds, port_waits, eta_predictions
│
├── waterrouter/                Rute jarak dekat (sampai sekitar 500 mil laut).
│   ├── waterrouter.go          Cari jalan terpendek di air (algoritma A*), hindari daratan dan
│   │                           perairan dangkal.
│   ├── tiles.go                Baca gambar kedalaman laut jadi data darat / air / kedalaman.
│   ├── waterrouter_test.go     Rute dibandingkan golden.
│   └── testdata/
│       ├── gen_synth.mts       Pembuat golden dengan peta laut buatan.
│       ├── sharp_dump.mts      Pembaca gambar versi JavaScript, sebagai pembanding.
│       ├── synth.json.gz       Golden rutenya.
│       └── synth/**/*.webp     Potongan peta laut buatan.
│
└── searoute/                   Rute jarak jauh lewat jalur pelayaran.
    ├── searoute.go             Pintu masuk: cari rute antara dua titik.
    ├── graph.go                Jaringan jalur laut dan pencari jalur terpendek (Dijkstra).
    ├── restrictions.go         Selat/terusan yang dilewati atau dilarang.
    ├── ports.go                Daftar pelabuhan dunia.
    ├── turf.go                 Rumus jarak, tiruan library Turf.js.
    ├── searoute_test.go        Rute dibandingkan dengan library JavaScript aslinya.
    ├── data/                   Data bawaan, ikut masuk ke binary.
    │   ├── marnet-20km.geojson     Peta jalur pelayaran dunia.
    │   ├── ports.json              Data pelabuhan dunia.
    │   └── LICENSE-searoute-ts     Lisensi data dan kode asalnya.
    └── testdata/               gen_golden.mjs = pembuat golden; golden.json = hasilnya.
```

## 10. `internal/` — jalur data antar service

Dipakai saat server dipecah (`MODE=backend`, `collector`, `alerts`). Alur membaca data:

```
Backend / Alerts → svcclient ──HTTP /read/...──▶ readapi → readstore → PostgreSQL
                   (penelepon)                  (penerima) (query SQL)
                                                └───── di Collector ─────┘
```

Dengan `MODE=all`, `readstore` dipanggil langsung tanpa HTTP.
Nama file di `readstore`, `readapi`, dan `svcclient` sengaja berpasangan. Tambah satu jenis data
berarti mengubah ketiganya.

```
internal/
├── collectapi/                 API internal Collector (port 8091).
│   ├── collectapi.go           Route untuk menyuruh Collector bekerja (/collect-all, /ramus/sync,
│   │                           /history, dll) dan memasang /read/.... Juga mengabari Alerts
│   │                           setelah data kapal baru masuk.
│   └── collectapi_test.go      Test route dan pemberitahuan ke Alerts.
│
├── alertapi/                   API internal Alerts (port 8092).
│   ├── alertapi.go             Route untuk menyuruh Alerts mengecek zona, peringatan, notifikasi,
│   │                           dan menerima kabar "data kapal baru masuk".
│   └── alertapi_test.go        Test route-nya.
│
├── readstore/                  Query SQL pembaca data milik Collector.
│   ├── store.go                Dasar: interface Reader, Store, dan penjalan query.
│   ├── assets.go               Daftar dan nama kapal.
│   ├── ramus.go                Posisi, sensor, jejak kapal, status pengambilan data.
│   ├── weather.go              Cuaca kota.
│   ├── datalog.go              Isi tabel Data log.
│   ├── eta.go                  Posisi dan kecepatan kapal, pelabuhan tujuan.
│   ├── ports.go                Daftar dan detail pelabuhan.
│   ├── stats.go                Kelengkapan data grid dan pasang surut.
│   ├── alerts.go               Data untuk aturan dan alarm (dipakai Alerts saja).
│   └── alerts_test.go          Test query puncak cuaca.
│
├── readapi/                    Sisi penerima: route GET /read/... di Collector.
│   ├── api.go                  Pemasang semua route, pembaca parameter, dan /read/assets.
│   ├── ramus.go                /read/ramus/...
│   ├── weather.go              /read/weather/... dan /read/collection-runs
│   ├── datalog.go              /read/datalog/...
│   ├── eta.go                  /read/eta/...
│   ├── ports.go                /read/ports...
│   ├── stats.go                /read/stats/...
│   ├── alerts.go               Route untuk Alerts: puncak cuaca, nilai sensor, posisi kapal.
│   ├── api_test.go             Test dasar dan parameter.
│   ├── ramus_test.go           Test route kapal.
│   ├── weather_test.go         Test route cuaca.
│   ├── datalog_test.go         Test route Data log.
│   ├── alerts_test.go          Test route untuk Alerts.
│   └── ports_eta_stats_test.go   Test route pelabuhan, ETA, dan statistik.
│
└── svcclient/                  Sisi penelepon: dipakai Backend dan Alerts.
    ├── svcclient.go            Dasar: kirim request, batas waktu, token internal, error.
    │                           Juga RequireToken, penolak request tanpa token.
    ├── read_assets.go          Minta daftar kapal.
    ├── read_ramus.go           Minta data kapal.
    ├── read_weather.go         Minta cuaca kota.
    ├── read_datalog.go         Minta isi Data log.
    ├── read_eta.go             Minta data untuk ETA.
    ├── read_ports.go           Minta data pelabuhan.
    ├── read_stats.go           Minta statistik.
    ├── read_alerts.go          Minta data untuk aturan dan alarm.
    ├── svcclient_test.go       Test token, batas waktu, dan error.
    ├── read_ramus_test.go      Test permintaan data kapal.
    ├── read_weather_test.go    Test permintaan cuaca.
    ├── read_datalog_test.go    Test permintaan Data log.
    ├── read_alerts_test.go     Test permintaan data alarm.
    └── read_ports_eta_stats_test.go   Test permintaan pelabuhan, ETA, dan statistik.
```

## 11. `deploy/`, `docs/`, `scripts/`

```
deploy/railway/                 Deploy ke Railway, satu file setting per service.
├── backend.toml                Setting Backend (punya alamat publik).
├── collector.toml              Setting Collector (jaringan internal saja).
└── alerts.toml                 Setting Alerts (jaringan internal saja).

docs/
├── codebase.md                 Penjelasan singkat codebase.
├── struktur-file.md            File ini.
├── rencana.md                  Rencana ke depan, versi simpel.
├── desain-data.md              Rancangan lengkap pengumpulan data.
├── timescale.md                Panduan pindah database ke TimescaleDB.
├── arsitektur.svg              Gambar arsitekturnya.
├── deploy.md                   Panduan deploy ke Railway.
└── sql/
    ├── roles.sql               Membuat user database terpisah per service. Dijalankan manual.
    ├── cek-fase2.sql           Cek kelengkapan dan kualitas posisi kapal. Hanya membaca.
    ├── cek-fase3.sql           Cek voyage, kunjungan, dan label. Hanya membaca.
    ├── cek-fase4.sql           Cek ETA belajar: tabel kecepatan, antri, prediksi, error. Hanya membaca.
    └── timescale-ramus-readings.sql   Kompresi ramus_readings. Dipakai oleh timescale.md.

scripts/
└── e2e-split.sh                Test menyeluruh: nyalakan ketiga service dengan RAMUS asli dan
                                database khusus test. Memakai kuota RAMUS.
```
