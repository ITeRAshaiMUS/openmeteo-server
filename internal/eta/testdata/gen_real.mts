// How to regenerate (from a scratch dir, NOT inside this repo):
//   ln -s <open-meteo-app>/node_modules node_modules; echo '{"type":"module"}' > package.json
//   SRC=<open-meteo-app>/server/src
//   sed -e "s#\"\.\./db\.js\"#\"$SRC/db.ts\"#; s#\"\.\./http\.js\"#\"$SRC/http.ts\"#; s#\"\./waterRouter\.js\"#\"$SRC/ramus/waterRouter.ts\"#" \
//     $SRC/ramus/eta.ts > eta_exp.ts
//   echo 'export { planRoute, repairLegs, smoothRoute, followRoute, networkRoute, gridRoute, vertexAfter };' >> eta_exp.ts
//   mkdir tilecache; TILE_CACHE_DIR=$PWD/tilecache ./node_modules/.bin/tsx gen_real.mts real.json   (downloads tiles)
//   tsx ../../waterrouter/testdata/sharp_dump.mts tilecache/seascape-dem decoded
//   ETA_REAL_GOLDEN=$PWD/real.json ETA_REAL_TILES=$PWD/tilecache/seascape-dem go test ./internal/eta ./handlers
//   WATERROUTER_REAL_TILES=$PWD/tilecache/seascape-dem WATERROUTER_SHARP_DIR=$PWD/decoded go test ./internal/waterrouter
// End-to-end goldens from the original eta.ts / waterRouter.ts on real Seascape tiles
// (TILE_CACHE_DIR must point at a cache shared with the Go test). The pool is mocked.
import { writeFileSync } from "node:fs";
import express from "express";
const SRC = "/home/syaddad/github_repo/open-meteo-app/server/src";
const { pool } = await import(`${SRC}/db.ts`);
const { errorHandler } = await import(`${SRC}/http.ts`);
const wr = await import(`${SRC}/ramus/waterRouter.ts`);
const eta = await import("./eta_exp.ts");

type LL = [number, number];
const cases: { name: string; from: LL; to: LL; minDepth: number }[] = [
  { name: "jakarta-thousand-islands", from: [106.88, -6.05], to: [106.6, -5.75], minDepth: 0 },
  { name: "priok-to-merak", from: [106.90, -6.09], to: [105.99, -5.93], minDepth: 0 },
  { name: "surabaya-makassar", from: [112.73, -7.19], to: [119.40, -5.13], minDepth: 0 },
  { name: "surabaya-makassar-draft12", from: [112.73, -7.19], to: [119.40, -5.13], minDepth: 12 },
  { name: "jakarta-singapore", from: [106.88, -6.05], to: [103.85, 1.22], minDepth: 0 },
  { name: "jakarta-balikpapan", from: [106.88, -6.05], to: [116.80, -1.27], minDepth: 0 },
  { name: "singapore-kotakinabalu-draft10", from: [103.85, 1.22], to: [116.07, 5.98], minDepth: 10 },
];
const only = process.argv[3];
const out: any = { cases: [], http: [], ports: [], legs: [] };
for (const c of cases) {
  if (only && c.name !== only) continue;
  const t0 = Date.now();
  const p1 = await eta.planRoute(c.from, c.to, c.minDepth);
  const t1 = Date.now();
  const p2 = await eta.repairLegs(p1, c.minDepth);
  const p3 = await eta.smoothRoute(p2, c.minDepth);
  const p4 = await eta.repairLegs(p3, c.minDepth);
  const t2 = Date.now();
  const g = await wr.waterRoute(c.from, c.to, { minDepth: c.minDepth, pad: 0.35 });
  out.cases.push({ ...c, p1, p2, p3, p4, grid: g, ms: { plan: t1 - t0, total: t2 - t0 } });
  console.log(c.name, "plan", t1 - t0, "ms total", t2 - t0, "ms", p1.method, p1.path.length, p4.path.length);
}

// legBlocked samples
const legs: [LL, LL, number][] = [
  [[106.88, -6.05], [106.6, -5.75], 0],
  [[106.88, -6.05], [105.99, -5.93], 0],
  [[112.73, -7.19], [113.5, -6.9], 0],
  [[112.8, -7.0], [112.8, -6.5], 5],
  [[106.7, -5.9], [106.5, -5.6], 30],
];
for (const [a, b, d] of legs) out.legs.push({ a, b, minDepth: d, hit: await wr.legBlocked(a, b, d) });

// HTTP: router with the pool mocked.
const fixTime = new Date("2026-11-30T03:04:05.678Z");
let fixRow: any = null;
let localPorts: any[] = [];
const sqls: any[] = [];
(pool as any).query = async (sql: string, params: unknown[]) => {
  sqls.push({ sql, params });
  if (/FROM ramus_readings g/.test(sql)) return { rows: fixRow ? [fixRow] : [] };
  if (/FROM ports/.test(sql)) return { rows: localPorts };
  return { rows: [] };
};
const app = express();
app.use("/eta", eta.etaRouter);
app.use(errorHandler);
const server = app.listen(0);
const port = (server.address() as any).port;
const get = async (url: string) => {
  const r = await fetch(`http://127.0.0.1:${port}${url}`);
  return { status: r.status, body: await r.json() };
};
const httpCases: { url: string; fix: any }[] = [
  { url: "/eta?asset=A1&to=-5.75,106.6", fix: { time: fixTime, lat: -6.05, lon: 106.88, speed: 7.3, avg: 6.1, name: "Kapal A" } },
  { url: "/eta?asset=A1&to=-5.75,106.6&speed=12.34", fix: { time: fixTime, lat: -6.06, lon: 106.87, speed: 0.2, avg: 6.1, name: "Kapal A" } },
  { url: "/eta?asset=A2&to=-5.93,105.99&draft=0", fix: { time: fixTime, lat: -6.09, lon: 106.90, speed: null, avg: 0.3, name: "A2" } },
  { url: "/eta?asset=A3&to=-5.13,119.40&draft=12", fix: { time: fixTime, lat: -7.19, lon: 112.73, speed: null, avg: 9.87, name: "Kapal C" } },
  { url: "/eta?asset=A4&to=1.22,103.85", fix: { time: fixTime, lat: -6.05, lon: 106.88, speed: 11, avg: null, name: "A4" } },
  { url: "/eta?asset=A5&to=1.22,103.85&fresh=1", fix: { time: fixTime, lat: -6.05, lon: 106.88, speed: 11, avg: null, name: "A5" } },
  { url: "/eta?asset=A7&to=-1.27,116.80&speed=9", fix: { time: fixTime, lat: -6.05, lon: 106.88, speed: 11, avg: null, name: "A7" } },
  { url: "/eta?asset=&to=1,2", fix: null },
  { url: "/eta?asset=A1&to=91,2", fix: null },
  { url: "/eta?asset=A1&to=abc", fix: null },
  { url: "/eta?asset=A1&to=,106", fix: null },
  { url: "/eta?asset=A9&to=-5,106", fix: null },
  { url: "/eta?asset=A6&to=40.0,-100.0", fix: { time: fixTime, lat: -6.05, lon: 106.88, speed: 11, avg: null, name: "A6" } },
];
for (const h of httpCases) {
  if (only) break;
  fixRow = h.fix;
  const r = await get(h.url);
  delete r.body.routeCalculatedAt;
  out.http.push({ url: h.url, fix: h.fix && { ...h.fix, time: h.fix.time.toISOString() }, ...r });
  console.log(h.url, r.status, r.body.distanceNm ?? r.body.error);
}
// The cached route followed from a moved position (same key, inside 3 nm).
if (!only) {
  fixRow = { time: fixTime, lat: -5.98, lon: 106.80, speed: 7.3, avg: 6.1, name: "Kapal A" };
  const r = await get("/eta?asset=A1&to=-5.75,106.6");
  delete r.body.routeCalculatedAt;
  out.follow = { fix: { ...fixRow, time: fixTime.toISOString() }, ...r };
}

const portQs: [string, any[]][] = [
  ["", []], ["a", []], ["sura", [{ name: "Surabaya", category: "port", lat: -7.2, lon: 112.73, locode: "IDSUB" }]],
  ["jak", []], ["ID", []], ["sing", []], ["port", [{ name: "Anchorage X", category: "anchorage", lat: -6, lon: 106, locode: null }]],
  ["  Makas  ", []], ["xx", []], ["new", []], ["sa", []], ["ña", []],
];
for (const [q, rows] of portQs) {
  if (only) break;
  localPorts = rows;
  sqls.length = 0;
  const r = await get(`/eta/ports?q=${encodeURIComponent(q)}`);
  out.ports.push({ q, local: rows, ...r, params: sqls.map((s) => s.params) });
}
server.close();
writeFileSync(process.argv[2], JSON.stringify(out));
process.exit(0);
