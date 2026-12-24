"use strict";

// Keep unsaved input intact across the page's usage polls.
let splitEditing = false;
let splitSaving = false;
const sessionCount = n => n + (n === 1 ? " session" : " sessions");

function splitStatus(message, error = false) {
  $("split-status").classList.toggle("error", error);
  setText($("split-status"), message);
}

function renderSplit(pool) {
  const { split, accounts } = pool;
  const enabled = $("split-enabled"), across = $("split-across"), top = $("split-top");
  const scope = $("split-scope");
  if (!splitEditing) {
    const size = accounts.filter(a => a.enabled && a.automatic).length || 1;
    enabled.checked = split.enabled;
    across.value = split.across || Math.min(3, size);
    scope.value = split.top ? "top" : "all";
    top.value = split.top || Math.max(across.valueAsNumber, Math.min(5, size));
  }
  enabled.disabled = splitSaving;
  across.disabled = scope.disabled = !enabled.checked || splitSaving;
  top.closest("label").hidden = scope.value === "all";
  top.disabled = scope.disabled || scope.value === "all";
  top.min = String(across.valueAsNumber || 1);
  $("split-apply").hidden = $("split-cancel").hidden = !splitEditing;
  $("split-apply").disabled = $("split-cancel").disabled = splitSaving;
  $("split-force").hidden = splitEditing || !split.enabled;
  const family = $("family").value;
  const count = pool.members?.[family]?.length || 0;
  const range = scope.value === "all"
    ? "Uses the highest-priority signed-in accounts with room. Skips accounts on hold."
    : "Only the selected priority range can serve new sessions, even if every account in it is unavailable.";
  const help = !enabled.checked
    ? (splitEditing ? "Turning split mode off clears session assignments." : "Distribute new sessions by priority and remaining quota.")
    : splitEditing ? range + " Existing sessions stay pinned."
    : family === "fable" ? "Fable uses its own route."
    : count + " of " + split.across + " ready for new sessions. " + range + " Existing sessions stay pinned while available.";
  setText($("split-help"), help);
}

function startSplit() {
  const form = $("claude-split");
  form.oninput = () => {
    splitEditing = true;
    splitStatus("");
    renderSplit(view.claude);
  };
  $("split-cancel").onclick = () => {
    splitEditing = false;
    splitStatus("");
    renderSplit(view.claude);
  };
  form.onsubmit = async event => {
    event.preventDefault();
    if (!splitEditing || splitSaving) return;
    const enabled = $("split-enabled").checked;
    const body = enabled
      ? { enabled, across: $("split-across").valueAsNumber, top: $("split-scope").value === "all" ? 0 : $("split-top").valueAsNumber }
      : { enabled, across: view.claude.split.across || 1, top: view.claude.split.top || 0 };
    splitSaving = true;
    renderSplit(view.claude);
    try {
      await api("/api/claude/split", body);
      await refresh();
      splitEditing = false;
      splitStatus(enabled ? "Split mode saved. Rebalance only when you want existing sessions redistributed." : "Split mode off.");
    } catch (err) {
      splitStatus(err.message, true);
    } finally {
      splitSaving = false;
      renderSplit(view.claude);
    }
  };
  $("split-force").onclick = previewRebalance;
}

function editClaudePriority(account) {
  const input = el("input", { type: "number", required: true, value: account.priority });
  const error = el("div", { role: "alert", class: "bad" });
  const save = el("button", { type: "submit", class: "pri" }, "Save priority");
  const form = el("form", { method: "dialog", onsubmit: async e => {
    e.preventDefault();
    save.disabled = true;
    try {
      await api("/api/claude/accounts/" + encodeURIComponent(account.name) + "/priority", { priority: input.valueAsNumber });
      box.close();
      refresh();
    } catch (err) { setText(error, err.message); } finally { save.disabled = false; }
  } }, el("label", {}, "Priority", input), error, el("div", { class: "reset-actions" },
    el("button", { type: "button", onclick: () => box.close() }, "Cancel"), save));
  const box = el("dialog", { class: "reset-dialog note-dialog", "aria-label": "Edit Claude priority" },
    el("strong", {}, account.identity), el("p", {}, "Lower numbers come first. Ties follow account order."), form);
  box.onclose = () => box.remove();
  document.body.append(box);
  box.showModal();
  input.select();
}

function rebalanceCounts(plan) {
  return plan.moved + " moved · " + plan.assigned + " newly assigned · " + plan.kept + " kept" +
    (plan.unavailable ? " · " + plan.unavailable + " without capacity" : "");
}

async function previewRebalance() {
  const path = "/api/claude/rebalance";
  const trigger = $("split-force");
  trigger.disabled = true;
  try {
    const plan = await api(path, { apply: false });
    const error = el("div", { role: "alert", class: "bad" });
    const cancel = el("button", { type: "button", onclick: () => box.close() }, "Cancel");
    const apply = el("button", { type: "button", class: "pri", onclick: async () => {
      apply.disabled = true;
      try {
        const result = await api(path, { apply: true });
        box.close();
        splitStatus("Rebalanced once. " + rebalanceCounts(result));
        refresh();
      } catch (err) { setText(error, err.message); } finally { apply.disabled = false; }
    } }, "Rebalance once");
    const changes = plan.moved + plan.assigned;
    if (!changes) cancel.textContent = "Close";
    const box = el("dialog", { class: "reset-dialog use-dialog", "aria-label": "Force rebalance" },
      el("strong", {}, "Force rebalance"),
      el("p", {}, "Open Claude sessions and sessions active in the last hour. Only automatic general routes change."),
      el("ul", { class: "split-counts" }, Object.entries(plan.counts).map(([name, n]) =>
        el("li", {}, displayName("claude", name), el("b", {}, sessionCount(n))))),
      el("b", {}, rebalanceCounts(plan)),
      el("p", {}, changes ? "Uses current capacity when confirmed. Running replies finish normally. Switching accounts on the next turn may rebuild the prompt cache." : "No assignments need to change."),
      error, el("div", { class: "reset-actions" }, cancel, changes > 0 && apply));
    box.onclose = () => box.remove();
    document.body.append(box);
    box.showModal();
  } catch (err) {
    splitStatus(err.message, true);
  } finally {
    trigger.disabled = false;
  }
}
