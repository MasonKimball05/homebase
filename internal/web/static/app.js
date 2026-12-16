const el = (id) => document.getElementById(id);
const POLL_MS = 3000;
const LOG_POLL_MS = 1500;

const LABELS = {
  running: "Running", starting: "Starting", stopping: "Stopping", stopped: "Stopped",
  backoff: "Restarting", crashed: "Crashed", external: "External", "external-ok": "Running (own app)",
  unhealthy: "Unhealthy", recovering: "Recovering",
};

let logApp = null;    // app whose logs are open
let logAfter = 0;     // last log seq received
let logTimer = null;
const pending = new Set(); // apps with an action in flight
let usage = null;          // latest CPU/memory readings (absent on macOS)
let extra = {};            // the optional parts that are on: backups, updates, peers, monitor, standin

async function refresh() {
  try {
    const res = await fetch("api/status");
    const data = await res.json();
    el("error").hidden = true;
    render(data);
  } catch {
    el("error").textContent = "Can't reach homebase. Is it still running?";
    el("error").hidden = false;
    el("overall").dataset.state = "crashed";
  }
}

// Refine the server's state for display: a running app whose health check
// fails is "unhealthy", and one that came back from a crash less than a
// minute ago is "recovering" (so a crash loop doesn't look green).
function visualState(app) {
  if (app.state === "external" && app.external_ok) return "external-ok";
  if (app.state === "running" && app.health && !app.health.ok) return "unhealthy";
  if (app.state === "running" && app.last_exit && !app.last_exit.requested && app.last_exit.code !== 0 && app.started_at &&
      Date.now() - Date.parse(app.started_at) < 60_000) return "recovering";
  return app.state;
}

function render(data) {
  usage = data.resources ?? null;
  extra = data.extra ?? {};
  renderMachine(data);
  renderPeers();
  renderTools();
  el("host").textContent = data.host ? `on ${data.host}` : "";
  const own = data.apps.filter((a) => !a.standby); // the rest run on another machine for now
  const states = own.map(visualState);
  const up = states.filter((s) => s === "running" || s === "external-ok").length;
  const problems = states.filter((s) => ["crashed", "backoff", "unhealthy", "recovering"].includes(s)).length;
  el("summary").textContent =
    (own.length || !data.apps.length ? `${up}/${own.length} running` : `Standing by for ${data.apps.length} app${data.apps.length === 1 ? "" : "s"}`) + (problems ? ` · ${problems} need attention` : "") +
    ` · homebase up ${duration(data.uptime_seconds)}`;
  el("overall").dataset.state = problems ? "crashed" : up === own.length ? "running" : "backoff";
  document.title = problems ? `(${problems}) homebase` : "homebase";

  const grid = el("apps");
  if (data.apps.length === 0) {
    grid.innerHTML = "";
    const p = document.createElement("p");
    p.className = "muted";
    p.textContent = "No apps configured yet. Add one to homebase.json, then press Reload config.";
    grid.append(p);
    return;
  }
  grid.replaceChildren(...data.apps.map(card));
}

function card(app) {
  const node = el("card").content.firstElementChild.cloneNode(true);
  const state = visualState(app);
  node.querySelector(".dot").dataset.state = state;
  node.querySelector("h2").textContent = app.title;
  node.querySelector(".state").textContent = app.standby && state === "stopped" ? "Standing by" : LABELS[state] ?? state;

  const link = node.querySelector(".link");
  if (app.url) {
    link.href = app.url;
    link.textContent = app.url.replace(/^https?:\/\//, "").replace(/\/$/, "") + " ↗";
  } else {
    link.remove();
  }

  const msg = node.querySelector(".message");
  const healthMsg = state === "unhealthy" ? `Health check failing: ${app.health.error || "no response"}` : "";
  if (app.message || healthMsg) {
    msg.textContent = app.message || healthMsg;
    msg.hidden = false;
  }

  renderStandIn(node.querySelector(".standin"), app);
  renderUpdate(node.querySelector(".update"), app);
  renderResponse(node.querySelector(".response"), app.response_ms ?? []);

  const saved = extra.backups?.apps?.[app.name];
  const facts = [
    ["Uptime", app.started_at ? duration((Date.now() - Date.parse(app.started_at)) / 1000) : "–"],
    ["Response", app.health ? (app.health.ok ? `${app.health.latency_ms} ms` : "down") : "–", app.health && !app.health.ok],
    ["CPU", appUsage(app) ? `${appUsage(app).cpu_percent.toFixed(1)}%` : "–"],
    ["Memory", memoryText(app), false, appUsage(app)?.processes > 1 ? `Across ${appUsage(app).processes} processes` : ""],
    ["Restarts", String(app.restarts)],
    ["PID", app.pid ? String(app.pid) : "–"],
    ["Last exit", lastExit(app.last_exit), app.last_exit && !app.last_exit.requested && app.last_exit.code !== 0],
    ...(saved ? [["Backup", ...backupFact(saved)]] : []),
  ];
  const dl = node.querySelector(".facts");
  for (const [label, value, bad, tip] of facts) {
    const div = document.createElement("div");
    const dt = document.createElement("dt");
    const dd = document.createElement("dd");
    dt.textContent = label;
    dd.textContent = value;
    if (bad) dd.className = "bad";
    if (tip) div.title = tip;
    div.append(dt, dd);
    dl.append(div);
  }

  const busy = pending.has(app.name) || extra.updates?.[app.name]?.step || ["starting", "stopping"].includes(app.state);
  const owned = app.pid > 0 || ["backoff", "starting"].includes(app.state);
  const buttons = {
    // An app that normally runs from its own program is already up: Start would only collide with it.
    start: !busy && !owned && !app.standby && !(app.state === "external" && app.external_ok),
    restart: !busy && !app.standby && app.state !== "external",
    stop: !busy && (owned || app.state === "backoff"),
  };
  for (const btn of node.querySelectorAll("[data-action]")) {
    const action = btn.dataset.action;
    btn.disabled = !buttons[action];
    btn.addEventListener("click", () => act(app, action));
  }
  node.querySelector("[data-logs]").addEventListener("click", () => openLogs(app));
  return node;
}

async function act(app, action) {
  if (action === "stop" && !confirm(`Stop ${app.title}?`)) return;
  pending.add(app.name);
  try {
    // The custom header proves the request came from this page (see server.go).
    const res = await fetch(`api/apps/${encodeURIComponent(app.name)}/${action}`, {
      method: "POST",
      headers: { "X-Homebase": "1" },
    });
    if (!res.ok) {
      const body = await res.json().catch(() => ({}));
      alert(body.error || `Couldn't ${action} ${app.title}.`);
    }
  } finally {
    pending.delete(app.name);
    setTimeout(refresh, 400);
  }
}

// ---------- standing in, updates, backups, other machines ----------

// An app whose home is another machine (internal/standin).
function renderStandIn(box, app) {
  const s = extra.standin?.[app.name];
  if (!s) return;
  box.hidden = false;
  const [head, detail, choices] = [box.querySelector("strong"), box.querySelector("span"), box.querySelector("div")];
  const copied = s.copy ? `Data copied ${ago(s.copy_at)}.` : "";
  if (s.conflict) {
    box.classList.add("failed");
    head.textContent = "Changed in two places";
    detail.textContent = `While this machine stood in for ${s.for}, ${s.conflict}. For now ${s.for} is using its own. Which do you want to keep?`;
    choices.hidden = false;
    for (const btn of choices.querySelectorAll("button")) {
      const which = btn.dataset.keep;
      btn.textContent = which === "here" ? "The one from here" : `The one on ${s.for}`;
      btn.addEventListener("click", async () => {
        const [kept, other] = which === "here" ? ["here", s.for] : [s.for, "here"];
        if (!confirm(`Keep ${app.title}'s data from ${kept}? What was changed on ${other === "here" ? "this machine" : other} won't be in the app. A copy of it stays in homebase's standin folder.`)) return;
        try {
          await post(`api/standin/${encodeURIComponent(app.name)}/keep/${which}`);
        } catch (e) {
          alert(e.message);
        }
        refresh();
      });
    }
  } else if (s.base) {
    if (s.error) box.classList.add("failed");
    head.textContent = s.paused ? `Going back to ${s.for}` : `Standing in for ${s.for}`;
    detail.textContent = s.error || (s.paused ? "Handing its data over." : `Since ${ago(s.since)}. What you change here goes back when ${s.for} does.`);
  } else if (s.old) {
    head.textContent = `Not running: ${s.for} is away`;
    detail.textContent = `This machine wasn't watching when it left, so its copy, from ${ago(s.copy_at)}, may lack your latest changes.`;
    const [use, other] = choices.querySelectorAll("button");
    other.hidden = true;
    choices.hidden = false;
    use.textContent = "Use this copy";
    use.addEventListener("click", async () => {
      if (!confirm(`Start ${app.title} here with its data from ${ago(s.copy_at)}? If you changed it on ${s.for} after that, you'll have to choose between the two later.`)) return;
      try {
        await post(`api/standin/${encodeURIComponent(app.name)}/use`);
      } catch (e) {
        alert(e.message);
      }
      refresh();
    });
  } else {
    head.textContent = `Runs on ${s.for}`;
    detail.textContent = [s.error || `It starts here by itself if ${s.for} is away.`, copied].filter(Boolean).join(" ");
    if (s.error && !s.copy) box.classList.add("failed");
  }
}

// post presses one of homebase's own buttons; it says what went wrong, if anything did.
async function post(path) {
  const res = await fetch(path, { method: "POST", headers: { "X-Homebase": "1" } }).catch(() => null);
  const body = await res?.json().catch(() => ({}));
  if (!res?.ok) throw new Error(body?.error || "Homebase didn't answer.");
  return body;
}

function renderUpdate(box, app) {
  const u = extra.updates?.[app.name];
  const failed = u?.last && !u.last.ok;
  if (!u || (!u.behind && !u.step && !failed && !u.error)) return;
  box.hidden = false;
  const [head, detail] = [box.querySelector("strong"), box.querySelector("span")];
  const btn = box.querySelector("button");
  const count = `${u.behind} new commit${u.behind === 1 ? "" : "s"}`;
  head.textContent = u.step ? `${u.step}…` : failed ? "The last update failed" : u.behind ? count : "Can't check for updates";
  detail.textContent = u.step ? "Follow along in its logs." : failed ? u.last.message : u.behind ? u.commits[0] : u.error;
  if (failed && !u.step) box.classList.add("failed");
  box.title = u.commits.join("\n");
  btn.disabled = Boolean(u.step);
  btn.hidden = !u.behind && !u.step;
  if (failed) btn.textContent = "Try again";
  btn.addEventListener("click", async () => {
    const restarts = app.pid > 0 ? " It stops while it builds, then starts again." : "";
    if (!confirm(`Update ${app.title} with ${count}?${restarts}`)) return;
    try {
      await post(`api/updates/${encodeURIComponent(app.name)}/run`);
      openLogs(app);
    } catch (e) {
      alert(e.message);
    }
    refresh();
  });
}

function backupFact(b) {
  const copies = Object.entries(b.copies ?? {});
  const tip = [
    b.error && `The latest try failed: ${b.error}`,
    b.file && `${b.file}, ${bytes(b.bytes)}`,
    ...copies.map(([to, c]) => (c.file === b.file ? `Copied to ${to.replace("@", "")}` : `Not copied to ${to.replace("@", "")} yet${c.error ? `: ${c.error}` : ""}`)),
  ].filter(Boolean).join("\n");
  const never = Date.parse(b.last_good) < 0; // Go's zero time
  return [b.error ? "failed" : never ? "not yet" : ago(b.last_good), Boolean(b.error), tip];
}

// Response time over the last hours, scaled to its own highest point, with
// gaps where the app was down.
function renderResponse(box, ms) {
  const known = ms.filter((v) => v >= 0);
  if (known.length < 3) return;
  box.hidden = false;
  const top = Math.max(...known, 1);
  const step = 100 / (ms.length - 1);
  let pen = "M";
  let path = "";
  ms.forEach((v, i) => {
    if (v < 0) return (pen = "M");
    path += `${pen}${(i * step).toFixed(2)},${(28 - (v / top) * 25).toFixed(2)}`;
    // A lone reading between two gaps still needs to be seen.
    if (pen === "M" && !(ms[i + 1] >= 0)) path += "h0.6";
    pen = "L";
  });
  box.querySelector("path").setAttribute("d", path);
  const usual = [...known].sort((a, b) => a - b)[Math.floor(known.length / 2)];
  const text = `Usually ${usual} ms, highest ${top} ms · last ${duration(ms.length * 300)}`;
  box.querySelector("svg").setAttribute("aria-label", `Response time. ${text}`);
  box.querySelector(".meter-sub").textContent = text;
}

function renderPeers() {
  const machines = extra.peers ?? [];
  el("peers").hidden = machines.length === 0;
  el("peers").replaceChildren(...machines.map((m) => {
    const a = document.createElement("a");
    a.href = m.url;
    a.target = "_blank";
    a.rel = "noopener noreferrer";
    const dot = document.createElement("span");
    dot.className = "dot";
    dot.dataset.state = !m.checked ? "" : m.up ? (m.running === m.apps ? "running" : "unhealthy") : "crashed";
    const name = document.createElement("strong");
    name.textContent = m.name;
    const what = document.createElement("span");
    what.className = "muted";
    what.textContent = !m.checked ? "checking…" : m.up ? `${m.running}/${m.apps} running` : m.last_seen ? `not answering, last seen ${ago(m.last_seen)}` : "not answering";
    if (m.error) a.title = m.error;
    a.append(dot, name, what);
    return a;
  }));
}

function renderTools() {
  el("tool-backup").hidden = !extra.backups;
  el("tool-updates").hidden = !extra.updates;
  if (extra.backups) {
    el("tool-backup").disabled = extra.backups.running;
    el("tool-backup").textContent = extra.backups.running ? "Backing up…" : "Back up now";
    el("tool-backup").title = `Runs by itself every night at ${extra.backups.at}.`;
  }
}

// tool wires one of the buttons under the apps: run it, then say what happened.
function tool(id, run) {
  el(id).addEventListener("click", async () => {
    el(id).disabled = true;
    el("tools-note").textContent = "";
    try {
      el("tools-note").textContent = await run();
    } catch (e) {
      el("tools-note").textContent = e.message;
    } finally {
      el(id).disabled = false;
      refresh();
    }
  });
}
tool("tool-backup", async () => (await post("api/backups/run"), "Backing up. Each app's card shows when it's done."));
tool("tool-updates", async () => {
  const all = Object.values(await post("api/updates/check"));
  const [behind, unknown] = [all.filter((u) => u.behind).length, all.filter((u) => u.error).length];
  const say = [behind && `${behind} app${behind === 1 ? " has" : "s have"} new commits.`, unknown && `Couldn't check ${unknown}; see ${unknown === 1 ? "its card" : "their cards"}.`].filter(Boolean);
  return say.join(" ") || "Every app is up to date.";
});
tool("tool-reload", async () => {
  const ch = await post("api/reload");
  const did = [["started", ch.added], ["stopped", ch.removed], ["restarted", ch.restarted]]
    .filter(([, names]) => names.length).map(([what, names]) => `${what} ${names.join(", ")}`);
  return did.length ? `Config reloaded: ${did.join("; ")}.` : "Config reloaded. No app needed a restart.";
});

// ---------- logs ----------

function openLogs(app) {
  logApp = app.name;
  logAfter = 0;
  el("logs-title").textContent = `Logs · ${app.title}`;
  el("logs-body").replaceChildren();
  el("logs").hidden = false;
  el("logs").scrollIntoView({ behavior: "smooth", block: "nearest" });
  clearInterval(logTimer);
  pollLogs();
  logTimer = setInterval(pollLogs, LOG_POLL_MS);
}

function closeLogs() {
  clearInterval(logTimer);
  logApp = null;
  el("logs").hidden = true;
}

async function pollLogs() {
  if (!logApp) return;
  const name = logApp;
  const res = await fetch(`api/apps/${encodeURIComponent(name)}/logs?after=${logAfter}`);
  if (!res.ok || name !== logApp) return;
  const lines = await res.json();
  if (lines.length === 0) return;

  const pre = el("logs-body");
  const frag = document.createDocumentFragment();
  for (const ln of lines) {
    // textContent only: app output must never be interpreted as HTML.
    const row = document.createElement("div");
    const ts = document.createElement("span");
    ts.className = "ts";
    ts.textContent = new Date(ln.time).toLocaleTimeString() + " ";
    const text = document.createElement("span");
    text.className = ln.stream;
    text.textContent = ln.text;
    row.append(ts, text);
    frag.append(row);
  }
  pre.append(frag);
  while (pre.childElementCount > 2000) pre.firstElementChild.remove();
  logAfter = lines[lines.length - 1].seq;
  if (el("follow").checked) pre.scrollTop = pre.scrollHeight;
}

// ---------- formatting ----------

// ---- resource monitor ----

function appUsage(app) {
  return app.pid > 0 ? usage?.apps?.[app.name] : undefined;
}

// Memory for the whole process tree when the monitor has it, else the
// supervisor's reading of the main process.
function memoryText(app) {
  const u = appUsage(app);
  if (u && u.memory_bytes) return bytes(u.memory_bytes);
  return app.memory_bytes ? bytes(app.memory_bytes) : "–";
}

function renderMachine(data) {
  const r = data.resources;
  renderDisks();
  el("machine").hidden = !r;
  if (!r) return;

  const memPct = r.mem_total_bytes ? (r.mem_used_bytes / r.mem_total_bytes) * 100 : 0;
  el("cpu-value").textContent = `${Math.round(r.cpu_percent)}%`;
  const temp = extra.monitor?.temp_c;
  el("cpu-sub").textContent = `${r.cores} logical processors · ${temp ? `${temp} °C · ` : ""}last 5 minutes`;
  el("cpu-sub").classList.toggle("bad", Boolean(extra.monitor?.hot));
  el("mem-value").textContent = `${bytes(r.mem_used_bytes)} / ${bytes(r.mem_total_bytes)}`;
  el("mem-sub").textContent = `${Math.round(memPct)}% in use · last 5 minutes`;
  sparkline(el("cpu-spark"), r.history.map((p) => p.cpu_percent));
  sparkline(el("mem-spark"), r.history.map((p) => p.mem_percent));

  // One row per running app, biggest memory first, then everything else.
  const rows = data.apps
    .map((app) => ({ app, u: appUsage(app) }))
    .filter((x) => x.u)
    .sort((a, b) => b.u.memory_bytes - a.u.memory_bytes);
  const appCPU = rows.reduce((n, x) => n + x.u.cpu_percent, 0);
  const appMem = rows.reduce((n, x) => n + x.u.memory_bytes, 0);
  const share = (b) => (r.mem_total_bytes ? `${((b / r.mem_total_bytes) * 100).toFixed(1)}%` : "–");
  const tr = (name, cpu, mem, cls) => {
    const row = document.createElement("tr");
    if (cls) row.className = cls;
    for (const [text, c] of [[name, ""], [`${cpu.toFixed(1)}%`, "num"], [bytes(mem), "num"], [share(mem), "num share-col"]]) {
      const td = document.createElement("td");
      td.textContent = text;
      if (c) td.className = c;
      row.append(td);
    }
    return row;
  };
  el("usage-rows").replaceChildren(
    ...rows.map((x) => tr(x.app.title, x.u.cpu_percent, x.u.memory_bytes)),
    tr("Everything else", Math.max(0, r.cpu_percent - appCPU), Math.max(0, r.mem_used_bytes - appMem), "other"),
  );
}

function renderDisks() {
  const disks = extra.monitor?.disks ?? [];
  el("disks").hidden = disks.length === 0;
  el("disks").replaceChildren(...disks.map((d) => {
    const row = document.createElement("div");
    row.className = d.full ? "disk full" : "disk";
    const name = document.createElement("span");
    name.className = "disk-name";
    name.textContent = `Disk ${d.name}`;
    const bar = document.createElement("span");
    bar.className = "disk-bar";
    const fill = document.createElement("span");
    fill.style.width = `${Math.min(d.percent, 100)}%`;
    bar.append(fill);
    const text = document.createElement("span");
    text.className = "disk-text";
    text.textContent = `${bytes(d.total_bytes - d.used_bytes)} free of ${bytes(d.total_bytes)}`;
    row.append(name, bar, text);
    return row;
  }));
}

// Draw a 0-100 series into an SVG with a .spark-line polyline and a
// .spark-area path (viewBox 0 0 100 30).
function sparkline(svg, values) {
  const line = svg.querySelector(".spark-line");
  const area = svg.querySelector(".spark-area");
  if (values.length < 2) {
    line.setAttribute("points", "");
    area.setAttribute("d", "");
    return;
  }
  const step = 100 / (values.length - 1);
  const pts = values.map((v, i) => `${(i * step).toFixed(2)},${(29 - (Math.min(Math.max(v, 0), 100) / 100) * 27).toFixed(2)}`);
  line.setAttribute("points", pts.join(" "));
  area.setAttribute("d", `M0,30 L${pts.join(" L")} L100,30 Z`);
}

function duration(sec) {
  sec = Math.max(0, Math.floor(sec));
  if (sec < 60) return `${sec}s`;
  const m = Math.floor(sec / 60);
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60);
  if (h < 48) return `${h}h ${m % 60}m`;
  return `${Math.floor(h / 24)}d ${h % 24}h`;
}

function lastExit(e) {
  if (!e) return "–";
  return `${e.requested ? "stopped" : `code ${e.code}`}, ${ago(e.at)}`;
}

function bytes(n) {
  if (n < 1048576) return `${Math.max(1, Math.round(n / 1024))} KB`;
  if (n < 1073741824) return `${Math.round(n / 1048576)} MB`;
  return `${(n / 1073741824).toFixed(1)} GB`;
}

function ago(iso) {
  return `${duration((Date.now() - Date.parse(iso)) / 1000)} ago`;
}

el("logs-close").addEventListener("click", closeLogs);
refresh();
setInterval(refresh, POLL_MS);

// The Projects page link, when homebase.json has a "projects" section (see internal/projects).
fetch("api/projects")
  .then((r) => r.json())
  .then((info) => {
    if (info.enabled) el("projects-link").hidden = false;
  })
  .catch(() => {});

// The Away page link, when homebase.json has an "away" section (see internal/away).
fetch("api/away")
  .then((r) => r.json())
  .then((info) => {
    if (info.enabled !== false) el("away-link").hidden = false;
  })
  .catch(() => {});

// The chat page link, when homebase.json has an "ai" section (see internal/ai).
fetch("api/ai")
  .then((r) => r.json())
  .then((info) => {
    if (!info.enabled) return;
    // The Local AI page: models, how to connect Loom, and the chat.
    el("chat-link").hidden = false;
  })
  .catch(() => {});
