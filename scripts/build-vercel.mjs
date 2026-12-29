// The dashboard and the downloadable Python SDK are both static assets.
import { execFileSync } from "node:child_process";
import { cp, mkdir, readFile, writeFile } from "node:fs/promises";

const source = "internal/webui/static";
const output = ".vercel/output";
// Only Qipher's production dashboard gets the Hostinger backend by default.
// Forks and preview deployments must opt in to a trusted API explicitly.
const dashboardHosts = ["app.qipher.xyz", "python-two-xi.vercel.app"];
const qipherProduction = process.env.VERCEL_ENV === "production" &&
  dashboardHosts.includes(process.env.VERCEL_PROJECT_PRODUCTION_URL);
const origin = (process.env.LAB_API_URL ?? process.env.SANDBOX_API_URL)?.trim() ??
  (qipherProduction ? "https://srv2315679.hstgr.cloud" : "");
const routes = [
  {
    src: "^/.*$",
    headers: {
      "Content-Security-Policy": "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'; object-src 'none'",
      "X-Content-Type-Options": "nosniff",
      "Referrer-Policy": "no-referrer",
      "Cache-Control": "no-cache",
    },
    continue: true,
  },
  { src: "^/(?:login|signup|register|signin)/?$", status: 302, headers: { Location: "/" } },
];

let html = await readFile(source + "/index.html", "utf8");
if (origin) {
  const api = new URL(origin);
  if (api.protocol !== "https:" || api.href !== api.origin + "/" || api.username || api.password ||
      [process.env.VERCEL_URL, process.env.VERCEL_PROJECT_PRODUCTION_URL, process.env.VERCEL_BRANCH_URL].includes(api.host)) {
    throw new Error("LAB_API_URL must be the HTTPS origin of a separate Qipher Lab server.");
  }
  // The SDK builds preview URLs from its API origin, which owns the wildcard DNS.
  html = html.replace("<html ", `<html data-api-origin="${api.origin}" `);
  // Keep the browser on its own origin for session cookies and streamed responses.
  // Never proxy the server's internal Caddy endpoints or arbitrary paths.
  routes.push({
    src: "^/(api/config|health|templates|usage|auth/[^/]+(?:/[^/]+)?|(?:api-keys|sandboxes)(?:/.*)?)$",
    dest: api.origin + "/$1",
    headers: { "Cache-Control": "private, no-store" },
  });
} else {
  html = html.replace("<html ", "<html data-disconnected ");
  if (!html.includes("data-disconnected")) throw new Error("Cannot mark the dashboard as disconnected.");
  console.log("LAB_API_URL is unset. Publishing the dashboard with sign-in disabled.");
}

await mkdir(output + "/static", { recursive: true });
await cp(source, output + "/static/static", {
  recursive: true,
  filter: path => !path.endsWith("index.html"),
});
await writeFile(output + "/static/index.html", html);
// Package only SDK sources. Never include local caches, tests or credentials.
execFileSync("tar", [
  "-czf", output + "/static/qipher-lab.tar.gz", "-C", "sdk",
  "python/pyproject.toml", "python/README.md", "python/LICENSE",
  "python/qipher_lab/__init__.py", "python/qipher_lab/lab.py", "python/vetoprotocol_sandbox.py",
]);
await writeFile(output + "/config.json", JSON.stringify({ version: 3, routes }, null, 2));
