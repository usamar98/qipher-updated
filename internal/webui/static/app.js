// VetoProtocol Sandbox web app: dashboard + playground. No dependencies, no
// build step. Visual language follows the VetoProtocol dashboard.
//
// Security: everything coming from a sandbox is inserted with textContent
// (via h()), never innerHTML. HTML results render in sandboxed iframes with
// scripts disabled, and charts as data: images.

const BRAND = "VetoProtocol Sandbox";
const CSRF = { "X-Requested-With": "sandbox-web" };
const disconnected = document.documentElement.hasAttribute("data-disconnected");

const SAMPLE_CODE = `import pandas as pd
import matplotlib.pyplot as plt

df = pd.DataFrame({
    "month": ["Jan", "Feb", "Mar", "Apr", "May"],
    "revenue": [12, 18, 15, 24, 29],
})
df.plot(x="month", y="revenue", kind="bar", legend=False, title="Revenue (k$)")
print("Total revenue:", df.revenue.sum())
df`;

const state = { me: null, config: null, sandbox: null };
let cleanups = [];
const onLeave = (fn) => cleanups.push(fn);

// ---------------------------------------------------------------- DOM helpers

function h(tag, attrs = {}, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v == null || v === false) continue;
    if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
    else if (k === "class") el.className = v;
    else if (k === "value") el.value = v;
    else el.setAttribute(k, v === true ? "" : v);
  }
  for (const c of children.flat()) {
    if (c != null && c !== false) el.append(c instanceof Node ? c : String(c));
  }
  return el;
}

const SVGNS = "http://www.w3.org/2000/svg";
function svg(attrs, shapes) {
  const el = document.createElementNS(SVGNS, "svg");
  for (const [k, v] of Object.entries({ fill: "none", stroke: "currentColor", "aria-hidden": "true", ...attrs })) el.setAttribute(k, v);
  for (const [tag, a] of shapes) {
    const s = document.createElementNS(SVGNS, tag);
    for (const [k, v] of Object.entries(a)) s.setAttribute(k, v);
    el.append(s);
  }
  return el;
}

/** The VetoProtocol wireframe V. */
const mark = (size = 18) => svg({ width: size, height: size, viewBox: "0 0 24 24", "stroke-width": "1.1", "stroke-linejoin": "round" }, [
  ["path", { d: "M3 4h5l4 13 4-13h5l-6.5 16h-5L3 4z" }],
  ["path", { d: "M8 4l4 13 4-13", opacity: "0.4" }],
]);

const ICONS = {
  overview: [["rect", { x: 3, y: 3, width: 8, height: 8 }], ["rect", { x: 13, y: 3, width: 8, height: 8 }], ["rect", { x: 3, y: 13, width: 8, height: 8 }], ["rect", { x: 13, y: 13, width: 8, height: 8 }]],
  playground: [["polyline", { points: "4 17 10 11 4 5" }], ["line", { x1: 12, y1: 19, x2: 20, y2: 19 }]],
  sandboxes: [["path", { d: "M21 8l-9-5-9 5 9 5 9-5z" }], ["path", { d: "M3 8v8l9 5 9-5V8" }], ["line", { x1: 12, y1: 13, x2: 12, y2: 21 }]],
  keys: [["circle", { cx: 7.5, cy: 15.5, r: 4.5 }], ["path", { d: "M10.7 12.3L20 3" }], ["path", { d: "M16 7l3 3" }], ["path", { d: "M18 5l2 2" }]],
  docs: [["path", { d: "M6 3h9l4 4v14a1 1 0 0 1-1 1H6a1 1 0 0 1-1-1V4a1 1 0 0 1 1-1z" }], ["path", { d: "M15 3v4h4" }], ["line", { x1: 8, y1: 12, x2: 16, y2: 12 }], ["line", { x1: 8, y1: 16, x2: 14, y2: 16 }]],
  signout: [["path", { d: "M9 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h4" }], ["polyline", { points: "16 17 21 12 16 7" }], ["line", { x1: 21, y1: 12, x2: 9, y2: 12 }]],
  help: [["circle", { cx: 12, cy: 12, r: 10 }], ["path", { d: "M9.5 9a2.5 2.5 0 0 1 5 0c0 1.5-2.5 2-2.5 4" }], ["circle", { cx: 12, cy: 17, r: 0.6, fill: "currentColor", stroke: "none" }]],
};
const icon = (name) => svg({ width: 13, height: 13, viewBox: "0 0 24 24", "stroke-width": "1.5", "stroke-linecap": "round", "stroke-linejoin": "round" }, ICONS[name]);

/** Bordered panel with the chrome bar: TITLE, meta, three decorative dots. */
function panel(title, meta, ...body) {
  return h("section", { class: "panel" },
    h("header", { class: "panel-head" },
      h("span", { class: "title" }, title),
      meta ? h("span", { class: "meta" }, meta) : null,
      h("span", { class: "dots", "aria-hidden": "true" }, h("span"), h("span"), h("span"))),
    body);
}
const padded = (...children) => h("div", { class: "panel-body" }, children);
const chip = (text, tone = "") => h("span", { class: `chip ${tone}` }, text);
const tile = (value, label, tone = "") => h("div", { class: "tile" }, h("div", { class: `value ${tone}` }, value), h("div", { class: "label" }, label));
const notice = (kind, text) => h("div", { class: `notice ${kind}`, role: "status" }, text);
const empty = (text) => h("div", { class: "empty" }, text);

function pageHead(path, title, sub, action) {
  return h("div", { class: "page-head" },
    h("div", {},
      h("p", { class: "path" }, `~/sandbox/${path}`),
      h("h1", { class: "headline" }, title),
      sub ? h("div", { class: "sub" }, sub) : null),
    action || null);
}

// ---------------------------------------------------------------- API helpers

async function api(method, path, body) {
  const opts = { method, headers: { ...CSRF }, credentials: "same-origin" };
  if (body !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const res = await fetch(path, opts);
  if (res.status === 204) return null;
  const data = await res.json().catch(() => null);
  if (!res.ok) {
    const err = new Error(data?.error || res.statusText);
    err.status = res.status;
    throw err;
  }
  return data;
}

// stream POSTs and calls onEvent for every NDJSON line of the response.
async function stream(path, body, onEvent, signal) {
  const res = await fetch(path, {
    method: "POST",
    headers: { ...CSRF, "Content-Type": "application/json" },
    body: JSON.stringify(body),
    credentials: "same-origin",
    signal,
  });
  if (!res.ok) {
    const d = await res.json().catch(() => null);
    throw new Error(d?.error || res.statusText);
  }
  await readNDJSON(res, onEvent);
}

/** Calls onEvent for every NDJSON line of a streaming response. */
async function readNDJSON(res, onEvent) {
  const reader = res.body.getReader();
  const decoder = new TextDecoder();
  let buf = "";
  for (;;) {
    const { value, done } = await reader.read();
    if (done) break;
    buf += decoder.decode(value, { stream: true });
    let i;
    while ((i = buf.indexOf("\n")) >= 0) {
      const line = buf.slice(0, i);
      buf = buf.slice(i + 1);
      if (line.trim()) onEvent(JSON.parse(line));
    }
  }
}

const envd = (path) => `/sandboxes/${state.sandbox.sandbox_id}/envd${path}`;
const fmtTime = (iso) => (iso ? new Date(iso).toLocaleString() : "—");
function fmtDuration(seconds) {
  seconds = Math.max(0, Math.round(seconds));
  const m = Math.floor(seconds / 60), s = seconds % 60;
  return m >= 60 ? `${Math.floor(m / 60)}h ${m % 60}m` : `${m}m ${String(s).padStart(2, "0")}s`;
}
const remaining = (iso) => (new Date(iso) - Date.now()) / 1000;
function fmtBytes(n) {
  if (n < 1024) return `${n} B`;
  if (n < 1048576) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / 1048576).toFixed(1)} MB`;
}
async function copy(text, btn) {
  await navigator.clipboard.writeText(text);
  const old = btn.textContent;
  btn.textContent = "copied";
  setTimeout(() => (btn.textContent = old), 1200);
}
const shortAddress = (a) => (a ? `${a.slice(0, 6)}…${a.slice(-4)}` : "");
/** What to call the signed-in person: their email, or their wallet address. */
const displayName = (me) => me.email || shortAddress(me.wallet_address);
const initials = (me) => (me.email ? me.email.replace(/@.*/, "").slice(0, 2).toUpperCase() : "0x");
const go = (page) => () => (location.hash = `#/${page}`);

// ---------------------------------------------------------------- shell & routing

const NAV = [
  ["overview", "Overview"],
  ["playground", "Playground"],
  ["sandboxes", "Sandboxes"],
  ["keys", "API keys"],
  ["docs", "Docs"],
];
const PAGES = { overview: Overview, playground: Playground, sandboxes: Sandboxes, keys: Keys, docs: Docs };

function route() {
  const name = location.hash.replace(/^#\/?/, "").split("/")[0];
  return PAGES[name] ? name : "overview";
}

function topbar() {
  return h("header", { class: "topbar" },
    h("a", { class: "wordmark", href: "#/overview", "aria-label": BRAND }, mark(), h("span", {}, "veto"), h("span", { class: "product" }, "/ sandbox")),
    disconnected ? h("span", { class: "status-dot disconnected" }, "API disconnected")
      : h("span", { class: "status-dot" }, "systems operational"));
}

async function render() {
  cleanups.forEach((fn) => fn());
  cleanups = [];
  const root = document.getElementById("app");
  if (!state.me && !disconnected) {
    root.replaceChildren(topbar(), AuthPage());
    return;
  }
  const available = (id) => !disconnected || id === "overview" || id === "docs";
  const requested = route();
  const current = available(requested) ? requested : "overview";
  const main = h("main", { id: "main", class: "main grid-ground" });
  const rail = h("nav", { class: "rail", "aria-label": "Sections" },
    h("div", { class: "rail-head" },
      h("span", { class: "avatar", style: "width:22px;height:22px", "aria-hidden": "true" }, "S"),
      h("div", { style: "min-width:0;flex:1" },
        h("div", { class: "tiny-label" }, "product"),
        h("div", { class: "truncate", style: "font-size:12px;margin-top:3px" }, "sandbox"))),
    h("div", { class: "rail-section" },
      h("div", { class: "rail-label" }, "overview"),
      NAV.map(([id, label]) => available(id)
        ? h("a", { class: "rail-row", href: `#/${id}`, "aria-current": id === current ? "page" : null }, icon(id), h("span", {}, label))
        : h("button", { class: "rail-row", disabled: true, title: "Connect a sandbox server to enable this section" }, icon(id), h("span", {}, label)))),
    state.me && h("div", { class: "rail-foot" },
      h("button", { class: "rail-row", onclick: logout }, icon("signout"), h("span", {}, "Sign out")),
      h("a", { class: "rail-row help", href: "https://vetoprotocol.live", target: "_blank", rel: "noopener noreferrer" }, icon("help"), h("span", {}, "Get Help")),
      h("div", { class: "rail-user" },
        h("span", { class: "avatar", style: "width:26px;height:26px", "aria-hidden": "true" }, initials(state.me)),
        h("div", { style: "min-width:0;flex:1" },
          h("div", { class: "truncate", style: "font-size:12px;line-height:1.2", title: state.me.email || state.me.wallet_address }, displayName(state.me)),
          h("div", { class: "truncate faint", style: "font-size:10px;line-height:1.2" }, state.me.email ? "signed in" : "signed in · wallet")))));

  root.replaceChildren(topbar(), h("div", { class: "shell" }, rail, main));
  try {
    await PAGES[current](main);
  } catch (err) {
    if (err.status === 401) { state.me = null; return render(); }
    main.append(panel("UNAVAILABLE", "CONTROL PLANE", padded(h("span", { class: "dim" }, err.message))));
  }
}

async function logout() {
  await api("POST", "/auth/logout").catch(() => {});
  state.me = null;
  state.sandbox = null;
  render();
}

// ---------------------------------------------------------------- sign in

/**
 * Sign in or sign up with MetaMask (Sign-In with Ethereum), as on the
 * VetoProtocol dashboard. The warning is a step, not small print: it appears
 * before the wallet is ever asked to connect. The message is the server's;
 * this only asks for it and signs it.
 */
function walletSection(inviteInput, onNeedsInvite, startNotice) {
  const box = h("div", { class: "wallet" });
  const error = h("div");
  if (startNotice) error.replaceChildren(notice("", startNotice));

  const run = async (button) => {
    error.replaceChildren();
    const provider = window.ethereum;
    if (!provider) {
      error.replaceChildren(notice("error", "No wallet found in this browser. Install MetaMask, then try again."));
      return;
    }
    button.disabled = true;
    button.textContent = "waiting for your wallet…";
    try {
      const [address] = await provider.request({ method: "eth_requestAccounts" });
      if (!address) throw new Error("No account was shared.");
      const { message } = await api("POST", "/auth/wallet/nonce", { address });
      const hexMessage = "0x" + Array.from(new TextEncoder().encode(message), (b) => b.toString(16).padStart(2, "0")).join("");
      const signature = await provider.request({ method: "personal_sign", params: [hexMessage, address] });
      const res = await fetch("/auth/wallet/verify", {
        method: "POST",
        headers: { ...CSRF, "Content-Type": "application/json" },
        credentials: "same-origin",
        body: JSON.stringify({ address, signature, invite_code: inviteInput?.value || "" }),
      });
      const data = await res.json().catch(() => ({}));
      if (data.needs_invite) return onNeedsInvite();
      if (!res.ok) throw new Error(data.error || "That did not complete. Try again.");
      state.me = data;
      if (!location.hash) location.hash = "#/overview";
      render();
    } catch (e) {
      // 4001 is the wallet's "user rejected the request".
      error.replaceChildren(notice("error", e?.code === 4001 ? "The signature request was rejected." : e.message || "That did not complete. Try again."));
      button.disabled = false;
      button.textContent = "I understand — continue";
    }
  };

  const showButton = () => box.replaceChildren(
    h("button", { type: "button", class: "auth-submit", onclick: showWarning }, "Continue with MetaMask"),
    error);
  const showWarning = () => {
    const go = h("button", { type: "button", class: "solid", onclick: () => run(go) }, "I understand — continue");
    box.replaceChildren(h("div", { class: "wallet-warning", role: "alertdialog", "aria-label": "Before you use a wallet" },
      h("strong", {}, "A wallet-only account can’t be recovered."),
      h("p", { class: "dim" }, "Lose the key and you lose the account, its API keys and its sandboxes. Nobody can reset it, because nobody can vouch that you are the same person."),
      h("div", { class: "row" }, go, h("button", { type: "button", onclick: showButton }, "Cancel")),
      error));
  };
  showButton();
  return box;
}

function AuthPage() {
  let mode = "login";
  let walletNotice = "";
  const box = h("div", { class: "auth-box" });
  const draw = () => {
    const err = h("div");
    const email = h("input", { type: "email", required: true, autocomplete: "email", placeholder: "you@company.com" });
    const password = h("input", {
      type: "password", required: true, minlength: 8,
      autocomplete: mode === "login" ? "current-password" : "new-password",
      placeholder: mode === "login" ? "Your password" : "At least 8 characters",
    });
    const invite = h("input", { type: "text", placeholder: "Code from your invitation" });
    const submit = h("button", { class: "solid auth-submit", type: "submit" }, mode === "login" ? "Sign in" : "Create account");
    const form = h("form", {
      onsubmit: async (e) => {
        e.preventDefault();
        submit.disabled = true;
        err.replaceChildren();
        try {
          const body = { email: email.value, password: password.value };
          if (mode === "signup") body.invite_code = invite.value;
          state.me = await api("POST", mode === "login" ? "/auth/login" : "/auth/signup", body);
          if (!location.hash) location.hash = "#/overview";
          render();
        } catch (e2) {
          err.replaceChildren(notice("error", e2.message));
          submit.disabled = false;
        }
      },
    },
      err,
      h("div", { class: "field" }, h("label", { class: "field-label" }, "Email"), email),
      h("div", { class: "field" }, h("label", { class: "field-label" }, "Password"), password),
      mode === "signup" && state.config?.signup_requires_code
        ? h("div", { class: "field" }, h("label", { class: "field-label" }, "Invite code"), invite) : null,
      submit);
    const tab = (m, label) => h("button", { type: "button", class: mode === m ? "active" : "", onclick: () => { mode = m; walletNotice = ""; draw(); } }, label);
    box.replaceChildren(
      h("div", { class: "auth-brand" }, mark(28), h("span", {}, "veto")),
      h("h1", { class: "headline" }, mode === "login" ? "Sign in to Sandbox" : "Create your account"),
      h("p", { class: "lede" }, "Secure cloud sandboxes for AI agents.", h("br"), "Run code, commands and apps in isolation."),
      h("div", { class: "auth-tabs" }, tab("login", "Sign in"), tab("signup", "Sign up")),
      form,
      h("div", { class: "auth-or", "aria-hidden": "true" }, "or"),
      walletSection(mode === "signup" ? invite : null, () => {
        mode = "signup";
        walletNotice = "This wallet is new here. Enter your invite code above, then continue with MetaMask again.";
        draw();
      }, walletNotice),
      h("p", { class: "auth-foot" },
        state.config?.signup_requires_code ? ["Access is by invitation during the preview.", h("br")] : null,
        "Every sandbox is isolated and destroyed when it ends."));
    email.focus();
  };
  draw();
  return h("main", { id: "main", class: "auth-ground" }, box, h("div", { class: "auth-tag", "aria-hidden": "true" }, "veto protocol · sandbox preview"));
}

// ---------------------------------------------------------------- overview

async function Overview(main) {
  if (disconnected) {
    main.append(
      pageHead("overview", BRAND, "Run Python, shell commands and web apps in isolated Linux sandboxes.",
        h("button", { class: "solid", disabled: true, "aria-describedby": "server-status" }, "Sign in")),
      panel("Server connection", "Offline", padded(
        h("p", { id: "server-status", class: "dim" }, "Sign-in, the playground and API keys are disabled until a sandbox server is connected."),
        h("div", { class: "row" },
          h("a", { class: "btn solid", href: "https://github.com/usamar98/qipher-updated#vercel-dashboard" }, "Server setup ↗"),
          h("button", { onclick: go("docs") }, "Read the docs →")))),
      panel("Quickstart", "Python SDK", padded(
        h("p", { class: "dim" }, "Once connected, replace the example URL and API key with your own."),
        quickstartSnippet())));
    return;
  }
  const [running, usage] = await Promise.all([api("GET", "/sandboxes"), api("GET", "/usage")]);
  main.append(
    pageHead("overview",
      [`${running.length} running`, h("span", { class: "faint" }, ` · ${usage.sandboxes} in 30 days`)],
      null,
      h("button", { class: "solid", onclick: go("playground") }, "Open Playground")),
    h("div", { class: "tiles" },
      tile(`${running.length}/${state.config.max_sandboxes}`, "running now", running.length ? "allow" : ""),
      tile(usage.sandboxes, "sandboxes · 30 days"),
      tile(usage.sandbox_minutes.toFixed(1), "sandbox minutes · 30 days"),
      tile(state.config.runtime, "isolation runtime")),
    panel("QUICKSTART", "PYTHON SDK",
      padded(
        h("p", { class: "dim" }, "Create an API key, install the SDK, then start sandboxes from your own code or AI agent."),
        quickstartSnippet(),
        h("div", { class: "row" },
          h("button", { onclick: go("keys") }, "Create an API key"),
          h("button", { class: "ghost", onclick: go("docs") }, "Read the docs →")))),
    panel("SANDBOXES", "NEWEST FIRST", historyTable(usage.recent)));
}

function quickstartSnippet() {
  return h("pre", { class: "snippet" },
    h("span", { class: "c" }, "# 1. Install the SDK\n"),
    "pip install vetoprotocol-sandbox\n\n",
    h("span", { class: "c" }, "# 2. Configure\n"),
    `export SANDBOX_API_URL=${disconnected ? "https://sandbox.example.com" : location.origin}\n`,
    "export SANDBOX_API_KEY=sk_...\n\n",
    h("span", { class: "c" }, "# 3. Run code in a sandbox\n"),
    "from vetoprotocol_sandbox import Sandbox\n\n",
    "with Sandbox.create() as sbx:\n",
    '    print(sbx.run_code("1 + 1").text)   # 2');
}

const END_TONE = { timeout: "challenge", "init failed": "deny" };

function historyTable(rows) {
  if (!rows.length) return empty("No sandboxes yet. One appears here the first time you start a sandbox — from the Playground or the SDK.");
  return h("div", { class: "table-wrap" }, h("table", {},
    h("thead", {}, h("tr", {}, ["sandbox", "template", "started", "duration", "status"].map((t) => h("th", {}, t)))),
    h("tbody", {}, rows.map((r) => {
      const end = r.ended_at ? new Date(r.ended_at) : new Date();
      return h("tr", {},
        h("td", {}, r.sandbox_id),
        h("td", { class: "dim" }, r.template),
        h("td", { class: "dim" }, fmtTime(r.started_at)),
        h("td", { class: "dim" }, fmtDuration((end - new Date(r.started_at)) / 1000)),
        h("td", {}, r.ended_at ? chip(r.end_reason || "ended", END_TONE[r.end_reason] || "") : chip("running", "allow")));
    }))));
}

// ---------------------------------------------------------------- sandboxes

async function Sandboxes(main) {
  const runningPanel = h("div");
  const historyPanel = h("div");
  const title = h("span");
  main.append(
    pageHead("sandboxes", title, "Destroyed when killed or when their time runs out.",
      h("button", { class: "solid", onclick: go("playground") }, "New sandbox")),
    runningPanel, historyPanel);

  const refresh = async () => {
    const [running, usage] = await Promise.all([api("GET", "/sandboxes"), api("GET", "/usage")]);
    title.textContent = `${running.length} running`;
    runningPanel.replaceChildren(panel("RUNNING", `${running.length} OF ${state.config.max_sandboxes}`,
      running.length ? h("div", { class: "table-wrap" }, h("table", {},
        h("thead", {}, h("tr", {}, ["sandbox", "template", "created", "time left", ""].map((t) => h("th", {}, t)))),
        h("tbody", {}, running.map((sb) => h("tr", {},
          h("td", {}, sb.sandbox_id),
          h("td", { class: "dim" }, sb.template),
          h("td", { class: "dim" }, fmtTime(sb.created_at)),
          h("td", {}, chip(fmtDuration(remaining(sb.expires_at)), remaining(sb.expires_at) < 60 ? "challenge" : "allow")),
          h("td", { class: "actions" },
            h("div", { class: "row", style: "justify-content:flex-end" },
              h("button", { class: "small", onclick: () => { state.sandbox = sb; location.hash = "#/playground"; } }, "Open"),
              h("button", { class: "small danger", onclick: async () => { await killSandbox(sb.sandbox_id); refresh(); } }, "Kill"))))))))
        : empty("No running sandboxes.")));
    historyPanel.replaceChildren(panel("HISTORY", "LAST 20", historyTable(usage.recent)));
  };
  await refresh();
  const timer = setInterval(() => refresh().catch(() => {}), 5000);
  onLeave(() => clearInterval(timer));
}

async function killSandbox(id) {
  await api("DELETE", `/sandboxes/${id}`);
  if (state.sandbox?.sandbox_id === id) state.sandbox = null;
}

// ---------------------------------------------------------------- API keys

async function Keys(main) {
  const listPanel = h("div");
  const created = h("div");
  const name = h("input", { placeholder: "Key name, e.g. my-agent", maxlength: 64 });
  const createBtn = h("button", { class: "solid", type: "submit" }, "Create key");

  const refresh = async () => {
    const keys = await api("GET", "/api-keys");
    listPanel.replaceChildren(panel("YOUR KEYS", `${keys.length} ACTIVE`,
      keys.length ? h("div", { class: "table-wrap" }, h("table", {},
        h("thead", {}, h("tr", {}, ["name", "key", "created", "last used", ""].map((t) => h("th", {}, t)))),
        h("tbody", {}, keys.map((k) => h("tr", {},
          h("td", {}, k.name),
          h("td", { class: "dim" }, `${k.prefix}…`),
          h("td", { class: "dim" }, fmtTime(k.created_at)),
          h("td", {}, k.last_used_at ? h("span", { class: "dim" }, fmtTime(k.last_used_at)) : chip("never")),
          h("td", { class: "actions" }, h("button", {
            class: "small danger",
            onclick: async () => {
              if (!confirm(`Revoke key "${k.name}"? Programs using it will stop working.`)) return;
              await api("DELETE", `/api-keys/${k.id}`);
              refresh();
            },
          }, "Revoke")))))))
        : empty("No API keys yet. Create one above to use the SDK.")));
  };

  main.append(
    pageHead("api-keys", "API keys", "Keys let your code and AI agents create sandboxes. Treat them like passwords."),
    panel("CREATE A KEY", "SHOWN ONCE",
      padded(
        h("form", {
          class: "row",
          onsubmit: async (e) => {
            e.preventDefault();
            createBtn.disabled = true;
            try {
              const res = await api("POST", "/api-keys", { name: name.value });
              const copyBtn = h("button", { class: "small", type: "button", onclick: (ev) => copy(res.key, ev.currentTarget) }, "copy");
              created.replaceChildren(
                h("div", { class: "secret" }, h("code", {}, res.key), copyBtn),
                h("p", { class: "hint", style: "margin:8px 0 0" }, "Copy it now — it will not be shown again."));
              name.value = "";
              await refresh();
            } catch (err) {
              created.replaceChildren(notice("error", err.message));
            } finally {
              createBtn.disabled = false;
            }
          },
        }, h("div", { class: "grow" }, name), createBtn),
        created)),
    listPanel);
  await refresh();
}

// ---------------------------------------------------------------- docs

function Docs(main) {
  const section = (title, meta, intro, code) => panel(title, meta, padded(intro ? h("p", { class: "dim" }, intro) : null, h("pre", { class: "snippet", style: "margin:0" }, code)));
  main.append(
    pageHead("docs", "Docs", "Python SDK reference."),
    panel("SETUP", "THREE STEPS", padded(quickstartSnippet())),
    section("SANDBOXES", "LIFECYCLE", "A sandbox is an isolated Linux machine. It is destroyed when killed or when its timeout ends.",
      `sbx = Sandbox.create("code-interpreter", timeout=300, metadata={"user": "42"})
sbx.set_timeout(600)          # extend: 10 more minutes from now
Sandbox.list()                # your running sandboxes
sbx = Sandbox.connect(sandbox_id)
sbx.kill()`),
    section("RUN PYTHON", "PERSISTENT KERNEL", "Variables and imports persist between calls, like notebook cells. Charts and tables come back as rich results.",
      `ex = sbx.run_code("import pandas as pd\\ndf = pd.DataFrame({'x': [1, 2, 3]})\\nint(df.x.sum())")
ex.text            # '6'  (last expression)
ex.logs.stdout     # printed output
ex.results         # Result(text, html, png) — tables and matplotlib charts
ex.error           # ExecutionError(name, value, traceback) or None
sbx.run_code("for i in range(3): print(i)", on_stdout=print)   # stream output`),
    section("RUN COMMANDS", "SHELL", null,
      `r = sbx.commands.run("pip install requests && python3 -V", timeout=120, on_stdout=print)
r.exit_code, r.stdout, r.stderr`),
    section("BACKGROUND COMMANDS", "SERVERS · LONG JOBS", "Returns at once; the command keeps running until it exits, is killed or the sandbox ends. Needs vetoprotocol-sandbox 0.3.0 or later.",
      `h = sbx.commands.run("python3 train.py", background=True, timeout=None)
h.output().stdout            # output so far
h.send_stdin("yes\\n")
r = h.wait(on_stdout=print)  # stream until it exits
sbx.commands.list()          # [ProcessInfo(pid, cmd, started_at, exited, exit_code, error)]
sbx.commands.connect(pid)    # from another program
h.kill()`),
    section("TERMINAL", "PTY", "An interactive terminal: full-screen programs, Ctrl+C and resizing. Output arrives as raw bytes. Needs vetoprotocol-sandbox 0.2.0 or later.",
      `term = sbx.pty.create(cols=120, rows=40, on_data=sys.stdout.buffer.write)
term.send_stdin("top\\n")
term.send_stdin("q")         # b"\\x03" is Ctrl+C
term.resize(100, 30)
term.send_stdin("exit\\n")
term.wait()                  # exit code`),
    section("FILES", "READ · WRITE · LIST", null,
      `sbx.files.write("data/input.csv", "a,b\\n1,2\\n")
sbx.files.read("data/input.csv")
sbx.files.list("data")       # [EntryInfo(name, path, type, size)]
sbx.files.remove("data")
w = sbx.files.watch_dir("data", lambda ev: print(ev.type, ev.name), recursive=True)
w.stop()                     # watch_dir needs vetoprotocol-sandbox 0.4.0+`),
    section("PREVIEW URLS", "PUBLIC", "Any server listening inside the sandbox gets a public HTTPS URL.",
      `sbx.commands.run("python3 -m http.server 8000", background=True, timeout=None)
sbx.get_url(8000)   # https://8000-<sandbox-id>.${state.config?.preview_domain || "<domain>"}`));
}

// ---------------------------------------------------------------- playground

async function Playground(main) {
  const top = h("div");
  const body = h("div");
  main.append(
    pageHead("playground", "Playground", "Start a sandbox and run Python, shell commands and web servers in it — from the browser."),
    top, body);

  if (state.sandbox) {
    try {
      state.sandbox = await api("GET", `/sandboxes/${state.sandbox.sandbox_id}`);
    } catch {
      state.sandbox = null;
    }
  }

  const drawStart = async () => {
    body.replaceChildren(panel("WORKSPACE", "IDLE",
      h("div", { class: "placeholder" },
        h("div", { class: "headline" }, "No sandbox running"),
        h("div", {}, "Start one above. It is ready in well under a second."))));
    const running = await api("GET", "/sandboxes").catch(() => []);
    const err = h("div");
    const tpl = h("select", { "aria-label": "Template" }, state.config.templates.map((t) =>
      h("option", { value: t, selected: t === state.config.default_template }, t)));
    const maxMin = Math.floor(state.config.max_timeout / 60);
    const life = h("select", { "aria-label": "Lifetime" }, [5, 15, 30, 60].filter((m) => m <= maxMin).map((m) =>
      h("option", { value: m * 60 }, `${m} min`)));
    const startBtn = h("button", {
      class: "solid",
      onclick: async () => {
        startBtn.disabled = true;
        startBtn.textContent = "Starting…";
        err.replaceChildren();
        try {
          const t0 = performance.now();
          state.sandbox = await api("POST", "/sandboxes", { template: tpl.value, timeout: Number(life.value) });
          state.sandbox.startedIn = Math.round(performance.now() - t0);
          drawSandbox();
        } catch (e) {
          err.replaceChildren(notice("error", e.message));
          startBtn.disabled = false;
          startBtn.textContent = "Start sandbox";
        }
      },
    }, "Start sandbox");
    top.replaceChildren(panel("NEW SANDBOX", "TEMPLATE · LIFETIME", padded(err,
      h("div", { class: "toolbar" },
        h("span", { class: "label" }, "template"), tpl,
        h("span", { class: "label" }, "lifetime"), life,
        startBtn,
        running.length ? h("span", { class: "push" },
          h("span", { class: "faint" }, "or open"),
          running.map((sb) => h("button", { class: "small", onclick: () => { state.sandbox = sb; drawSandbox(); } }, sb.sandbox_id))) : null))));
  };

  const drawSandbox = () => {
    const sb = state.sandbox;
    const left = chip("", "allow");
    const tick = () => {
      const r = remaining(sb.expires_at);
      left.textContent = r > 0 ? `${fmtDuration(r)} left` : "expired";
      left.className = `chip ${r < 60 ? "challenge" : "allow"}`;
      if (r <= 0) { clearInterval(timer); state.sandbox = null; drawStart(); }
    };
    const timer = setInterval(tick, 1000);
    onLeave(() => clearInterval(timer));
    tick();
    const extend = async () => {
      const seconds = Math.round(Math.min(state.config.max_timeout, Math.max(300, remaining(sb.expires_at) + 300)));
      const info = await api("POST", `/sandboxes/${sb.sandbox_id}/timeout`, { timeout: seconds });
      state.sandbox = { ...sb, ...info };
      clearInterval(timer);
      drawSandbox();
    };
    top.replaceChildren(panel("SANDBOX", sb.template.toUpperCase(), padded(h("div", { class: "toolbar" },
      chip("running", "allow"),
      h("span", {}, sb.sandbox_id),
      sb.startedIn ? h("span", { class: "faint" }, `started in ${sb.startedIn} ms`) : null,
      h("span", { class: "push" },
        left,
        h("button", { class: "small", onclick: extend }, "+5 min"),
        h("button", { class: "small danger", onclick: async () => {
          clearInterval(timer);
          await killSandbox(sb.sandbox_id).catch(() => {});
          drawStart();
        } }, "Kill"))))));
    body.replaceChildren(SandboxTabs());
  };

  state.sandbox ? drawSandbox() : await drawStart();
}

function SandboxTabs() {
  const tabs = [["python", "Python"], ["terminal", "Terminal"], ["files", "Files"], ["preview", "Preview"]];
  const panes = { python: PythonPane(), terminal: TerminalPane(), files: FilesPane(), preview: PreviewPane() };
  const bar = h("div", { class: "pg-tabs", role: "tablist" });
  const content = h("div", { class: "pg-body" });
  const select = (id) => {
    bar.replaceChildren(...tabs.map(([t, label]) =>
      h("button", { class: t === id ? "active" : "", role: "tab", "aria-selected": t === id ? "true" : "false", onclick: () => select(t) }, label)));
    content.replaceChildren(panes[id]);
    panes[id].dispatchEvent(new Event("shown"));
  };
  select("python");
  return h("section", { class: "panel" }, bar, content);
}

// appendOutput renders one envd event into an output panel.
function appendOutput(out, ev) {
  const text = (data, cls) => {
    const last = out.lastElementChild;
    if (last && last.tagName === "PRE" && last.className === cls) last.textContent += data;
    else out.append(h("pre", { class: cls }, data));
  };
  switch (ev.type) {
    case "stdout": text(ev.data, ""); break;
    case "stderr": text(ev.data, "stderr"); break;
    case "result": out.append(renderResult(ev)); break;
    case "error":
      out.append(h("div", { class: "error-block" },
        h("pre", { class: "name" }, `${ev.name}: ${ev.value}`),
        ev.traceback ? h("pre", { class: "stderr" }, ev.traceback) : null));
      break;
    case "exit":
      out.append(h("pre", { class: "meta" }, `exit ${ev.exit_code}${ev.error ? ` (${ev.error})` : ""}`));
      break;
  }
  out.scrollTop = out.scrollHeight;
}

// Default look for HTML results such as pandas DataFrames, matching the app.
// The doctype matters: without it the frame is in quirks mode, where tables
// do not inherit the text colour and come out black on black.
const RESULT_CSS = `<!doctype html><style>
  body { margin: 0; background: #0c0c0c; color: #ededed; font: 12px/1.45 ui-monospace, SFMono-Regular, Menlo, monospace; }
  table { border-collapse: collapse; font-variant-numeric: tabular-nums; border: 0; color: #ededed; font: inherit; }
  th, td { padding: 6px 14px; border: 0; border-bottom: 1px solid #1e1e1e; text-align: right; }
  thead th { color: #9a9a9a; font-weight: 400; letter-spacing: .08em; border-bottom: 1px solid #2c2c2c; }
  tbody th { color: #6f6f6f; font-weight: 400; }
</style>`;

function renderResult(ev) {
  if (ev.png) return h("div", { class: "result" }, h("img", { src: `data:image/png;base64,${ev.png}`, alt: ev.text || "chart" }));
  if (ev.html) {
    // Sandboxed iframe without allow-scripts: the HTML can never run code
    // here. Scripts are off, so size it from the row count instead.
    const rows = (ev.html.match(/<tr/gi) || []).length;
    const height = Math.min(420, Math.max(60, rows * 27 + 24));
    return h("div", { class: "result" },
      h("iframe", { sandbox: "", srcdoc: RESULT_CSS + ev.html, title: "result", style: `height:${height}px` }));
  }
  return h("div", { class: "result" }, h("pre", {}, ev.text));
}

function PythonPane() {
  const editor = h("textarea", { class: "code", spellcheck: "false", "aria-label": "Python code" }, SAMPLE_CODE);
  const out = h("div", { class: "output", "data-placeholder": "Output appears here. Press Run or Ctrl+Enter." });
  const runBtn = h("button", { class: "solid" }, "Run");
  let controller = null;

  const run = async () => {
    if (controller) { controller.abort(); return; }
    controller = new AbortController();
    runBtn.textContent = "Stop";
    out.replaceChildren();
    const t0 = performance.now();
    try {
      await stream(envd("/code/run"), { code: editor.value, timeout_ms: 120000 }, (ev) => appendOutput(out, ev), controller.signal);
      out.append(h("pre", { class: "meta" }, `finished in ${Math.round(performance.now() - t0)} ms`));
    } catch (e) {
      out.append(h("pre", { class: "stderr" }, e.name === "AbortError" ? "Stopped." : e.message));
    } finally {
      controller = null;
      runBtn.textContent = "Run";
    }
  };
  runBtn.addEventListener("click", run);
  editor.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) { e.preventDefault(); run(); }
    if (e.key === "Tab") {
      e.preventDefault();
      const { selectionStart: s, selectionEnd: end } = editor;
      editor.setRangeText("    ", s, end, "end");
    }
  });
  return h("div", {},
    editor,
    h("div", { class: "row", style: "margin-top:12px" },
      runBtn,
      h("button", { onclick: async () => { await api("POST", envd("/code/restart")); out.replaceChildren(h("pre", { class: "meta" }, "Kernel restarted: variables cleared.")); } }, "Restart kernel"),
      h("button", { class: "ghost", onclick: () => out.replaceChildren() }, "Clear"),
      h("span", { class: "hint" }, "ctrl+enter to run · variables persist between runs")),
    out);
}

const b64encode = (text) => {
  let s = "";
  for (const b of new TextEncoder().encode(text)) s += String.fromCharCode(b);
  return btoa(s);
};
const b64bytes = (b64) => Uint8Array.from(atob(b64), (c) => c.charCodeAt(0));

let xtermLoading = null;
/** Loads the vendored xterm.js (~300 KB) the first time a terminal opens. */
function loadXterm() {
  if (!xtermLoading) {
    const script = (src) => new Promise((resolve, reject) => {
      document.head.append(h("script", { src, onload: resolve, onerror: () => reject(new Error(`could not load ${src}`)) }));
    });
    document.head.append(h("link", { rel: "stylesheet", href: "/static/vendor/xterm/xterm.css" }));
    xtermLoading = script("/static/vendor/xterm/xterm.js").then(() => script("/static/vendor/xterm/addon-fit.js"));
  }
  return xtermLoading;
}

/**
 * A real terminal (PTY) in the sandbox. The session lives in the sandbox,
 * not in this page: leaving the tab or reloading reattaches to it and the
 * recent screen is replayed. Keystrokes are batched into one request every
 * few milliseconds and sent in order.
 */
function TerminalPane() {
  const screen = h("div", { class: "term-box" });
  const status = h("span", { class: "hint" });
  let term = null, fit = null, sessionId = null, controller = null, exited = false;
  let pending = "", flushTimer = null, resizeTimer = null, sendChain = Promise.resolve();

  const post = (path, body) => fetch(envd(path), {
    method: "POST", headers: { ...CSRF, "Content-Type": "application/json" }, credentials: "same-origin", body: JSON.stringify(body),
  });

  const flush = () => {
    flushTimer = null;
    const data = pending;
    pending = "";
    if (!data || !sessionId) return;
    const id = sessionId;
    sendChain = sendChain.then(() => post(`/pty/${id}/input`, { data: b64encode(data) })).catch(() => {});
  };

  const attach = async (id) => {
    controller?.abort();
    const mine = (controller = new AbortController());
    sessionId = id;
    exited = false;
    term.reset();
    status.textContent = "connected";
    try {
      const res = await fetch(envd(`/pty/${id}/output`), { headers: CSRF, credentials: "same-origin", signal: mine.signal });
      if (!res.ok) throw new Error((await res.json().catch(() => ({}))).error || res.statusText);
      await readNDJSON(res, (ev) => {
        if (ev.type === "data") term.write(b64bytes(ev.data));
        if (ev.type === "exit") {
          exited = true;
          sessionId = null;
          status.textContent = "exited";
          term.write(`\r\n\x1b[2m[process exited with code ${ev.exit_code}] press any key for a new shell\x1b[0m\r\n`);
        }
      });
    } catch (e) {
      if (e.name !== "AbortError") status.textContent = e.message;
    }
  };

  const resize = () => {
    if (!fit) return;
    fit.fit();
    clearTimeout(resizeTimer);
    resizeTimer = setTimeout(() => {
      if (sessionId) post(`/pty/${sessionId}/resize`, { cols: term.cols, rows: term.rows }).catch(() => {});
    }, 100);
  };

  const start = async () => {
    fit.fit();
    const res = await post("/pty", { cols: term.cols, rows: term.rows });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) {
      term.write(`\r\n${data.error || res.statusText}\r\n`);
      return;
    }
    attach(data.id);
  };

  // Reattach to a session left running (e.g. before a reload), else start one.
  const connect = async () => {
    const list = await api("GET", envd("/pty")).catch(() => []);
    const live = list.find((s) => !s.exited);
    if (live) {
      attach(live.id);
      resize();
    } else {
      start();
    }
  };

  const restart = async () => {
    if (sessionId) await fetch(envd(`/pty/${sessionId}`), { method: "DELETE", headers: CSRF, credentials: "same-origin" }).catch(() => {});
    start();
    term.focus();
  };

  const pane = h("div", {},
    screen,
    h("div", { class: "row", style: "margin-top:10px" },
      h("button", { class: "small", onclick: restart }, "New session"),
      h("span", { class: "hint" }, "real terminal · ctrl+c works · keeps running if you leave this tab ·"),
      status));

  pane.addEventListener("shown", async () => {
    if (!term) {
      try {
        await loadXterm();
      } catch (e) {
        screen.replaceChildren(notice("error", e.message));
        return;
      }
      term = new window.Terminal({
        cursorBlink: true,
        fontFamily: '"JetBrains Mono", ui-monospace, Menlo, monospace',
        fontSize: 13,
        scrollback: 5000,
        theme: { background: "#0f0f0f", foreground: "#ededed", cursor: "#ededed", selectionBackground: "#3a3a3a" },
      });
      fit = new window.FitAddon.FitAddon();
      term.loadAddon(fit);
      term.open(screen);
      term.onData((d) => {
        if (exited) {
          exited = false;
          start();
          return;
        }
        pending += d;
        if (!flushTimer) flushTimer = setTimeout(flush, 15);
      });
      window.addEventListener("resize", resize);
      onLeave(() => {
        window.removeEventListener("resize", resize);
        controller?.abort();
      });
      await connect();
    } else {
      resize();
    }
    term.focus();
  });
  return pane;
}

function FilesPane() {
  let dir = "/home/user";
  const crumbs = h("div", { class: "crumbs" });
  const list = h("div", { class: "file-list" });
  const err = h("div");
  const viewer = h("div", {}, empty("Select a file to view or edit it."));
  const upload = h("input", { type: "file", style: "display:none" });
  const live = h("span", { class: "hint" });
  let watched = null, watchController = null, reloadTimer = null, leaveHooked = false;

  // Follow changes in the open folder (from the terminal, code or the SDK) and
  // refresh the list; bursts of changes cause one refresh.
  const watch = async () => {
    if (watched === dir) return;
    watchController?.abort();
    const mine = (watchController = new AbortController());
    watched = dir;
    live.textContent = "";
    try {
      const res = await fetch(envd(`/files/watch?path=${encodeURIComponent(dir)}`), { headers: CSRF, credentials: "same-origin", signal: mine.signal });
      if (!res.ok) throw new Error(res.statusText);
      await readNDJSON(res, (ev) => {
        if (ev.type === "start") live.textContent = "● live";
        if (ev.type === "fs") {
          clearTimeout(reloadTimer);
          reloadTimer = setTimeout(load, 200);
        }
      });
    } catch {
      // aborted, or the folder is gone: the list still works without live updates
    }
    if (watchController === mine) {
      live.textContent = "";
      watched = null;
    }
  };

  const load = async () => {
    err.replaceChildren();
    crumbs.textContent = dir;
    watch();
    if (!leaveHooked) {
      leaveHooked = true;
      onLeave(() => { watchController?.abort(); clearTimeout(reloadTimer); });
    }
    try {
      const entries = await api("GET", envd(`/files/list?path=${encodeURIComponent(dir)}`));
      entries.sort((a, b) => (a.type === "dir") === (b.type === "dir") ? a.name.localeCompare(b.name) : a.type === "dir" ? -1 : 1);
      list.replaceChildren(
        dir !== "/" ? h("button", { onclick: () => { dir = dir.replace(/\/[^/]+\/?$/, "") || "/"; load(); } }, "../") : "",
        ...entries.map((e) => h("button", {
          onclick: () => (e.type === "dir" ? ((dir = e.path), load()) : openFile(e)),
        }, e.type === "dir" ? `${e.name}/` : e.name, e.type === "file" ? h("span", { class: "size" }, fmtBytes(e.size)) : null)));
      if (!entries.length) list.append(h("div", { class: "empty", style: "margin:12px" }, "Empty folder"));
    } catch (e) {
      err.replaceChildren(notice("error", e.message));
    }
  };

  const writeFile = async (path, data) => {
    const res = await fetch(envd(`/files?path=${encodeURIComponent(path)}`), {
      method: "PUT", headers: CSRF, credentials: "same-origin", body: data,
    });
    if (!res.ok) throw new Error((await res.json().catch(() => ({}))).error || res.statusText);
  };

  const openFile = async (entry) => {
    if (entry.size > 2 * 1024 * 1024) {
      viewer.replaceChildren(notice("error", "File is larger than 2 MB; download it with the SDK instead."));
      return;
    }
    const res = await fetch(envd(`/files?path=${encodeURIComponent(entry.path)}`), { headers: CSRF, credentials: "same-origin" });
    const text = await res.text();
    const area = h("textarea", { class: "code viewer", spellcheck: "false", "aria-label": entry.path }, text);
    const status = h("span", { class: "hint" });
    viewer.replaceChildren(
      h("div", { class: "row", style: "margin-bottom:10px" },
        h("span", {}, entry.path),
        h("button", { class: "small solid", onclick: async () => { await writeFile(entry.path, area.value); status.textContent = "saved"; load(); } }, "Save"),
        h("button", { class: "small danger", onclick: async () => {
          if (!confirm(`Delete ${entry.path}?`)) return;
          await api("DELETE", envd(`/files?path=${encodeURIComponent(entry.path)}`));
          viewer.replaceChildren(empty("Deleted."));
          load();
        } }, "Delete"),
        status),
      area);
  };

  upload.addEventListener("change", async () => {
    const f = upload.files[0];
    if (!f) return;
    try {
      await writeFile(`${dir.replace(/\/$/, "")}/${f.name}`, f);
      load();
    } catch (e) {
      err.replaceChildren(notice("error", e.message));
    }
    upload.value = "";
  });

  const pane = h("div", {},
    err,
    h("div", { class: "row", style: "margin-bottom:12px" },
      h("button", { class: "small", onclick: () => upload.click() }, "Upload"),
      h("button", { class: "small", onclick: async () => {
        const name = prompt("New file name:");
        if (!name) return;
        const path = name.startsWith("/") ? name : `${dir.replace(/\/$/, "")}/${name}`;
        await writeFile(path, "");
        await load();
        openFile({ path, size: 0 });
      } }, "New file"),
      h("button", { class: "small ghost", onclick: load }, "Refresh"),
      live,
      upload),
    h("div", { class: "files" }, h("div", {}, crumbs, list), viewer));
  pane.addEventListener("shown", load);
  return pane;
}

function PreviewPane() {
  const domain = state.config.preview_domain;
  const cmdInput = h("input", { class: "grow", value: "python3 -m http.server 8000", "aria-label": "Command", spellcheck: "false" });
  const runBtn = h("button", { class: "solid" }, "Run in background");
  const runError = h("div");
  const list = h("div");
  const logTitle = h("div", { class: "hint", style: "margin-top:16px" });
  const logs = h("div", { class: "output", "data-placeholder": "Select a process to see its output." });
  let selected = null, logController = null, pollTimer = null;

  const pane = h("div", {},
    h("p", { class: "dim" }, "Start a web server (or any long-running command) in the background. It keeps running when you leave this tab, and any port it listens on gets a public URL."),
    h("div", { class: "row" }, cmdInput, runBtn), runError,
    h("h3", { class: "section-label" }, "Background processes"), list,
    logTitle, logs);

  // Preview link for a port.
  let port = null;
  if (domain) {
    port = h("input", { type: "number", min: 1, max: 65535, value: 8000, style: "width:120px", "aria-label": "Port" });
    const linkBox = h("div");
    const show = () => {
      const hostPort = location.port ? `:${location.port}` : "";
      const url = `${location.protocol}//${port.value}-${state.sandbox.sandbox_id}.${domain}${hostPort}`;
      linkBox.replaceChildren(h("div", { class: "secret" },
        h("code", {}, url),
        h("button", { class: "small", onclick: (e) => copy(url, e.currentTarget) }, "copy"),
        h("a", { class: "btn small solid", href: url, target: "_blank", rel: "noopener noreferrer" }, "Open ↗")));
    };
    port.addEventListener("input", show);
    show();
    pane.append(h("h3", { class: "section-label" }, "Preview URL"), h("div", { class: "row" }, h("span", { class: "label" }, "port"), port), linkBox);
  } else {
    pane.append(notice("error", "Preview URLs need a domain: start sandboxd with -domain (SANDBOXD_DOMAIN)."));
  }
  // Suggest the port a command mentions, e.g. "http.server 8000" or "--port 3000".
  cmdInput.addEventListener("input", () => {
    const m = cmdInput.value.match(/\b(\d{4,5})\b/);
    if (port && m && +m[1] <= 65535) {
      port.value = m[1];
      port.dispatchEvent(new Event("input"));
    }
  });

  const status = (p) => {
    if (!p.exited) return h("span", { class: "chip allow" }, "running");
    if (p.error) return h("span", { class: "chip deny" }, p.error);
    return h("span", { class: p.exit_code === 0 ? "chip" : "chip deny" }, `exit ${p.exit_code}`);
  };

  const refresh = async () => {
    let procs;
    try {
      procs = await api("GET", envd("/process"));
    } catch {
      return;
    }
    if (!procs.length) {
      list.replaceChildren(h("p", { class: "hint" }, "Nothing running yet."));
      return;
    }
    list.replaceChildren(h("div", { class: "table-wrap" }, h("table", {},
      h("thead", {}, h("tr", {}, h("th", {}, "status"), h("th", {}, "command"), h("th", {}, "pid"), h("th", {}, ""))),
      h("tbody", {}, procs.slice().reverse().map((p) => h("tr", { class: p.pid === selected ? "selected" : "" },
        h("td", {}, status(p)),
        h("td", {}, h("code", {}, p.cmd)),
        h("td", { class: "dim" }, String(p.pid)),
        h("td", { class: "actions" },
          h("button", { class: "small", onclick: () => follow(p) }, "Logs"),
          p.exited ? null : h("button", { class: "small danger", onclick: () => kill(p.pid) }, "Kill"))))))));
  };

  const follow = async (p) => {
    logController?.abort();
    const mine = (logController = new AbortController());
    selected = p.pid;
    logTitle.replaceChildren("Output of ", h("code", {}, p.cmd));
    logs.replaceChildren();
    refresh();
    const append = (cls, text) => {
      logs.append(h("pre", { class: cls }, text));
      while (logs.childNodes.length > 2000) logs.firstChild.remove();
      logs.scrollTop = logs.scrollHeight;
    };
    try {
      const res = await fetch(envd(`/process/${p.pid}/output`), { headers: CSRF, credentials: "same-origin", signal: mine.signal });
      if (!res.ok) throw new Error((await res.json().catch(() => ({}))).error || res.statusText);
      await readNDJSON(res, (ev) => {
        if (ev.type === "stdout") append("", ev.data);
        if (ev.type === "stderr") append("stderr", ev.data);
        if (ev.type === "exit") {
          append("meta", ev.error ? `[${ev.error}]` : `[exited with code ${ev.exit_code}]`);
          refresh();
        }
      });
    } catch (e) {
      if (e.name !== "AbortError") append("stderr", e.message);
    }
  };

  const kill = async (pid) => {
    try {
      await api("DELETE", envd(`/process/${pid}`));
    } catch (e) {
      runError.replaceChildren(notice("error", e.message));
    }
    refresh();
  };

  const run = async () => {
    const cmd = cmdInput.value.trim();
    if (!cmd) return;
    runBtn.disabled = true;
    runError.replaceChildren();
    try {
      const p = await api("POST", envd("/process/start"), { cmd });
      follow(p);
    } catch (e) {
      runError.replaceChildren(notice("error", e.message));
    } finally {
      runBtn.disabled = false;
    }
  };
  runBtn.addEventListener("click", run);
  cmdInput.addEventListener("keydown", (e) => { if (e.key === "Enter") run(); });

  pane.addEventListener("shown", () => {
    refresh();
    if (!pollTimer) {
      pollTimer = setInterval(refresh, 4000);
      onLeave(() => {
        clearInterval(pollTimer);
        logController?.abort();
      });
    }
  });
  return pane;
}

// ---------------------------------------------------------------- boot

async function boot() {
  if (!disconnected) {
    state.config = await api("GET", "/api/config");
    if (!state.config?.runtime) throw new Error("The sandbox server did not return its configuration.");
    state.me = await api("GET", "/auth/me").catch(() => null);
  }
  document.title = BRAND;
  window.addEventListener("hashchange", render);
  render();
}

boot().catch((e) => {
  document.getElementById("app").replaceChildren(h("div", { class: "boot" }, `Could not load ${BRAND}: ${e.message}`));
});
