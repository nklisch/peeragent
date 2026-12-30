"use strict";
// The account pools' page polls /api/pool every two
// seconds while the tab is visible (every second while a sign-in is in flight)
// and ticks countdowns every second in between. Every write carries the CSRF
// value the page was served with.

const CSRF = document.querySelector('meta[name="csrf"]').content;
const POLL_MS = 2000;
const FAST_MS = 1000;
const GROUP_NAMES = { claude: "Claude", "gemini": "Gemini", "non-google": "Opus", "codex": "Codex" };
const GROUP_TITLES = { "gemini": "Gemini models", "non-google": "Non-Google models", "codex": "Codex models" };

let view = null;
let clockOffset = 0; // server time minus this browser's time
let pollTimer = null;
let dialog = null; // {kind: "signin"|"codex-signin"|"codex-add"|"remove", ...}
let note = null;
const refreshing = new Set();


const $ = (id) => document.getElementById(id);

function el(tag, attrs, ...children) {
  const node = document.createElement(tag);
  for (const [key, value] of Object.entries(attrs || {})) {
    if (value === undefined || value === null || value === false) continue;
    if (key === "class") node.className = value;
    else if (key.startsWith("on")) node[key] = value;
    else if (key === "dataset") Object.assign(node.dataset, value);
    else node.setAttribute(key, value === true ? "" : value);
  }
  for (const child of children.flat(Infinity)) {
    if (child === null || child === undefined || child === false) continue;
    node.append(child instanceof Node ? child : document.createTextNode(String(child)));
  }
  return node;
}

function setText(node, text) {
  if (node.textContent !== text) node.textContent = text;
}

// Keep existing nodes (including focus and active animations) on each poll.
// Repeated siblings have stable keys. Other fields match by tag and role.
function syncChildren(parent, next) {
  const buckets = new Map();
  const key = node => node._key ?? node.nodeName + "." + (node.classList?.[0] || "");
  for (const child of parent.childNodes) {
    const k = key(child);
    if (!buckets.has(k)) buckets.set(k, []);
    buckets.get(k).push(child);
  }
  const matches = next.map(node => buckets.get(key(node))?.shift());
  for (const unused of buckets.values()) for (const child of unused) child.remove();
  let cursor = parent.firstChild;
  for (const [i, fresh] of next.entries()) {
    const current = matches[i];
    const child = current || fresh;
    if (current && current !== fresh && !current._static) {
      if (current.nodeType === Node.TEXT_NODE) {
        if (current.data !== fresh.data) current.data = fresh.data;
      } else {
        for (const name of current.getAttributeNames()) {
          if (!fresh.hasAttribute(name)) current.removeAttribute(name);
        }
        for (const { name, value } of fresh.attributes) {
          if (current.getAttribute(name) !== value) current.setAttribute(name, value);
        }
        if (current instanceof HTMLInputElement) {
          current.checked = fresh.checked;
          if (current.value !== fresh.value) current.value = fresh.value;
        }
        current.onclick = fresh.onclick;
        current.onchange = fresh.onchange;
        current._render = fresh._render;
        syncChildren(current, Array.from(fresh.childNodes));
      }
    }
    if (child !== cursor) {
      if (current && parent.moveBefore) parent.moveBefore(child, cursor);
      else parent.insertBefore(child, cursor);
    }
    cursor = child.nextSibling;
  }
}

function now() { return Date.now() + clockOffset; }
function time(iso) { return iso ? Date.parse(iso) : 0; }
function groupName(group) { return GROUP_NAMES[group] || group; }

function at(ms) {
  const d = new Date(ms);
  const hm = d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", hour12: false });
  const today = new Date(now());
  if (d.toDateString() === today.toDateString()) return hm;
  if (Math.abs(ms - now()) < 6 * 86400000) return d.toLocaleDateString([], { weekday: "short" }) + " " + hm;
  return d.toLocaleDateString([], { month: "short", day: "numeric" }) + " " + hm;
}

function span(ms) {
  const minutes = Math.floor(ms / 60000);
  const hours = Math.floor(minutes / 60);
  if (hours >= 24) return Math.floor(hours / 24) + "d " + hours % 24 + "h";
  if (hours) return hours + "h " + minutes % 60 + "m";
  return minutes + "m";
}

function countdown(ms) {
  const left = ms - now();
  if (left <= 0) return "any moment";
  return left < 60000 ? "in <1m" : "in " + span(left);
}

function remaining(ms) {
  return "(" + countdown(ms) + ")";
}

function resetTime(iso) {
  const ms = time(iso);
  return el("span", { class: "reset-time" }, at(ms), " ", live(ms, remaining));
}

function ago(ms) {
  const past = now() - ms;
  if (past < 60000) return "just now";
  return span(past) + " ago";
}

function live(ms, render) {
  const node = el("span");
  if (render === countdown || render === remaining) node.className = "countdown";
  return onTick(node, target => setText(target, render(ms)));
}

function onTick(node, update) {
  node.classList.add("live");
  node._render = update;
  node._render(node);
  return node;
}

function tick() {
  for (const node of document.querySelectorAll(".live")) node._render && node._render(node);
}

async function api(path, body) {
  const init = body === undefined ? { headers: { "X-Peeragent-Csrf": CSRF } } : {
    method: "POST",
    headers: { "Content-Type": "application/json", "X-Peeragent-Csrf": CSRF },
    body: JSON.stringify(body),
  };
  const res = await fetch(path, init);
  let data = {};
  try { data = await res.json(); } catch (_) { /* no body */ }
  if (!res.ok) throw new Error(data.error || res.statusText);
  return data;
}

// Avoid rebuilding controls and losing focus on clock-only updates.
let previousContent;
function present(data) {
  clockOffset = time(data.now) - Date.now();
  view = data;
  const content = JSON.stringify(data, (key, value) => key === "now" ? undefined : value);
  if (content !== previousContent) {
    render();
    previousContent = content;
  }
}

let request = 0;
async function refresh() {
  const id = ++request;
  try {
    const data = await api("/api/pool");
    if (request !== id) return;
    // A restarted page service has a new write key. Renew the page once.
    if (!data.identities) { location.reload(); return; }
    present(data);
    $("stale").hidden = true;

  } catch (err) {
    $("stale").hidden = false;
  }
  schedule();
}

function signInFlight() {
  if (!view) return false;
  if ((view.sign_ins || []).some((s) => s.phase !== "done" && s.phase !== "failed")) return true;
  if (view.codex && (view.codex.sign_ins || []).some((s) => s.phase !== "done" && s.phase !== "failed")) return true;
  return false;
}

function schedule() {
  clearTimeout(pollTimer);
  if (pageHidden()) return;
  pollTimer = setTimeout(refresh, signInFlight() ? FAST_MS : POLL_MS);
}

document.addEventListener("visibilitychange", () => {
  if (pageHidden()) clearTimeout(pollTimer);
  else refresh();
});

function say(text, bad) {
  note = { text, bad };
  renderNote();
}

function renderNote() {
  const box = $("note");
  box.hidden = !note;
  if (!note) return;
  box.className = "note" + (note.bad ? " bad" : "");
  box.replaceChildren(note.text, " ", el("button", { class: "link", type: "button", onclick: () => { note = null; renderNote(); } }, "Dismiss"));
}

function accountApi(provider, name) {
  const prefix = provider === "agy" ? "" : provider + "/";
  return "/api/" + prefix + "accounts/" + encodeURIComponent(name);
}

async function act(path, body, busy) {
  if (busy) busy.disabled = true;
  try {
    const data = await api(path, body || {});
    if (data.message) say(data.message + (data.message.endsWith(".") ? "" : "."), false);
  } catch (err) {
    say(err.message, true);
  } finally {
    if (busy) busy.disabled = false;
  }
  await refresh();
}

function isRefreshing(provider, name) {
  const key = provider + "/" + name;
  return refreshing.has(key) || Boolean(view?.refreshing?.includes(key));
}

async function refreshAccount(provider, name) {
  const key = provider + "/" + name;
  if (isRefreshing(provider, name)) return;
  refreshing.add(key);
  if (view) render();
  try {
    await act(accountApi(provider, name) + "/refresh", {});
  } finally {
    refreshing.delete(key);
    if (view) render();
  }
}

// ---- rendering ----

function displayName(provider, name) {
  return view.identities?.[provider + "/" + name] || name;
}

function render() {
  renderAvailability(view);
  const hasCodex = Boolean(view && view.codex);
  $("codex-section").hidden = !hasCodex;
  $("add-codex").hidden = !hasCodex;
  if (hasCodex) {
    renderStrip($("codex-strip"), view.codex, "codex");
    renderCards($("codex-cards"), view.codex, "codex");
    renderEvents($("codex-events"), view.codex.events || []);
  }
  $("claude-section").hidden = !view.claude;
  if (view.claude) {
    const { gateway, routes, served } = view.claude;
    const traffic = view.claude.traffic;
    const routing = view.claude.split.enabled && $("family").value !== "fable" ? "new sessions" : "next automatic turn";
    const activity = traffic ? traffic.active + " active · " + traffic.waiting + " queued · " + traffic.per_session + " per session · " + traffic.per_account + " per account" : routing;
    setText($("claude-mode"), gateway ? "Gateway on · " + activity : "Gateway off · routing preview");
    renderSplit(view.claude);
    const renewalErr = view.claude_renewals_error || "";
    const errBox = $("claude-renewals-error");
    errBox.hidden = !renewalErr;
    if (renewalErr) {
      const msg = renewalErr.endsWith(".") ? renewalErr : renewalErr + ".";
      setText(errBox, "Renewal calendar error: " + msg + " Quota and routing still work.");
    }
    const renewals = view.claude_renewals || {};
    const hasRenewals = Object.keys(renewals).length > 0;
    const sortToggle = $("claude-renewal-order");
    sortToggle.closest(".renewal-sort").hidden = !hasRenewals;
    if (!hasRenewals && sortToggle.checked) sortToggle.checked = false;
    const family = $("family").value;
    const familyOrder = view.claude.orders?.find(o => o.group === family);
    const order = sortToggle.checked ? claudeRenewalOrder(view.claude, familyOrder, renewals) : familyOrder;
    const last = served?.[family];
    const accounts = new Map(view.claude.accounts.map(a => [a.name, a]));
    // Keep ready accounts first even when the renewal calendar is selected.
    const availability = p => accounts.get(p.name)?.sign_in !== "signed_in" ? 2 : p.state === "ready" ? 0 : 1;
    const entries = (order?.entries || []).filter(p => !accounts.get(p.name)?.canceled)
      .sort((a, b) => availability(a) - availability(b));
    renderCanceled(view.claude.accounts.filter(a => a.canceled));
    renderResetOrder(view.claude);
    setText($("claude-routes"), gateway && last && !accounts.get(last)?.canceled && last !== routes[family]
      ? "last served by " + displayName("claude", last) : "");
    renderCards($("claude-cards"), view.claude, "claude", { ...order, entries });
  }
  renderStrip($("strip"), view, "agy");
  const sections = (view.accounts.length ? view.orders : null) || [{ group: "agy" }];
  const existing = new Map(Array.from($("cards").children, section => [section._key, section]));
  syncChildren($("cards"), sections.map(order => {
    const label = order.group === "gemini" ? "Gemini · Neon + Carbon" : groupName(order.group);
    const section = existing.get(order.group) || el("section", { class: "quota-section" },
      order.entries ? el("h3", {}, label) : null,
      el("div", { class: "cards", "aria-label": label + " accounts" }));
    section._key = order.group;
    renderCards(section.lastElementChild, view, "agy", order);
    return section;
  }));
  renderEvents($("events"), view.events || []);
  renderDialog();
}

function runningIn(poolView, group) {
  let n = 0;
  for (const account of poolView.accounts || []) {
    n += (account.running || []).filter((j) => j.group === group).length;
  }
  return n;
}

function renderStrip(container, poolView, provider) {
  const tiles = (poolView.groups || []).map((g) => {
    const waiting = g.waiting || 0;
    const total = g.ready + g.spent + waiting + g.cooling + g.needs_sign_in;
    const running = runningIn(poolView, g.group);
    const parts = [];
    if (total === 0) {
      parts.push("no account takes these jobs");
    } else if (g.ready === 0) {
      const what = g.spent > 0 && waiting === 0 && g.cooling === 0 ? "all spent"
        : waiting > 0 && g.spent === 0 && g.cooling === 0 ? "all waiting for slots"
        : g.cooling > 0 && g.spent === 0 && waiting === 0 ? "all cooling"
        : "none ready";
      parts.push(el("span", { class: "pill bad" }, what));
      if (g.first_back) parts.push(" first back ", at(time(g.first_back)), " ", live(time(g.first_back), remaining));
      else if (g.needs_sign_in > 0) parts.push(" " + g.needs_sign_in + " need sign-in");
    } else {
      parts.push(g.ready + " of " + total + " ready");
      if (g.spent) parts.push(" · " + g.spent + " spent");
      if (waiting) parts.push(" · " + waiting + " waiting");
      if (g.cooling) parts.push(" · " + g.cooling + " cooling");
      if (g.needs_sign_in) parts.push(" · " + g.needs_sign_in + " need sign-in");
    }
    if (g.active) {
      parts.push(" · on ", el("b", {}, displayName(provider, g.active)));
      const active = (poolView.accounts || []).find((a) => a.name === g.active);
      const ag = (active && active.groups.find((x) => x.group === g.group)) || {};
      const q = ag.state === "ready" && ag.quota;
      if (q && !q.stale && q.lowest) parts.push(" (" + Math.floor(q.lowest.fraction * 100) + "% left)");
    }
    parts.push(running ? " · " + running + (running === 1 ? " job" : " jobs") + " running" : " · idle");
    const prime = [];
    if (g.next_prime) {
      if (g.next_prime.running) {
        prime.push("Priming ", el("b", {}, displayName(provider, g.next_prime.account)), " now…");
      } else if (g.next_prime.due) {
        prime.push("Next priming: ", el("b", {}, displayName(provider, g.next_prime.account)), " due now");
      } else if (g.next_prime.at) {
        prime.push("Next priming: ", el("b", {}, displayName(provider, g.next_prime.account)), " at ", at(time(g.next_prime.at)), " ", live(time(g.next_prime.at), remaining));
      }
    }
    return el("div", { class: "tile" },
      el("div", { class: "m" }, GROUP_TITLES[g.group] || g.label, " ", el("span", { class: "models" }, (g.models || []).map(shortModel).join(", "))),
      el("div", { class: "v" }, parts),
      prime.length ? el("div", { class: "v" }, prime) : null);
  });
  syncChildren(container, tiles);
}

function shortModel(id) {
  const m = /^(?:gemini-\d+-|claude-|gpt-[0-9.]+-)(\w+)/.exec(id);
  return m ? m[1][0].toUpperCase() + m[1].slice(1) : id;
}

const STATE_WORDS = {
  ready: ["ready", "ok"],
  manual: ["manual", "off-pill"],
  held: ["held", "warn"],
  spent: ["spent", "bad"],
  at_limit: ["at limit", "warn"],
  unread: ["not read", "warn"],
  has_room: ["has room", "ok"],
  waiting: ["waiting", "warn"],
  cooling: ["cooling", "warn"],
  needs_sign_in: ["needs sign-in", "bad"],
  needs_verification: ["needs verifying", "bad"],
  disabled: ["off", "off-pill"],
};

const WEEK_MS = 7 * 86400000;
const FIVE_H_MS = 5 * 3600000;
const DAILY_MS = 86400000;
const SLIDING_MARGIN_MS = 120000;

function windowLengthMs(name) {
  if (name === "5h") return FIVE_H_MS;
  if (name === "daily") return DAILY_MS;
  if (["weekly", "fable", "opus", "sonnet", "haiku", "apps"].includes(name)) return WEEK_MS;
  return 0;
}

function hasFixedReset(w, readAt) {
  if (!w || !w.reset_at) return false;
  if (w.fraction != null && w.fraction < 1) return true;
  const stamp = time(w.read_at) || readAt;
  const len = windowLengthMs(w.window);
  if (!stamp || !len) return false;
  return time(w.reset_at) - stamp < len - SLIDING_MARGIN_MS;
}

function formatPlaceReason(place) {
  if (!place || !place.reason) return "";
  if (!place.at) return place.reason;
  if (place.reason === "waiting for its slot") return place.reason + " until " + at(time(place.at));
  if (place.reason.endsWith(" until") || place.reason.endsWith(" expires")) return place.reason + " " + at(time(place.at));
  return place.reason;
}

function slotLine(g) {
  if (!g.slot || g.state === "disabled") return null;
  const slotMs = time(g.slot);
  if (g.state === "waiting" && g.slot_hold_until) {
    const holdMs = time(g.slot_hold_until);
    if (slotMs <= holdMs) return null;
    return el("span", { class: "slot" }, "Projected weekly slot: ", at(slotMs), " ", live(slotMs, remaining));
  }
  if (slotMs <= now()) {
    return el("span", { class: "slot" }, "Weekly slot: due now");
  }
  return el("span", { class: "slot" }, "Next weekly slot: ", at(slotMs), " ", live(slotMs, remaining));
}

function primeLine(g) {
  const p = g.priming;
  if (!p) return null;
  if (p.state === "running") {
    return el("span", { class: "prime" }, "Priming weekly window now…");
  }
  if (p.state === "retrying") {
    const parts = ["Priming attempt " + (p.attempts || 1) + " failed"];
    if (p.next_retry && p.next_retry_at) {
      parts.push(" (retry " + p.next_retry + " of " + (p.max_retries || 3) + " at " + at(time(p.next_retry_at)) + " · ", live(time(p.next_retry_at), countdown), ")");
    } else {
      parts.push(" (will retry)");
    }
    if (p.error) parts.push(": " + p.error);
    return el("span", { class: "prime warn-text" }, parts);
  }
  if (p.state === "failed") {
    return el("span", { class: "prime bad-text" }, "Priming failed" + (p.at ? " at " + at(time(p.at)) : "") + ": " + (p.error || ""));
  }
  return null;
}

function groupRow(poolView, provider, account, g) {
  const [word, tone] = STATE_WORDS[g.state] || [g.state, "warn"];
  const running = (account.running || []).filter((j) => j.group === g.group).length;
  const when = [];
  let why = "";
  if (g.state === "held" && g.held_until) {
    when.push("held until " + at(time(g.held_until)) + " · ", live(time(g.held_until), countdown));
    why = g.stop;
  } else if (g.state === "at_limit" && g.held_until) {
    when.push("limit reached until " + at(time(g.held_until)) + " · ", live(time(g.held_until), countdown));
    why = g.stop;
  } else if (g.state === "spent" && g.held_until) {
    when.push("back " + at(time(g.held_until)) + " · ", live(time(g.held_until), countdown));
    why = g.stop;
  } else if (g.state === "waiting" && g.slot_hold_until) {
    when.push("waiting for its slot until " + at(time(g.slot_hold_until)) + " · ", live(time(g.slot_hold_until), countdown));
  } else if (g.state === "cooling" && account.cooldown_until) {
    when.push("until " + at(time(account.cooldown_until)) + " · ", live(time(account.cooldown_until), countdown));
    why = account.cooldown_reason;
  } else if (running) {
    when.push(running + " running now");
  } else if (g.next_reset && !(g.quota && !g.quota.stale)) {
    when.push("last told reset ", resetTime(g.next_reset));
  }
  const spend = provider === "agy" && !g.quota ? ((poolView.spend || {})[account.name] || []).find((x) => x.group === g.group) : null;
  return el("div", { class: "row" },
    el("span", { class: "model" }, groupName(g.group)),
    el("span", { class: "pill " + tone }, word),
    g.active ? el("span", { class: "active", title: "Most recently selected for this group" }, "last selected") : null,
    el("span", { class: "when" }, when),
    why ? el("span", { class: "why" }, why) : null,
    slotLine(g),
    primeLine(g),
    quotaLine(poolView, provider, account, g),
    spend ? spendLine(g.group, spend) : null);
}

function quotaLine(poolView, provider, account, g) {
  const toolName = provider === "codex" ? "codex" : "agy";
  if (!poolView.quota_readable) {
    return el("span", { class: "quota none", title: poolView.quota_note || "" }, "Quota is not read on this host.");
  }
  const q = g.quota;
  if (account.usage_failed_at) return el("span", { class: "quota" }, readingAge(account));
  if (!q) {
    const probing = (account.running || []).length === 0 && account.enabled && account.sign_in === "signed_in";
    return el("span", { class: "quota none" }, probing && account.quota_probe_due ? "Usage not read yet: asking " + toolName + "…" : "Usage not read yet.");
  }
  const source = q.source === "job" ? "from a job's " + toolName : "from " + toolName + " probe";
  const readAt = time(q.read_at);
  const sorted = [...(q.windows || [])].sort((a, b) => windowRank(a.window) - windowRank(b.window));
  const rows = sorted.map((w) => windowRow(provider, account, w, readAt));
  if (rows.length === 0) rows.push(el("span", { class: "quota none" }, "Every limit has refilled since it was read."));
  return el("span", { class: "quota" + (q.stale ? " stale-q" : ""), title: "Reported by " + toolName + " " + source + (q.stale ? "; too old to move jobs, it only orders them" : "") },
    rows,
    el("span", { class: "age" }, live(time(q.read_at), (ms) => "read " + ago(ms))));
}

const WINDOW_NAMES = { fable: "Fable week", opus: "Opus week", haiku: "Haiku week", sonnet: "Sonnet week", apps: "Apps week", weekly: "Weekly", "5h": "5-hour", daily: "Daily" };
const WINDOW_ORDER = ["5h", "weekly", "fable", "opus", "sonnet", "haiku", "apps", "daily"];

function windowRank(name) {
  const i = WINDOW_ORDER.indexOf(name);
  return i >= 0 ? i : WINDOW_ORDER.length;
}

function windowRow(provider, account, w, readAt = 0) {
  const fixed = hasFixedReset(w, readAt);
  const resetText = fixed ? ["resets ", resetTime(w.reset_at)]
    : (w.fraction != null && w.fraction >= 1) ? "not started"
    : w.reset_at ? ["resets ", resetTime(w.reset_at)] : "no reset reported";
  return el("span", { class: "win" },
    usagePoint(provider, account, w, WINDOW_NAMES[w.window] || w.window, false, readAt, false, false),
    el("span", { class: "qt" }, percent(w) + "% left · ", resetText));
}

function tokens(n) {
  if (n < 1000) return String(n);
  if (n < 1e6) return (n / 1e3).toFixed(n < 1e4 ? 1 : 0) + " k";
  return (n / 1e6).toFixed(n < 1e7 ? 1 : 0) + " M";
}

function spendLine(group, s) {
  const total = s.input + s.cached + s.cache_write + s.output;
  const since = s.since_reset ? "since it reset at " + at(time(s.since)) : "in the last day (no reset known yet)";
  const parts = [total ? tokens(total) + " tokens of " + groupName(group) + " " + since : "No " + groupName(group) + " tokens " + since];
  if (total) {
    const split = ["input " + tokens(s.input), "output " + tokens(s.output), "cached " + tokens(s.cached + s.cache_write)];
    parts.push(": " + split.join(" · "));
  }
  parts.push(".");
  if (s.last_ran_out) {
    parts.push(" It ran out last time at about " + tokens(s.last_ran_out) + " tokens (an estimate: Google does not say what it counts).");
  }
  return el("span", { class: "spend", title: "Read from this account's own conversations on this machine" }, parts);
}

function hasFiveHourWindow(provider, account) {
  if (provider === "agy") return true;
  const t = account.thresholds || {};
  if ((t.stop_5h !== undefined && t.stop_5h !== 90)) return true;
  let sawQuota = false;
  for (const g of account.groups || []) {
    if (g.quota && (g.quota.windows || []).length > 0) {
      sawQuota = true;
      if (g.quota.windows.some((w) => w.window !== "weekly")) return true;
    }
  }
  return !sawQuota;
}

// Keep the draft and its handlers together until the saved setting changes.
function thresholdSlider(provider, account, key, value, unread = false) {
  const label = (WINDOW_NAMES[key] || key) + " limit";
  const input = el("input", {
    type: "range", min: 0, max: 100, value, "aria-label": label,
    oninput: () => draft(input.value),
  });
  const output = el("span", { class: "thresh-val" });
  const apply = el("button", { type: "button", class: "pri", onclick: async () => {
    const prefix = provider === "agy" ? "" : provider + "/";
    const base = "/api/" + prefix + "accounts/" + encodeURIComponent(account.name);
    const limit = Number(input.value);
    input.disabled = true;
    if (provider === "claude") await act(base + "/limit", { window: key, limit }, apply);
    else await act(base + "/thresholds", { ["stop_" + key]: limit }, apply);
    input.disabled = false;
  } }, "Apply");
  const actions = el("span", { class: "confirm", hidden: true }, apply,
    el("button", { type: "button", class: "link", onclick: () => {
      draft(value);
      input.focus();
    } }, "Cancel"));
  const control = el("span", { class: "thresh-ctl" }, output, input, actions);
  control._key = key + ":" + value + ":" + (unread ? "u" : "r");
  control._static = true;
  control._show = limit => {
    input.value = limit;
    input.setAttribute("aria-valuetext", limit + "% used");
    setText(output, (unread ? "limit " : " / ") + limit + "%");
    actions.hidden = Number(limit) === value;
  };
  // Overview, detail and both Antigravity groups share a saved setting.
  function draft(limit) {
    const rows = input.closest(".pool-section").querySelectorAll(".account");
    for (const row of rows) {
      if (row.dataset.name !== account.name) continue;
      for (const other of row.querySelectorAll(".thresh-ctl")) {
        if (other._key === control._key) other._show(limit);
      }
    }
  }
  control._show(value);
  return control;
}

function historyBlock(provider, name, block) {
  const key = provider + "/" + encodeURIComponent(name);
  if (block._loading || Date.now() - block._updated < 30000) return;
  block._loading = true;
  function show(data) {
    const series = new Map();
    for (const entry of data.history || []) {
      for (const w of entry.windows || []) {
        const label = groupName(entry.group) + " · " + (WINDOW_NAMES[w.window] || w.window);
        if (!series.has(label)) series.set(label, []);
        const pct = percent(w);
        const title = at(time(entry.at)) + " · " + pct + "% left";
        const bar = el("span", { class: "sample", role: "img", title, "aria-label": title });
        bar.style.height = Math.max(2, pct) + "%";
        series.get(label).unshift(bar);
      }
    }
    syncChildren(block, [el("h3", {}, "Usage history"),
      series.size ? "Remaining share · newest on the right" : null,
      series.size ? Array.from(series, ([label, bars]) =>
        el("div", { class: "series" }, label, el("span", { class: "samples" }, bars))) : "No readings yet.",
      el("h3", {}, "Recent jobs"),
      data.jobs?.length ? data.jobs.map(j => el("div", { class: "ev", title: j.id },
        at(time(j.at)), " · ", shortModel(j.model), " · ", j.status)) : "No completed jobs recorded."]
      .flat().filter(Boolean).map(x => typeof x === "string" ? document.createTextNode(x) : x));
  }
  api("/api/detail/" + key).then(show, () => {
    if (!block.hasChildNodes()) setText(block, "History unavailable.");
  }).finally(() => {
    block._updated = Date.now();
    block._loading = false;
  });
}

function percent(w) {
  return Math.max(0, Math.min(100, Math.floor(w.fraction * 100 + 1e-7)));
}

function usageLimit(account, key) {
  return key === "5h" && account.skip_short ? null :
    account.limits?.[key] ?? account.thresholds?.["stop_" + key];
}

function reachedLimit(w, limit) {
  return limit != null && w.fraction <= (100 - limit) / 100 + 1e-9;
}

function windowResetLine(w, readAt, unread) {
  if (unread) {
    return el("span", { class: "point-reset muted" }, unread === "failed" ? "Read failed" : "Not read");
  }
  if (w.notStarted || (w.fraction != null && w.fraction >= 1 && !hasFixedReset(w, readAt))) {
    return el("span", { class: "point-reset muted" }, "Not started");
  }
  if (hasFixedReset(w, readAt) || w.reset_at) {
    return el("span", { class: "point-reset" }, "Resets ", resetTime(w.reset_at));
  }
  return el("span", { class: "point-reset muted" }, "No reset reported");
}

function usagePoint(provider, account, w, label, secondary = false, readAt = 0, unread = false, showReset = true) {
  const key = provider === "claude" || w.window === "weekly" ? w.window : "5h";
  const limit = usageLimit(account, key);
  const notStarted = Boolean(w.notStarted || (!unread && w.fraction != null && w.fraction >= 1 && !hasFixedReset(w, readAt)));
  const used = unread || w.fraction == null ? null : 100 - percent(w);
  const fixed = !unread && hasFixedReset(w, readAt);
  const reset = fixed ? time(w.reset_at) : 0;
  const title = [label,
    unread ? "Usage unavailable" : notStarted ? "0% used · Not started" : used + "% used",
    limit != null && "Limit at " + limit + "% used",
    reset && "Resets " + at(reset)].filter(Boolean).join(" · ");
  const atLimit = !unread && w.fraction != null && reachedLimit(w, limit);
  const valueNode = used == null ? el("strong", { class: "unread-val" }, "")
    : el("strong", { class: atLimit ? "at-limit" : "" }, used + "%");
  const point = el("span", { class: "point" + (secondary ? " secondary" : "") + (w.stale ? " old" : ""), title },
    el("span", {}, label, w.stale ? " · stale" : ""),
    valueNode,
    el("span", { class: "meter" }, used == null ? null : el("progress", { max: 100, value: used, "aria-label": title })),
    limit == null ? null : thresholdSlider(provider, account, key, limit, used == null),
    showReset ? windowResetLine(w, readAt, unread) : null);
  point._key = label + ":" + w.window;
  return point;
}

function modelStrip(provider, windows, account) {
  const byWindow = new Map();
  for (const w of windows) {
    if (!byWindow.has(w.window)) byWindow.set(w.window, w);
  }
  const hasReading = !account.usage_failed_at && (windows.length > 0 || (account.groups || []).some(g => g.quota != null));
  const unreadMode = account.usage_failed_at ? "failed" : !hasReading ? "unread" : false;
  const keys = [];
  if (byWindow.has("5h") || (!account.skip_short && hasFiveHourWindow(provider, account))) keys.push("5h");
  keys.push("weekly");
  for (const w of [...windows].sort((a, b) => windowRank(a.window) - windowRank(b.window))) {
    if (!keys.includes(w.window)) keys.push(w.window);
  }
  return keys.map(key => {
    const label = (WINDOW_NAMES[key] || key).replace(/ week$/, "");
    const w = byWindow.get(key);
    if (w) {
      return usagePoint(provider, account, w, label, false, w.readAt || 0, false, true);
    }
    if (key === "5h" && hasReading) {
      return usagePoint(provider, account, { window: "5h", fraction: 1, notStarted: true }, label, false, 0, false, true);
    }
    return usagePoint(provider, account, { window: key }, label, false, 0, unreadMode || "unread", true);
  });
}

// Use the oldest visible window timestamp (falling back to its group's
// timestamp for providers without per-window stamps) so a row never claims
// to be fresher than its oldest displayed window or group.
function readingStamp(account) {
  if (account.usage_failed_at) return time(account.usage_failed_at);
  const stamps = [];
  for (const g of account.groups || []) {
    const groupStamp = time(g.quota?.read_at);
    const windows = g.quota?.windows || [];
    if (windows.length) {
      for (const w of windows) {
        const s = time(w.read_at) || groupStamp;
        if (s) stamps.push(s);
      }
    } else if (groupStamp) {
      stamps.push(groupStamp);
    }
  }
  return stamps.length ? Math.min(...stamps) : 0;
}

function readingAge(account) {
  const failed = account.usage_failed_at;
  const stamp = readingStamp(account);
  if (!stamp) return "Usage not read";
  return el("span", { class: failed ? "bad" : "", title: new Date(stamp).toLocaleString() },
    failed ? "Read failed " : "Read ", live(stamp, ms => {
      const seconds = Math.max(0, Math.floor((now() - ms) / 1000));
      return seconds < 60 ? seconds + "s ago" : ago(ms);
    }));
}

function readLine(provider, account) {
  const busy = isRefreshing(provider, account.name);
  const signIn = provider === "claude" && account.sign_in === "needs_sign_in";
  return el("span", { class: "read-age" },
    readingAge(account),
    el("span", { "aria-hidden": "true" }, "·"),
    el("button", {
      type: "button",
      class: "link refresh-btn",
      disabled: busy,
      "aria-busy": busy ? "true" : null,
      onclick: e => {
        e.preventDefault();
        e.stopPropagation();
        if (signIn) claudeLogin(account.name, "login");
        else refreshAccount(provider, account.name);
      },
    }, signIn ? "Sign in" : busy ? "Refreshing…" : "Refresh"));
}

// The gateway supplies the last reading for each unexpired window.
// Show its age on the read line independently of account status.
function claudeStatus(a, windows) {
  if (a.sign_in !== "signed_in") return a.sign_in;
  if (a.place?.state === "held") return "held";
  if (a.holds?.claude || a.holds?.[a.family]) return "spent";
  if (windows.some(w => w.fraction === 0)) return "spent";
  if (a.cooldown_until) return "cooling";
  if (!windows.length) return "unread";
  if (windows.some(w => reachedLimit(w, usageLimit(a, w.window)))) return "at_limit";
  return a.enabled && a.automatic ? "ready" : "has_room";
}

function overview(pool, provider, a) {
  const claude = provider === "claude";
  const groups = a.groups || [];
  const windows = groups.flatMap(g => {
    const readAt = time(g.quota?.read_at);
    return (g.quota?.windows || []).map(w => ({ ...w, group: g.group, readAt, stale: !claude && g.quota.stale }));
  });

  const sorted = [...windows].sort((x, y) => x.fraction - y.fraction);
  const applicable = claude ? sorted.filter(w => ["5h", "weekly", "apps", a.family].includes(w.window)) : sorted;
  const state = claude ? claudeStatus(a, applicable) : a.place?.state || groups[0]?.state;
  const [word, tone] = STATE_WORDS[state] || [state || "unknown", "warn"];
  const fable = windows.find(w => w.window === "fable");
  const place = a.place;
  let reason = formatPlaceReason(place);
  if (claude && !a.enabled) reason = "Routing paused";
  const runningCount = a.running?.length || 0;
  const runningBadge = runningCount ? el("span", { class: "running-count" }, runningCount + " running now") : null;
  let extra = null;
  if (claude && state !== "needs_sign_in") {
    if (a.holds?.fable) extra = "Fable on hold";
    else if (!fable) extra = "Fable not reported";
    else if (reachedLimit(fable, a.limits.fable)) extra = "Fable at limit";
  } else if (provider === "codex") {
    const offer = (a.reset_options?.available_resets || a.scheduled_resets) ? resetOffer(a)
      : a.reset_options ? el("span", { class: "saved-resets none" }, "No saved resets") : null;
    extra = [offer, runningBadge].filter(Boolean);
    if (!extra.length) extra = null;
  } else if (a.banked_resets) {
    extra = ["Reset available", runningBadge].filter(Boolean);
  } else if (runningBadge) {
    extra = runningBadge;
  }
  const renewal = provider === "claude" ? (view.claude_renewals?.[a.name] || null) : null;
  return el("summary", { class: "overview" },
    el("span", { class: "identity" },
      place && !a.hideRank ? el("span", { class: "rank", "aria-label": "Place " + place.rank }, place.rank) : null,
      el("b", {}, a.identity), a.identity !== a.name ? el("span", {}, a.name) : null,
      place ? el("small", { class: "why" }, provider === "claude" ? "Priority " + a.priority + " · " : "",
        reason,
        provider === "claude" && pool.split.enabled && a.family !== "fable" && pool.recent?.[a.name]
          ? " · " + sessionCount(pool.recent[a.name]) + " in the last hour" : null) : null,
      readLine(provider, a)),
    el("span", { class: "pill " + tone }, word),
    el("span", { class: "balance" }, modelStrip(provider, windows, a)),
    el("span", { class: "extra" }, extra),
    provider === "claude" ? el("span", { class: "renewal-line" }, savedResetsText(a), claudeRenewalLine(renewal)) : null);
}

const LIMIT_NAMES = { five_hour: "five-hour", seven_day: "weekly", seven_day_overage_included: "Fable",
  seven_day_fable: "Fable", seven_day_opus: "Opus", seven_day_sonnet: "Sonnet", seven_day_haiku: "Haiku",
  seven_day_oauth_apps: "connected apps", seven_day_cowork: "Cowork" };

function countResets(n) {
  return n + (n === 1 ? " saved reset" : " saved resets");
}

// Notes still worth using. An expiry can pass between page updates.
function liveResets(account) {
  return (account.saved_resets?.resets || []).filter(r => r.left > 0 && (!r.expires_at || time(r.expires_at) > now()));
}

function resetTitle(r) {
  return r.label || (r.kind ? r.kind[0].toUpperCase() + r.kind.slice(1) + " reset" : "Saved reset");
}

function resetRefills(r) {
  return [...new Set((r.clears || []).map(key => LIMIT_NAMES[key] || key.replace(/_/g, " ")))].join(", ");
}

const claudeRow = name => (view.claude?.accounts || []).find(a => a.name === name);
const usedPercent = w => Math.round((1 - w.fraction) * 100);

function sameAccountText(account) {
  const others = account.same_as || [];
  return others.length ? "Same Claude account as " + others.join(" and ") + ", counted once." : "";
}

function resetReason(c) {
  if (c.advice === "unknown") return "Usage not read lately";
  const limit = c.window === "weekly" ? "" : (WINDOW_NAMES[c.window] || c.window) + " ";
  return [limit, c.used + "% used", c.advice === "wait" ? ", worth more once used up" : "",
    c.refills_at ? [", refills ", live(time(c.refills_at), countdown)] : ""];
}

function claudeAction(name, action, body, button) {
  return act("/api/claude/accounts/" + encodeURIComponent(name) + "/" + action, body, button);
}

function usedButton(name, reset, label = "Mark used") {
  return el("button", { type: "button", class: "link", onclick: e => { e.preventDefault(); e.stopPropagation();
    claudeAction(name, "reset-used", { id: reset.id, used: true }, e.target); } }, label);
}

const asOf = iso => new Date(time(iso)).toLocaleString([], { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });

// Notes, best first, so the list can be worked from the top.
function renderResetOrder(claude) {
  const saved = claude.saved || { total: 0, accounts: 0, order: [] };
  setText($("claude-saved"), saved.total ? countResets(saved.total) + " noted on " + saved.accounts +
    (saved.accounts === 1 ? " account" : " accounts") : "");
  const box = $("claude-resets");
  const rows = saved.order.map(c => ({ c, account: claudeRow(c.name), reset: claudeRow(c.name)?.saved_resets?.resets?.[c.reset] }))
    .filter(x => x.reset && (!x.reset.expires_at || time(x.reset.expires_at) > now()));
  box.hidden = !claude.accounts?.length;
  if (box.hidden) return;
  const line = ({ c, account, reset }, i) => el("li", { class: "reset-row " + c.advice },
    el("span", { class: "rank" }, i + 1),
    el("span", { class: "reset-who" }, el("b", {}, displayName("claude", c.name)),
      el("small", {}, (reset.left > 1 ? reset.left + " × " : "") + resetTitle(reset) + (account.same_as?.length ? " · also listed as " + account.same_as.join(", ") : ""))),
    el("span", { class: "reset-why" }, account.saved_resets.refilled_at ? el("span", { class: "asks" }, "Refilled early. Did you use it? ",
      usedButton(c.name, reset, "Yes, mark used"), el("button", { type: "button", class: "link",
        onclick: e => claudeAction(c.name, "reset-kept", {}, e.target) }, "No, keep it")) : resetReason(c),
      el("small", {}, reset.expires_at ? ["Expires ", resetTime(reset.expires_at)] : "Expiry not noted")),
    el("span", { class: "reset-do" }, usedButton(c.name, reset),
      el("button", { type: "button", class: c.advice === "now" ? "pri" : "", onclick: () => useReset(c.name, c.reset) }, "Use on claude.ai")));
  const groups = [["now", "Use now, in this order"], ["wait", "Can wait"], ["unknown", "Check usage first"]];
  let n = 0;
  const error = view.saved_resets_error;
  syncChildren(box, [
    el("div", { class: "reset-head" }, el("h3", {}, "Saved resets"),
      el("button", { type: "button", onclick: () => noteReset() }, "Add one")),
    el("p", { class: "section-sub" }, "Your notes" + (saved.read_at ? ", as of " + asOf(saved.read_at) + " and kept by hand since" : ", kept by hand") +
      ". Claude shows saved resets only in its own apps, so check claude.ai if in doubt."),
    error ? el("p", { class: "bad" }, error) : null,
    ...groups.flatMap(([advice, title]) => {
      const some = rows.filter(x => x.c.advice === advice);
      return some.length ? [el("h4", {}, title), el("ol", { "aria-label": title }, some.map(x => line(x, n++)))] : [];
    }), expiringBlock(rows), saved.unchecked?.length ? el("div", { class: "unchecked" }, el("h4", {}, "Not checked yet"),
      el("p", {}, saved.unchecked.map((name, i) => [i ? " · " : "", displayName("claude", name),
        el("button", { type: "button", class: "link", onclick: () => noteReset(name) }, "Add"),
        el("button", { type: "button", class: "link", onclick: e => claudeAction(name, "reset-none", {}, e.target) }, "Has none")]))) : null,
  ].filter(Boolean));
}

// One form for every account: what claude.ai shows, copied down.
function noteReset(name) {
  const accounts = (view.claude?.accounts || []).filter(a => !a.canceled).filter((a, i, all) => a.name === name || !all.slice(0, i).some(b => b.same_as?.includes(a.name)));
  const who = el("select", { "aria-label": "Account" }, accounts.map(a => el("option", { value: a.name, selected: a.name === name }, displayName("claude", a.name))));
  const refills = el("select", { "aria-label": "Refills" }, el("option", { value: "weekly" }, "Weekly and Fable (full reset)"),
    el("option", { value: "fable" }, "Fable only"), el("option", { value: "session" }, "Five-hour only"));
  const expires = el("input", { type: "datetime-local", required: true, min: localMinute(now()), "aria-label": "Expires" });
  const error = el("div", { class: "bad", role: "alert" });
  const save = el("button", { type: "submit", class: "pri" }, "Add");
  const form = el("form", { method: "dialog", onsubmit: async e => {
    e.preventDefault();
    save.disabled = true;
    try {
      await api("/api/claude/accounts/" + encodeURIComponent(who.value) + "/reset-note", { refills: refills.value, expires_at: new Date(expires.value).toISOString() });
      dialog.close();
      refresh();
    } catch (err) { setText(error, err.message); } finally { save.disabled = false; }
  } }, el("label", {}, "Account", who), el("label", {}, "What it refills", refills), el("label", {}, "Expires", expires), error,
    el("div", { class: "reset-actions" }, el("button", { type: "button", onclick: () => dialog.close() }, "Cancel"), save));
  const dialog = el("dialog", { class: "reset-dialog note-dialog", "aria-label": "Add a saved reset" },
    el("strong", {}, "Add a saved reset"), el("p", {}, "Copy it from claude.ai, Settings › Usage, Limit resets."), form);
  dialog.onclose = () => dialog.remove();
  document.body.append(dialog);
  dialog.showModal();
}

// What is lost if nothing is used, by the moment it goes.
function expiringBlock(rows) {
  const byTime = new Map();
  for (const { c, reset } of rows) {
    if (!reset.expires_at || time(reset.expires_at) - now() > 7 * 86400000) continue;
    const entry = byTime.get(reset.expires_at) || { left: 0, names: new Set() };
    entry.left += reset.left;
    entry.names.add(displayName("claude", c.name));
    byTime.set(reset.expires_at, entry);
  }
  if (!byTime.size) return null;
  const block = el("div", { class: "expiring" }, el("h4", {}, "Expires unused this week"),
    [...byTime].sort((a, b) => time(a[0]) - time(b[0])).map(([at, { left, names }]) =>
      el("p", {}, el("b", {}, countResets(left)), " ", resetTime(at), el("small", {}, [...names].join(", ")))),
    el("p", { class: "section-sub" }, "A desktop reminder comes a day and three hours before, and when an account with one reaches its weekly limit. Mark one used to silence it."));
  return block;
}

function limitLines(account) {
  const q = account.groups[0].quota;
  if (!q?.windows?.length) return [el("div", {}, "Usage not read lately.")];
  return q.windows.map(w => el("div", {}, el("b", {}, (WINDOW_NAMES[w.window] || w.window) + " "), usedPercent(w) + "% used",
    w.reset_at ? [" · refills ", resetTime(w.reset_at)] : ""));
}

const usedNow = account => Object.fromEntries((account.groups[0].quota?.windows || []).map(w => [w.window, usedPercent(w)]));

function whatChanged(before, account) {
  const after = usedNow(account);
  const lines = Object.keys(after).filter(key => key in before && after[key] !== before[key])
    .map(key => (WINDOW_NAMES[key] || key) + " " + before[key] + "% used → " + after[key] + "% used");
  return { refilled: Object.keys(after).some(key => before[key] - after[key] >= 20), lines };
}

// Claude accepts a saved reset only on its own page. peeragent names the
// account and the reset, opens that page, and reads the usage afterwards.
// Whether the reset was used is his to say.
function useReset(name, index) {
  const account = claudeRow(name);
  const reset = account?.saved_resets?.resets?.[index];
  if (!reset) return;
  const who = displayName("claude", name);
  const before = usedNow(account);
  const result = el("div", { class: "reset-result", role: "status" });
  const close = el("button", { type: "button", onclick: () => dialog.close() }, "Close");
  const check = el("button", { type: "button", onclick: () => verify() }, "Check the limits");
  const mark = el("button", { type: "button", onclick: async () => {
    await claudeAction(name, "reset-used", { id: reset.id, used: true }, mark);
    dialog.close();
  } }, "Mark used");
  let opened = false, checking = false;
  async function verify() {
    if (checking) return;
    checking = check.disabled = true;
    result.replaceChildren("Reading this account’s limits…");
    try {
      await api("/api/claude/accounts/" + encodeURIComponent(name) + "/refresh", {});
      await refresh();
      const { refilled, lines } = whatChanged(before, claudeRow(name));
      mark.classList.toggle("pri", refilled);
      result.replaceChildren(el("b", {}, refilled ? "The limit was refilled. Mark the reset used." : "No refill seen yet."),
        ...lines.map(text => el("div", {}, text)), refilled ? "" : el("div", {}, "If you just used it, check again in a minute."));
    } catch (err) {
      result.replaceChildren(el("span", { class: "bad" }, err.message));
    } finally { checking = check.disabled = false; }
  }
  // Coming back from claude.ai is the moment to look, once.
  const back = () => { if (opened) { opened = false; verify(); } };
  const openBtn = el("button", { type: "button", class: "pri", onclick: async () => {
    openBtn.disabled = true;
    result.replaceChildren("Opening claude.ai in ", el("b", {}, who), "’s browser window…");
    try {
      await api("/api/claude/accounts/" + encodeURIComponent(name) + "/open", {});
      opened = true;
      result.replaceChildren("Opened claude.ai in its own window for ", el("b", {}, who),
        ". Sign in as ", el("b", {}, who), " if asked, then return here to check the limits.");
    } catch (err) {
      result.replaceChildren(el("span", { class: "bad" }, err.message));
    } finally { openBtn.disabled = false; }
  } }, "Open claude.ai");
  const dialog = el("dialog", { class: "reset-dialog use-dialog", "aria-label": "Use a saved reset" },
    el("strong", {}, "Use a saved reset for " + who),
    el("p", {}, el("b", {}, resetTitle(reset)), el("br"), "Refills ", resetRefills(reset) || "limits Claude did not name", ".", el("br"),
      reset.expires_at ? ["Expires ", resetTime(reset.expires_at)] : "Expiry not noted"),
    el("div", { class: "reset-now" }, el("span", { class: "billing-title" }, "Limits now"), limitLines(account)),
    el("p", { class: "reset-as" }, "Opens in a browser window kept for ", el("b", {}, who),
      who !== name ? [" (", name, ")"] : null,
      ". The first time, sign in as ", el("b", {}, who), " yourself; after that it stays signed in."),
    account.same_as?.length ? el("p", {}, sameAccountText(account)) : null,
    el("p", {}, "There, open Limit resets, choose “Reset for free” and confirm. It cannot be undone."),
    result,
    el("div", { class: "reset-actions" }, close, check, mark, openBtn));
  window.addEventListener("focus", back);
  dialog.onclose = () => { window.removeEventListener("focus", back); dialog.remove(); };
  document.body.append(dialog);
  dialog.showModal();
}

function useResetButton(account) {
  const order = view.claude?.saved?.order || [];
  const first = order.find(c => c.name === account.name);
  return el("button", { type: "button", class: "link use-reset", "aria-haspopup": "dialog",
    onclick: e => { e.preventDefault(); e.stopPropagation(); useReset(account.name, first?.reset || 0); } }, "Use on claude.ai");
}

function savedResetsText(account) {
  const saved = account.saved_resets;
  const resets = liveResets(account);
  const n = resets.reduce((sum, r) => sum + r.left, 0);
  if (!n) return el("span", { class: "saved-resets none" }, saved ? "No saved resets noted" : "Saved resets not checked");
  const first = resets.find(r => r.expires_at);
  const soon = first && time(first.expires_at) - now() < 3 * 86400000;
  return el("span", { class: "saved-resets" + (soon ? " soon" : "") }, el("b", {}, countResets(n)),
    first ? [n === 1 ? " · expires " : " · first expires ", resetTime(first.expires_at)] : " · expiry not noted",
    " ", useResetButton(account), account.same_as?.length ? el("small", {}, sameAccountText(account)) : null);
}

function savedResetsBlock(account) {
  const saved = account.saved_resets;
  const resets = liveResets(account);
  const used = (saved?.resets || []).filter(r => r.used > 0);
  const stamp = saved && [saved.read_at, saved.checked_at].filter(Boolean).sort((a, b) => time(b) - time(a))[0];
  return el("div", { class: "billing" },
    el("div", { class: "billing-head" }, el("span", { class: "billing-title" }, "Saved resets"),
      resets.length ? null : savedResetsText(account),
      el("button", { type: "button", class: "link", onclick: () => noteReset(account.name) }, "Add one")),
    resets.map(r => {
      const limits = resetRefills(r);
      return el("div", {}, el("b", {}, r.left + " left"), " · " + resetTitle(r),
        r.expires_at ? [" · expires ", resetTime(r.expires_at)] : " · expiry not noted", r.paused ? " · paused" : "", " ", usedButton(account.name, r),
        limits ? el("div", { class: "billing-meta" }, "Refills " + limits + ".") : null);
    }),
    used.map(r => el("div", { class: "billing-meta" }, resetTitle(r) + " · marked used " + asOf(r.used_at) + " ",
      el("button", { type: "button", class: "link", onclick: e => claudeAction(account.name, "reset-used", { id: r.id, used: false }, e.target) }, "Undo"))),
    stamp ? el("div", { class: "billing-meta" }, "Noted " + asOf(stamp) + ". Kept by hand; claude.ai has the current list.") : null);
}

const MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
const CADENCE_LABELS = { monthly: "Monthly", annual: "Annual", unknown: "Cadence unknown" };

function formatCalendarDate(iso, daysUntil = 0) {
  const [y, m, d] = String(iso || "").split("-").map(Number);
  if (!y || !m || !d) return iso || "";
  const base = (MONTHS[m - 1] || "") + " " + d;
  return Math.abs(daysUntil) >= 330 ? base + ", " + y : base;
}

function formatCalendarDays(days) {
  if (days === 0) return "today";
  if (days === 1) return "tomorrow";
  if (days > 1) return days + " days";
  if (days === -1) return "yesterday";
  return Math.abs(days) + " days ago";
}

function renewalSummaryText(renewal) {
  const dateText = formatCalendarDate(renewal.next_date, renewal.days_until);
  if (renewal.check_billing) {
    const verb = renewal.event === "ends" ? "Ended" : "Was";
    return verb + " " + dateText + " · " + formatCalendarDays(renewal.days_until);
  }
  const verb = renewal.event === "ends" ? "Ends" : "Renews";
  return verb + " " + dateText + " · " + formatCalendarDays(renewal.days_until);
}

function claudeRenewalLine(renewal) {
  if (!renewal) {
    return el("span", { class: "renewal renewal-empty" },
      el("span", { class: "renewal-label" }, "Subscription"),
      el("span", { class: "renewal-text" }, "No renewal date"));
  }
  if (renewal.check_billing) {
    return el("span", { class: "renewal renewal-check" },
      el("span", { class: "renewal-label" }, "Subscription"),
      el("span", { class: "pill bad renewal-pill" }, "Check billing"),
      el("span", { class: "renewal-text" }, renewalSummaryText(renewal)));
  }
  return el("span", { class: "renewal" + (renewal.due_soon ? " renewal-soon" : "") + (renewal.estimated ? " renewal-est" : "") },
    el("span", { class: "renewal-label" }, "Subscription"),
    el("span", { class: "renewal-text" }, renewalSummaryText(renewal)),
    renewal.due_soon ? el("span", { class: "pill warn renewal-pill" }, "Due soon") : null,
    renewal.estimated ? el("span", { class: "pill off-pill renewal-pill" }, "Estimated") : null);
}

function claudeBillingBlock(account, renewal) {
  if (!renewal) {
    return el("div", { class: "billing" },
      el("div", { class: "billing-head" },
        el("span", { class: "billing-title" }, "Subscription"),
        el("span", { class: "billing-meta" }, "No renewal date recorded.")),
      el("div", { class: "billing-meta" }, "Set one with ",
        el("code", {}, "peeragent claude-pool renewal set " + account.name + " YYYY-MM-DD --renews|--ends [--monthly|--annual]")));
  }
  const meta = [];
  if (renewal.cadence) meta.push(CADENCE_LABELS[renewal.cadence] || renewal.cadence);
  if (renewal.estimated && renewal.date && renewal.date !== renewal.next_date) {
    meta.push("projected from " + formatCalendarDate(renewal.date, 0));
  }
  if (renewal.checked) meta.push("checked " + formatCalendarDate(renewal.checked, 0));
  return el("div", { class: "billing" },
    el("div", { class: "billing-head" },
      el("span", { class: "billing-title" }, "Subscription"),
      renewal.check_billing ? el("span", { class: "pill bad renewal-pill" }, "Check billing") : null,
      el("span", { class: renewal.check_billing ? "renewal-text-bad" : renewal.due_soon ? "renewal-text-soon" : "" }, renewalSummaryText(renewal)),
      !renewal.check_billing && renewal.due_soon ? el("span", { class: "pill warn renewal-pill" }, "Due soon") : null,
      renewal.estimated ? el("span", { class: "pill off-pill renewal-pill" }, "Estimated") : null),
    meta.length ? el("div", { class: "billing-meta" }, meta.join(" · ")) : null,
    renewal.check_billing ? el("div", { class: "billing-meta" }, "Date passed without rolling forward. Confirm in billing and update with ",
      el("code", {}, "peeragent claude-pool renewal set " + account.name + " ...")) : null);
}

function claudeRenewalOrder(claudeView, familyOrder, renewals) {
  const baseEntries = familyOrder?.entries || (claudeView.accounts || []).map(a => ({ name: a.name }));
  const rank = new Map(baseEntries.map((entry, i) => [entry.name, i]));
  const bucket = name => {
    const r = renewals[name];
    if (!r) return 2;
    return r.check_billing ? 0 : 1;
  };
  const sorted = [...baseEntries].sort((a, b) => {
    const ba = bucket(a.name);
    const bb = bucket(b.name);
    if (ba !== bb) return ba - bb;
    if (ba < 2) {
      const da = renewals[a.name].days_until;
      const db = renewals[b.name].days_until;
      if (da !== db) return da - db;
    }
    return (rank.get(a.name) ?? 0) - (rank.get(b.name) ?? 0);
  });
  return { group: familyOrder?.group || "claude", entries: sorted, noRank: true };
}

function accountRow(pool, provider, account, row) {
  account = { ...account, identity: displayName(provider, account.name) };
  const busyRefresh = isRefreshing(provider, account.name);
  const renewal = provider === "claude" ? (view.claude_renewals?.[account.name] || null) : null;
  const state = JSON.stringify([account, busyRefresh, renewal, pool.routes, pool.gateway, pool.split, pool.recent?.[account.name], pool.quota_readable,
    pool.quota_note, pool.spend?.[account.name], pool.sign_ins?.filter(s => s.account === account.name)]);
  if (!row) {
    row = el("details", { class: "account" });
    row.dataset.name = account.name;
    row._key = account.name;
    // Build the card while closed. Warm the separate history request on intent.
    const load = () => historyBlock(provider, account.name, row.querySelector(".history"));
    row.onpointerenter = load;
    row.addEventListener("focusin", load);
    row.ontoggle = () => { if (row.open) load(); };
  }
  if (row._state !== state) {
    const body = provider === "claude" ? claudeCard(pool, account) : card(pool, provider, account);
    const history = row.querySelector(".history") || el("div", { class: "history" });
    const expanded = row.querySelector(".jobs button")?.getAttribute("aria-expanded") === "true";
    const jobs = runningJobs(account.running, expanded);
    if (jobs) body.querySelector(".foot").before(jobs);
    syncChildren(row, [overview(pool, provider, account), body, history]);
    row.querySelector(".offer")?._syncPlans(account);
    row._state = state;
  }
  if (row.open) historyBlock(provider, account.name, row.querySelector(".history"));
  return row;
}

async function claudeLogin(name, action) {
  if (!name) return;
  const identity = displayName("claude", name);
  say("Finish signing in as " + identity + " in the dedicated browser window.", false);
  try {
    await api("/api/claude/accounts/" + encodeURIComponent(name) + "/" + action, {});
    say("Signed in as " + identity + ".", false);
  } catch (err) { say(err.message, true); }
  refresh();
}

function renderCanceled(accounts) {
  const box = $("claude-canceled");
  box.hidden = !accounts.length;
  if (box.hidden) box.open = false;
  const rows = accounts.map(a => [a.name, displayName("claude", a.name), a.priority]);
  const state = JSON.stringify(rows);
  if (box._state === state) return;
  box._state = state;
  setText(box.querySelector("summary"), "Canceled subscriptions (" + rows.length + ")");
  box.querySelector("div").replaceChildren(...rows.map(([name, email, priority]) =>
    el("div", { class: "foot" }, el("b", {}, email), "Priority " + priority, el("span", { class: "pill off-pill" }, "Off"), el("span", { class: "sp" }),
      el("button", { type: "button", onclick: e => act(accountApi("claude", name) + "/enable", {}, e.target) }, "Restore and enable"))));
}

function claudeCard(pool, account) {
  const base = "/api/claude/accounts/" + encodeURIComponent(account.name);
  const q = account.groups[0].quota;
  const stamp = readingStamp(account);
  const renewal = view.claude_renewals?.[account.name] || null;
  const route = (key, label) => el("button", { type: "button", disabled: pool.routes[key] === account.name,
    onclick: e => act(base + "/route", { window: key }, e.target) }, label);
  const readAt = time(q?.read_at);
  return el("article", { class: "card" },
    el("div", { class: "quota" }, [...(q?.windows || [])].sort((a, b) => windowRank(a.window) - windowRank(b.window)).map(w => windowRow("claude", account, w, readAt)),
      ["5h", "weekly", "fable"].filter(key => !q?.windows?.some(w => w.window === key))
        .map(key => el("span", { class: "age" }, WINDOW_NAMES[key] + " usage not reported by Claude Code.")),
      stamp ? el("span", { class: "age" }, live(stamp, ms => "Read " + ago(ms))) : null),
    savedResetsBlock(account),
    claudeBillingBlock(account, renewal),
    account.cooldown_until ? el("p", { class: "section-sub" }, "Cooling until ", resetTime(account.cooldown_until)) : null,
    Object.entries(account.holds || {}).map(([key, until]) =>
      el("p", { class: "section-sub" }, (key === "claude" ? "All models" : key) + " on hold until ", resetTime(until))),
    account.subagents ? el("p", { class: "section-sub" }, "Subagents use this account while enabled.") : null,
    account.skip_short ? el("p", { class: "section-sub" }, "Five-hour limit check off. Provider holds still apply.") : null,
    el("p", { class: "section-sub" }, !pool.gateway ? "Preview only while the gateway is off." : pool.split.enabled
      ? "Priority affects new sessions. Lower numbers come first." : "Choices apply on the next automatic turn. Pinned sessions keep their account."),
    el("div", { class: "foot" }, !pool.split.enabled && route("claude", "Use for general"), route("fable", "Use for Fable"),
      el("button", { type: "button", onclick: () => editClaudePriority(account) }, "Priority " + account.priority + " · Edit"),
      el("span", { class: "sp" }),
      el("button", { type: "button", onclick: e => act(base + "/open", {}, e.target) }, "Open claude.ai"),
      el("button", { type: "button", onclick: () => claudeLogin(account.name, "login") }, account.sign_in === "needs_sign_in" ? "Sign in" : "Sign in again"),
      el("button", { type: "button", onclick: e => act(base + (account.enabled ? "/disable" : "/enable"), {}, e.target) },
        account.enabled ? "Pause routing" : "Resume routing"),
      el("button", { type: "button", title: "Hide this account and stop routing to it. Billing stays unchanged.",
        onclick: e => act(base + "/mark-canceled", {}, e.target) }, "Mark canceled and hide")));
}

function localMinute(ms) {
  return new Date(ms - new Date(ms).getTimezoneOffset() * 60000).toISOString().slice(0, 16);
}

function scheduleCountdown(ms) {
  const seconds = Math.ceil((ms - now()) / 1000);
  return seconds <= 0 ? "due now" : seconds < 60 ? "in " + seconds + "s" : countdown(ms);
}

function creditChoice(account, credit, index) {
  const path = "/api/codex/accounts/" + encodeURIComponent(account.name) + "/";
  const expiry = time(credit.expires_at);
  const error = el("div", { class: "bad", role: "alert" });
  const atLimit = el("input", { type: "checkbox" });
  const timed = el("input", { type: "checkbox", disabled: !expiry });
  const status = el("div", { class: "schedule-status" });
  const custom = el("input", { type: "datetime-local", "aria-label": "Local reset time",
    max: expiry ? localMinute(expiry - 1) : null });
  const preview = el("div", { class: "schedule-preview" });
  const confirm = el("button", { type: "button", class: "pri" }, "Confirm reset");
  const cancel = el("button", { type: "button" }, "Cancel");
  const edit = el("button", { type: "button", class: "link" }, "Edit time");
  const editor = el("div", { class: "schedule-editor", hidden: true },
    el("label", {}, "Custom local time (optional)", custom), preview,
    el("div", { class: "reset-actions" }, cancel, confirm));
  const row = el("fieldset", { class: "credit-choice" },
    el("legend", {}, "Credit " + (index + 1), expiry ? [" · expires ", resetTime(credit.expires_at)] : " · expiry unknown"),
    el("label", {}, atLimit, "Use at the account’s limit"),
    el("label", {}, timed, "Use before expiry"), status, edit, editor, error);
  let saved, planned;
  function sync(a) {
    saved = a.scheduled_resets?.[credit.id];
    planned = Boolean(a.planned_resets?.[credit.id]);
    atLimit.checked = planned;
    if (editor.hidden) timed.checked = Boolean(saved);
    edit.hidden = !saved || !editor.hidden || credit.missing;
    timed.disabled = !expiry || (credit.missing && !saved);
    status.replaceChildren();
    if (saved) {
      const ms = time(saved.at);
      if (saved.failure) {
        status.append(el("span", { class: "bad" }, "Reset failed. ", saved.failure,
          " · Retrying ", live(time(saved.retry_at), scheduleCountdown)));
      } else {
        status.append("Will be used at " + at(ms) + " if not used before · ", live(ms, scheduleCountdown));
      }
    }
  }
  async function save(action, body) {
    row.disabled = true;
    setText(error, "");
    try {
      await api(path + action, { credit_id: credit.id, ...body });
      editor.hidden = true;
      await refresh();
    } catch (err) {
      setText(error, err.message);
      atLimit.checked = planned;
      timed.checked = Boolean(saved) || !editor.hidden;
    } finally { row.disabled = false; }
  }
  function showPreview() {
    const ms = custom.value ? new Date(custom.value).getTime() : expiry - 15 * 60000;
    const when = ms <= now() ? "now" : "at " + at(ms);
    setText(preview, (custom.value ? "" : "Default · 15 minutes before expiry. ") +
      "Use this credit " + when + " even if the account has room or is disabled. Reaching the limit earlier uses it then.");
  }
  function begin() {
    setText(error, "");
    editor.hidden = false;
    edit.hidden = true;
    custom.value = saved ? localMinute(time(saved.at)) : "";
    showPreview();
  }
  custom.oninput = showPreview;
  edit.onclick = begin;
  cancel.onclick = () => {
    editor.hidden = true;
    timed.checked = Boolean(saved);
    edit.hidden = !saved;
    setText(error, "");
  };
  confirm.onclick = () => {
    const ms = custom.value ? new Date(custom.value).getTime() : null;
    if (!custom.reportValidity() || (custom.value && !(ms > now() && ms < expiry))) {
      setText(error, "Choose a future time before expiry.");
      return;
    }
    save("schedule-reset", { scheduled: true, confirm: credit.id, at: custom.value ? new Date(ms).toISOString() : undefined });
  };
  timed.onchange = () => {
    if (timed.checked) begin();
    else if (saved) save("schedule-reset", { scheduled: false });
    else cancel.click();
  };
  atLimit.onchange = () => save("plan-reset", { planned: atLimit.checked });
  row._discard = () => { if (!editor.hidden) cancel.click(); };
  row._sync = sync;
  sync(account);
  return row;
}

function resetOffer(account) {
  const { available_resets: count = 0, reset_credits: credits } = account.reset_options || {};
  const dates = (credits || []).filter(c => !c.status || c.status === "available").map(c => time(c.expires_at)).filter(Boolean).sort((a, b) => a - b);
  const start = el("button", { type: "button", class: "pri claim", "aria-haspopup": "dialog",
    onclick: () => prompt.showModal() }, "Claim reset");
  const cancel = el("button", { type: "button", autofocus: true, onclick: () => prompt.close() }, "Cancel");
  const confirm = el("button", { type: "button", class: "pri", onclick: async () => {
    cancel.disabled = true;
    await act("/api/codex/accounts/" + encodeURIComponent(account.name) + "/reset", {}, confirm);
    cancel.disabled = false;
    prompt.close();
  } }, "Confirm reset");
  const title = "Reset Codex limits for " + account.identity + "?";
  const prompt = el("dialog", { class: "reset-dialog", "aria-label": title,
    oncancel: e => { if (confirm.disabled) e.preventDefault(); },
    onclick: e => e.preventDefault() }, // Keep clicks inside the dialog from toggling the account.
    el("strong", {}, title),
    el("p", {}, "Use 1 of " + count + " free " + (count === 1 ? "credit" : "credits") + " to reset eligible Codex limits."),
    el("div", { class: "expiry" }, dates.length ? ["Expires",
      el("span", {}, dates.map(date => resetTime(new Date(date).toISOString())))] : "Expiry unknown."),
    el("div", { class: "reset-actions" }, cancel, confirm));
  const plans = (credits || []).filter(c => c.id && (!c.status || c.status === "available"));
  // A failed usage read clears the offers. Keep outstanding schedules visible
  // and cancellable until the server confirms a claim or records expiry.
  for (const [id, saved] of Object.entries(account.scheduled_resets || {})) {
    if (!plans.some(c => c.id === id)) plans.push({ id, expires_at: saved.expires_at, missing: true });
  }
  const rows = plans.map((credit, i) => creditChoice(account, credit, i));
  const plan = el("button", { type: "button", class: "link plan-reset", "aria-haspopup": "dialog",
    onclick: () => settings.showModal() }, "Plan reset");
  const settings = el("dialog", { class: "reset-dialog plan-dialog", "aria-label": "Plan reset" },
    el("strong", {}, "Plan resets for " + account.identity),
    el("p", {}, "At the limit, the earliest expiring marked credit goes first. Scheduling also marks it for the limit. Clear the limit mark to cancel both."),
    rows,
    el("div", { class: "reset-actions" }, el("button", { type: "button", onclick: () => settings.close() }, "Done")));
  settings.onclose = () => rows.forEach(row => row._discard());
  const scheduled = el("span", { class: "scheduled" });
  const offer = el("span", { class: "offer" }, count ? [start, el("small", {}, count + " free"), prompt] : null,
    plans.length ? [plan, settings, scheduled] : null);
  offer._key = account.identity + JSON.stringify(plans.map(c => [c.id, c.expires_at, c.missing])) + count;
  offer._static = true;
  offer._syncPlans = a => {
    const n = plans.filter(c => a.planned_resets?.[c.id]).length;
    setText(plan, n ? n + " planned" : "Plan reset");
    const schedules = Object.values(a.scheduled_resets || {});
    const failed = schedules.some(p => p.failure);
    scheduled.hidden = !schedules.length;
    scheduled.classList.toggle("bad", failed);
    setText(scheduled, failed ? "Reset failed · retrying" : schedules.length ?
      "By " + at(Math.min(...schedules.map(p => time(p.at)))) : "");
    for (const row of rows) row._sync(a);
  };
  return offer;
}

function codexResetOptionsBlock(account) {
  const ro = account.reset_options;
  if (!ro) return null;
  const parts = [];
  if (!ro.available_resets) parts.push(el("div", { class: "banked" }, "No saved resets"));
  if (ro.credits && (ro.credits.unlimited || (ro.credits.has_credits && ro.credits.balance))) {
    const bal = ro.credits.unlimited ? "unlimited" : trimBalance(ro.credits.balance) + " available";
    parts.push(el("div", { class: "banked" }, "Credits: " + bal));
  }
  return parts.length ? parts : null;
}

function trimBalance(raw) {
  const s = String(raw || "").trim();
  const dot = s.indexOf(".");
  return dot >= 0 && s.length > dot + 3 ? s.slice(0, dot + 3) : s;
}

function card(poolView, provider, account) {
  const needsSignIn = account.sign_in !== "signed_in";
  const who = account.sign_in === "needs_verification" ? "Google asks to verify it"
    : account.sign_in === "needs_sign_in" ? "needs sign-in" : "signed in";
  const name = account.name;
  const signIns = poolView.sign_ins || [];
  const busy = signIns.some((s) => s.account === name && !s.adding && s.phase !== "done" && s.phase !== "failed");
  const apiPrefix = provider === "codex" ? "/api/codex/accounts/" : "/api/accounts/";
  const plan = account.reset_options && account.reset_options.plan_type;
  return el("article", { class: "card" + (account.enabled ? "" : " off") },
    el("div", { class: "top" },
      el("span", { class: "name" }, account.identity),
      plan ? el("span", { class: "plan" }, plan) : null,
      el("span", { class: "who" + (needsSignIn ? " bad" : "") }, who),
      account.automatic ? null : el("span", { class: "who", title: "Only jobs that name it with --account run on it" }, "manual"),
      el("span", { class: "prio" }, "priority " + account.priority)),
    el("div", { class: "rows" }, (account.groups || []).map((g) => groupRow(poolView, provider, account, g))),
    provider === "agy" && account.banked_resets
      ? el("div", { class: "banked", title: "peeragent never claims one" }, account.banked_resets + (account.banked_resets === 1 ? " banked reset" : " banked resets") + " you can claim in the desktop app") : null,
    provider === "agy" && !account.banked_resets
      ? el("div", { class: "banked" }, "Antigravity’s usage report does not say how many saved resets this account has.") : null,
    provider === "codex" ? codexResetOptionsBlock(account) : null,
    el("div", { class: "foot" },
      el("span", {}, account.last_used_at ? "last used " : "never used", account.last_used_at ? live(time(account.last_used_at), ago) : null),
      el("span", { class: "sp" }),
      account.sign_in === "needs_verification" && account.verification_url
        ? el("button", { class: "link", type: "button", onclick: () => window.open(account.verification_url, "_blank", "noopener") }, "Verify") : null,
      el("button", {
        class: needsSignIn ? "pri" : "link",
        type: "button",
        disabled: busy,
        onclick: () => provider === "codex" ? startCodexSignIn(name, "", false) : startSignIn(name),
      }, busy ? "Signing in…" : "Sign in again"),
      el("label", { class: "switch", title: account.enabled ? "Jobs can take this account" : "Jobs skip this account" },
        el("input", { type: "checkbox", checked: account.enabled, onchange: (e) => act(`${apiPrefix}${encodeURIComponent(name)}/${e.target.checked ? "enable" : "disable"}`, {}, e.target) }),
        "on"),
      el("button", { class: "link", type: "button", title: "Take sooner (lower priority number)", "aria-label": "Take sooner", onclick: (e) => act(`${apiPrefix}${encodeURIComponent(name)}/priority`, { priority: account.priority - 1 }, e.target) }, "↑"),
      el("button", { class: "link", type: "button", title: "Take later (higher priority number)", "aria-label": "Take later", onclick: (e) => act(`${apiPrefix}${encodeURIComponent(name)}/priority`, { priority: account.priority + 1 }, e.target) }, "↓"),
      el("button", { class: "link", type: "button", title: "Check sign-in and usage without spending quota", onclick: (e) => { say("Testing " + name + "…", false); act(`${apiPrefix}${encodeURIComponent(name)}/test`, {}, e.target); } }, "Test"),
      el("button", { class: "link danger", type: "button", onclick: () => openRemove(provider, account) }, "Remove")));
}

function workName(path) {
  const folder = (path || "").split(/[\\/]/).filter(Boolean).pop() || "";
  const words = folder.replace(/^native-port-(?=.)/, "").replace(/[-_]+/g, " ").trim();
  return words ? words[0].toUpperCase() + words.slice(1) : "Unnamed task";
}

function elapsed(start) {
  const ms = Math.max(0, now() - start);
  return ms < 60000 ? Math.floor(ms / 1000) + "s" : span(ms);
}

function runningJobs(jobs, expanded, heading) {
  if (!jobs?.length) return null;
  const rows = [...jobs].sort((a, b) => time(b.started_at) - time(a.started_at)).map(j => {
    const start = time(j.started_at);
    const name = shortModel(j.model || "") || groupName(j.group) || "Default";
    const maker = snapshot?.families[name.toLowerCase()] || (j.group === "non-google" ? "claude" : j.group);
    const row = el("li", { title: j.job_id },
      el("strong", {class: maker}, name),
      el("span", { title: j.cwd }, workName(j.cwd)),
      el("span", { class: "elapsed" }, start ? live(start, elapsed) : "—"));
    row._key = j.job_id;
    return row;
  });
  const label = open => open ? "Show fewer" : "Show all " + jobs.length;
  const toggle = jobs.length > 3 ? el("button", {
    class: "link", type: "button", "aria-expanded": String(expanded),
    onclick: e => {
      const button = e.currentTarget;
      const open = button.getAttribute("aria-expanded") !== "true";
      button.setAttribute("aria-expanded", String(open));
      setText(button, label(open));
    },
  }, label(expanded)) : null;
  return el("section", { class: "jobs" }, heading || el("h3", {}, "Running jobs"), toggle, el("ul", {}, rows));
}

function renderCards(container, poolView, provider, order = poolView.orders?.[0]) {
  const accounts = poolView.accounts || [];
  if (accounts.length === 0) {
    if (provider === "claude") {
      syncChildren(container, [el("div", { class: "empty" }, "Add a separate Claude Code sign-in to see usage. Existing sessions stay where they are.")]);
      return;
    }
    const emptyText = provider === "codex"
      ? "No Codex accounts yet: Codex jobs run on codex's own sign-in. "
      : "No accounts yet: Gemini jobs run on Antigravity's own sign-in. ";
    syncChildren(container, [el("div", { class: "empty" },
      emptyText,
      el("button", {
        class: "link",
        type: "button",
        onclick: () => provider === "codex" ? openCodexAdd() : startSignIn(""),
      }, "Add an account"))]);
    return;
  }
  const existing = new Map(Array.from(container.children, row => [row.dataset.name, row]));
  const byName = new Map(accounts.map(a => [a.name, a]));
  const entries = order?.entries || accounts;
  const moved = entries.some((p, i) => existing.has(p.name) && container.children[i] !== existing.get(p.name));
  const positions = new Map();
  if (moved && !matchMedia("(prefers-reduced-motion: reduce)").matches) {
    for (const row of existing.values()) positions.set(row, row.getBoundingClientRect().top);
  }
  const focus = container.contains(document.activeElement) && document.activeElement;
  const rows = entries.map((p, i) => {
    const a = { ...byName.get(p.name) };
    if (order?.entries) {
      a.place = { ...p, rank: i + 1 };
      a.hideRank = Boolean(order.noRank);
      a.family = order.group;
      if (provider !== "claude") {
        a.groups = a.groups.filter(g => g.group === order.group);
        a.running = a.running?.filter(job => job.group === order.group);
      }
    }
    return accountRow(poolView, provider, a, existing.get(p.name));
  });
  syncChildren(container, rows);
  if (focus && focus.isConnected && document.activeElement !== focus) focus.focus({ preventScroll: true });
  // Measure before and after the keyed move in one frame. Only transform
  // existing rows, leaving document layout and all controls in place.
  for (const [row, top] of positions) {
    if (!row.isConnected) continue;
    row._move?.cancel();
    const dy = top - row.getBoundingClientRect().top;
    if (dy) row._move = row.animate([{ transform: "translateY(" + dy + "px)" }, { transform: "none" }],
      { duration: 240, easing: "ease-out" });
  }
}

function eventLine(e) {
  const who = (name) => el("b", {}, name);
  const g = groupName(e.group);
  const job = e.job ? " (job " + e.job + ")" : "";
  const until = e.until ? at(time(e.until)) : "";
  switch (e.kind) {
    case "added": return [who(e.account), " added", e.text ? ": " + e.text : ""];
    case "signed_in": return [who(e.account), " signed in"];
    case "sign_in_failed": return [who(e.account), " sign-in did not finish: ", e.text || ""];
    case "tested": return [who(e.account), " tested", e.text ? ": " + e.text : ""];
    case "needs_sign_in": return [who(e.account), " needs sign-in", e.text ? ": " + e.text : ""];
    case "needs_verification": return [who(e.account), " needs verifying with Google"];
    case "held": return [who(e.account), " ", g, " spent", until ? "; pool resumes " + until : "", job];
    case "cooling": return [who(e.account), " cooling", until ? " until " + until : "", e.text ? ": " + e.text : ""];
    case "active": return [g, " jobs now go to ", who(e.account), e.from ? [" (was ", who(e.from), ")"] : ""];
    case "handed_off": return ["job ", e.job || "", " moved from ", who(e.from), " to ", who(e.account)];
    case "pool_spent": return [g, ": every account spent", until ? "; first back " + until : "", job];
    case "removed": return [who(e.account), " removed"];
    case "usage_unreadable": return [e.text || "agy's usage report could not be read"];
    case "unknown_model": return ["agy reports quota for ", e.model || "a model", ", which fits neither quota group; left out"];
    case "primed": return [who(e.account), " ", g, " weekly window primed"];
    case "prime_failed": return [who(e.account), " ", g, " priming failed", e.text ? ": " + e.text : ""];
    case "reset": return [who(e.account), " ", e.text || "usage reset claimed"];
    case "thresholds": return [e.text || [who(e.account), " thresholds updated"]];
    case "enabled": case "disabled": case "priority": return [e.text || [who(e.account), " " + e.kind]];
  }
  return [e.kind, e.account ? [" ", who(e.account)] : "", e.text ? ": " + e.text : ""];
}

function renderEvents(container, events) {
  if (!events || events.length === 0) {
    syncChildren(container, [el("div", { class: "ev" }, "Nothing yet.")]);
    return;
  }
  syncChildren(container, events.map((e) => el("div", { class: "ev" }, at(time(e.at)) + " · ", eventLine(e))));
}

// ---- dialogs ----

async function startSignIn(account) {
  try {
    const started = await api("/api/sign-in", { account });
    dialog = { kind: "signin", id: started.id };
    if (view) view.sign_ins.push(started);
    renderDialog();
  } catch (err) {
    say(err.message, true);
  }
  refresh();
}

function openCodexAdd() {
  dialog = { kind: "codex-add" };
  renderDialog();
}

// startCodexSignIn signs account in again, or adds an account (named name,
// if given) when account is empty. The browser sign-in is the default: OpenAI's
// page calls back to Codex on this machine. device picks the one-time code,
// for a browser on another machine.
async function startCodexSignIn(account, name, device) {
  try {
    const started = await api("/api/codex/sign-in", { account, name, device: Boolean(device) });
    dialog = { kind: "codex-signin", id: started.id };
    if (view && view.codex) view.codex.sign_ins.push(started);
    renderDialog();
  } catch (err) {
    say(err.message, true);
    if (dialog && dialog.kind === "codex-add") closeDialog();
  }
  refresh();
}

// switchCodexToDevice cancels a browser sign-in and starts a device one.
async function switchCodexToDevice(s) {
  try { await api(`/api/codex/sign-in/${s.id}/cancel`, {}); } catch (_) { /* gone already */ }
  startCodexSignIn(s.adding ? "" : s.account, s.adding ? s.account || "" : "", true);
}

function openRemove(provider, account) {
  dialog = { kind: "remove", provider, name: account.name, externalHome: Boolean(account.external_home) };
  renderDialog();
}

function closeDialog() {
  dialog = null;
  renderDialog();
}

function renderDialog() {
  const box = $("dialog");
  box.hidden = !dialog;
  if (!dialog) return;
  if (dialog.kind === "claude-add") {
    if (dialog.rendered) return;
    dialog.rendered = true;
    $("dlg-title").textContent = "Add a Claude account";
    const label = el("input", { placeholder: "Account label", "aria-label": "Account label", autocomplete: "off", maxlength: 128 });
    const go = el("button", { class: "pri", type: "button", disabled: true, onclick: () => {
      closeDialog();
      claudeLogin(label.value.trim(), "add");
    } }, "Sign in");
    label.addEventListener("input", () => { go.disabled = !/^[a-z0-9][a-z0-9._+-]*$/i.test(label.value.trim()); });
    label.addEventListener("keydown", e => { if (e.key === "Enter") go.click(); });
    $("dlg-body").replaceChildren(el("p", {}, "Choose a label without spaces or an email address. Claude Code opens a browser on this machine and keeps this sign-in separate from your sessions."), label);
    $("dlg-acts").replaceChildren(el("button", { type: "button", onclick: closeDialog }, "Cancel"), go);
    label.focus();
    return;
  }
  if (dialog.kind === "remove") return renderRemove();
  if (dialog.kind === "codex-add") return renderCodexAdd();
  if (dialog.kind === "codex-signin") return renderCodexSignIn();
  const s = view && (view.sign_ins || []).find((x) => x.id === dialog.id);
  if (!s) return;
  if (dialog.renderedPhase === s.phase && dialog.renderedLink === s.link) return;
  dialog.renderedPhase = s.phase;
  dialog.renderedLink = s.link;
  $("dlg-title").textContent = s.adding ? "Add an Antigravity account" : "Sign " + s.account + " in again";
  const body = [];
  const acts = [];
  if (s.phase === "starting") {
    body.push(el("p", { class: "status" }, "Starting Antigravity's sign-in…"));
    acts.push(el("button", { type: "button", onclick: () => cancelSignIn(s.id) }, "Cancel"));
  } else if (s.phase === "waiting_for_code") {
    const code = el("input", { id: "code", placeholder: "The code, or that page's whole address", autocomplete: "off", spellcheck: "false", "aria-label": "The code, or the address of the page Google lands on" });
    const connect = el("button", { class: "pri", type: "button", onclick: () => sendCode(s.id, code, connect) }, "Connect");
    code.addEventListener("keydown", (e) => { if (e.key === "Enter") connect.click(); });
    const linkBox = el("input", { readonly: true, value: s.link, "aria-label": "Google's sign-in link" });
    body.push(el("ol", {},
      el("li", {}, "Open Google's sign-in page. ",
        el("button", { class: "link", type: "button", onclick: () => window.open(s.link, "_blank", "noopener") }, "Open it"),
        el("button", { class: "link", type: "button", onclick: (e) => copyText(s.link, linkBox, e.target) }, "Copy link")),
      el("li", {}, s.adding ? "Sign in with the Google account you want to add." : "Sign in with " + s.account + "'s Google account."),
      el("li", {}, "Google then lands on a page with a code. Paste the code here, or the whole address from that page's address bar:")));
    body.push(linkBox, code);
    acts.push(el("button", { type: "button", onclick: () => cancelSignIn(s.id) }, "Cancel"), connect);
    setTimeout(() => code.focus(), 0);
  } else if (s.phase === "checking") {
    body.push(el("p", { class: "status" }, "Checking the code, then testing the account without spending quota…"));
  } else {
    body.push(el("p", { class: "status " + (s.works ? "ok" : "bad") }, s.message || (s.phase === "done" ? "Done." : "The sign-in did not finish.")));
    if (s.retry) {
      body.push(el("p", {}, "Try again for a fresh link, and paste its code soon after Google shows it."));
      acts.push(el("button", { type: "button", onclick: closeDialog }, "Close"),
        el("button", { class: "pri", type: "button", onclick: () => { closeDialog(); startSignIn(s.adding ? "" : s.account); } }, "Try again"));
    } else {
      acts.push(el("button", { class: "pri", type: "button", onclick: closeDialog }, "Close"));
    }
  }
  $("dlg-body").replaceChildren(...body);
  $("dlg-acts").replaceChildren(...acts);
}

function renderCodexAdd() {
  if (dialog.rendered) return;
  dialog.rendered = true;
  $("dlg-title").textContent = "Add a Codex account";
  const nameInput = el("input", { placeholder: "Pool name (optional — defaults to email prefix)", autocomplete: "off", spellcheck: "false", "aria-label": "Pool name" });
  const begin = (device) => {
    go.disabled = true;
    viaCode.disabled = true;
    startCodexSignIn("", nameInput.value.trim(), device);
  };
  const go = el("button", { class: "pri", type: "button", onclick: () => begin(false) }, "Sign in in this browser");
  const viaCode = el("button", { type: "button", onclick: () => begin(true) }, "Use a device code");
  nameInput.addEventListener("keydown", (e) => { if (e.key === "Enter") go.click(); });
  $("dlg-body").replaceChildren(
    el("p", {}, "Creates an isolated Codex home and signs it in through OpenAI's page in this browser. ",
      "If this browser is on another machine than peeragent, use a device code instead. ",
      "Or run ", el("b", {}, "peeragent codex-pool add NAME"), " in a terminal."),
    nameInput);
  $("dlg-acts").replaceChildren(el("button", { type: "button", onclick: closeDialog }, "Cancel"), viaCode, go);
  setTimeout(() => nameInput.focus(), 0);
}

// signInLink is an address to open, as a link and a box to copy it from.
function signInLink(label, link) {
  const box = el("input", { readonly: true, value: link, "aria-label": label + " address" });
  return [
    el("p", {},
      el("a", { class: "button pri", href: link, target: "_blank", rel: "noopener noreferrer" }, label),
      el("button", { class: "link", type: "button", onclick: (e) => copyText(link, box, e.target) }, "Copy link")),
    box,
  ];
}

function renderCodexSignIn() {
  const s = view && view.codex && (view.codex.sign_ins || []).find((x) => x.id === dialog.id);
  if (!s) return;
  const shown = [s.phase, s.link, s.link_with_code, s.user_code, s.message].join("\n");
  if (dialog.rendered === shown) return;
  dialog.rendered = shown;
  $("dlg-title").textContent = s.adding ? "Add a Codex account" : "Sign " + s.account + " in again";
  const body = [];
  const acts = [];
  if (s.phase === "starting") {
    body.push(el("p", { class: "status" }, s.device ? "Starting Codex's device sign-in…" : "Starting Codex's sign-in…"));
    acts.push(el("button", { type: "button", onclick: () => cancelCodexSignIn(s.id) }, "Cancel"));
  } else if (s.phase === "waiting_for_login" && s.device) {
    body.push(el("p", {}, "1. Open OpenAI's device page and sign in", s.adding ? " with the account to add." : " with " + s.account + "'s account."));
    body.push(...signInLink("Open OpenAI's device page", s.link_with_code || s.link));
    body.push(el("p", {}, s.link_with_code ? "2. Check the page shows this one-time code:" : "2. Enter this one-time code there:"),
      el("div", { class: "code-box" },
        el("span", { class: "user-code" }, s.user_code),
        el("button", { class: "link sm", type: "button", onclick: (e) => copyText(s.user_code, null, e.target) }, "Copy")));
    body.push(el("p", { class: "status" }, "Waiting for you to finish signing in… The code works for 15 minutes."));
    acts.push(el("button", { type: "button", onclick: () => cancelCodexSignIn(s.id) }, "Cancel"));
  } else if (s.phase === "waiting_for_login") {
    body.push(el("p", {}, "Open OpenAI's sign-in page and sign in", s.adding ? " with the account to add." : " with " + s.account + "'s account.",
      " The page then hands the sign-in back to Codex on this machine, and this dialog updates."));
    body.push(...signInLink("Open OpenAI's sign-in page", s.link));
    body.push(el("p", { class: "status" }, "Waiting for you to finish signing in…"));
    body.push(el("p", { class: "status" }, "Is this browser on another machine than peeragent? ",
      el("button", { class: "link", type: "button", onclick: () => switchCodexToDevice(s) }, "Use a device code instead")));
    acts.push(el("button", { type: "button", onclick: () => cancelCodexSignIn(s.id) }, "Cancel"));
  } else {
    const ok = s.phase === "done" && s.works;
    body.push(el("p", { class: "status " + (ok ? "ok" : "bad") }, s.message || (s.phase === "done" ? "Signed in." : "Sign-in did not finish.")));
    acts.push(el("button", { class: s.phase === "failed" ? "" : "pri", type: "button", onclick: closeDialog }, "Close"));
    if (s.phase === "failed") {
      acts.push(el("button", { class: "pri", type: "button", onclick: () => { closeDialog(); startCodexSignIn(s.adding ? "" : s.account, s.adding ? s.account || "" : "", s.device); } }, "Try again"));
    }
  }
  $("dlg-body").replaceChildren(...body);
  $("dlg-acts").replaceChildren(...acts);
}

async function copyText(text, box, button) {
  try {
    await navigator.clipboard.writeText(text);
    button.textContent = "Copied";
  } catch (_) {
    if (box) {
      box.select();
      button.textContent = "Selected: press Ctrl+C";
    }
  }
}

async function sendCode(id, input, button) {
  if (!input.value.trim()) { input.focus(); return; }
  button.disabled = true;
  try {
    const s = await api(`/api/sign-in/${id}/code`, { code: input.value });
    input.value = "";
    replaceSignIn(s);
  } catch (err) {
    say(err.message, true);
    button.disabled = false;
  }
  refresh();
}

function replaceSignIn(s) {
  if (!view) return;
  const i = view.sign_ins.findIndex((x) => x.id === s.id);
  if (i >= 0) view.sign_ins[i] = s;
  renderDialog();
}

async function cancelSignIn(id) {
  try { await api(`/api/sign-in/${id}/cancel`, {}); } catch (_) { /* gone already */ }
  closeDialog();
  refresh();
}

async function cancelCodexSignIn(id) {
  try { await api(`/api/codex/sign-in/${id}/cancel`, {}); } catch (_) { /* gone already */ }
  closeDialog();
  refresh();
}

function renderRemove() {
  if (dialog.rendered) return;
  dialog.rendered = true;
  const name = dialog.name;
  const apiPrefix = dialog.provider === "codex" ? "/api/codex/accounts/" : "/api/accounts/";
  $("dlg-title").textContent = "Remove " + name;
  const typed = el("input", { placeholder: name, autocomplete: "off", spellcheck: "false", "aria-label": "Type the account's name" });
  const remove = el("button", { class: "pri", type: "button", disabled: true, onclick: async () => {
    remove.disabled = true;
    await act(`${apiPrefix}${encodeURIComponent(name)}/remove`, { confirm: typed.value });
    closeDialog();
  } }, "Remove");
  typed.addEventListener("input", () => { remove.disabled = typed.value !== name; });
  const detail = dialog.externalHome
    ? el("p", {}, "This removes ", el("b", {}, name), " from the pool without deleting its existing Codex folder. Jobs running on it must finish first.")
    : el("p", {}, "This deletes ", el("b", {}, name), "'s folder with its sign-in and every conversation in it. Jobs running on it must finish first.");
  $("dlg-body").replaceChildren(detail, el("p", {}, "Type its name to remove it:"), typed);
  $("dlg-acts").replaceChildren(el("button", { type: "button", onclick: closeDialog }, "Cancel"), remove);
  setTimeout(() => typed.focus(), 0);
}

document.addEventListener("keydown", (e) => {
  if (e.key === "Escape" && dialog && (dialog.kind === "remove" || dialog.kind === "claude-add" || dialog.kind === "codex-add")) closeDialog();
});

$("add-claude").addEventListener("click", () => {
  dialog = { kind: "claude-add" };
  renderDialog();
});
$("add").addEventListener("click", () => startSignIn(""));
$("add-codex").addEventListener("click", () => openCodexAdd());
$("family").onchange = render;
$("claude-renewal-order").onchange = render;
startSplit();
const initial = $("initial").content.textContent;
if (initial) present(JSON.parse(initial));
setInterval(() => { if (!pageHidden()) tick(); }, 1000);
startCenter();
