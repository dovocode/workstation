import { build } from "esbuild";

const production = process.env.NODE_ENV === "production";

await Promise.all([
  build({
    entryPoints: ["src/extension.ts"],
    outfile: "dist/extension.js",
    bundle: true,
    platform: "node",
    format: "cjs",
    target: "node18",
    external: ["vscode"],
    sourcemap: !production,
    minify: production,
  }),
  build({
    entryPoints: ["src/resolveBinary.ts"],
    outfile: "dist/resolveBinary.mjs",
    bundle: false,
    platform: "node",
    format: "esm",
    target: "node18",
  }),
]);
