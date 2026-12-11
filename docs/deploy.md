# Deploy Mentari ke Railway (Phase 1: backend, collector, alerts)

Satu image (`Dockerfile` di root repo) untuk ketiga service; `MODE` yang menentukan apa yang jalan. Penjelasan codebase: [codebase.md](codebase.md).

| Service                                 | MODE        | Config-as-code                  | Domain publik | Listen                                  |
| --------------------------------------- | ----------- | ------------------------------- | ------------- | --------------------------------------- |
| `backend` (service prod yang sudah ada) | `backend`   | `deploy/railway/backend.toml`   | ya            | `PORT`                                  |
| `collector`                             | `collector` | `deploy/railway/collector.toml` | **tidak**     | `PORT` (fallback dari `COLLECTOR_PORT`) |
| `alerts`                                | `alerts`    | `deploy/railway/alerts.toml`    | **tidak**     | `PORT` (fallback dari `ALERTS_PORT`)    |

Path config-as-code diisi per service di dashboard: _Service → Settings → Config-as-code → Railway config file_ (mis. `/deploy/railway/collector.toml`). Ketiganya: builder `DOCKERFILE`, healthcheck `GET /health` (timeout 120 s), restart `ON_FAILURE`. Collector dan alerts hanya membuka `/health` tanpa token; semua route lain butuh `Authorization: Bearer $INTERNAL_TOKEN`.

## Image

- Stage `go`: `server` dan `ports-import` (CGO off, statis). Data port/searoute sudah `go:embed`, jadi tidak ada file data lain di runtime.
- Stage `client`: web client dari repo `open-meteo-app` (workspace `client`, `npm ci` + `npm run build -w client`). Sumber default: `git fetch` `CLIENT_REPO` (default `https://github.com/DEsiege/open-meteo-app.git`) pada `CLIENT_REF` (default `master`; branch, tag, atau SHA commit). Repo ini **private**: set variable `CLIENT_GIT_TOKEN` (GitHub fine-grained PAT, read-only _Contents_ untuk repo itu) di ketiga service. Dockerfile memakai build secret `CLIENT_GIT_TOKEN` bila builder mendukung, kalau tidak build arg dengan nama sama; token hanya ada di stage fetch, tidak di image akhir.
- `RAILWAY_GIT_COMMIT_SHA` membuat client di-fetch ulang tiap deploy (tidak diambil dari cache). Perubahan di repo client saja **tidak** memicu deploy: redeploy manual, atau pin `CLIENT_REF` ke SHA dan ubah nilainya.
- Runtime: `alpine` + `ca-certificates` + `tzdata`, user non-root `mentari` (uid 10001), `WORKDIR /app`, `CLIENT_DIST=/app/client/dist`, `TILE_CACHE_DIR=/app/tile-cache` (ephemeral; kalau dipasang volume, Railway me-mount sebagai root, jadi tambahkan `RAILWAY_RUN_UID=0`).
- Docker `HEALTHCHECK` memanggil `/app/healthcheck` (memilih port sesuai `MODE`), untuk `docker run` lokal; Railway memakai `healthcheckPath` sendiri.

Build lokal:

```sh
docker build --secret id=CLIENT_GIT_TOKEN,env=GH_TOKEN -t mentari .            # client dari GitHub
docker build --build-context client-local=../open-meteo-app \
  --build-arg CLIENT_SRC=client-local -t mentari .                              # client dari checkout lokal
docker build --target go -t mentari-go .                                        # hanya Go (tanpa BuildKit pun jalan)
```

`--secret`, `--build-context` dan `RUN --mount` butuh BuildKit (`docker buildx`).

## Variables per service

Shared variable (Project Settings → Shared Variables), dibuat sekali:

```sh
openssl rand -hex 32        # → INTERNAL_TOKEN
```

**Semua service**

| Variable           | Nilai                                                                                     |
| ------------------ | ----------------------------------------------------------------------------------------- |
| `DATABASE_URL`     | `${{Postgres.DATABASE_URL}}` (prod: sama dengan nilai yang sekarang dipakai service prod) |
| `INTERNAL_TOKEN`   | `${{shared.INTERNAL_TOKEN}}`                                                              |
| `CLIENT_GIT_TOKEN` | PAT read-only repo client (atau shared variable)                                          |
| `CLIENT_REF`       | opsional, default `master`                                                                |

**backend**

| Variable          | Nilai                                                              |
| ----------------- | ------------------------------------------------------------------ |
| `MODE`            | `backend`                                                          |
| `PORT`            | `4000`                                                             |
| `COLLECTOR_URL`   | `http://${{collector.RAILWAY_PRIVATE_DOMAIN}}:${{collector.PORT}}` |
| `ALERTS_URL`      | `http://${{alerts.RAILWAY_PRIVATE_DOMAIN}}:${{alerts.PORT}}`       |
| `CLIENT_ORIGIN`   | URL publik web, mis. `https://<domain-backend>`                    |
| `TILE_USER_AGENT` | opsional                                                           |

Tidak perlu `RAMUS_API_TOKEN` di backend. Hapus variable scheduler lama (RAMUS__, CAP__, SHIP_ALERTS_*) dari backend setelah cutover stabil; selama `MODE=backend` variable itu tidak dipakai, jadi aman disimpan untuk rollback.

**collector**

| Variable                                                                        | Nilai                                                                                 |
| ------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------- |
| `MODE`                                                                          | `collector`                                                                           |
| `PORT`                                                                          | `8091` (eksplisit, supaya `${{collector.PORT}}` bisa di-resolve)                      |
| `ALERTS_URL`                                                                    | `http://${{alerts.RAILWAY_PRIVATE_DOMAIN}}:${{alerts.PORT}}` (webhook ramus-ingested) |
| `RAMUS_API_TOKEN`, `RAMUS_*`                                                    | salin dari service prod sekarang                                                      |
| `COLLECT_INTERVAL_MINUTES`, `FIELD_COLLECT_INTERVAL_MINUTES`, `ASSET_WEATHER_*` | opsional, salin bila di-set di prod                                                   |
| `ETA_LEARN_INTERVAL_MINUTES`                                                    | opsional, default `10`: ETA belajar disimpan dan dinilai tiap N menit; `0` = mati     |

**alerts**

| Variable                 | Nilai                                                                                                              |
| ------------------------ | ------------------------------------------------------------------------------------------------------------------ |
| `MODE`                   | `alerts`                                                                                                           |
| `PORT`                   | `8092`                                                                                                             |
| `COLLECTOR_URL`          | `http://${{collector.RAILWAY_PRIVATE_DOMAIN}}:${{collector.PORT}}` (alerts nanti membaca lewat Read API collector) |
| `CAP_*`, `SHIP_ALERTS_*` | salin dari service prod sekarang                                                                                   |

Collector dan alerts: **jangan** generate domain publik, dan tetap 1 replica (scheduler jalan di setiap replica). Saat redeploy, Railway menjalankan deployment lama dan baru bersamaan sampai healthcheck lolos, jadi scheduler bisa tumpang tindih sebentar (run pertama scheduler baru biasanya tertunda, tapi perhatikan log saat redeploy).

## Staging dulu

1. Buat environment `staging` dengan duplikasi production (service + variables; Postgres staging = database baru/kosong).
2. Di staging: buat service `collector` dan `alerts` dari repo/branch yang sama, isi config-as-code path dan variables di atas; ubah service backend ke `MODE=backend` + `COLLECTOR_URL`/`ALERTS_URL`/`INTERNAL_TOKEN`.
3. Jalankan verifikasi (lihat langkah 3 cutover). Untuk data RAMUS nyata di staging pakai `RAMUS_API_TOKEN` yang sama (perhatikan kuota API) atau biarkan kosong.

## Cutover production (urutan ini)

0. **Persiapan** (belum ada efek): buat shared variable `INTERNAL_TOKEN`; buat service `collector` dan `alerts` _tanpa_ deploy (service kosong), isi semua variable-nya, supaya referensi `${{collector.*}}`/`${{alerts.*}}` di backend bisa di-resolve.
1. **Backend → `MODE=backend`.** Di service prod: set `MODE=backend`, `COLLECTOR_URL`, `ALERTS_URL`, `INTERNAL_TOKEN`, config-as-code `deploy/railway/backend.toml`, lalu deploy. Scheduler di prod berhenti. Sampai collector hidup, route yang membaca data koleksi (peta, readings, RAMUS) menjawab 502, jadi lanjutkan langsung ke langkah 2.
2. **Deploy collector, lalu alerts.** Hubungkan repo/branch, deploy `collector`, tunggu healthy, lalu `alerts`. Jeda beberapa menit aman: cursor RAMUS melakukan backfill dari posisi terakhir.
3. **Verifikasi**
   - `/health` di ketiganya hijau (status deployment di dashboard; backend juga `curl https://<domain-backend>/health`).
   - `curl https://<domain-backend>/api/ramus/status` → `enabled: true`, `usage` terisi (state berasal dari collector).
   - Log collector: run RAMUS (`railway logs --service collector`).
   - Log alerts: menerima webhook `ramus-ingested` setelah run RAMUS.
   - `curl -X POST https://<domain-backend>/api/notifications/check` → `{"created": n}`.

**Rollback:** set service prod kembali ke `MODE=all` (variable lain tetap), redeploy; lalu stop/hapus deployment `collector` dan `alerts` supaya scheduler tidak jalan dua kali.

`docs/sql/roles.sql` (role DB terpisah per service, `MIGRATE=false`) adalah langkah **terpisah sesudah** cutover stabil; belum dipakai di sini.

## Perintah Railway CLI (dijalankan oleh user, copy-paste)

Nama service di bawah: `backend` = nama service prod yang sekarang; sesuaikan. Cek `railway <cmd> --help` untuk versi CLI Anda.

```sh
railway login
railway link                                    # pilih project Mentari

# --- staging ---
railway environment new staging --duplicate production
railway environment staging

# --- service baru (kosong, belum deploy) ---
railway add --service collector
railway add --service alerts

railway variables --service collector --skip-deploys \
  --set 'MODE=collector' --set 'PORT=8091' \
  --set 'DATABASE_URL=${{Postgres.DATABASE_URL}}' \
  --set 'INTERNAL_TOKEN=${{shared.INTERNAL_TOKEN}}' \
  --set 'ALERTS_URL=http://${{alerts.RAILWAY_PRIVATE_DOMAIN}}:${{alerts.PORT}}' \
  --set 'RAMUS_API_TOKEN=<salin dari prod>' \
  --set 'CLIENT_GIT_TOKEN=<pat>'

railway variables --service alerts --skip-deploys \
  --set 'MODE=alerts' --set 'PORT=8092' \
  --set 'DATABASE_URL=${{Postgres.DATABASE_URL}}' \
  --set 'INTERNAL_TOKEN=${{shared.INTERNAL_TOKEN}}' \
  --set 'COLLECTOR_URL=http://${{collector.RAILWAY_PRIVATE_DOMAIN}}:${{collector.PORT}}' \
  --set 'CLIENT_GIT_TOKEN=<pat>'
  # + CAP_* / SHIP_ALERTS_* dari prod

# --- langkah 1: backend ---
railway variables --service backend \
  --set 'MODE=backend' --set 'PORT=4000' \
  --set 'INTERNAL_TOKEN=${{shared.INTERNAL_TOKEN}}' \
  --set 'COLLECTOR_URL=http://${{collector.RAILWAY_PRIVATE_DOMAIN}}:${{collector.PORT}}' \
  --set 'ALERTS_URL=http://${{alerts.RAILWAY_PRIVATE_DOMAIN}}:${{alerts.PORT}}' \
  --set 'CLIENT_GIT_TOKEN=<pat>'

# --- langkah 2: hubungkan repo di dashboard (Settings → Source) + config-as-code path, atau:
railway up --service collector --detach         # upload direktori lokal (alternatif tanpa GitHub)
railway up --service alerts --detach

# --- langkah 3: verifikasi ---
railway logs --service collector
railway logs --service alerts
railway logs --service backend

# --- rollback ---
railway variables --service backend --set 'MODE=all'
railway down --service collector
railway down --service alerts
```

`--set` dengan `${{...}}` harus di dalam tanda kutip tunggal supaya shell tidak mengekspansinya. Shared variable `INTERNAL_TOKEN` dan config-as-code path dibuat lewat dashboard.
