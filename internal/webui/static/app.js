// Qipher web app: dashboard + Workspace. No dependencies, no
// build step for the Go server.
//
// Security: everything coming from a Lab is inserted with textContent
// (via h()), never innerHTML. HTML results render in sandboxed iframes with
// scripts disabled, and charts as data: images.

const BRAND = "Qipher";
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

const state = { me: null, config: null, lab: null };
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

// Use the supplied artwork at both wordmark and sign-in sizes.
const mark = () => h("span", { class: "brand-mark", "aria-hidden": "true" },
  h("img", { src: "/static/qipher.webp", alt: "", width: 60, height: 60 }));

const ICONS = {
  play: [["path", { d: "M6 4.7a1 1 0 0 1 1.5-.89L21 12 7.5 20.19A1 1 0 0 1 6 19.3Z", fill: "currentColor" }]],
  stop: [["path", { d: "M6 6h12v12H6z", fill: "currentColor" }]],
  loading: [["path", { d: "M21 12a9 9 0 1 1-9-9" }]],
  down: [["path", { d: "m6 9 6 6 6-6" }]],
  folder: [["path", { d: "M2 7V5a1.5 1.5 0 0 1 1.5-1.5H9L12 7h8a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V7Z" }]],
  preview: [["path", { d: "M4 4h16a2 2 0 0 1 2 2v10a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2ZM2 9h20M6 6.5h.2m3 0h.2" }]],
  restart: [["path", { d: "M3 11a9 9 0 1 1 2.3 7M3 5v6h6" }]],
  upload: [["path", { d: "M12 15V3m-5 5 5-5 5 5M3 15v4a2 2 0 0 0 2 2h14a2 2 0 0 0 2-2v-4" }]],
  book: [["path", { d: "M12 6C9 4 6 3 2 4v15c4-1 7 0 10 2 3-2 6-3 10-2V4c-4-1-7 0-10 2Zm0 0v15" }]],
  close: [["path", { d: "m6 6 12 12M6 18 18 6" }]],
  plus: [["path", { d: "M12 4v16M4 12h16" }]],
  chevron: [["path", { d: "m9 6 6 6-6 6" }]],
  clock: [["circle", { cx: 12, cy: 12, r: 9 }], ["path", { d: "M12 7v5l3 2" }]],
  activity: [["path", { d: "M2 12h5l3-9 4 18 3-9h5" }]],
  shield: [["path", { d: "M12 2 4 5v6q0 7 8 11 8-4 8-11V5zM8.5 12l2.5 2.5 4.5-5" }]],
  lock: [["rect", { x: 5, y: 10, width: 14, height: 11, rx: 2 }], ["path", { d: "M8 10V7a4 4 0 0 1 8 0v3" }]],
  wallet: [["path", { d: "M19 8V5H5a2 2 0 0 0 0 4h15v11H5a2 2 0 0 1-2-2V7m17 5h-5v5h5" }]],
  external: [["path", { d: "M5 19 19 5M6 5h13v13" }]],
  arrow: [["path", { d: "M4 12h16m-7-7 7 7-7 7" }]],
  code: [["path", { d: "m7 6-6 6 6 6m10-12 6 6-6 6M14 3l-4 18" }]],
  copy: [["rect", { x: 8, y: 8, width: 12, height: 13, rx: 2 }], ["path", { d: "M15 5a2 2 0 0 0-2-2H5a2 2 0 0 0-2 2v9a2 2 0 0 0 2 2" }]],
  check: [["path", { d: "m4 12 5 5L20 6" }]],
  overview: [[3, 3], [14, 3], [3, 14], [14, 14]].map(([x, y]) => ["rect", { x, y, width: 7, height: 7, rx: 1.5 }]),
  workspace: [["polyline", { points: "4 17 10 11 4 5" }], ["line", { x1: 12, y1: 19, x2: 20, y2: 19 }]],
  lab: [["path", { d: "M21 8l-9-5-9 5 9 5 9-5z" }], ["path", { d: "M3 8v8l9 5 9-5V8" }], ["line", { x1: 12, y1: 13, x2: 12, y2: 21 }]],
  twin: [["rect", { x: 3, y: 3, width: 12, height: 12, rx: 2 }], ["rect", { x: 9, y: 9, width: 12, height: 12, rx: 2 }]],
  agent: [["rect", { x: 4, y: 7, width: 16, height: 13, rx: 4 }], ["path", { d: "M12 7V3H9m0 9v3m6-3v3M2 12v3m20-3v3" }]],
  quantum: [["circle", { cx: 12, cy: 12, r: 1.5, fill: "currentColor" }],
    ...[-45, 45].map(angle => ["ellipse", { cx: 12, cy: 12, rx: 11, ry: 4.5, transform: `rotate(${angle} 12 12)` }])],
  keys: [["circle", { cx: 7.5, cy: 15.5, r: 4.5 }], ["path", { d: "M10.7 12.3L20 3" }], ["path", { d: "M16 7l3 3" }], ["path", { d: "M18 5l2 2" }]],
  docs: [["path", { d: "M6 3h9l4 4v14a1 1 0 0 1-1 1H6a1 1 0 0 1-1-1V4a1 1 0 0 1 1-1z" }], ["path", { d: "M15 3v4h4" }], ["line", { x1: 8, y1: 12, x2: 16, y2: 12 }], ["line", { x1: 8, y1: 16, x2: 14, y2: 16 }]],
  signout: [["path", { d: "M9 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h4" }], ["polyline", { points: "16 17 21 12 16 7" }], ["line", { x1: 21, y1: 12, x2: 9, y2: 12 }]],
  help: [["circle", { cx: 12, cy: 12, r: 10 }], ["path", { d: "M9.5 9a2.5 2.5 0 0 1 5 0c0 1.5-2.5 2-2.5 4" }], ["circle", { cx: 12, cy: 17, r: 0.6, fill: "currentColor", stroke: "none" }]],
};
const icon = (name) => svg({ width: 18, height: 18, viewBox: "0 0 24 24", "stroke-width": "1.5", "stroke-linecap": "round", "stroke-linejoin": "round" }, ICONS[name]);

/** Shared panel heading and content. */
function panel(title, meta, ...body) {
  return h("section", { class: "panel" },
    h("header", { class: "panel-head" },
      h("span", { class: "title" }, title),
      meta ? h("span", { class: "meta" }, meta) : null),
    body);
}
const padded = (...children) => h("div", { class: "panel-body" }, children);
const chip = (text, tone = "") => h("span", { class: `chip ${tone}` }, text);
const notice = (kind, text) => h("div", { class: `notice ${kind}`, role: "status" }, text);
const empty = (text) => h("div", { class: "empty" }, text);

// Share one animation frame across dynamically mounted cards. The CSS owns
// the hover/leave transition, including when the pointer exits the window.
const cardMotion = matchMedia("(hover: hover) and (pointer: fine) and (prefers-reduced-motion: no-preference)");
let lightFrame;
document.addEventListener("pointermove", (event) => {
  if (!cardMotion.matches || event.pointerType === "touch" || event.buttons || !(event.target instanceof Element)) return;
  const card = event.target.closest(".overview-metric, .panel:not(.overview-metrics), .auth-box, .connect-hero");
  if (!card) return;
  const { clientX, clientY } = event;
  cancelAnimationFrame(lightFrame);
  lightFrame = requestAnimationFrame(() => {
    if (!card.isConnected) return;
    const { left, top, width, height } = card.getBoundingClientRect();
    if (!width || !height) return;
    card.style.setProperty("--light-x", ((clientX - left) / width).toFixed(3));
    card.style.setProperty("--light-y", ((clientY - top) / height).toFixed(3));
  });
}, { passive: true });

function pageHead(path, title, sub, action) {
  return h("div", { class: "page-head", "data-section": path },
    h("div", {},
      h("h1", { class: "headline" }, title),
      sub ? h("div", { class: "sub" }, sub) : null),
    action || null);
}

// ---------------------------------------------------------------- API helpers

// Older servers still use the original term in error responses. Leave code,
// file contents and terminal output exactly as the Lab returned them.
function apiError(message) {
  return String(message)
    .replace(/^sandbox limit reached \((\d+)\); kill one first$/, "Lab limit reached ($1). Stop a Lab first.")
    .replace(/^sandbox (not found|is not reachable)$/, "Lab $1")
    .replace(/^failed to (start|initialize) sandbox$/, "Could not $1 the Lab.")
    .replace(/^the sandbox stopped: it /, "The Lab stopped because it ")
    .replace(/^the sandbox stopped: (.+)$/, "The Lab stopped ($1).")
    .replace(/^(nothing is listening on port \d+) in the sandbox$/, "$1 in the Lab")
    .replace(/ in this sandbox$/, " in this Lab");
}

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
    const err = new Error(apiError(data?.error || res.statusText));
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
    throw new Error(apiError(d?.error || res.statusText));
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

const envd = (path) => `/sandboxes/${state.lab.sandbox_id}/envd${path}`;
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
  if (btn.dataset.copying) return;
  btn.dataset.copying = "true";
  const label = btn.getAttribute("aria-label");
  const children = Array.from(btn.childNodes);
  try {
    await navigator.clipboard.writeText(text);
    btn.replaceChildren(icon("check"));
    if (btn.classList.contains("copy-step")) btn.setAttribute("aria-label", "Copied");
    else btn.append("Copied");
  } catch {
    btn.replaceChildren("Select and copy");
    btn.setAttribute("aria-label", "Select and copy");
  }
  setTimeout(() => {
    btn.replaceChildren(...children);
    if (label) btn.setAttribute("aria-label", label);
    else btn.removeAttribute("aria-label");
    delete btn.dataset.copying;
  }, 1600);
}
const shortAddress = (a) => (a ? `${a.slice(0, 6)}…${a.slice(-4)}` : "");
/** What to call the signed-in person: their email, or their wallet address. */
const displayName = (me) => me.email || shortAddress(me.wallet_address);
const initials = (me) => (me.email ? me.email.replace(/@.*/, "").slice(0, 2).toUpperCase() : "0x");
const go = (page) => () => (location.hash = `#/${page}`);

// ---------------------------------------------------------------- shell & routing

const PAGES = {
  overview: { label: "Overview", view: Overview },
  workspace: { label: "Workspace", view: Workspace },
  keys: { label: "API keys", view: Keys },
  lab: { label: "Lab", view: Lab },
  docs: { label: "Docs", view: Docs },
};

function route() {
  const name = location.hash.replace(/^#\/?/, "").split("/")[0];
  // Keep existing dashboard bookmarks working.
  if (name === "playground") return "workspace";
  if (name === "sandboxes") return "lab";
  return Object.hasOwn(PAGES, name) ? name : "overview";
}

function topbar(current) {
  return h("header", { class: current ? "topbar" : "topbar auth-nav" },
    h("a", { class: "wordmark", href: "#/overview", "aria-label": BRAND }, mark(), BRAND),
    current && h("div", { class: "breadcrumb" }, current === "lab" ? "Platform" : "Dashboard",
      icon("chevron"), h("strong", {}, PAGES[current].label)),
    !current && h("button", { class: "auth-docs ghost", type: "button", "aria-haspopup": "dialog", onclick: openDocs }, icon("book"), h("span", {}, "Docs")),
    disconnected ? h("span", { class: "status-dot disconnected" }, "API disconnected")
      : h("span", { class: "status-dot" }, "API connected"),
    disconnected && h("button", {
      class: "wallet-link", disabled: true, title: "Connect a Lab server to sign in",
      "aria-label": "Sign in with MetaMask",
    }, icon("wallet"), h("span", {}, "Sign in with "), "MetaMask"));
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
  const main = h("main", { id: "main", class: "main grid-ground", "data-page": current });
  const navItem = (id) => available(id)
    ? h("a", { class: "rail-row", href: `#/${id}`, "aria-current": id === current ? "page" : null }, icon(id), PAGES[id].label)
    : h("button", { class: "rail-row", disabled: true, title: "Connect a Lab server to enable this section" }, icon(id), PAGES[id].label, icon("lock"));
  const productLink = (id, label, symbol = id) => h("a", {
    class: "rail-row", href: `https://qipher.xyz/#${id}`, target: "_blank", rel: "noopener noreferrer",
    title: `Qipher ${label} (opens in a new tab)`,
  }, icon(symbol), label, icon("external"));
  const rail = h("nav", { class: "rail", "aria-label": "Sections" },
    h("div", { class: "rail-section" },
      h("div", { class: "rail-label" }, "Dashboard"),
      navItem("overview"), navItem("workspace"), navItem("keys")),
    h("section", { class: "rail-section rail-platform", "aria-labelledby": "platform-heading" },
      h("h2", { id: "platform-heading" }, "Platform"),
      navItem("lab"),
      productLink("twin", "Twin"),
      productLink("agent", "Agent"),
      productLink("quantum", "Quantum"),
      productLink("confidential", "Confidential", "shield")),
    h("div", { class: "rail-section" },
      h("div", { class: "rail-label" }, "Resources"),
      navItem("docs")),
    state.me && h("div", { class: "rail-foot" },
      h("button", { class: "rail-row", title: "Sign out", "aria-label": "Sign out", onclick: logout }, icon("signout"), h("span", {}, "Sign out")),
      h("a", { class: "rail-row help", href: "https://github.com/usamar98/qipher-updated#readme", target: "_blank", rel: "noopener noreferrer" }, icon("help"), h("span", {}, "Get Help")),
      h("div", { class: "rail-user" },
        h("span", { class: "avatar", "aria-hidden": "true" }, initials(state.me)),
        h("div", { style: "min-width:0;flex:1" },
          h("div", { class: "truncate", style: "font-size:12px;line-height:1.2", title: state.me.email || state.me.wallet_address }, displayName(state.me)),
          h("div", { class: "truncate faint" }, state.me.email ? "Signed in" : "Connected wallet")))));

  root.replaceChildren(topbar(current), h("div", { class: "shell" }, rail, main));
  try {
    await PAGES[current].view(main);
  } catch (err) {
    if (err.status === 401) { state.me = null; return render(); }
    main.append(panel("UNAVAILABLE", "CONTROL PLANE", padded(h("span", { class: "dim" }, err.message))));
  }
}

async function logout() {
  await api("POST", "/auth/logout").catch(() => {});
  state.me = null;
  state.lab = null;
  render();
}

// ---------------------------------------------------------------- sign in

// Always show the recovery warning before requesting a wallet connection.
function walletSection(inviteInput, onNeedsInvite, startNotice) {
  const box = h("div", { class: "wallet" });
  const error = h("div");
  if (startNotice) error.replaceChildren(notice("", startNotice));

  const run = async (button) => {
    error.replaceChildren();
    const provider = window.ethereum?.providers?.find(p => p.isMetaMask) || window.ethereum;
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
      // Never ask the wallet to sign a challenge intended for a different site.
      if (typeof message !== "string" ||
          !message.startsWith(`${location.host} wants you to sign in with your Ethereum account:\n${address}\n`) ||
          !message.includes(`\nURI: https://${location.host}\n`)) {
        throw new Error("The sign-in message doesn’t match this site or wallet. Refresh the page and try again.");
      }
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
    h("button", { type: "button", class: "solid auth-submit", onclick: showWarning },
      h("img", { src: "/static/metamask.svg", alt: "", width: 25, height: 24 }), "Continue with MetaMask", icon("arrow")),
    error);
  const showWarning = () => {
    const cancel = () => {
      showButton();
      box.querySelector(".auth-submit").focus({ preventScroll: true });
    };
    const go = h("button", { type: "button", class: "solid", onclick: () => run(go) }, "I understand — continue");
    box.replaceChildren(h("div", { class: "wallet-warning", role: "alertdialog", "aria-label": "Before you use a wallet" },
      h("strong", {}, icon("wallet"), "Keep access to your wallet."),
      h("p", { class: "dim" }, "If you lose access to this wallet, you can’t recover your Qipher account, API keys or Labs."),
      h("div", { class: "row" }, go, h("button", { type: "button", onclick: cancel }, "Cancel")),
      error));
    go.focus({ preventScroll: true });
  };
  showButton();
  return box;
}

function AuthPage() {
  const invite = h("input", { id: "invite-code", type: "text", autocomplete: "off", placeholder: "Enter your invite code" });
  const fields = h("div");
  const account = h("div");
  const requestInvite = () => {
    fields.replaceChildren(h("div", { class: "field" },
      h("label", { class: "field-label", for: "invite-code" }, "Invite code"), invite));
    account.replaceChildren(walletSection(invite, requestInvite, "This wallet needs a valid invite code to create an account."));
    invite.focus();
  };
  account.append(walletSection(null, requestInvite));
  return h("main", { id: "main", class: "auth-ground" },
    h("div", { class: "auth-layout" },
      h("div", { class: "auth-art", "aria-hidden": "true" },
        h("img", { src: "/static/lab-core.webp", alt: "", width: 1254, height: 1254, fetchpriority: "high" })),
      h("section", { class: "auth-box", "aria-labelledby": "signin-title" },
        h("div", { class: "auth-emblem" }, mark()),
        h("h1", { id: "signin-title", class: "headline" }, "Sign in to Qipher"),
        h("p", { class: "lede" }, "Connect your wallet to open your Workspace and manage your Labs."),
        fields, account,
        h("p", { class: "auth-foot" }, icon("lock"), "No gas fees or transactions"),
        h("div", { class: "auth-install" }, "Need a wallet?",
          h("a", { href: "https://metamask.io/download/", target: "_blank", rel: "noopener noreferrer" }, "Get MetaMask", icon("external"))))));
}

// ---------------------------------------------------------------- overview

const tile = (glyph, label, value, detail) => h("div", { class: "overview-metric" },
  h("dt", {}, glyph, label),
  h("dd", {}, value, detail && h("span", {}, detail)));

async function Overview(main) {
  if (disconnected) {
    main.append(
      h("section", { class: "connect-hero" },
        h("div", { class: "hero-copy" },
          h("div", { class: "eyebrow" }, icon("lab"), "Lab setup"),
          h("h1", { class: "headline" }, "Connect your Lab server"),
          h("p", { class: "dim" }, "Once your server is online, sign in with MetaMask to run code in isolated Linux environments and manage API keys."),
          h("div", { class: "row" },
            h("a", { class: "btn solid", href: "https://github.com/usamar98/qipher-updated#vercel-dashboard" }, "Server setup", icon("external")),
            h("button", { onclick: go("docs") }, "Read the docs", icon("arrow"))))),
      panel([icon("code"), "Quickstart"], "Python SDK", padded(
        h("p", { class: "dim" }, "Once connected, replace the example URL and API key with your own."),
        quickstartSnippet())));
    return;
  }
  const [running, usage] = await Promise.all([api("GET", "/sandboxes"), api("GET", "/usage")]);
  const runtime = state.config.runtime;
  main.append(
    pageHead("overview", "Overview", null,
      h("button", { class: "solid", onclick: go("workspace") }, icon("workspace"), "Open Workspace")),
    h("dl", { class: "panel overview-metrics", "aria-label": "Workspace usage" },
      tile(icon("activity"), "Running now", running.length, `/ ${state.config.max_sandboxes}`),
      tile(icon("lab"), "Lab starts", usage.sandboxes, "last 30 days"),
      tile(icon("clock"), "Compute minutes", usage.sandbox_minutes.toFixed(1), "last 30 days"),
      tile(icon("shield"), "Isolation runtime", runtime === "gvisor" ? "gVisor" : runtime === "firecracker" ? "Firecracker" : runtime)),
    h("section", { class: "panel overview-quickstart" },
      h("div", { class: "guide-intro" },
        h("div", { class: "guide-art", "aria-hidden": "true" }),
        h("div", { class: "guide-copy" },
          h("h2", { class: "headline" }, "Python quickstart"),
          h("p", { class: "dim" }, "Use the Python SDK to run code in an isolated Lab."),
          h("div", { class: "row guide-actions" },
            h("button", { onclick: go("keys") }, icon("keys"), "Create an API key"),
            h("button", { class: "ghost", onclick: go("docs") }, "Read the docs", icon("arrow"))))),
      quickstartSnippet()),
    h("section", { class: "panel overview-history" },
      h("header", { class: "panel-head" },
        h("h2", { class: "title" }, icon("lab"), "Recent Lab activity"),
        h("button", { class: "small ghost", onclick: go("lab") }, "Manage", icon("arrow"))),
      historyTable(usage.recent)));
}

function codeBlock(title, parts) {
  const code = h("code", {}, parts);
  return h("div", { class: "code-block" },
    h("pre", { class: "snippet" }, code),
    h("button", {
      type: "button", class: "copy-step ghost", "aria-label": "Copy " + title, title: "Copy code",
      onclick: (e) => copy(code.textContent, e.currentTarget),
    }, icon("copy")));
}

function quickstartSnippet() {
  const step = (n, title, ...parts) => h("div", { class: "step" },
    h("div", { class: "step-title" }, h("span", {}, n), title), codeBlock(title, parts));
  const kw = (word) => h("span", { class: "keyword" }, word);
  const value = (text) => h("span", { class: "literal" }, text);
  const fn = (text) => h("span", { class: "function" }, text);
  return h("div", { class: "steps" },
    step("1", "Install the SDK", kw("pip"), " install ", value("https://app.qipher.xyz/qipher-lab.tar.gz")),
    step("2", "Set credentials",
      kw("export"), " LAB_API_URL=", h("wbr"), value(disconnected ? "https://lab.example.com" : document.documentElement.dataset.apiOrigin || location.origin), "\n",
      kw("export"), " LAB_API_KEY=", value("sk_...")),
    step("3", "Run Python",
      kw("from"), " qipher_lab ", kw("import"), " Lab\n\n",
      kw("with"), " Lab.", fn("create"), "() ", kw("as"), " lab:\n",
      "    ", fn("print"), "(lab.", fn("run_code"), "(", value('"1 + 1"'), ").text)   ", h("span", { class: "c" }, "# 2")));
}

const END_TONE = { timeout: "challenge", "init failed": "deny" };

// Keep the column labels next to their values when a table stacks on a phone.
function recordTable(labels, rows) {
  for (const row of rows) {
    labels.forEach((label, i) => { if (label) row.cells[i].dataset.label = label; });
  }
  return h("div", { class: "table-wrap records" }, h("table", {},
    h("thead", {}, h("tr", {}, labels.map((label) => h("th", { scope: "col", class: label ? null : "actions" }, label || "Actions")))),
    h("tbody", {}, rows)));
}

function historyTable(rows) {
  if (!rows.length) return empty("Start a Lab in the Workspace or with the SDK to see it here.");
  return recordTable(["Lab", "Template", "Started", "Duration", "Status"],
    rows.map((r) => {
      const end = r.ended_at ? new Date(r.ended_at) : new Date();
      return h("tr", {},
        h("td", { class: "mono" }, r.sandbox_id),
        h("td", { class: "dim" }, r.template),
        h("td", { class: "dim" }, fmtTime(r.started_at)),
        h("td", { class: "dim" }, fmtDuration((end - new Date(r.started_at)) / 1000)),
        h("td", {}, r.ended_at ? chip(r.end_reason || "ended", END_TONE[r.end_reason] || "") : chip("running", "allow")));
    }));
}

// ---------------------------------------------------------------- Lab

async function Lab(main) {
  const runningPanel = h("div");
  const historyPanel = h("div");
  main.append(
    pageHead("lab", "Lab", "Qipher deletes each Lab when you stop it or its time runs out.",
      h("button", { class: "solid", onclick: go("workspace") }, icon("plus"), "New Lab")),
    runningPanel, historyPanel);

  const refresh = async () => {
    const [running, usage] = await Promise.all([api("GET", "/sandboxes"), api("GET", "/usage")]);
    runningPanel.replaceChildren(panel([icon("lab"), "Running"], `${running.length} of ${state.config.max_sandboxes}`,
      running.length ? recordTable(["Lab", "Template", "Created", "Time left", ""],
        running.map((sb) => h("tr", {},
          h("td", { class: "mono" }, sb.sandbox_id),
          h("td", { class: "dim" }, sb.template),
          h("td", { class: "dim" }, fmtTime(sb.created_at)),
          h("td", {}, chip(fmtDuration(remaining(sb.expires_at)), remaining(sb.expires_at) < 60 ? "challenge" : "allow")),
          h("td", { class: "actions" },
            h("div", { class: "row" },
              h("button", { class: "small", onclick: () => { state.lab = sb; location.hash = "#/workspace"; } }, "Open", icon("arrow")),
              h("button", { class: "small danger", onclick: async () => { await killLab(sb.sandbox_id); refresh(); } }, "Kill"))))))
        : empty("No Lab is running.")));
    historyPanel.replaceChildren(panel([icon("clock"), "History"], "Last 20", historyTable(usage.recent)));
  };
  await refresh();
  const timer = setInterval(() => refresh().catch(() => {}), 5000);
  onLeave(() => clearInterval(timer));
}

async function killLab(id) {
  await api("DELETE", `/sandboxes/${id}`);
  if (state.lab?.sandbox_id === id) state.lab = null;
}

// ---------------------------------------------------------------- API keys

async function Keys(main) {
  const listPanel = h("div");
  const created = h("div");
  const name = h("input", { "aria-label": "Key name", placeholder: "Key name, e.g. my-agent", maxlength: 64 });
  const createBtn = h("button", { class: "solid", type: "submit" }, icon("plus"), "Create key");

  const refresh = async () => {
    const keys = await api("GET", "/api-keys");
    listPanel.replaceChildren(panel([icon("keys"), "Your keys"], `${keys.length} active`,
      keys.length ? recordTable(["Name", "Key", "Created", "Last used", ""],
        keys.map((k) => h("tr", {},
          h("td", {}, k.name),
          h("td", { class: "dim mono" }, `${k.prefix}…`),
          h("td", { class: "dim" }, fmtTime(k.created_at)),
          h("td", {}, k.last_used_at ? h("span", { class: "dim" }, fmtTime(k.last_used_at)) : chip("never")),
          h("td", { class: "actions" }, h("button", {
            class: "small danger",
            onclick: async () => {
              if (!confirm(`Revoke key "${k.name}"? Programs using it will stop working.`)) return;
              await api("DELETE", `/api-keys/${k.id}`);
              refresh();
            },
          }, "Revoke")))))
        : empty("No API keys yet. Create one above to use the SDK.")));
  };

  main.append(
    pageHead("api-keys", "API keys", "Keys let your code and AI agents create Labs. Treat them like passwords."),
    panel([icon("lock"), "Create a key"], "Shown once",
      padded(
        h("form", {
          class: "row key-form",
          onsubmit: async (e) => {
            e.preventDefault();
            createBtn.disabled = true;
            try {
              const res = await api("POST", "/api-keys", { name: name.value });
              const copyBtn = h("button", { class: "small", type: "button", onclick: (ev) => copy(res.key, ev.currentTarget) }, icon("copy"), "Copy");
              created.replaceChildren(
                h("div", { class: "secret" }, h("code", {}, res.key), copyBtn),
                h("p", { class: "key-reminder" }, "Copy your key now. You won’t be able to see it again."));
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

function openDocs() {
  const content = h("div", { class: "docs-content" });
  const modal = h("dialog", { class: "docs-dialog", "aria-label": "Qipher documentation" },
    h("header", { class: "docs-bar" }, icon("book"), "Python SDK reference",
      h("button", { class: "ghost small", "aria-label": "Close documentation", onclick: () => modal.close() }, icon("close"))),
    content);
  Docs(content, true);
  modal.addEventListener("close", () => modal.remove(), { once: true });
  modal.addEventListener("click", (e) => { if (e.target === modal) modal.close(); });
  document.body.append(modal);
  modal.showModal();
}

function Docs(main, embedded = false) {
  const section = (title, meta, intro, code) => panel(title, meta,
    padded(intro ? h("p", { class: "dim" }, intro) : null, codeBlock(title, code)));
  if (!embedded) main.append(pageHead("docs", "Python SDK reference"));
  main.append(
    panel([icon("code"), "Quickstart"], "3 steps", padded(quickstartSnippet())),
    section("Lab", "Lifecycle", "A Lab is an isolated Linux machine. Qipher deletes it when you stop it or its time runs out.",
      `from qipher_lab import Lab

lab = Lab.create("code-interpreter", timeout=300, metadata={"user": "42"})
lab.set_timeout(600)          # extend by resetting the timer to 10 minutes
Lab.list()                    # your running Labs
lab = Lab.connect(lab.lab_id)
lab.kill()`),
    section("Run Python", "Persistent kernel", "Variables and imports persist between calls, like notebook cells. Charts and tables come back as rich results.",
      `ex = lab.run_code("import pandas as pd\\ndf = pd.DataFrame({'x': [1, 2, 3]})\\nint(df.x.sum())")
ex.text            # '6'  (last expression)
ex.logs.stdout     # printed output
ex.results         # Result(text, html, png) — tables and matplotlib charts
ex.error           # ExecutionError(name, value, traceback) or None
lab.run_code("for i in range(3): print(i)", on_stdout=print)   # stream output`),
    section("Run commands", "Shell", null,
      `r = lab.commands.run("pip install requests && python3 -V", timeout=120, on_stdout=print)
r.exit_code, r.stdout, r.stderr`),
    section("Background commands", "SDK 0.3.0+", "The call returns immediately. The command runs until it exits, you stop it, or the Lab ends.",
      `h = lab.commands.run("python3 train.py", background=True, timeout=None)
h.output().stdout            # output so far
h.send_stdin("yes\\n")
r = h.wait(on_stdout=print)  # stream until it exits
lab.commands.list()          # [ProcessInfo(pid, cmd, started_at, exited, exit_code, error)]
lab.commands.connect(pid)    # from another program
h.kill()`),
    section("Terminal", "PTY · SDK 0.2.0+", "The interactive terminal supports full-screen programs, Ctrl+C and resizing. Output arrives as raw bytes.",
      `term = lab.pty.create(cols=120, rows=40, on_data=sys.stdout.buffer.write)
term.send_stdin("top\\n")
term.send_stdin("q")         # b"\\x03" is Ctrl+C
term.resize(100, 30)
term.send_stdin("exit\\n")
term.wait()                  # exit code`),
    section("Files", "Read · Write · List", null,
      `lab.files.write("data/input.csv", "a,b\\n1,2\\n")
lab.files.read("data/input.csv")
lab.files.list("data")       # [EntryInfo(name, path, type, size)]
w = lab.files.watch_dir("data", lambda ev: print(ev.type, ev.name), recursive=True)
w.stop()
lab.files.remove("data")`),
    section("Preview URLs", "Public", "Any server listening inside the Lab gets a public HTTPS URL.",
      `lab.commands.run("python3 -m http.server 8000", background=True, timeout=None)
lab.get_url(8000)   # https://8000-<lab-id>.${state.config?.preview_domain || "<domain>"}`));
}

// ---------------------------------------------------------------- Workspace

async function Workspace(main) {
  const top = h("div", { class: "pg-setup" });
  const body = h("div", { class: "pg-workspace" });
  main.append(
    pageHead("workspace", "Workspace", "Run Python, work in a terminal and preview web apps in an isolated Lab."),
    top, body);

  if (state.lab) {
    try {
      state.lab = await api("GET", `/sandboxes/${state.lab.sandbox_id}`);
    } catch {
      state.lab = null;
    }
  }

  const drawStart = async () => {
    const title = h("h2", { class: "headline" }, "No Lab running");
    const guidance = h("p", {}, "Choose a template and lifetime above, then start your Lab.");
    body.replaceChildren(h("section", { class: "panel pg-idle" },
      h("div", { class: "pg-illustration", "aria-hidden": "true" },
        h("div", { class: "pg-screen" }, icon("workspace")),
        h("div", { class: "pg-cube" }, icon("lab"))),
      title, guidance));
    const running = await api("GET", "/sandboxes").catch(() => []);
    if (running.length) {
      title.textContent = "Choose a Lab";
      guidance.textContent = "Open a running Lab above or start a new one.";
    }
    const err = h("div");
    const tpl = h("select", { "aria-label": "Template" }, state.config.templates.map((t) =>
      h("option", { value: t, selected: t === state.config.default_template }, t)));
    const maxMin = Math.floor(state.config.max_timeout / 60);
    const life = h("select", { "aria-label": "Lifetime" }, [5, 15, 30, 60].filter((m) => m <= maxMin).map((m) =>
      h("option", { value: m * 60 }, `${m} min`)));
    const startBtn = h("button", {
      class: "solid pg-start",
      onclick: async () => {
        startBtn.disabled = true;
        startBtn.replaceChildren(icon("loading"), "Starting…");
        err.replaceChildren();
        try {
          const t0 = performance.now();
          state.lab = await api("POST", "/sandboxes", { template: tpl.value, timeout: Number(life.value) });
          state.lab.startedIn = Math.round(performance.now() - t0);
          drawLab();
        } catch (e) {
          err.replaceChildren(notice("error", e.message));
          startBtn.disabled = false;
          startBtn.replaceChildren(icon("play"), "Start Lab");
        }
      },
    }, icon("play"), "Start Lab");
    const field = (label, glyph, control) => h("label", { class: "pg-field" }, label,
      h("span", { class: "pg-select" }, glyph, control, icon("down")));
    top.replaceChildren(h("section", { class: "panel", "aria-label": "New Lab" }, padded(err,
      h("div", { class: "pg-launch" },
        field("Template", icon("lab"), tpl),
        field("Lifetime", icon("clock"), life),
        startBtn),
      running.length ? h("div", { class: "row pg-resume" },
        h("span", { class: "dim" }, "Open a running Lab"),
        running.map((sb) => h("button", { class: "small", onclick: () => { state.lab = sb; drawLab(); } }, icon("lab"), sb.sandbox_id))) : null)));
  };

  const drawLab = () => {
    const sb = state.lab;
    const left = chip("", "allow");
    const tick = () => {
      const r = remaining(sb.expires_at);
      left.textContent = r > 0 ? `${fmtDuration(r)} left` : "expired";
      left.className = `chip ${r < 60 ? "challenge" : "allow"}`;
      if (r <= 0) { clearInterval(timer); state.lab = null; drawStart(); }
    };
    const timer = setInterval(tick, 1000);
    onLeave(() => clearInterval(timer));
    tick();
    const extend = async () => {
      const seconds = Math.round(Math.min(state.config.max_timeout, Math.max(300, remaining(sb.expires_at) + 300)));
      const info = await api("POST", `/sandboxes/${sb.sandbox_id}/timeout`, { timeout: seconds });
      state.lab = { ...sb, ...info };
      clearInterval(timer);
      drawLab();
    };
    top.replaceChildren(h("section", { class: "panel pg-session", "aria-label": "Active Lab" }, padded(h("div", { class: "toolbar" },
      h("div", { class: "pg-identity" }, icon("lab"),
        h("div", {},
          h("div", { class: "row" }, h("code", {}, sb.sandbox_id), chip("Running", "allow")),
          h("div", { class: "pg-details" }, sb.template,
            sb.startedIn ? ` · started in ${sb.startedIn} ms` : null))),
      h("span", { class: "push" },
        h("span", { class: "pg-timer" }, icon("clock"), left),
        h("button", { class: "small", onclick: extend }, "+5 min"),
        h("button", { class: "small danger", onclick: async () => {
          clearInterval(timer);
          await killLab(sb.sandbox_id).catch(() => {});
          drawStart();
        } }, icon("stop"), "Kill"))))));
    body.replaceChildren(LabTabs());
  };

  state.lab ? drawLab() : await drawStart();
}

function LabTabs() {
  const tabs = [["python", "Python", icon("code")], ["terminal", "Terminal", icon("workspace")],
    ["files", "Files", icon("folder")], ["preview", "Preview", icon("preview")]];
  const panes = { python: PythonPane(), terminal: TerminalPane(), files: FilesPane(), preview: PreviewPane() };
  const bar = h("div", { class: "pg-tabs", role: "tablist", "aria-label": "Lab tools" });
  const content = h("div", { class: "pg-body", role: "tabpanel", id: "pg-tool" });
  const select = (id) => {
    tabs.forEach(([t], i) => {
      const tab = bar.children[i];
      tab.classList.toggle("active", t === id);
      tab.setAttribute("aria-selected", String(t === id));
      tab.tabIndex = t === id ? 0 : -1;
    });
    content.setAttribute("aria-labelledby", `pg-tab-${id}`);
    content.replaceChildren(panes[id]);
    panes[id].dispatchEvent(new Event("shown"));
  };
  // Moving focus alone should never launch a terminal session.
  tabs.forEach(([id, label, glyph], index) => {
    bar.append(h("button", {
      role: "tab", id: `pg-tab-${id}`, "aria-controls": "pg-tool", onclick: () => select(id),
      onkeydown: (event) => {
        const count = tabs.length;
        const next = { ArrowLeft: (index + count - 1) % count, ArrowRight: (index + 1) % count, Home: 0, End: count - 1 };
        if (!Object.hasOwn(next, event.key)) return;
        event.preventDefault();
        bar.children[next[event.key]].focus();
      },
    }, glyph, label));
  });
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
  body { margin: 0; background: #12101e; color: #f2effc; font: 12px/1.45 ui-monospace, SFMono-Regular, Menlo, monospace; }
  table { border-collapse: collapse; font-variant-numeric: tabular-nums; border: 0; color: #f2effc; font: inherit; }
  th, td { padding: 6px 14px; border: 0; border-bottom: 1px solid #262137; text-align: right; }
  thead th { color: #b3acca; font-weight: 400; letter-spacing: .08em; border-bottom: 1px solid #38304d; }
  tbody th { color: #9189aa; font-weight: 400; }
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
  const out = h("div", { class: "output", "data-placeholder": "Run your code to see the output here." });
  const runBtn = h("button", { class: "solid pg-run", "aria-keyshortcuts": "Control+Enter Meta+Enter" }, icon("play"), "Run");
  let controller = null;

  const run = async () => {
    if (controller) { controller.abort(); return; }
    controller = new AbortController();
    runBtn.replaceChildren(icon("stop"), "Stop");
    out.replaceChildren();
    const t0 = performance.now();
    try {
      await stream(envd("/code/run"), { code: editor.value, timeout_ms: 120000 }, (ev) => appendOutput(out, ev), controller.signal);
      out.append(h("pre", { class: "meta" }, `finished in ${Math.round(performance.now() - t0)} ms`));
    } catch (e) {
      out.append(h("pre", { class: "stderr" }, e.name === "AbortError" ? "Stopped." : e.message));
    } finally {
      controller = null;
      runBtn.replaceChildren(icon("play"), "Run");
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
  return h("div", { class: "pg-python" },
    editor,
    h("div", { class: "row pg-editor-actions" },
      runBtn,
      h("button", { onclick: async () => { await api("POST", envd("/code/restart")); out.replaceChildren(h("pre", { class: "meta" }, "Kernel restarted: variables cleared.")); } }, icon("restart"), "Restart kernel"),
      h("span", { class: "hint pg-shortcut" }, h("kbd", {}, "Ctrl"), "+", h("kbd", {}, "Enter"), " to run")),
    h("div", { class: "row pg-output-head" },
      h("h3", { class: "section-label" }, "Output"),
      h("button", { class: "small ghost", onclick: () => out.replaceChildren() }, "Clear")),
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
 * A real terminal (PTY) in the Lab. The session lives in the Lab,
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
      if (!res.ok) throw new Error(apiError((await res.json().catch(() => ({}))).error || res.statusText));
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
      term.write(`\r\n${apiError(data.error || res.statusText)}\r\n`);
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

  const pane = h("div", { class: "pg-terminal" },
    screen,
    h("div", { class: "row pg-terminal-foot" },
      h("button", { class: "small", onclick: restart }, icon("plus"), "New session"),
      h("span", { class: "hint" }, "Ctrl+C interrupts a command. Your session stays open across tabs."),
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
        theme: { background: "#0d0a17", foreground: "#f2effc", cursor: "#b78bff", selectionBackground: "#51377d" },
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
        dir !== "/" ? h("button", { onclick: () => { dir = dir.replace(/\/[^/]+\/?$/, "") || "/"; load(); } }, icon("folder"), "../") : "",
        ...entries.map((e) => h("button", {
          onclick: () => (e.type === "dir" ? ((dir = e.path), load()) : openFile(e)),
        }, e.type === "dir" ? icon("folder") : icon("docs"),
        h("span", { class: "pg-file-name" }, e.type === "dir" ? `${e.name}/` : e.name),
        e.type === "file" ? h("span", { class: "size" }, fmtBytes(e.size)) : null)));
      if (!entries.length) list.append(h("div", { class: "empty", style: "margin:12px" }, "Empty folder"));
    } catch (e) {
      err.replaceChildren(notice("error", e.message));
    }
  };

  const writeFile = async (path, data) => {
    const res = await fetch(envd(`/files?path=${encodeURIComponent(path)}`), {
      method: "PUT", headers: CSRF, credentials: "same-origin", body: data,
    });
    if (!res.ok) throw new Error(apiError((await res.json().catch(() => ({}))).error || res.statusText));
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
        h("span", { class: "pg-file-name" }, entry.path),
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

  const pane = h("div", { class: "pg-files" },
    err,
    h("div", { class: "row pg-file-actions" },
      h("button", { class: "small", onclick: () => upload.click() }, icon("upload"), "Upload"),
      h("button", { class: "small", onclick: async () => {
        const name = prompt("New file name:");
        if (!name) return;
        const path = name.startsWith("/") ? name : `${dir.replace(/\/$/, "")}/${name}`;
        await writeFile(path, "");
        await load();
        openFile({ path, size: 0 });
      } }, icon("plus"), "New file"),
      h("button", { class: "small ghost", onclick: load }, icon("restart"), "Refresh"),
      live,
      upload),
    h("div", { class: "files" }, h("div", {}, crumbs, list), viewer));
  pane.addEventListener("shown", load);
  return pane;
}

function PreviewPane() {
  const domain = state.config.preview_domain;
  const cmdInput = h("input", { class: "grow", value: "python3 -m http.server 8000", "aria-label": "Command", spellcheck: "false" });
  const runBtn = h("button", { class: "solid" }, icon("play"), "Run in background");
  const runError = h("div");
  const list = h("div");
  const logTitle = h("div", { class: "hint", style: "margin-top:16px" });
  const logs = h("div", { class: "output", "data-placeholder": "Select a process to see its output." });
  let selected = null, logController = null, pollTimer = null;

  const pane = h("div", { class: "pg-preview" },
    h("p", { class: "dim" }, "Run a server or a command in the background. It keeps running across tabs, and each listening port gets a public URL."),
    h("div", { class: "row pg-command" }, cmdInput, runBtn), runError,
    h("h3", { class: "section-label" }, "Background processes"), list,
    logTitle, logs);

  // Preview link for a port.
  let port = null;
  if (domain) {
    port = h("input", { type: "number", min: 1, max: 65535, value: 8000, style: "width:120px", "aria-label": "Port" });
    const linkBox = h("div");
    const show = () => {
      const hostPort = location.port ? `:${location.port}` : "";
      const url = `${location.protocol}//${port.value}-${state.lab.sandbox_id}.${domain}${hostPort}`;
      linkBox.replaceChildren(h("div", { class: "secret" },
        h("code", {}, url),
        h("button", { class: "small", onclick: (e) => copy(url, e.currentTarget) }, icon("copy"), "Copy"),
        h("a", { class: "btn small solid", href: url, target: "_blank", rel: "noopener noreferrer" }, "Open", icon("external"))));
    };
    port.addEventListener("input", show);
    show();
    pane.append(h("h3", { class: "section-label" }, "Preview URL"), h("div", { class: "row" }, h("span", { class: "label" }, "port"), port), linkBox);
  } else {
    pane.append(notice("error", "Set a preview domain on the Lab server with the -domain flag."));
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
    list.replaceChildren(recordTable(["Status", "Command", "PID", ""],
      procs.slice().reverse().map((p) => h("tr", { class: p.pid === selected ? "selected" : "" },
        h("td", {}, status(p)),
        h("td", {}, h("code", {}, p.cmd)),
        h("td", { class: "dim" }, String(p.pid)),
        h("td", { class: "actions" }, h("div", { class: "row" },
          h("button", { class: "small", onclick: () => follow(p) }, "Logs"),
          p.exited ? null : h("button", { class: "small danger", onclick: () => kill(p.pid) }, "Kill")))))));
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
      if (!res.ok) throw new Error(apiError((await res.json().catch(() => ({}))).error || res.statusText));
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
    if (!state.config?.runtime) throw new Error("The Lab server did not return its configuration.");
    state.me = await api("GET", "/auth/me").catch(() => null);
  }
  document.title = BRAND;
  window.addEventListener("hashchange", render);
  render();
}

boot().catch((e) => {
  document.getElementById("app").replaceChildren(h("div", { class: "boot" }, `Could not load ${BRAND}: ${e.message}`));
});
