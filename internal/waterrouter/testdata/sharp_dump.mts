// sharp raw decode of every cached seascape-dem tile: <out>/<z>_<x>_<y>.rgba (4 ch) + .i8 (TS classification)
import sharp from "sharp";
import { readdirSync, readFileSync, writeFileSync, mkdirSync, statSync } from "node:fs";
const [dir, out] = process.argv.slice(2);
mkdirSync(out, { recursive: true });
const stats: Record<string, number> = {};
for (const z of readdirSync(dir)) for (const x of readdirSync(`${dir}/${z}`)) for (const f of readdirSync(`${dir}/${z}/${x}`)) {
  if (!f.endsWith(".webp")) continue;
  const y = f.replace(".webp", "");
  const buf = readFileSync(`${dir}/${z}/${x}/${f}`);
  const kind = buf.subarray(12, 16).toString() + (buf.subarray(30, 34).toString());
  const { data, info } = await sharp(buf).raw().toBuffer({ resolveWithObject: true });
  const key = `${kind}|ch${info.channels}|${info.width}x${info.height}`;
  stats[key] = (stats[key] ?? 0) + 1;
  const n = info.width * info.height;
  const o = new Int8Array(n);
  for (let i = 0, p = 0; i < n; i++, p += info.channels) {
    const v = data[p] * 256 + data[p + 1] + data[p + 2] / 256 - 32768;
    o[i] = v >= 1.5 ? 2 : v >= 0.5 ? 1 : v > -0.01 ? 0 : Math.max(-127, Math.min(-1, Math.round(v)));
  }
  writeFileSync(`${out}/${z}_${x}_${y}.i8`, Buffer.from(o.buffer));
  writeFileSync(`${out}/${z}_${x}_${y}.raw`, data);
  writeFileSync(`${out}/${z}_${x}_${y}.ch`, String(info.channels));
}
console.log(stats);
