"use strict";

let centerVisible = true;
const pageHidden = () => document.hidden || !centerVisible;

function startCenter() {
  const root = document.documentElement;
  const params = new URLSearchParams(location.search);
  const {origin, record} = root.dataset;
  const frameId = params.get("cc_frame");
  const channel = "dng.command-center.v1";
  const framed = parent !== window && origin && origin === params.get("cc_origin") &&
    /^[a-z0-9][a-z0-9_-]{0,47}$/.test(frameId || "");
  function theme(value) {
    if (value === "dark" || value === "light") root.dataset.theme = value;
  }
  theme(params.get("theme") || (matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light"));
  $("record").hidden = record !== "true";
  if (!framed) {
    if (!pageHidden()) refresh();
    startRecord();
    return;
  }
  centerVisible = false;
  root.classList.add("embedded");
  const post = (type, fields) => parent.postMessage({channel, frameId, type, ...fields}, origin);
  const route = () => ({query: $("exceptions").checked ? "exceptions=1" : "", hash: location.hash});
  function visit(query, hash) {
    $("exceptions").checked = new URLSearchParams(query).get("exceptions") === "1";
    if (snapshot) renderRecord();
    const target = ["#accounts", "#building", "#record"].includes(hash) ? hash : "";
    if (location.hash !== target) {
      const url = new URL(location.href);
      url.hash = target;
      history.replaceState(null, "", url);
      $(target.slice(1))?.scrollIntoView();
    }
  }
  visit(location.search, location.hash);
  window.addEventListener("message", (event) => {
    const data = event.data;
    if (event.source !== parent || event.origin !== origin || !data || typeof data !== "object" ||
        Array.isArray(data) || data.channel !== channel || data.frameId !== frameId) return;
    if (data.type === "cc:theme" || data.type === "cc:visibility") theme(data.theme);
    if (data.type === "cc:visibility" && typeof data.visible === "boolean" && data.visible !== centerVisible) {
      centerVisible = data.visible;
      if (pageHidden()) clearTimeout(pollTimer);
      else refresh();
      startRecord();
    }
    if (data.type === "cc:focus" && !dialog) document.querySelector("main").focus({preventScroll:true});
    if (data.type === "cc:route" && typeof data.query === "string") visit(data.query, data.hash);
  });
  $("exceptions").addEventListener("change", () => post("cc:route", route()));
  window.addEventListener("hashchange", () => post("cc:route", route()));
  post("cc:ready", {title:document.title, route:route()});
  new ResizeObserver(() => post("cc:height", {height:document.body.scrollHeight})).observe(document.body);
}

function renderAvailability(data) {
  const jobs = [];
  const tiles = [[data.codex,"codex"],[data.claude,"claude"],[data,"gemini"],[data,"non-google"]].map(([pool,group]) => {
    const accounts = pool?.accounts || [];
    const ready = accounts.filter(a => a.automatic && a.enabled &&
      a.groups.some(g => g.group === group && g.state === "ready")).length;
    const label = group === "non-google" ? "Opus via Antigravity" : groupName(group);
    return el("a", {href:"#accounts"}, label, el("strong", {}, pool ? ready : "—",
      pool && el("small", {}, " of " + accounts.length)), "with room");
  });
  for (const pool of [data.codex, data.claude, data]) {
    for (const account of pool?.accounts || []) jobs.push(...(account.running || []));
  }
  tiles.push(el("a", {href:"#building"}, "Agent jobs", el("strong", {}, jobs.length), "building"));
  $("availability").replaceChildren(...tiles);
  $("building").replaceChildren(el("h2", {}, "Building now"), runningJobs(jobs, true) || "No running jobs");
}

let snapshot;
let recordTimer;
let reading = false;
async function startRecord() {
  clearTimeout(recordTimer);
  if ($("record").hidden || pageHidden() || reading) return;
  reading = true;
  try {
    const next = await api("/api/assignments");
    if (JSON.stringify(snapshot) !== JSON.stringify(next)) {
      snapshot = next;
      renderRecord();
    }
  } catch {
    snapshot = null;
    setText($("assignments"), "Cannot read model-pick. Retrying in one minute.");
  } finally {
    reading = false;
    if (!pageHidden()) recordTimer = setTimeout(startRecord, 60000);
  }
}
document.addEventListener("visibilitychange", startRecord);

function renderRecord() {
  const {assignments, families, kinds} = snapshot;
  const model = name => el("b", {class:families[name]}, name);
  const exception = row => row.override || row.blockers || row.reviews.some(r => r.findings || r.verdict) ||
    (row.ending && !["reported","landed"].includes(row.ending)) || !kinds[row.kind]?.includes(row.model);
  const rows = assignments.filter(row => !$("exceptions").checked || exception(row));
  const roles = new Map();
  function add(name, role, row) {
    if (!name || name === "none" || name === "spawner") return;
    if (!roles.has(name)) roles.set(name, []);
    roles.get(name).push(el("div", {}, role + " · " + row.kind + " · " + row.unit));
  }
  for (const row of rows) {
    if (row.ending) continue;
    add(row.model, "Build", row);
    for (const name of row.reviewers) {
      if (!row.reviews.some(r => r.reviewer === name)) add(name, "Review", row);
    }
  }
  const history = rows.map(row => el("div", {class:"assignment"},
    model(row.model), " · " + row.kind + " · " + (row.ending || "open"),
    row.override ? " · override" : "", row.blockers ? " · blockers " + row.blockers : "",
    el("div", {}, row.repository + "/" + row.unit),
    row.reviews.map(r => el("div", {}, "Review · ", model(r.reviewer), " · ",
      r.verdict || "recorded", r.findings != null ? " · findings " + r.findings : ""))));
  const picks = Object.entries(kinds).filter(([kind]) => !$("exceptions").checked || rows.some(row => row.kind === kind))
    .map(([kind, names]) => el("div", {}, kind + " · ", names.map(name => [model(name), " "])));
  $("assignments").replaceChildren(
    ...[...roles].map(([name, tasks]) => el("details", {}, el("summary", {}, model(name), " · " + tasks.length + " open roles"), tasks)),
    roles.size ? "" : "No matching open roles",
    el("details", {}, el("summary", {}, "Picks by kind"), picks),
    el("details", {}, el("summary", {}, "Assignments and reviews · " + history.length), history));
}
