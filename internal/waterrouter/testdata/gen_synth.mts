// How to regenerate (from a scratch dir, NOT inside this repo):
//   ln -s <open-meteo-app>/node_modules node_modules; echo '{"type":"module"}' > package.json
//   SRC=<open-meteo-app>/server/src
//   sed -e "s#\"\.\./db\.js\"#\"$SRC/db.ts\"#; s#\"\.\./http\.js\"#\"$SRC/http.ts\"#; s#\"\./waterRouter\.js\"#\"$SRC/ramus/waterRouter.ts\"#" \
//     $SRC/ramus/eta.ts > eta_exp.ts
//   echo 'export { planRoute, repairLegs, smoothRoute, followRoute, networkRoute, gridRoute, vertexAfter };' >> eta_exp.ts
//   mkdir synthcache; TILE_CACHE_DIR=$PWD/synthcache ./node_modules/.bin/tsx gen_synth.mts synth.json
//   → copy synthcache/seascape-dem to testdata/synth and gzip synth.json to testdata/synth.json.gz
// Goldens on a synthetic depth world: fetch is mocked to serve generated terrarium WebP tiles; the
// TS tile cache (TILE_CACHE_DIR) ends up holding exactly the tiles the TS asked for, which the Go test
// then serves. Also terrarium and Math.hypot tables.
import { writeFileSync } from "node:fs";
import sharp from "sharp";
const SRC = "/home/syaddad/github_repo/open-meteo-app/server/src";
const wr = await import(`${SRC}/ramus/waterRouter.ts`);
const eta = await import("./eta_exp.ts");

const TILE = 512;
const pxToLon = (px: number, z: number) => (px / (TILE * 2 ** z)) * 360 - 180;
const pxToLat = (py: number, z: number) => (Math.atan(Math.sinh(Math.PI * (1 - (2 * py) / (TILE * 2 ** z)))) * 180) / Math.PI;

const islands: [number, number, number][] = [
  [106.1, -5.85, 0.02], [106.15, -5.88, 0.015], [106.25, -5.83, 0.03], [106.3, -5.9, 0.01], [106.2, -5.95, 0.025],
  [106.33, -5.8, 0.012], [106.357, -5.8, 0.012],
];
function elevation(lon: number, lat: number): number {
  // lake inside the land
  if (Math.hypot(lon - 106.08, lat + 5.65) < 0.01) return -8;
  // river channel into the land
  if (lat > -5.73 && lat < -5.66 && Math.abs(lon - 106.2) < 0.0025) return -2;
  if (lat > -5.72 + 0.01 * Math.sin(lon * 200)) return 25;
  for (const [x, y, r] of islands) {
    const d = Math.hypot(lon - x, lat - y);
    if (d < r) return 12;
    if (d < r * 1.15) return 1;
  }
  if (lon > 106.05 && lon < 106.12 && lat > -5.97 && lat < -5.92) return -4;
  if (lon > 106.3 && lon < 106.35 && lat > -5.98 && lat < -5.95) return 0;
  if (lat > -5.78) return -9;
  return lat > -5.85 ? -20.5 : -150;
}
async function makeTile(z: number, x: number, y: number): Promise<Buffer> {
  const raw = Buffer.alloc(TILE * TILE * 3);
  for (let r = 0; r < TILE; r++) {
    const lat = pxToLat(y * TILE + r + 0.5, z);
    for (let c = 0; c < TILE; c++) {
      const lon = pxToLon(x * TILE + c + 0.5, z);
      const v = elevation(lon, lat) + 32768;
      const R = Math.floor(v / 256), G = Math.floor(v) % 256, B = Math.floor((v - Math.floor(v)) * 256);
      const p = (r * TILE + c) * 3;
      raw[p] = R; raw[p + 1] = G; raw[p + 2] = B;
    }
  }
  return sharp(raw, { raw: { width: TILE, height: TILE, channels: 3 } }).webp({ lossless: true }).toBuffer();
}
(globalThis as any).fetch = async (url: string) => {
  const m = /\/(\d+)\/(\d+)\/(\d+)\.webp$/.exec(String(url));
  if (!m) return new Response("", { status: 500 });
  const [z, x, y] = m.slice(1).map(Number);
  // a hole in the data: "no tile" at one z9 tile far away, to cover missing tiles
  if (z === 9 && x === 410 && y === 263) return new Response(null, { status: 404 });
  return new Response(await makeTile(z, x, y), { status: 200 });
};

type LL = [number, number];
const routes: { from: LL; to: LL; minDepth: number; pad: number }[] = [
  { from: [106.02, -5.8], to: [106.38, -5.92], minDepth: 0, pad: 0.35 },
  { from: [106.02, -5.8], to: [106.38, -5.92], minDepth: 6, pad: 0.35 },
  { from: [106.25, -5.83], to: [106.05, -5.95], minDepth: 0, pad: 0.35 },
  { from: [106.1, -5.78], to: [106.2, -5.70], minDepth: 0, pad: 0.35 },
  { from: [106.1, -5.78], to: [106.2, -5.70], minDepth: 5, pad: 1 },
  { from: [106.1, -5.78], to: [106.08, -5.65], minDepth: 0, pad: 0.35 },
  { from: [106.34, -5.83], to: [106.345, -5.77], minDepth: 0, pad: 0.35 },
  { from: [106.2, -5.9], to: [106.2, -5.9], minDepth: 0, pad: 0.35 },
  { from: [179.9, -5.9], to: [-179.9, -5.9], minDepth: 0, pad: 0.35 },
  { from: [106.08, -5.65], to: [106.3, -5.85], minDepth: 0, pad: 0.35 },
  { from: [106.3, -5.97], to: [106.36, -5.96], minDepth: 0, pad: 0.35 },
];
const out: any = { routes: [], legs: [], plans: [], terrarium: [], hypot: [] };
for (const r of routes) {
  out.routes.push({ ...r, result: await wr.waterRoute(r.from, r.to, { minDepth: r.minDepth, pad: r.pad }) });
}
const legs: [LL, LL, number, number?][] = [
  [[106.02, -5.8], [106.38, -5.92], 0],
  [[106.02, -5.8], [106.38, -5.92], 30],
  [[106.0, -5.95], [106.2, -5.95], 0],
  [[106.0, -5.945], [106.15, -5.94], 5],
  [[106.0, -5.945], [106.15, -5.94], 3],
  [[106.32, -5.96], [106.36, -5.965], 50],
  [[106.2, -5.69], [106.2, -5.75], 0],
  [[106.2, -5.69], [106.2, -5.75], 3],
  [[106.1, -5.85], [106.1, -5.85], 0],
  [[106.02, -5.8], [106.38, -5.92], 0, 11],
  [[106.02, -5.8], [106.38, -5.92], 0, 8],
  [[105.0, -6.5], [106.2, -5.86], 0, 9],
];
for (const [a, b, d, z] of legs) out.legs.push({ a, b, minDepth: d, z: z ?? 9, hit: await wr.legBlocked(a, b, d, z) });

// eta.ts stages on the synthetic world (grid-only distances; the network is offline searoute).
const plans: [LL, LL, number][] = [
  [[106.02, -5.8], [106.38, -5.92], 0],
  [[106.25, -5.83], [106.05, -5.95], 0],
  [[106.1, -5.78], [106.2, -5.70], 4],
  [[106.34, -5.83], [106.345, -5.77], 0],
];
for (const [from, to, minDepth] of plans) {
  const p1 = await eta.planRoute(from, to, minDepth);
  const p2 = await eta.repairLegs(p1, minDepth);
  const p3 = await eta.smoothRoute(p2, minDepth);
  const p4 = await eta.repairLegs(p3, minDepth);
  out.plans.push({ from, to, minDepth, p1, p2, p3, p4 });
}
// Hand-made plans through repair/smooth (network-method legs crossing the islands, follow).
const hand: any = { path: [[106.02, -5.8], [106.25, -5.83], [106.3, -5.9], [106.38, -5.92]], approach: [], passages: ["x"], method: "network", detailMeters: null };
const h2 = await eta.repairLegs(hand, 0);
const h3 = await eta.smoothRoute(h2, 0);
out.hand = { plan: hand, repaired: h2, smoothed: h3 };
const cached = { plan: { ...h3, approach: [[[106.0, -5.79], [106.02, -5.8]], [[106.38, -5.92], [106.39, -5.93]]] }, at: 0, from: [106.0, -5.79] as LL };
const follows: LL[] = [[106.0, -5.79], [106.01, -5.795], [106.1, -5.81], [106.2, -5.86], [106.37, -5.91], [106.2, -5.5], [106.02, -5.8]];
out.follow = { cached, cases: follows.map((pos) => ({ pos, plan: eta.followRoute(cached as any, pos) })) };

// terrarium decode table and Math.hypot
for (const r of [0, 1, 126, 127, 128, 129, 255]) for (let g = 0; g < 256; g++) for (const b of [0, 1, 2, 127, 128, 129, 254, 255]) {
  const v = r * 256 + g + b / 256 - 32768;
  out.terrarium.push([r, g, b, v >= 1.5 ? 2 : v >= 0.5 ? 1 : v > -0.01 ? 0 : Math.max(-127, Math.min(-1, Math.round(v)))]);
}
let seed = 4242;
const rnd = () => ((seed = (seed * 1103515245 + 12345) % 2147483648) / 2147483648);
for (let i = 0; i < 4000; i++) {
  const a = i < 2000 ? Math.floor(rnd() * 801) - 400 : (rnd() - 0.5) * 3000;
  const b = i < 2000 ? Math.floor(rnd() * 801) - 400 : (rnd() - 0.5) * 3000;
  out.hypot.push([a, b, Math.hypot(a, b)]);
}
writeFileSync(process.argv[2], JSON.stringify(out));
console.log("routes", out.routes.map((r: any) => r.result ? `${r.result.zoom}:${r.result.path.length}/${r.result.approach.length}` : "null").join(" "));
console.log("legs", out.legs.map((l: any) => (l.hit ? "hit" : "-")).join(" "));
console.log("plans", out.plans.map((p: any) => `${p.p1.method}:${p.p1.path.length}->${p.p4.path.length}${p.p4.warning ? "!" : ""}`).join(" "));
console.log("hand", h2.path.length, h3.path.length, h2.method, h2.warning, "follow", out.follow.cases.map((c: any) => (c.plan ? c.plan.path.length : "null")).join(" "));
process.exit(0);
