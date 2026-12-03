"use strict";
// The account pool's page. It polls /api/pool every 5 seconds while the tab
// is visible (every second while a sign-in is in flight) and ticks its
// countdowns every second in between. Every write carries the CSRF value the
// page was served with.

const CSRF = document.querySelector('meta[name="csrf"]').content;
const POLL_MS = 5000;
const FAST_MS = 1000;
const GROUP_NAMES = { "gemini": "Gemini", "non-google": "Opus" };
const GROUP_TITLES = { "gemini": "Gemini models", "non-google": "Non-Google models" };

let view = null;
let clockOffset = 0; // server time minus this browser's time
let pollTimer = null;
let dialog = null; // {kind: "signin", id} | {kind: "remove", name}
let note = null;

const $ = (id) => document.getElementById(id);

function el(tag, attrs, ...children) {
  const node = document.createElement(tag);
  for (const [key, value] of Object.entries(attrs || {})) {
    if (value === undefined || value === null || value === false) continue;
    if (key === "class") node.className = value;
    else if (key.startsWith("on")) node.addEventListener(key.slice(2), value);
    else if (key === "dataset") Object.assign(node.dataset, value);
    else node.setAttribute(key, value === true ? "" : value);
  }
  for (const child of children.flat(Infinity)) {
    if (child === null || child === undefined || child === false) continue;
    node.append(child instanceof Node ? child : document.createTextNode(String(child)));
  }
  return node;
}

function now() { return Date.now() + clockOffset; }
function time(iso) { return iso ? Date.parse(iso) : 0; }
function groupName(group) { return GROUP_NAMES[group] || group; }

// at is a local clock time: today's as 18:40, this week's as Thu 09:05.
function at(ms) {
  const d = new Date(ms);
  const hm = d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", hour12: false });
  const today = new Date(now());
  if (d.toDateString() === today.toDateString()) return hm;
  if (Math.abs(ms - now()) < 6 * 86400000) return d.toLocaleDateString([], { weekday: "short" }) + " " + hm;
  return d.toLocaleDateString([], { month: "short", day: "numeric" }) + " " + hm;
}

function span(ms) {
  let s = Math.max(0, Math.round(ms / 1000));
  const d = Math.floor(s / 86400); s -= d * 86400;
  const h = Math.floor(s / 3600); s -= h * 3600;
  const m = Math.floor(s / 60); s -= m * 60;
  if (d > 0) return d + "d " + h + "h";
  if (h > 0) return h + "h " + m + "m";
  if (m > 0) return m + "m " + s + "s";
  return s + "s";
}

function countdown(ms) {
  const left = ms - now();
  return left > 0 ? "in " + span(left) : "any moment";
}

function ago(ms) {
  const past = now() - ms;
  if (past < 60000) return "just now";
  return span(past).replace(/ \d+s$/, "") + " ago";
}

// A live countdown: its text is redrawn every second.
function live(ms, render) {
  const node = el("span", { class: "live" });
  node._render = () => { node.textContent = render(ms); };
  node._render();
  return node;
}

function tick() {
  for (const node of document.querySelectorAll(".live")) node._render && node._render();
}

async function api(path, body) {
  const init = body === undefined ? {} : {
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

async function refresh() {
  try {
    const data = await api("/api/pool");
    clockOffset = time(data.now) - Date.now();
    view = data;
    $("stale").hidden = true;
    render();
  } catch (err) {
    $("stale").hidden = false;
  }
  schedule();
}

function signInFlight() {
  return view && view.sign_ins.some((s) => s.phase !== "done" && s.phase !== "failed");
}

function schedule() {
  clearTimeout(pollTimer);
  if (document.hidden) return;
  pollTimer = setTimeout(refresh, signInFlight() ? FAST_MS : POLL_MS);
}

document.addEventListener("visibilitychange", () => {
  if (document.hidden) clearTimeout(pollTimer);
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
  refresh();
}

// ---- rendering ----

function render() {
  renderNote();
  renderStrip();
  renderCards();
  renderEvents();
  renderDialog();
}

function runningIn(group) {
  let n = 0;
  for (const account of view.accounts) n += account.running.filter((j) => j.group === group).length;
  return n;
}

function renderStrip() {
  const tiles = view.groups.map((g) => {
    const waiting = g.waiting || 0;
    const total = g.ready + g.spent + waiting + g.cooling + g.needs_sign_in;
    const running = runningIn(g.group);
    const parts = [];
    if (total === 0) {
      parts.push("no account takes these jobs");
    } else if (g.ready === 0) {
      const what = g.spent > 0 && waiting === 0 && g.cooling === 0 ? "all spent"
        : waiting > 0 && g.spent === 0 && g.cooling === 0 ? "all waiting for slots"
        : g.cooling > 0 && g.spent === 0 && waiting === 0 ? "all cooling"
        : "none ready";
      parts.push(el("span", { class: "pill bad" }, what));
      if (g.first_back) parts.push(" first back ", at(time(g.first_back)), " (", live(time(g.first_back), countdown), ")");
      else if (g.needs_sign_in > 0) parts.push(" " + g.needs_sign_in + " need sign-in");
    } else {
      parts.push(g.ready + " of " + total + " ready");
      if (g.spent) parts.push(" · " + g.spent + " spent");
      if (waiting) parts.push(" · " + waiting + " waiting");
      if (g.cooling) parts.push(" · " + g.cooling + " cooling");
      if (g.needs_sign_in) parts.push(" · " + g.needs_sign_in + " need sign-in");
    }
    if (g.active) {
      parts.push(" · on ", el("b", {}, g.active));
      const active = view.accounts.find((a) => a.name === g.active);
      const ag = (active && active.groups.find((x) => x.group === g.group)) || {};
      const q = ag.state === "ready" && ag.quota;
      if (q && !q.stale && q.lowest) parts.push(" (" + Math.floor(q.lowest.fraction * 100) + "% left)");
    }
    parts.push(running ? " · " + running + (running === 1 ? " job" : " jobs") + " running" : " · idle");
    const prime = [];
    if (g.next_prime) {
      if (g.next_prime.running) {
        prime.push("Priming ", el("b", {}, g.next_prime.account), " now…");
      } else if (g.next_prime.due) {
        prime.push("Next priming: ", el("b", {}, g.next_prime.account), " due now");
      } else if (g.next_prime.at) {
        prime.push("Next priming: ", el("b", {}, g.next_prime.account), " at ", at(time(g.next_prime.at)), " (", live(time(g.next_prime.at), countdown), ")");
      }
    }
    return el("div", { class: "tile" },
      el("div", { class: "m" }, GROUP_TITLES[g.group] || g.label, " ", el("span", { class: "models" }, g.models.map(shortModel).join(", "))),
      el("div", { class: "v" }, parts),
      prime.length ? el("div", { class: "v" }, prime) : null);
  });
  $("strip").replaceChildren(...tiles);
}

function shortModel(id) {
  const m = /^(?:gemini-\d+-|claude-)(\w+)/.exec(id);
  return m ? m[1][0].toUpperCase() + m[1].slice(1) : id;
}

const STATE_WORDS = {
  ready: ["ready", "ok"],
  spent: ["spent", "bad"],
  waiting: ["waiting", "warn"],
  cooling: ["cooling", "warn"],
  needs_sign_in: ["needs sign-in", "bad"],
  needs_verification: ["needs verifying", "bad"],
  disabled: ["off", "off-pill"],
};

function slotLine(g) {
  if (!g.slot || g.state === "disabled") return null;
  const slotMs = time(g.slot);
  if (g.state === "waiting" && g.slot_hold_until) {
    const holdMs = time(g.slot_hold_until);
    if (slotMs <= holdMs) return null;
    return el("span", { class: "slot" }, "Projected weekly slot: ", at(slotMs), " (", live(slotMs, countdown), ")");
  }
  if (slotMs <= now()) {
    return el("span", { class: "slot" }, "Weekly slot: due now");
  }
  return el("span", { class: "slot" }, "Next weekly slot: ", at(slotMs), " (", live(slotMs, countdown), ")");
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

function groupRow(account, g) {
  const [word, tone] = STATE_WORDS[g.state] || [g.state, "warn"];
  const running = account.running.filter((j) => j.group === g.group).length;
  const when = [];
  let why = "";
  if (g.state === "spent" && g.held_until) {
    when.push("back " + at(time(g.held_until)) + " · ", live(time(g.held_until), countdown));
    why = g.stop;
  } else if (g.state === "waiting" && g.slot_hold_until) {
    when.push("waiting for its slot until " + at(time(g.slot_hold_until)) + " · ", live(time(g.slot_hold_until), countdown));
  } else if (g.state === "cooling" && account.cooldown_until) {
    when.push("until " + at(time(account.cooldown_until)) + " · ", live(time(account.cooldown_until), countdown));
    why = account.cooldown_reason;
  } else if (running) {
    when.push(running + " running");
  } else if (g.next_reset && !(g.quota && !g.quota.stale)) {
    when.push("last told reset " + at(time(g.next_reset)));
  }
  // The token count is a guide for a group agy has not reported.
  const spend = g.quota ? null : ((view.spend || {})[account.name] || []).find((x) => x.group === g.group);
  return el("div", { class: "row" },
    el("span", { class: "model" }, groupName(g.group)),
    el("span", { class: "pill " + tone }, word),
    g.active ? el("span", { class: "active", title: "Every job of this group goes to this account while it has room" }, "active") : null,
    el("span", { class: "when" }, when),
    why ? el("span", { class: "why" }, why) : null,
    slotLine(g),
    primeLine(g),
    quotaLine(account, g),
    spend ? spendLine(g.group, spend) : null);
}

// quotaLine is what agy last reported of the group: the share left with a
// bar, the window's reset, and how old the reading is.
function quotaLine(account, g) {
  if (!view.quota_readable) {
    return el("span", { class: "quota none", title: view.quota_note || "" }, "Quota is not read on this host.");
  }
  const q = g.quota;
  if (!q) {
    const probing = account.running.length === 0 && account.enabled && account.sign_in === "signed_in";
    return el("span", { class: "quota none" }, probing && account.quota_probe_due ? "Quota not read yet: asking agy…" : "Quota not read yet.");
  }
  const source = q.source === "job" ? "from a running job's agy" : "from an agy started to ask";
  const rows = (q.windows || []).map((w) => windowRow(w));
  if (rows.length === 0) rows.push(el("span", { class: "quota none" }, "Every limit has refilled since it was read."));
  return el("span", { class: "quota" + (q.stale ? " stale-q" : ""), title: "Reported by agy " + source + (q.stale ? "; too old to move jobs, it only orders them" : "") },
    rows,
    el("span", { class: "age" }, live(time(q.read_at), (ms) => "read " + ago(ms))));
}

const WINDOW_NAMES = { weekly: "Weekly", "5h": "5-hour", daily: "Daily" };

// windowRow is one limit: "Weekly 30% left · resets Wed 21:22 (in 6d 2h)".
function windowRow(w) {
  const left = Math.max(0, Math.min(1, w.fraction));
  const pct = Math.floor(left * 100);
  const tone = left <= 0 || left < view.quota_low ? "bad" : left < 0.3 ? "warn" : "ok";
  const text = [(WINDOW_NAMES[w.window] || w.window) + " " + pct + "% left"];
  if (left < 1 && w.reset_at) {
    text.push(" · resets " + at(time(w.reset_at)) + " (", live(time(w.reset_at), countdown), ")");
  } else {
    // A full limit's reset is only the read time plus its length.
    text.push(" · not started: begins at first use");
  }
  return el("span", { class: "win" },
    el("span", { class: "bar", role: "img", "aria-label": text[0] }, el("span", { class: "fill " + tone, dataset: { w: String(pct) } })),
    el("span", { class: "qt" }, text));
}

// tokens is a count in plain words: 950, 12.5 k, 1.2 M.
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

function card(account) {
  const needsSignIn = account.sign_in !== "signed_in";
  const who = account.sign_in === "needs_verification" ? "Google asks to verify it"
    : account.sign_in === "needs_sign_in" ? "needs sign-in" : "signed in";
  const name = account.name;
  const busy = view.sign_ins.some((s) => s.account === name && !s.adding && s.phase !== "done" && s.phase !== "failed");
  return el("article", { class: "card" + (account.enabled ? "" : " off") },
    el("div", { class: "top" },
      el("span", { class: "name" }, name),
      el("span", { class: "who" + (needsSignIn ? " bad" : "") }, who),
      account.automatic ? null : el("span", { class: "who", title: "Only jobs that name it with --account run on it" }, "manual"),
      el("span", { class: "prio" }, "priority " + account.priority)),
    el("div", { class: "rows" }, account.groups.map((g) => groupRow(account, g))),
    account.banked_resets ? el("div", { class: "banked", title: "peeragent never claims one" }, account.banked_resets + (account.banked_resets === 1 ? " banked reset" : " banked resets") + " you can claim in the desktop app") : null,
    account.running.length ? el("div", { class: "jobs" }, account.running.map((j) =>
      el("span", { class: "job", title: j.cwd }, j.job_id + " " + shortModel(j.model || "") + " · " + folderName(j.cwd)))) : null,
    el("div", { class: "foot" },
      el("span", {}, account.last_used_at ? "last used " : "never used", account.last_used_at ? live(time(account.last_used_at), ago) : null),
      el("span", { class: "sp" }),
      account.sign_in === "needs_verification" && account.verification_url
        ? el("button", { class: "link", type: "button", onclick: () => window.open(account.verification_url, "_blank", "noopener") }, "Verify") : null,
      el("button", { class: needsSignIn ? "pri" : "link", type: "button", disabled: busy, onclick: () => startSignIn(name) }, busy ? "Signing in…" : "Sign in again"),
      el("label", { class: "switch", title: account.enabled ? "Jobs can take this account" : "Jobs skip this account" },
        el("input", { type: "checkbox", checked: account.enabled, onchange: (e) => act(`/api/accounts/${encodeURIComponent(name)}/${e.target.checked ? "enable" : "disable"}`, {}, e.target) }),
        "on"),
      el("button", { class: "link", type: "button", title: "Take sooner (lower priority number)", "aria-label": "Take sooner", onclick: (e) => act(`/api/accounts/${encodeURIComponent(name)}/priority`, { priority: account.priority - 1 }, e.target) }, "↑"),
      el("button", { class: "link", type: "button", title: "Take later (higher priority number)", "aria-label": "Take later", onclick: (e) => act(`/api/accounts/${encodeURIComponent(name)}/priority`, { priority: account.priority + 1 }, e.target) }, "↓"),
      el("button", { class: "link", type: "button", title: "Open a session on it without spending quota", onclick: (e) => { say("Testing " + name + "…", false); act(`/api/accounts/${encodeURIComponent(name)}/test`, {}, e.target); } }, "Test"),
      el("button", { class: "link danger", type: "button", onclick: () => openRemove(name) }, "Remove")));
}

function folderName(path) {
  const parts = (path || "").split(/[\\/]/).filter(Boolean);
  return parts[parts.length - 1] || path;
}

// Bars take their width from data-w: the page's security policy allows no
// inline styles in markup, so the width is set as a property.
function sizeBars() {
  for (const fill of document.querySelectorAll(".bar .fill")) fill.style.width = fill.dataset.w + "%";
}

function renderCards() {
  if (view.accounts.length === 0) {
    $("cards").replaceChildren(el("div", { class: "empty" },
      "No accounts yet: Gemini jobs run on Antigravity's own sign-in. ",
      el("button", { class: "link", type: "button", onclick: () => startSignIn("") }, "Add an account")));
    return;
  }
  $("cards").replaceChildren(...view.accounts.map(card));
  sizeBars();
}

function eventLine(e) {
  const who = (name) => el("b", {}, name);
  const g = groupName(e.group);
  const job = e.job ? " (job " + e.job + ")" : "";
  const until = e.until ? at(time(e.until)) : "";
  switch (e.kind) {
    case "added": return [who(e.account), " added"];
    case "signed_in": return [who(e.account), " signed in"];
    case "sign_in_failed": return [who(e.account), " sign-in did not finish: ", e.text || ""];
    case "tested": return [who(e.account), " tested", e.text ? ": " + e.text : ""];
    case "needs_sign_in": return [who(e.account), " needs sign-in", e.text ? ": " + e.text : ""];
    case "needs_verification": return [who(e.account), " needs verifying with Google"];
    case "held": return [who(e.account), " ", g, " spent", until ? " until " + until : "", job];
    case "cooling": return [who(e.account), " cooling", until ? " until " + until : "", e.text ? ": " + e.text : ""];
    case "active": return [g, " jobs now go to ", who(e.account), e.from ? [" (was ", who(e.from), ")"] : ""];
    case "handed_off": return ["job ", e.job || "", " moved from ", who(e.from), " to ", who(e.account)];
    case "pool_spent": return [g, ": every account spent", until ? "; first back " + until : "", job];
    case "removed": return [who(e.account), " removed"];
    case "unknown_model": return ["agy reports quota for ", e.model || "a model", ", which fits neither quota group; left out"];
    case "primed": return [who(e.account), " ", g, " weekly window primed"];
    case "prime_failed": return [who(e.account), " ", g, " priming failed", e.text ? ": " + e.text : ""];
    case "enabled": case "disabled": case "priority": return [e.text || [who(e.account), " " + e.kind]];
  }
  return [e.kind, e.account ? [" ", who(e.account)] : "", e.text ? ": " + e.text : ""];
}

function renderEvents() {
  if (view.events.length === 0) {
    $("events").replaceChildren(el("div", { class: "ev" }, "Nothing yet."));
    return;
  }
  $("events").replaceChildren(...view.events.map((e) => el("div", { class: "ev" }, at(time(e.at)) + " · ", eventLine(e))));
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

function openRemove(name) {
  dialog = { kind: "remove", name };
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
  if (dialog.kind === "remove") return renderRemove();
  const s = view && view.sign_ins.find((x) => x.id === dialog.id);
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
        el("button", { class: "link", type: "button", onclick: (e) => copyLink(s.link, linkBox, e.target) }, "Copy link")),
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

async function copyLink(link, box, button) {
  try {
    await navigator.clipboard.writeText(link);
    button.textContent = "Copied";
  } catch (_) {
    box.select();
    button.textContent = "Selected: press Ctrl+C";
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

function renderRemove() {
  if (dialog.rendered) return;
  dialog.rendered = true;
  const name = dialog.name;
  $("dlg-title").textContent = "Remove " + name;
  const typed = el("input", { placeholder: name, autocomplete: "off", spellcheck: "false", "aria-label": "Type the account's name" });
  const remove = el("button", { class: "pri", type: "button", disabled: true, onclick: async () => {
    remove.disabled = true;
    await act(`/api/accounts/${encodeURIComponent(name)}/remove`, { confirm: typed.value });
    closeDialog();
  } }, "Remove");
  typed.addEventListener("input", () => { remove.disabled = typed.value !== name; });
  $("dlg-body").replaceChildren(
    el("p", {}, "This deletes ", el("b", {}, name), "'s folder with its sign-in and every conversation in it. Jobs running on it must finish first."),
    el("p", {}, "Type its name to remove it:"), typed);
  $("dlg-acts").replaceChildren(el("button", { type: "button", onclick: closeDialog }, "Cancel"), remove);
  setTimeout(() => typed.focus(), 0);
}

document.addEventListener("keydown", (e) => {
  if (e.key === "Escape" && dialog && dialog.kind === "remove") closeDialog();
});

$("add").addEventListener("click", () => startSignIn(""));
setInterval(tick, 1000);
refresh();
