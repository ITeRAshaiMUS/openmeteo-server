// Generates golden.json for the Go port of searoute-ts (internal/searoute).
//
// Run from the open-meteo-app checkout so searoute-ts resolves from its node_modules:
//
//   cd ../open-meteo-app && node ../openmeteo-server/internal/searoute/testdata/gen_golden.mjs
//
// Every case uses the options server/src/ramus/eta.ts passes to seaRoute (marnet-20km network,
// nauticalmiles, returnPassages, maxSnapDistanceKm 250, default arctic restrictions), plus a few
// with explicit extra restrictions to exercise the bbox-blocking path.
import { createRequire } from "node:module";
import { writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const require = createRequire(join(process.cwd(), "noop.js"));
const pkgDir = dirname(require.resolve("searoute-ts/package.json"));
const pkg = require("searoute-ts/package.json");
const lib = await import(pathToFileURL(join(pkgDir, "dist/esm/index.js")).href);
const marnet20 = await import(pathToFileURL(join(pkgDir, "dist/esm/marnet/marnet-20km.js")).href);
const { seaRoute, NoRouteError, SnapFailedError } = lib;
const NETWORK = marnet20.default ?? Object.values(marnet20)[0];

/** @type {{name: string, from: [number, number], to: [number, number], restrictions?: string[]}[]} */
const cases = [
  { name: "jakarta-singapore", from: [106.83, -6.1], to: [103.85, 1.26] },
  { name: "surabaya-makassar", from: [112.73, -7.2], to: [119.4, -5.13] },
  { name: "singapore-rotterdam", from: [103.85, 1.26], to: [4.0, 51.95] },
  { name: "newyork-losangeles", from: [-74.0, 40.5], to: [-118.27, 33.7] },
  { name: "rotterdam-yokohama", from: [4.0, 51.95], to: [139.65, 35.45] },
  { name: "dubai-mumbai", from: [55.27, 25.25], to: [72.8, 18.9] },
  { name: "odessa-piraeus", from: [30.75, 46.48], to: [23.6, 37.94] },
  { name: "hamburg-gdansk", from: [9.9, 53.55], to: [18.65, 54.4] },
  { name: "capetown-buenosaires", from: [18.42, -33.9], to: [-58.37, -34.6] },
  { name: "balikpapan-sorong", from: [116.8, -1.27], to: [131.25, -0.88] },
  { name: "belawan-batam", from: [98.7, 3.8], to: [104.0, 1.15] },
  { name: "suva-apia", from: [178.44, -18.14], to: [-171.76, -13.83] },
  { name: "tokyo-vancouver", from: [139.8, 35.6], to: [-123.2, 49.2] },
  { name: "auckland-honolulu", from: [174.8, -36.8], to: [-157.9, 21.3] },
  { name: "ulaanbaatar-origin-snapfail", from: [106.9, 47.9], to: [103.85, 1.26] },
  { name: "kabul-destination-snapfail", from: [106.83, -6.1], to: [69.2, 34.5] },
  { name: "same-vertex", from: [106.88, -6.1], to: [106.881, -6.101] },
  // Start and finish on the same compacted chain (finish phantom ends at the start phantom).
  { name: "same-chain", from: [3.265, 53.752], to: [3.227, 53.724] },
  { name: "same-chain-reverse", from: [3.149, 53.666], to: [3.265, 53.752] },
  { name: "same-chain-to-afar", from: [3.265, 53.752], to: [6.265, 54.752] },
  { name: "singapore-rotterdam-no-suez", from: [103.85, 1.26], to: [4.0, 51.95], restrictions: ["suez"] },
  { name: "dubai-mumbai-no-ormuz", from: [55.27, 25.25], to: [72.8, 18.9], restrictions: ["ormuz"] },
  { name: "jakarta-singapore-no-sunda-malacca", from: [106.83, -6.1], to: [103.85, 1.26], restrictions: ["sunda", "malacca"] },
];

// Deterministic pseudo-random pairs (many land on land and fail to snap, which is also tested).
let seed = 12345;
const rnd = () => ((seed = (Math.imul(seed, 1103515245) + 12345) >>> 0) / 4294967296);
const r6 = (x) => Math.round(x * 1e6) / 1e6;
for (let i = 0; i < 40; i++) {
  cases.push({
    name: `random-${i}`,
    from: [r6(rnd() * 360 - 180), r6(rnd() * 130 - 60)],
    to: [r6(rnd() * 360 - 180), r6(rnd() * 130 - 60)],
  });
}
// Random pairs in the Indonesian archipelago (the server's main use).
for (let i = 0; i < 20; i++) {
  cases.push({
    name: `indonesia-${i}`,
    from: [r6(95 + rnd() * 46), r6(-11 + rnd() * 17)],
    to: [r6(95 + rnd() * 46), r6(-11 + rnd() * 17)],
  });
}

const out = { generator: `searoute-ts ${pkg.version}`, cases: [] };
for (const c of cases) {
  const opts = { units: "nauticalmiles", network: NETWORK, returnPassages: true, maxSnapDistanceKm: 250 };
  if (c.restrictions) opts.restrictions = c.restrictions;
  const rec = { ...c };
  try {
    const r = seaRoute(c.from, c.to, opts);
    rec.result = {
      coordinates: r.geometry.coordinates,
      length: r.properties.length,
      units: r.properties.units,
      passages: r.properties.passages,
      originSnapKm: r.properties.originSnapKm,
      destinationSnapKm: r.properties.destinationSnapKm,
      greatCircleLength: r.properties.greatCircleLength,
      detourRatio: r.properties.detourRatio,
      bbox: r.properties.bbox,
    };
  } catch (err) {
    if (err instanceof SnapFailedError) rec.error = { kind: "snap", side: err.side, distanceKm: err.distanceKm, message: err.message };
    else if (err instanceof NoRouteError) rec.error = { kind: "noroute", message: err.message };
    else throw err;
  }
  out.cases.push(rec);
}

const dest = join(dirname(fileURLToPath(import.meta.url)), "golden.json");
writeFileSync(dest, JSON.stringify(out) + "\n");
const ok = out.cases.filter((c) => c.result).length;
console.log(`wrote ${dest}: ${out.cases.length} cases (${ok} routes, ${out.cases.length - ok} errors)`);
