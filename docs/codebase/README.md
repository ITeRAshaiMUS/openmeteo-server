# Codebase ini buat apa?

Ini **server (backend) Mentari**, ditulis pakai Go. Mentari adalah web peta yang menampilkan kapal dan cuaca.

Server ini mengerjakan 4 hal:

1. **Mengambil data** kapal dan cuaca dari luar, otomatis sesuai jadwal.
2. **Menyimpan** data itu ke PostgreSQL.
3. **Memberi peringatan**, misalnya cuaca buruk, alarm kapal, atau kapal masuk/keluar zona.
4. **Melayani web**: web minta data, server menjawab dalam JSON.

Tampilan webnya **tidak ada di sini**. Itu di repo lain, `open-meteo-app`.

## Cara kerjanya

```
 RAMUS (data kapal) ───┐
 Open-Meteo (cuaca) ───┴─▶ COLLECTOR ──simpan──▶ PostgreSQL ──▶ BACKEND ──▶ web / browser
                                                     ▲
 BMKG dll (peringatan) ┐                             │
 Alarm kapal ──────────┴─▶ ALERTS ──────simpan───────┘
```

| Bagian | Tugas | Ibaratnya | Port |
|---|---|---|---|
| **Collector** | Ambil dan simpan data kapal, cuaca, pasang surut, pelabuhan | Gudang | 8091 |
| **Alerts** | Cek bahaya, bikin notifikasi | Satpam | 8092 |
| **Backend** | Melayani web | Kasir | 4000 |

Ketiganya **satu program yang sama**. Yang dijalankan dipilih lewat variabel `MODE`:

- `MODE=all` (default): semua jalan sekaligus di port 4000. Untuk di laptop, cukup ini.
- `MODE=collector`, `alerts`, atau `backend`: jalan sendiri-sendiri. Dalam mode ini, backend dan alerts tidak membaca tabel data kapal/cuaca langsung, tapi minta ke collector lewat HTTP (`/read/...`).

## Contoh: kapal muncul di peta

1. Tiap 10 menit, server mengambil posisi kapal dari RAMUS. → `internal/ramus/ingest.go`
2. Posisi disimpan ke tabel `ramus_readings`.
3. Server mengecek apakah kapal masuk/keluar zona. Kalau iya, muncul notifikasi. → `internal/ramus/fencewatch.go`
4. Orang membuka peta, web memanggil `GET /api/ramus/assets`. → `handlers/ramus.go`
5. Server membaca database dan mengirim posisi kapal. → `internal/readstore/ramus.go`

## Isi folder

```
openmeteo-server/
├── main.go                 Titik awal program
├── internal/               Logika utamanya, satu folder satu urusan
│   └── app/app.go          Menyalakan semuanya. MULAI BACA KODE DARI SINI
├── handlers/               Alamat API yang dipanggil web
│   └── db.go               Skema database (semua tabel)
├── cmd/                    Program kecil tambahan, misalnya import pelabuhan
├── scripts/                Script test menyeluruh
├── deploy/, Dockerfile     Untuk deploy
└── docs/                   Dokumentasi
```

Penjelasan **tiap file** ada di [struktur-file.md](struktur-file.md).

## Mau ubah sesuatu, buka file mana?

| Mau ubah | API di `handlers/` | Logika di `internal/` |
|---|---|---|
| Data kapal | `ramus.go` | `ramus/` |
| Cuaca kota | `locations.go` | `collector/`, `openmeteo/` |
| Angin, ombak, pasang surut di peta | `field.go` | `field/`, `tides/` |
| ETA (perkiraan tiba) | `eta.go` | `eta/`, `searoute/`, `waterrouter/` |
| Peringatan cuaca resmi | `alerts.go` | `cap/` |
| Alarm kapal | `shipalerts.go` | `ramus/shipalerts.go` |
| Notifikasi dan aturannya | `notifications.go` | `notify/` |
| Zona di peta | `geofences.go` | `geofence/`, `zone/` |
| Pelabuhan | `ports.go` | `ports/` |
| Tabel database | `db.go` | - |
| Setting / `.env` | - | `config/config.go` |

Query baca data kapal/cuaca dikumpulkan di `internal/readstore/`.

## Cara menjalankan

Butuh Go (versinya ada di `go.mod`) dan PostgreSQL yang sudah jalan, dengan database kosong bernama `open_meteo`.

```sh
cp -n .env.example .env             # -n: tidak menimpa .env yang sudah ada
go run .                            # tabel dibuat otomatis
curl localhost:4000/health          # harus menjawab {"ok":true}
go test ./...                       # menjalankan test
```

Sesuaikan `DATABASE_URL` di `.env`. Tanpa `RAMUS_API_TOKEN`, server tetap jalan, tapi data kapal baru tidak masuk.

## Arti istilah

- **RAMUS**: sistem asal data kapal (posisi, mesin, BBM).
- **Asset**: kapal.
- **Open-Meteo**: penyedia data cuaca gratis.
- **CAP**: format standar peringatan cuaca, dipakai BMKG dll.
- **Geofence / zona**: area yang digambar di peta.
- **ETA**: perkiraan waktu kapal tiba.

## Mau lebih detail?

- [Rencana ke depan, versi simpel](../plan/README-simple.md) (bagian "Belum" di sana sebagian sudah usang)
- [Detail teknis collector / alerts / backend](../plan/phase1-runbook.md)
- [Cara deploy ke Railway](../../deploy/railway/README.md)
