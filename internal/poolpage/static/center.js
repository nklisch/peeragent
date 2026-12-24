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
  const post = (type, fields) => {
    if (framed) parent.postMessage({channel, frameId, type, ...fields}, origin);
  };
  const route = () => ({query: $("exceptions").checked ? "" : "exceptions=0", hash: location.hash});
  const anchors = ["#accounts", "#claude-section", "#building", "#record"];
  function visit(query, hash) {
    $("exceptions").checked = new URLSearchParams(query).get("exceptions") !== "0";
    const url = new URL(location.href);
    if ($("exceptions").checked) url.searchParams.delete("exceptions");
    else url.searchParams.set("exceptions", "0");
    url.hash = anchors.includes(hash) ? hash : "";
    const jump = url.hash !== location.hash;
    history.replaceState(null, "", url);
    if (snapshot) renderHistory();
    if (jump) $(url.hash.slice(1))?.scrollIntoView();
  }
  visit(location.search, location.hash);
  $("exceptions").onchange = () => {
    visit(route().query, location.hash);
    post("cc:route", route());
  };
  if (!framed) {
    if (!pageHidden()) refresh();
    startRecord();
    return;
  }
  centerVisible = false;
  root.classList.add("embedded");
  let lastFocus;
  document.addEventListener("focusin", event => { lastFocus = event.target; });
  document.addEventListener("click", event => {
    const hash = event.target.closest("a")?.getAttribute("href");
    if (!anchors.includes(hash) || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
    event.preventDefault();
    if (location.hash === hash) $(hash.slice(1)).scrollIntoView();
    else visit(route().query, hash);
    post("cc:route", {...route(), replace:true});
  });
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
    if (data.type === "cc:focus" && !dialog && !document.querySelector("dialog[open]")) {
      const target = data.target === "restore" && lastFocus?.isConnected ? lastFocus : document.querySelector("main");
      target.focus({preventScroll:true});
    }
    if (data.type === "cc:route" && typeof data.query === "string") visit(data.query, data.hash);
  });
  post("cc:ready", {title:document.title, route:route()});
  let lastHeight;
  new ResizeObserver(() => {
    const height = document.body.scrollHeight;
    if (height !== lastHeight) post("cc:height", {height});
    lastHeight = height;
  }).observe(document.body);
}

function renderAvailability(data) {
  const jobs = [];
  const tiles = [[data.codex,"codex"],[data.claude,"claude"],[data,"gemini"],[data,"non-google"]].map(([pool,group]) => {
    const accounts = (pool?.accounts || []).filter(a => !a.canceled);
    const ready = accounts.filter(a => a.automatic && a.enabled &&
      a.groups.some(g => g.group === group && g.state === "ready")).length;
    const label = group === "non-google" ? "Opus via Antigravity" : groupName(group);
    const split = group === "claude" && pool?.split.enabled;
    return el("a", {href:group === "claude" ? "#claude-section" : "#accounts"}, label, el("strong", {}, pool ? ready : "—",
      pool && el("small", {}, " of " + accounts.length)), "with room",
      split && el("span", {class:"split-summary"}, pool.gateway ? "Split " : "Preview ",
        pool.members?.claude?.length || 0, " of ", pool.split.across,
        pool.split.top ? " · top " + pool.split.top : " · all available"),
      group === "claude" && pool?.traffic && el("div", {class:"section-sub"},
        pool.traffic.active + " active · " + pool.traffic.waiting + " queued"));
  });
  for (const pool of [data.codex, data.claude, data]) {
    for (const account of pool?.accounts || []) jobs.push(...(account.running || []));
  }
  tiles.push(el("a", {href:"#building"}, "Agent jobs", el("strong", {}, jobs.length), "building"));
  $("availability").replaceChildren(...tiles);
  const heading = el("h2", {}, "Building now");
  const expanded = $("building").querySelector("button")?.getAttribute("aria-expanded") !== "false";
  const list = runningJobs(jobs, expanded, heading);
  syncChildren($("building"), list ? [list] : [heading, el("p", {}, "No running jobs")]);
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
    $("roles").replaceChildren();
    setText($("assignments"), "Cannot read model-pick. Retrying in one minute.");
  } finally {
    reading = false;
    if (!pageHidden()) recordTimer = setTimeout(startRecord, 60000);
  }
}
document.addEventListener("visibilitychange", startRecord);

function model(name) {
  return el("b", {class:snapshot.families[name]}, name);
}

function names(list) {
  return list.map((name, i) => [i ? ", " : "", model(name)]);
}

function reviewLabel(policy) {
  if (Array.isArray(policy)) return policy.length ? names(policy) : "none";
  return typeof policy === "number" ? policy + " from pool" : policy;
}

function renderRecord() {
  const {roles_by_model, report, kinds, review_pool, areas, down} = snapshot;
  const roles = Object.entries(roles_by_model).map(([name, role]) => {
    const activity = report.filter(row => row.model === name);
    const units = activity.reduce((sum, row) => sum + (row.units || 0), 0);
    const reviews = activity.find(row => row.role === "review")?.reviews || 0;
    const lines = [["Primary", role.pick], ["Fallback", role.fallback], ["Reviews", role.reviews]];
    return el("details", {}, el("summary", {}, model(name), role.trial && " · trial",
      " · " + units + " assigned · " + reviews + " reviews",
      el("div", {class:"role-counts"}, lines.filter(([,list]) => list.length)
        .map(([label,list]) => label + " " + list.length).join(" · ") || "Outside rotation")),
      lines.filter(([,list]) => list.length).map(([label,list]) => el("div", {}, el("b", {}, label + " · "), list.join(", "))),
      activity.filter(row => row.units).map(row => el("div", {}, row.kind + " · " + row.units + " assigned · " + row.landed + " landed")));
  });
  const rules = Object.entries(kinds).map(([kind, rule]) => el("div", {}, el("b", {}, kind),
    [...rule.pick, ...rule.fallback].map(name => el("div", {}, model(name),
      rule.fallback.includes(name) ? " · fallback" : " · weight " + rule.weights[name],
      rule.trial.includes(name) && " · trial", " · reviewed by ", reviewLabel(rule.review[name])))));
  const marks = Object.entries(down).map(([target, mark]) => el("p", {class:"down"}, model(target),
    " down until " + new Date(mark.until).toLocaleString(), mark.keep.length > 0 && " except " + mark.keep.join(", ")));
  const exclusions = Object.entries(areas).map(([area, rule]) => el("p", {}, area + " excludes " +
    rule.families_excluded.join(", "), rule.substitute.length > 0 && [" · substitutes ", names(rule.substitute)]));
  const sections = [
    ...marks, el("p", {}, "Review pool · ", names(review_pool)), ...exclusions, ...roles,
    el("details", {}, el("summary", {}, "Picks and reviewers by kind"), rules)
  ];
  // A new report can arrive while someone is reading the rotation.
  const previous = $("roles").querySelectorAll("details");
  sections.filter(node => node.tagName === "DETAILS").forEach((node, i) => {
    node.open = previous[i]?.open || false;
  });
  syncChildren($("roles"), sections);
  renderHistory();
  if (view) renderAvailability(view);
}

function renderHistory() {
  const rows = snapshot.assignments.filter(row => !$("exceptions").checked || row.exceptions.length);
  const history = rows.map(row => el("div", {class:"assignment"},
    model(row.model), " · " + row.kind + " · " + (row.ending || "open"),
    row.exceptions.length > 0 && " · " + row.exceptions.join(" · "),
    el("div", {}, row.repository + "/" + row.unit),
    row.reviewers.length > 0 && el("div", {}, "Assigned review · ", names(row.reviewers)),
    row.reviews.map(r => el("div", {}, "Review · ", model(r.reviewer), " · ",
      r.verdict || "recorded", r.findings != null ? " · findings " + r.findings : ""))));
  const first = history.slice(0, 3);
  const rest = history.slice(first.length);
  const more = el("details", {open:$("assignments").querySelector("details")?.open},
    el("summary", {}, "More assignments and reviews · " + rest.length), rest);
  $("assignments").replaceChildren(...first, ...(rest.length ? [more] : []));
  if (!history.length) setText($("assignments"), "No matching assignments in the last 24 hours.");
}
