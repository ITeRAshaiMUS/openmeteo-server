# Mentari — penjelasan simpel: sekarang di mana, ke depan ke mana

_10 Des 2026 · ringkasan dari [mentari-data-collection-design.md](mentari-data-collection-design.md) dan [phase1-runbook.md](phase1-runbook.md)_

## 1. Project ini apa (1 kalimat)
Mentari = web peta kapal + cuaca. Kapal (dari RAMUS) kirim posisi/RPM/BBM, server ambil cuaca dari Open-Meteo,
lalu web nampilin kapal di peta + hitung ETA (kapan kapal sampai).

## 2. Masalah sekarang
Semua jalan di **1 program**: melayani web, narik data kapal, narik cuaca, ngecek alert — campur jadi satu.
ETA juga masih bodoh: `jarak ÷ kecepatan`. Gak peduli angin, ombak, antri di pelabuhan.

## 3. Tujuan akhir
ETA yang **belajar dari perjalanan lama**. Syaratnya: data perjalanan lama harus disimpan rapi dan lengkap.
Jadi project dipecah jadi 3 bagian:

| Bagian | Tugas | Analogi |
|---|---|---|
| **Collector** | Narik & simpan data (kapal, cuaca, pasang surut, pelabuhan) | Gudang |
| **Alerts** | Peringatan cuaca, alarm kapal, notifikasi | Satpam |
| **Backend** | Melayani web/user, cuma *baca* dari gudang | Kasir/etalase |

## 4. Peta jalan (5 fase)

| Fase | Isi singkat | Status |
|---|---|---|
| 1. Pisah | Pecah 1 program jadi 3 (collector, alerts, backend) | **Hampir selesai** ← kamu di sini |
| 2. Simpan rapi | Database TimescaleDB, data kapal disimpan selamanya + dibersihkan, mulai rekam AIS (kapal lain) | Belum |
| 3. Voyage | Otomatis potong data jadi "perjalanan" pelabuhan A → B, tiap titik diberi label "berapa menit lagi sampai" | Belum |
| 4. ETA belajar | Kecepatan rata-rata per rute + cuaca, tambah waktu antri pelabuhan | Belum |
| 5. Real-time + model | Data kapal tiap menit (MQTT), model ML, pindah ke server V5 Singapura | Belum |

## 5. Posisi sekarang (Fase 1, branch `phase1-split`)
Sudah jadi:
- 1 program bisa jalan 4 mode: `MODE=all` (seperti dulu), `backend`, `collector`, `alerts`.
- Backend tidak punya jadwal lagi; nyuruh collector/alerts lewat HTTP internal.
- Backend baca data cuaca/kapal hanya lewat **Read API** collector (`/read/...`), dijaga test `TestBackendReadsOnlyThroughReadAPI`.
- Token internal (`INTERNAL_TOKEN`) antar service.
- Data RAMUS tidak dihapus lagi (`RAMUS_RETENTION_DAYS=0`).
- Golden test 44 route: hasil sama persis antara mode lama dan mode pecah.

Belum:
- Deploy beneran 3 service (Dockerfile ada di repo `open-meteo-app`, belum di-setup 3 kali).
- Role database per service (`docs/sql/roles.sql`) belum dipasang.
- Alerts masih baca tabel collector langsung (harusnya lewat Read API).
- Repo terpisah — belum.

## 6. Langkah berikutnya (urut)
1. Merge `phase1-split` ke `main` setelah review.
2. Deploy 3 service (collector, alerts, backend) pakai image sama, beda `MODE`.
3. Pasang role DB dari `roles.sql`.
4. Pindahkan bacaan alerts ke Read API.
5. Baru mulai Fase 2 (TimescaleDB + tabel `positions` + AIS).

## Pertanyaan terbuka yang perlu dijawab bos/tim
- Full armada (~60 kapal) atau sebagian dulu?
- Open-Meteo gratis = non-komersial; perlu langganan berbayar?
- AIS gratis (aisstream.io) cukup di perairan Indonesia?

