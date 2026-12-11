"use strict";
// claude-hub GUI. All untrusted text is inserted with textContent, never as HTML.

const $ = (sel) => document.querySelector(sel);
let sessions = [];
let current = null;    // selected session id
let source = null;     // EventSource of the session part being shown
let selectGen = 0;     // incremented by select: callbacks of an older selection do nothing
let agentList = [];
const permissionCards = new Map(); // request_id -> card element, while it waits for an answer
const requestMarks = new Map();    // request_id -> its place in the transcript
const controlRequests = new Map(); // request_id -> hub control request (set_model, ...) without an answer

function el(tag, cls, text, ...children) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text !== undefined) e.textContent = text;
  e.append(...children);
  return e;
}

async function api(method, path, body) {
  const resp = await fetch(path, {
    method,
    headers: body ? { "Content-Type": "application/json" } : {},
    body: body ? JSON.stringify(body) : undefined,
  });
  if (!resp.ok) throw new Error(`${method} ${path}: ${resp.status} ${await resp.text()}`);
  return resp.status === 204 ? null : resp.json();
}

function report(err) {
  console.error(err);
  toast(err.message, "error");
}

// A notice in the corner of the page: it goes away by itself, or on a click.
function toast(text, kind = "") {
  const t = el("div", `toast ${kind}`);
  t.append(el("span", "", text));
  const x = t.appendChild(el("button", "close", "×"));
  x.type = "button";
  x.title = "Close";
  const close = () => t.remove();
  x.onclick = close;
  setTimeout(close, kind === "error" ? 12000 : 5000);
  $("#toasts").append(t);
}

// An in-page dialog in place of confirm and prompt. Resolves to null on
// Cancel (or Escape); else to true, or to the text of the input.
// o: {title, text, ok, danger, input: {placeholder, value}}
function ask(o) {
  const d = $("#ask-dialog");
  $("#ask-title").textContent = o.title;
  $("#ask-text").textContent = o.text || "";
  const input = $("#ask-input");
  input.hidden = !o.input;
  input.value = o.input?.value || "";
  input.placeholder = o.input?.placeholder || "";
  const ok = $("#ask-ok");
  ok.textContent = o.ok || "OK";
  ok.classList.toggle("danger", !!o.danger);
  d.returnValue = "";
  d.showModal();
  (o.input ? input : ok).focus();
  return new Promise((resolve) => {
    d.onclose = () => resolve(d.returnValue === "ok" ? (o.input ? input.value : true) : null);
  });
}
// Enter in the text sends it; Shift+Enter is a new line.
$("#ask-input").onkeydown = (ev) => {
  if (isShortcut(ev, "Enter")) {
    ev.preventDefault();
    $("#ask-dialog").close("ok");
  }
};

// --- Side bar ---

let failedRefreshes = 0; // in a row: from 2 (4 s), the page says that the hub does not answer

async function refresh() {
  try {
    const [agents, list] = await Promise.all([api("GET", "/api/agents"), api("GET", "/api/sessions")]);
    sessions = list;
    renderAgents(agents);
    renderSessions();
    failedRefreshes = 0;
  } catch (err) {
    console.error(err);
    failedRefreshes++;
  }
  const offline = failedRefreshes >= 2; // one failure: maybe a handoff
  $("#offline").hidden = !offline;
  document.body.classList.toggle("offline", offline);
  $("#send").lastChild.textContent = offline ? "Queue" : "Send";
  if (failedRefreshes === 0 && outbox.length) flushOutbox();
}

// --- Outbox: the messages sent while the hub does not answer ---
//
// They wait in the page, shown in the transcript as queued (with Cancel),
// and go to the hub in order when it answers again. A message for a session
// that ended meanwhile goes back to the draft of that session. The other
// actions need the hub: they are greyed out.

const outbox = []; // {session, text, node}
let flushing = false;

function queueMessage(id, text) {
  const item = { session: id, text, node: el("div", "msg user queued", text) };
  const note = item.node.appendChild(el("div", "queued-note", "Queued: sent when the hub answers again · "));
  const cancel = note.appendChild(el("button", "link", "Cancel"));
  cancel.type = "button";
  cancel.onclick = () => {
    const i = outbox.indexOf(item);
    if (i >= 0) outbox.splice(i, 1);
    item.node.remove();
    const box = $("#composer textarea");
    if (current === id && !box.value) box.value = text;
  };
  outbox.push(item);
  if (current === id) add(item.node);
}

async function flushOutbox() {
  if (flushing) return;
  flushing = true;
  try {
    while (outbox.length) {
      const item = outbox[0];
      const s = byId(item.session);
      if (!s || s.state === "exited" || s.state === "disconnected") {
        outbox.shift();
        item.node.remove();
        const draft = [drafts.get(item.session), item.text].filter(Boolean).join("\n\n");
        if (current === item.session) $("#composer textarea").value = [$("#composer textarea").value, item.text].filter(Boolean).join("\n\n");
        else drafts.set(item.session, draft);
        toast(`Not sent: session “${s ? sessionName(s) : item.session}” is not running. The text is back in its message box.`, "error");
        continue;
      }
      try {
        await api("POST", `/api/sessions/${encodeURIComponent(item.session)}/messages`, { text: item.text });
      } catch (err) {
        if (!(err instanceof TypeError)) { // the hub refused it: no retry
          outbox.shift();
          item.node.remove();
          report(err);
        }
        return; // the hub is gone again: the next answer retries
      }
      outbox.shift();
      item.node.remove(); // the hub's log shows it now
    }
  } finally {
    flushing = false;
  }
}

// The state changed in the log: update the side bar without waiting for the
// next poll. One refresh covers a burst of entries (a replay).
let refreshTimer = null;
function refreshSoon() {
  if (refreshTimer) return;
  refreshTimer = setTimeout(() => { refreshTimer = null; refresh(); }, 150);
}

function renderAgents(agents) {
  agentList = agents;
  renderSide();
  if (!current) renderStartAgents();
  if ($("#agent-dialog").open) renderAgentDialog();
  const select = $("#new-session select[name=agent]");
  const chosen = select.value;
  select.replaceChildren(...agents.map((a) => el("option", "", a.name)));
  if (agents.some((a) => a.name === chosen)) select.value = chosen;
  if (!$("#new-session-dialog").open) resetClaudeField();
}

// --- Agents: details, upgrade, stop ---

let hubVersion = null;          // GET /api/version: the hub's build and platform
const agentBusy = new Map();    // agent name -> the action in progress ("upgrade", "stop")
let agentShown = null;          // the agent of the open agent dialog

const plural = (n, one, many) => `${n} ${n === 1 ? one : many}`;

// The actions on an agent. why returns the reason that the action cannot
// run now, or "" when it can.
const AGENT_ACTIONS = {
  upgrade: {
    icon: "upgrade",
    text: "Upgrade",
    tip: (a) => `Upgrade agent ${a.name} to the hub's build (${hubVersion?.build || "?"}): it restarts in place, its sessions continue`,
    why: (a) => {
      if (a.version < 3) return `Agent ${a.name} is too old to upgrade in place (protocol version ${a.version})`;
      if (!a.upgradable) return `Agent ${a.name} does not accept upgrades in place: it was not started with --allow-self-upgrade`;
      if (!hubVersion) return "The hub's build is not known yet";
      if (a.os && (a.os !== hubVersion.os || a.arch !== hubVersion.arch))
        return `Agent ${a.name} runs on ${a.os}/${a.arch}: the hub has only its own binary, for ${hubVersion.os}/${hubVersion.arch}`;
      if (a.build === hubVersion.build) return `No need to upgrade: agent ${a.name} already runs the hub's build (${a.build})`;
      return "";
    },
    confirm: (a) => `Upgrade agent “${a.name}” from build ${a.build} to the hub's build ${hubVersion.build}?\n\n` +
      `The agent restarts in place with the new binary. Its ${plural(a.sessions, "running session continues", "running sessions continue")}.`,
    run: (a) => api("POST", `/api/agents/${encodeURIComponent(a.name)}/upgrade`),
  },
  stop: {
    icon: "power",
    text: "Stop",
    tip: (a) => `Stop agent ${a.name}: it ends its sessions and exits`,
    why: (a) => (a.version < 2 ? `Agent ${a.name} is too old to be stopped from the hub (protocol version ${a.version})` : ""),
    confirm: (a) => `Stop agent “${a.name}” on ${a.host}?\n\n` +
      (a.sessions ? `Its ${plural(a.sessions, "running session ends", "running sessions end")}: their Claude processes are killed. ` : "") +
      "The agent exits; to have it again, start it again from its machine" +
      (a.launched ? " (or with claude-hub vk, for a vk microVM)." : "."),
    run: (a) => api("DELETE", `/api/agents/${encodeURIComponent(a.name)}`),
  },
};

// A button for an action on an agent: an icon, or an icon and a text.
function agentActionButton(a, action, withText) {
  const act = AGENT_ACTIONS[action];
  const busy = agentBusy.get(a.name);
  const why = busy ? `${busy === "stop" ? "Stopping" : "Upgrading"} agent ${a.name}…` : act.why(a);
  const b = el("button", withText ? `agent-action ${action}` : `icon ${action}`);
  b.type = "button";
  b.append(icon(busy === action ? "busy" : act.icon));
  if (withText) b.append(act.text);
  const label = why || act.tip(a);
  b.title = label;
  b.setAttribute("aria-label", label);
  b.disabled = !!why;
  b.onclick = (ev) => {
    ev.stopPropagation();
    runAgentAction(a, action);
  };
  return b;
}

async function runAgentAction(a, action) {
  const act = AGENT_ACTIONS[action];
  if (agentBusy.has(a.name) || act.why(a)) return;
  const [title, ...text] = act.confirm(a).split("\n\n");
  if (!await ask({ title, text: text.join("\n\n"), ok: act.text, danger: action === "stop" })) return;
  agentBusy.set(a.name, action);
  renderAgents(agentList); // the side bar and the dialog show the action in progress
  try {
    await act.run(a);
    if (action === "stop" && agentShown === a.name) $("#agent-dialog").close();
  } catch (err) {
    report(err);
  } finally {
    agentBusy.delete(a.name);
    await refresh();
  }
}

// --- Side bar: one group per agent, with its sessions ---
//
// The head of a group folds it (kept in this browser). An open group has
// the running sessions, the ended ones (folded), a notice when the agent
// runs another build than the hub, and its tools: History…, + New… and ⚙
// (the details, with Upgrade and Stop). The agents that are not connected
// but have sessions get a group too.

const COLLAPSED_KEY = "claude-hub.collapsed-agents"; // [agent name]
const collapsed = new Set(loadJSON(COLLAPSED_KEY, []));
const endedOpen = new Set(); // the agents whose ended sessions are shown

function setCollapsed(name, fold) {
  if (fold === collapsed.has(name)) return;
  if (fold) collapsed.add(name);
  else collapsed.delete(name);
  localStorage.setItem(COLLAPSED_KEY, JSON.stringify([...collapsed]));
  renderSide();
}

const isOutdated = (a) => !!(hubVersion && a.build && a.build !== hubVersion.build);

// The sessions shown, by agent, in the order of the side bar: the agents
// in the hub's order (then the ones that are not connected), and in each,
// the running sessions then the ended ones, the newest first.
function sideGroups() {
  const resumed = new Set(sessions.map((s) => parentOf(s.id)).filter(Boolean));
  const shown = sessions.filter((s) => !hidden.has(s.id) && !resumed.has(s.id)).reverse();
  const names = agentList.map((a) => a.name);
  for (const s of shown) if (!names.includes(s.agent)) names.push(s.agent);
  return names.map((name) => {
    const mine = shown.filter((s) => s.agent === name);
    return {
      name,
      agent: agentList.find((a) => a.name === name),
      live: mine.filter((s) => s.state !== "exited"),
      ended: mine.filter((s) => s.state === "exited"),
    };
  });
}

// The session ids in the order of the side bar, folded groups included.
const sideBarOrder = () => sideGroups().flatMap((g) => [...g.live, ...g.ended].map((s) => s.id));

function renderSide() {
  // A refresh must not take the focus away (keyboard use).
  const focused = document.activeElement?.closest?.("#groups [data-focus]")?.dataset.focus;
  const groups = sideGroups();
  $("#groups").replaceChildren(...groups.map(agentGroup));
  if (!groups.length) $("#groups").append(el("div", "muted", "No agent connected: start one with claude-hub agent, or claude-hub vk"));
  if (focused) [...$("#groups").querySelectorAll("[data-focus]")].find((e) => e.dataset.focus === focused)?.focus();
  updateUpgradeAll();
}

function agentGroup(g) {
  const { name, agent: a } = g;
  const open = !collapsed.has(name);
  const box = el("section", "group" + (open ? " open" : "") + (a ? "" : " gone"));
  const waiting = g.live.filter(isWaiting).length;

  const head = box.appendChild(el("button", "group-head"));
  head.type = "button";
  head.dataset.focus = `head:${name}`;
  head.setAttribute("aria-expanded", String(open));
  head.append(el("i", "fa-solid fa-chevron-right caret"), el("span", "group-name", name));
  if (waiting) head.append(el("span", "badge", String(waiting)));
  head.append(el("span", "muted group-count", a ? `${g.live.length} running` : "not connected"));
  head.title = a
    ? [`agent ${name} on ${a.host}`, a.os && `${a.os}/${a.arch}`, a.build && `build ${a.build}`, `claude command: ${a.claude || "claude"}`].filter(Boolean).join("\n")
    : `agent ${name}: not connected`;
  head.querySelector(".caret").setAttribute("aria-hidden", "true");
  head.onclick = () => setCollapsed(name, open);
  if (!open) return box;

  const live = box.appendChild(el("ul", "sessions"));
  live.append(...g.live.map(sessionItem));
  if (g.ended.length) {
    const ended = box.appendChild(el("details", "ended-list"));
    ended.open = endedOpen.has(name);
    const summary = ended.appendChild(el("summary", "", plural(g.ended.length, "ended session", "ended sessions")));
    summary.dataset.focus = `ended:${name}`;
    ended.append(el("ul", "", "", ...g.ended.map(sessionItem)));
    ended.ontoggle = () => (ended.open ? endedOpen.add(name) : endedOpen.delete(name));
  }
  if (a && isOutdated(a)) {
    const notice = box.appendChild(el("button", "update-notice"));
    notice.type = "button";
    notice.dataset.focus = `update:${name}`;
    notice.append(el("i", "fa-solid fa-circle-up"), a.upgradable
      ? ` Update available (build ${hubVersion.build}) · sessions continue`
      : ` Older build (the hub runs ${hubVersion.build}) · restart to update`);
    notice.querySelector("i").setAttribute("aria-hidden", "true");
    notice.title = a.upgradable
      ? `Agent ${name} runs build ${a.build}: open its details to upgrade it`
      : `Agent ${name} runs build ${a.build} and does not accept upgrades in place (no --allow-self-upgrade): restart it on the hub's build`;
    notice.onclick = () => openAgentDialog(name);
  }
  const tools = box.appendChild(el("div", "group-tools"));
  const past = tools.appendChild(el("button", "history-open"));
  past.type = "button";
  past.dataset.focus = `history:${name}`;
  past.append(el("i", "fa-regular fa-clock"), "History…");
  past.querySelector("i").setAttribute("aria-hidden", "true");
  past.title = `The past conversations of Claude on agent ${name}`;
  past.onclick = () => openHistory(name);
  if (a) {
    const fresh = tools.appendChild(el("button", "new-session-open", "+ New…"));
    fresh.type = "button";
    fresh.dataset.focus = `new:${name}`;
    fresh.title = `Start a new session on agent ${name}`;
    fresh.onclick = () => openNewSession(name);
    const info = tools.appendChild(el("button", "agent-info"));
    info.type = "button";
    info.dataset.focus = `info:${name}`;
    info.append(icon("info"));
    if (isOutdated(a)) info.append(el("span", "pip"));
    const label = `Agent ${name}: details, sessions, upgrade, stop`;
    info.title = label;
    info.setAttribute("aria-label", label);
    info.onclick = () => openAgentDialog(name);
  }
  return box;
}

// "Upgrade all agents": after a hub upgrade, every agent is behind.
const upgradable = () => agentList.filter((a) => isOutdated(a) && !AGENT_ACTIONS.upgrade.why(a));

function updateUpgradeAll() {
  const b = $("#upgrade-agents");
  const n = upgradable().length;
  b.hidden = n === 0 || agentBusy.size > 0;
  b.replaceChildren(icon("upgrade"), ` Upgrade ${n === 1 ? "the agent" : `all agents (${n})`} to build ${hubVersion?.build || ""}`);
  b.title = `Upgrade ${upgradable().map((a) => a.name).join(", ")} to the hub's build: each one restarts in place, its sessions continue`;
}

$("#upgrade-agents").onclick = async () => {
  const list = upgradable();
  if (!list.length) return;
  if (!await ask({
    title: `Upgrade ${plural(list.length, "agent", "agents")} to build ${hubVersion.build}?`,
    text: `${list.map((a) => a.name).join(", ")}.\n\nEach one restarts in place with the hub's binary; its sessions continue.`,
    ok: "Upgrade",
  })) return;
  for (const a of list) agentBusy.set(a.name, "upgrade");
  renderSide();
  const failed = [];
  for (const a of list) {
    try {
      await AGENT_ACTIONS.upgrade.run(a);
    } catch (err) {
      failed.push(`${a.name}: ${err.message}`);
    } finally {
      agentBusy.delete(a.name);
    }
  }
  await refresh();
  if (failed.length) toast(`Not upgraded:\n${failed.join("\n")}`, "error");
  else toast(`${plural(list.length, "agent", "agents")} upgraded`);
};

function openAgentDialog(name) {
  agentShown = name;
  renderAgentDialog();
  $("#agent-dialog").showModal();
}

// The agent dialog shows the last known state: it follows each refresh.
function renderAgentDialog() {
  const name = agentShown;
  const a = agentList.find((x) => x.name === name);
  $("#agent-dialog-title").textContent = `Agent ${name}`;
  $("#agent-dialog-note").textContent = a ? "" : "This agent is no longer connected.";
  const rows = !a ? [] : [
    ["Host", a.host],
    ["Platform", a.os ? `${a.os}/${a.arch}` : "not reported (older agent)"],
    ["Build", !hubVersion ? a.build : a.build === hubVersion.build ? `${a.build} (the hub's build)` : `${a.build} (the hub runs ${hubVersion.build})`],
    ["Protocol", `version ${a.version}`],
    ["Claude command", a.claude || "claude"],
    ["Upgrade in place", a.upgradable ? "accepted (--allow-self-upgrade)" : "refused: restart the agent on the new binary, or with --allow-self-upgrade"],
    ["Started", a.launched ? "by the hub (--launch, --vk or claude-hub vk)" : "on its machine: it connected to the hub"],
  ];
  $("#agent-details").replaceChildren(...rows.flatMap(([k, v]) => [el("dt", "", k), el("dd", "", v)]));
  const mine = sessions.filter((s) => s.agent === name && s.state !== "exited").reverse();
  $("#agent-sessions").replaceChildren(...mine.map((s) => {
    const li = sessionItem(s);
    li.onclick = () => {
      $("#agent-dialog").close();
      select(s.id);
    };
    return li;
  }));
  if (mine.length === 0) $("#agent-sessions").append(el("li", "muted", "No running session"));
  // No Upgrade button for an agent that refuses it: the details say why.
  const up = a && a.upgradable ? agentActionButton(a, "upgrade", true) : null;
  if (up && isOutdated(a) && !up.disabled) up.classList.add("primary");
  $("#agent-upgrade").replaceChildren(...(up ? [up] : []));
  $("#agent-danger").hidden = !a;
  $("#agent-stop").replaceChildren(...(a ? [agentActionButton(a, "stop", true)] : []));
  $("#agent-stop-note").textContent = !a ? "" : (a.sessions ? `Ends its ${plural(a.sessions, "running session", "running sessions")}. ` : "") +
    "To have it again, start it again from its machine.";
}

$("#agent-close").onclick = () => $("#agent-dialog").close();
$("#agent-dialog").onclose = () => { agentShown = null; };

// The "Claude command" field starts with the --claude of the chosen agent.
function resetClaudeField() {
  const name = $("#new-session select[name=agent]").value;
  const a = agentList.find((x) => x.name === name);
  $("#new-session input[name=claude]").value = a ? a.claude || "" : "";
}

const STATE_LABEL = {
  idle: "waits for a message",
  working: "working",
  permission: "waits for a permission",
  question: "waits for an answer",
  disconnected: "agent disconnected",
  exited: "ended",
};

// --- Resumed and hidden sessions ---
//
// Resume makes the hub start a new session that continues the ended one
// (its "resumes" field names it). The GUI shows it in place of the ended
// one: one item in the side bar, and one transcript (the ended parts, then
// the new one). The × of an ended session hides it from this browser only.

const RESUMED_KEY = "claude-hub.resumed-from"; // links of older builds, which kept them in the browser: {new session id: the ended one}
const HIDDEN_KEY = "claude-hub.hidden";        // [session id]

function loadJSON(key, fallback) {
  try {
    return JSON.parse(localStorage.getItem(key)) || fallback;
  } catch {
    return fallback;
  }
}

const resumedFrom = loadJSON(RESUMED_KEY, {});
const hidden = new Set(loadJSON(HIDDEN_KEY, []));
const byId = (id) => sessions.find((s) => s.id === id);
// The session that id continues, if any.
const parentOf = (id) => byId(id)?.resumes || resumedFrom[id];

// The ids of a session and of the sessions that it resumes, the oldest first.
function chainOf(id) {
  const chain = [id];
  for (let p = parentOf(id); p && !chain.includes(p); p = parentOf(p)) chain.unshift(p);
  return chain;
}

// The last session of the chain that holds id.
function headOf(id) {
  const next = Object.fromEntries(Object.entries(resumedFrom).map(([n, o]) => [o, n]));
  for (const s of sessions) if (s.resumes) next[s.resumes] = s.id; // the newest one wins
  const seen = new Set([id]);
  while (next[id] && !seen.has(next[id])) seen.add(id = next[id]);
  return id;
}

function hideSession(id) {
  for (const x of chainOf(id)) hidden.add(x);
  localStorage.setItem(HIDDEN_KEY, JSON.stringify([...hidden]));
  if (current && chainOf(current).includes(id)) deselect();
  renderSessions();
}

// The session name (/rename, also of a session that it resumes), else where it runs.
const place = (s) => `${s.agent}: ${s.cwd || "~"}`;
const titleOf = (s) => chainOf(s.id).reverse().map(byId).find((x) => x && x.title)?.title || "";
const sessionName = (s) => titleOf(s) || place(s);
const stateLabel = (s) => (s.resume_error ? "resume failed" : STATE_LABEL[s.state] || s.state);

function sessionItem(s) {
  const li = el("li", `state-${s.state}` + (s.id === current ? " selected" : ""));
  li.dataset.id = s.id;
  const name = li.appendChild(el("div", "name"));
  name.append(el("span", `dot ${s.state}`), sessionName(s));
  const title = titleOf(s);
  if (title) li.append(el("div", "muted ellipsis", place(s)));
  li.append(el("div", "muted ellipsis", "", el("span", "state", stateLabel(s))));
  if (isWaiting(s)) li.classList.add("waiting");
  const config = [s.model, s.permission_mode].filter(Boolean).join(" · ");
  if (config) li.append(el("div", "muted ellipsis", config));
  li.dataset.focus = `session:${s.id}`;
  li.title = [title, place(s), `session ${s.id}`, s.model && `model: ${s.model}`, s.permission_mode && `permissions: ${s.permission_mode}`]
    .filter(Boolean).join("\n");
  li.onclick = () => select(s.id);
  li.tabIndex = 0;
  li.setAttribute("role", "button");
  li.onkeydown = (ev) => {
    if ((isShortcut(ev, "Enter") || isShortcut(ev, " ")) && ev.target === li) {
      ev.preventDefault();
      select(s.id);
    }
  };
  if (s.state === "exited") {
    const x = li.appendChild(iconButton("remove", "Remove from the list (in this browser only)"));
    x.classList.add("remove");
    x.onclick = (ev) => {
      ev.stopPropagation();
      hideSession(s.id);
    };
  }
  return li;
}

function renderSessions() {
  renderSide();
  updateHeader();
  updateAttention();
}

function updateHeader() {
  const s = sessions.find((x) => x.id === current);
  const live = s && s.state !== "exited" && s.state !== "disconnected";
  const title = $("#session-title");
  if (s) {
    const name = el("span", "name", sessionName(s));
    name.title = sessionName(s);
    // A live session shows its model and mode in the drop-downs.
    const cost = partCosts.size ? `$${sessionCost().toFixed(2)}` : "";
    const detail = [s.title && place(s), !live && s.model, !live && s.permission_mode, stateLabel(s), cost];
    title.replaceChildren(name, el("span", "muted", detail.filter(Boolean).join(" · ")));
    pageTitle = `${sessionName(s)} · claude-hub`;
  } else {
    title.replaceChildren("No session selected");
    pageTitle = "claude-hub";
  }
  updateConfigSelects(live ? s : null);
  $("#stop").hidden = !live;
  // A part that ended before its first message has no Claude session id of
  // its own: the hub then takes the one of an earlier part.
  $("#resume").hidden = !(s && s.state === "exited" && chainOf(s.id).some((x) => byId(x)?.claude_session_id));
  for (const c of $("#composer").elements) c.disabled = !live;
  // Enabled only while there is a turn to interrupt.
  $("#interrupt").disabled = !(s && (s.state === "working" || s.state === "permission" || s.state === "question"));
  $("#transcript").classList.toggle("working", !!s && s.state === "working");
}

// --- Attention: the sessions that wait for the user ---
//
// The number of waiting sessions is in the page title and the icon, and
// each one stands out in the side bar. A session that starts to wait gives a
// browser notification (if allowed), unless the user looks at it.

const isWaiting = (s) => s.state === "permission" || s.state === "question";
let pageTitle = "claude-hub";
let notified = null; // ids of the waiting sessions already seen; null until the first list
let faviconCount = -1;

function updateAttention() {
  const waiting = sessions.filter((s) => isWaiting(s) && !hidden.has(s.id));
  document.title = waiting.length ? `(${waiting.length}) ${pageTitle}` : pageTitle;
  $("#drawer-count").textContent = waiting.length || "";
  if (faviconCount !== waiting.length) setFavicon(faviconCount = waiting.length);
  const ids = new Set(waiting.map((s) => s.id));
  if (notified) {
    for (const s of waiting) if (!notified.has(s.id) && (s.id !== current || document.hidden)) notifyWaiting(s);
  }
  notified = ids; // the first list only primes: no burst of old requests on load
}

function setFavicon(n) {
  const badge = n ? `<circle cx="22" cy="10" r="10" fill="#c2410c"/><text x="22" y="14.5" font-size="13" font-family="sans-serif" font-weight="700" text-anchor="middle" fill="#fff">${n > 9 ? "9+" : n}</text>` : "";
  const svg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><rect x="2" y="6" width="24" height="24" rx="6" fill="#2563eb"/><text x="14" y="24" font-size="16" font-family="sans-serif" font-weight="700" text-anchor="middle" fill="#fff">c</text>${badge}</svg>`;
  $("#favicon").href = `data:image/svg+xml,${encodeURIComponent(svg)}`;
}

// The user can mute the notifications here: the browser gives no way to
// take back a permission from the page.
const NOTIFY_MUTED_KEY = "claude-hub-notify-muted";
const notifyOn = () => "Notification" in window && Notification.permission === "granted" && localStorage.getItem(NOTIFY_MUTED_KEY) !== "1";

function notifyWaiting(s) {
  if (!notifyOn()) return;
  const n = new Notification(sessionName(s), {
    body: s.state === "question" ? "Claude asks a question" : "Claude asks for a permission",
    tag: `claude-hub-${s.id}`, // one notification per session
  });
  n.onclick = () => {
    window.focus();
    select(s.id);
    n.close();
  };
}

// The bell in the side bar head: a bell while the notifications are on, a
// barred bell while they are off. Hidden where the browser cannot notify
// (not a secure context, such as plain http to another host).
function updateNotifyLink() {
  const b = $("#notify-enable");
  b.hidden = !(window.isSecureContext && "Notification" in window);
  if (b.hidden) return;
  const on = notifyOn();
  const denied = Notification.permission === "denied";
  b.querySelector("i").className = `fa-solid ${on ? "fa-bell" : "fa-bell-slash"}`;
  b.disabled = denied;
  b.title = denied
    ? "Notifications are blocked in the browser settings for this site"
    : on
      ? "Notifications are on when a session waits for you: click to mute"
      : "Notifications are off: click for a browser notification when a session waits for you";
  b.setAttribute("aria-label", b.title);
  b.setAttribute("aria-pressed", String(on));
}
$("#notify-enable").onclick = async () => {
  if (Notification.permission === "default") {
    if ((await Notification.requestPermission()) === "granted") localStorage.removeItem(NOTIFY_MUTED_KEY);
  } else if (Notification.permission === "granted") {
    localStorage.setItem(NOTIFY_MUTED_KEY, notifyOn() ? "1" : "");
  }
  updateNotifyLink();
};
updateNotifyLink();
setFavicon(0);

// The model and permission mode drop-downs of a live session. A drop-down
// that has the focus is left alone: the user may be choosing.
// The aliases offered, in order, with the full name that each one resolves
// to (update on a new model release). The current model shows as its alias
// when it is that latest version.
const MODEL_ALIASES = [
  { alias: "fable", label: "Fable", latest: "claude-fable-5-2" },
  { alias: "opus", label: "Opus", latest: "claude-opus-5-5" },
  { alias: "sonnet", label: "Sonnet", latest: "claude-sonnet-5-5" },
];
const OTHER_MODEL = "__other__";

function modelOption(value, label) {
  const o = el("option", "", label);
  o.value = value;
  return o;
}

function updateConfigSelects(s) {
  const model = $("#model");
  const mode = $("#permission-mode");
  model.hidden = mode.hidden = !s;
  if (!s) return;
  if (document.activeElement !== model) {
    const known = MODEL_ALIASES.find((m) => m.latest === s.model || m.alias === s.model);
    const options = MODEL_ALIASES.map((m) => modelOption(m.alias, m.label));
    if (s.model && !known) options.unshift(modelOption(s.model, s.model));
    model.replaceChildren(...options, modelOption(OTHER_MODEL, "Other…"));
    model.value = known ? known.alias : s.model || "";
  }
  if (document.activeElement !== mode) mode.value = s.permission_mode || "default";
}

$("#model").onchange = (ev) => {
  let model = ev.target.value;
  ev.target.blur();
  if (model === OTHER_MODEL) {
    updateHeader(); // the drop-down shows the current model while the dialog is open
    return ask({ title: "Other model", text: "An alias or a full model name:", ok: "Change", input: { placeholder: "claude-…" } }).then((m) => {
      if (m?.trim()) api("POST", `/api/sessions/${encodeURIComponent(current)}/model`, { model: m.trim() }).catch(report);
    });
  }
  if (!model) return updateHeader();
  api("POST", `/api/sessions/${encodeURIComponent(current)}/model`, { model }).catch((err) => { report(err); updateHeader(); });
};

$("#permission-mode").onchange = (ev) => {
  const mode = ev.target.value;
  ev.target.blur();
  api("POST", `/api/sessions/${encodeURIComponent(current)}/permission-mode`, { mode }).catch((err) => { report(err); updateHeader(); });
};

// --- Transcript ---

// Each session has its own draft in the composer: kept when the user leaves
// the session, put back when the user comes back.
const drafts = new Map(); // session id -> unsent text
// The drafts that the page kept before a reload on a new build.
try {
  for (const [id, text] of Object.entries(JSON.parse(sessionStorage.getItem("claude-hub.drafts") || "{}"))) drafts.set(id, text);
  sessionStorage.removeItem("claude-hub.drafts");
} catch { /* no storage: no drafts */ }

function saveDraft() {
  if (!current) return;
  const box = $("#composer textarea");
  if (box.value) drafts.set(current, box.value);
  else drafts.delete(current);
}

function clearTranscript() {
  if (source) source.close();
  source = null;
  selectGen++;
  permissionCards.clear();
  requestMarks.clear();
  controlRequests.clear();
  partCosts = new Map();
  workStart = null;
  $("#transcript").replaceChildren();
  $("#requests").replaceChildren();
}

// Shows a session: the transcripts of the sessions that it resumes, then its own.
function select(id) {
  document.body.classList.remove("drawer");
  id = headOf(id);
  const shown = byId(id);
  if (shown) {
    collapsed.delete(shown.agent); // its group opens (renderSessions below draws it)
    localStorage.setItem(COLLAPSED_KEY, JSON.stringify([...collapsed]));
    if (shown.state === "exited") endedOpen.add(shown.agent);
  }
  if (current !== id) {
    saveDraft();
    $("#composer textarea").value = drafts.get(id) || "";
  }
  current = id;
  clearTranscript();
  history.replaceState(null, "", `#${id}`);
  renderSessions();
  const chain = chainOf(id).filter((x) => x === id || byId(x));
  followPart(chain, 0, selectGen);
  for (const item of outbox) if (item.session === id) add(item.node);
}

function deselect() {
  saveDraft();
  current = null;
  clearTranscript();
  $("#composer textarea").value = "";
  history.replaceState(null, "", location.pathname);
  updateHeader();
  showStart();
}

// Shows the log of chain[i]. An ended part's log ends with its exit entry:
// then the next part follows. The last part stays open for new entries.
function followPart(chain, i, gen) {
  const id = chain[i];
  const last = i === chain.length - 1;
  if (i > 0) add(el("div", "msg info", `Session resumed (${id})`));
  let seq = 0; // EventSource reconnects replay the log: skip what we have
  let started = false, refusal = null; // of this part: Claude's init, and its refusal of a resume
  const src = new EventSource(`/api/sessions/${encodeURIComponent(id)}/events`);
  source = src;
  src.onmessage = (ev) => {
    if (gen !== selectGen) return src.close();
    const entry = JSON.parse(ev.data);
    if (entry.seq <= seq) return;
    seq = entry.seq;
    const atBottom = transcriptAtBottom();
    // Claude refuses a resume before its init, with an error result.
    const d = entry.data;
    if (entry.src === "claude" && d.type === "system" && d.subtype === "init") started = true;
    if (entry.src === "claude" && d.type === "result" && d.is_error && !started && Array.isArray(d.errors) && d.errors.length) refusal = d.errors.join("; ");
    entryTime = entry.time || 0;
    entryPart = id;
    render(entry);
    entryTime = 0;
    if (entry.src === "agent" && refusal) renderResumeError(id, refusal);
    if (atBottom) scrollToBottom();
    else updateScrollButton();
    if (!last && entry.src === "agent") {
      src.close();
      followPart(chain, i + 1, gen);
    }
  };
}

// --- Scrolling: the transcript follows new entries while it shows its end ---

function transcriptAtBottom() {
  const t = $("#transcript");
  return t.scrollHeight - t.scrollTop - t.clientHeight < 40;
}

function scrollToBottom() {
  const t = $("#transcript");
  t.scrollTop = t.scrollHeight;
  updateScrollButton();
}

function updateScrollButton() {
  $("#scroll-bottom").hidden = transcriptAtBottom();
}

$("#transcript").addEventListener("scroll", updateScrollButton, { passive: true });
$("#scroll-bottom").onclick = scrollToBottom;

// The transcript pane changes size (composer resized, request cards come and
// go, window resized): keep its end in view if it was in view.
{
  let wasAtBottom = true;
  $("#transcript").addEventListener("scroll", () => { wasAtBottom = transcriptAtBottom(); }, { passive: true });
  new ResizeObserver(() => {
    if (wasAtBottom) scrollToBottom();
    else updateScrollButton();
  }).observe($("#transcript"));
}

// --- Composer height: drag the line above it ---

const COMPOSER_HEIGHT_KEY = "claude-hub.composer-height";
const COMPOSER_MIN_HEIGHT = 56; // about two lines of text
const CHAT_MIN_HEIGHT = 150;    // the transcript keeps at least this much

// The height that the user chose (null: the default height). The box gets
// it when there is room, else as much as leaves CHAT_MIN_HEIGHT to the chat.
let composerHeight = Number(localStorage.getItem(COMPOSER_HEIGHT_KEY)) || null;

function fitComposer() {
  const box = $("#composer textarea");
  const room = box.offsetHeight + $("#transcript-pane").clientHeight - CHAT_MIN_HEIGHT;
  const max = Math.max(COMPOSER_MIN_HEIGHT, room);
  let h = composerHeight;
  if (h === null) {
    box.style.height = "";
    if (box.offsetHeight <= max) return;
    h = box.offsetHeight;
  }
  h = `${Math.round(Math.min(Math.max(h, COMPOSER_MIN_HEIGHT), max))}px`;
  if (box.style.height !== h) box.style.height = h;
}

// The window, the request cards or the header change the room: fit again.
new ResizeObserver(fitComposer).observe($("main"));
new ResizeObserver(fitComposer).observe($("#requests"));

{
  fitComposer();
  const splitter = $("#composer-splitter");
  let startY = 0, startHeight = 0;
  splitter.addEventListener("pointerdown", (ev) => {
    if (ev.button !== 0) return;
    ev.preventDefault();
    startY = ev.clientY;
    startHeight = $("#composer textarea").offsetHeight;
    splitter.setPointerCapture(ev.pointerId);
    splitter.classList.add("dragging");
  });
  splitter.addEventListener("pointermove", (ev) => {
    if (!splitter.hasPointerCapture(ev.pointerId)) return;
    composerHeight = Math.max(COMPOSER_MIN_HEIGHT, startHeight + startY - ev.clientY);
    fitComposer();
  });
  const end = (ev) => {
    if (!splitter.hasPointerCapture(ev.pointerId)) return;
    splitter.releasePointerCapture(ev.pointerId);
    splitter.classList.remove("dragging");
    // Keep what the user sees: a drag beyond the limit does not count.
    composerHeight = $("#composer textarea").offsetHeight;
    localStorage.setItem(COMPOSER_HEIGHT_KEY, String(composerHeight));
  };
  splitter.addEventListener("pointerup", end);
  splitter.addEventListener("pointercancel", end);
  splitter.addEventListener("dblclick", () => { // back to the default height
    composerHeight = null;
    localStorage.removeItem(COMPOSER_HEIGHT_KEY);
    fitComposer();
  });
}

// The entry being rendered: its time (Unix ms, 0 if the agent did not
// give one) and the session part that it belongs to.
let entryTime = 0;
let entryPart = null;

const isToolBlock = (n) => ["tool-call", "tool-result", "thinking"].some((c) => n.classList.contains(c));

// Adds a block to the transcript, with its time as a tooltip. Consecutive
// tool blocks (calls, results, thinking) fold into one group.
function add(node) {
  if (entryTime && !node.title) node.title = formatTime(entryTime);
  const t = $("#transcript");
  const last = t.lastElementChild;
  if (isToolBlock(node) && last) {
    if (last.classList.contains("tool-group")) return addToGroup(last, node);
    if (isToolBlock(last)) {
      const group = el("details", "msg tool-group");
      group.append(el("summary"), el("div", "tool-group-body"));
      last.replaceWith(group);
      addToGroup(group, last);
      return addToGroup(group, node);
    }
  }
  t.append(node);
  return node;
}

function addToGroup(group, node) {
  const body = group.querySelector(".tool-group-body");
  body.append(node);
  const calls = body.querySelectorAll(":scope > .tool-call");
  const errors = body.querySelectorAll(":scope > .tool-result.error").length;
  const summary = group.querySelector("summary");
  summary.replaceChildren(plural(calls.length, "tool call", "tool calls"));
  if (errors) summary.append(" · ", el("span", "err", plural(errors, "error", "errors")));
  const lastCall = calls[calls.length - 1];
  if (lastCall) {
    summary.append(el("span", "muted", ` · last: ${lastCall.dataset.summary}`));
    if (lastCall.dataset.preview) summary.append(el("div", "cmd-preview", lastCall.dataset.preview));
  }
  return node;
}

function formatTime(ms) {
  const d = new Date(ms);
  const today = d.toDateString() === new Date().toDateString();
  return today ? d.toLocaleTimeString() : d.toLocaleString();
}

function formatDuration(s) {
  s = Math.max(0, Math.round(s));
  if (s < 60) return `${s} s`;
  if (s < 3600) return `${Math.floor(s / 60)} min ${String(s % 60).padStart(2, "0")} s`;
  return `${Math.floor(s / 3600)} h ${String(Math.floor(s / 60) % 60).padStart(2, "0")} min`;
}

// While Claude works: since when (the time of the last message, if known).
let workStart = null;
function updateElapsed() {
  const t = $("#transcript");
  t.dataset.elapsed = workStart && t.classList.contains("working") ? ` ${formatDuration((Date.now() - workStart) / 1000)}` : "";
}
setInterval(updateElapsed, 1000);

// The cost of each part of the shown session: Claude reports the total of
// its process in each result.
let partCosts = new Map(); // session part id -> total in USD
const sessionCost = () => [...partCosts.values()].reduce((a, b) => a + b, 0);

function details(summary, body) {
  const d = el("details");
  d.append(el("summary", "", summary), copyable(el("pre", "", body), body));
  return d;
}

// --- Block buttons (copy, rendered/raw): shown when the mouse is over the block ---

function blockActions(...buttons) {
  const bar = el("div", "block-actions");
  bar.append(...buttons);
  return bar;
}

async function copyText(text) {
  if (navigator.clipboard && window.isSecureContext) return navigator.clipboard.writeText(text);
  const t = document.body.appendChild(el("textarea")); // fallback: a page served over plain http on a non-loopback name
  t.value = text;
  t.select();
  const ok = document.execCommand("copy");
  t.remove();
  if (!ok) throw new Error("copy refused");
}

// Icons: Font Awesome Free (task fontawesome), as their class names.
const ICONS = {
  copy: "fa-regular fa-copy",
  copied: "fa-solid fa-check",
  failed: "fa-solid fa-xmark",
  raw: "fa-solid fa-code",
  rendered: "fa-regular fa-eye",
  remove: "fa-solid fa-xmark",
  info: "fa-solid fa-gear",
  upgrade: "fa-solid fa-circle-up",
  power: "fa-solid fa-power-off",
  busy: "fa-solid fa-spinner fa-spin",
};

function icon(name) {
  const i = el("i", ICONS[name]);
  i.setAttribute("aria-hidden", "true");
  return i;
}

// A block button that shows an icon; the label is the tooltip.
function iconButton(name, label) {
  const b = el("button", "icon");
  b.type = "button";
  setIcon(b, name, label);
  return b;
}

function setIcon(b, name, label) {
  b.replaceChildren(icon(name));
  b.title = label;
  b.setAttribute("aria-label", label);
  b.classList.toggle("failed", name === "failed");
}

function copyButton(text) {
  const b = iconButton("copy", "Copy this block");
  b.onclick = async (ev) => {
    ev.preventDefault();
    ev.stopPropagation();
    try {
      await copyText(text);
      setIcon(b, "copied", "Copied");
    } catch (err) {
      console.error(err);
      setIcon(b, "failed", "Copy failed");
    }
    setTimeout(() => setIcon(b, "copy", "Copy this block"), 1200);
  };
  return b;
}

// Wraps a block (a <pre>) with a copy button.
function copyable(node, text) {
  const w = el("div", "has-actions");
  w.append(node, blockActions(copyButton(text)));
  return w;
}

// A reply of Claude: Markdown, with a rendered/raw toggle and a copy button.
// Each code block has its own copy button.
function addMarkdown(text) {
  const box = add(el("div", "msg assistant has-actions"));
  const rendered = el("div", "md");
  rendered.append(renderMarkdown(text));
  for (const pre of rendered.querySelectorAll("pre")) {
    const w = el("div", "has-actions");
    pre.replaceWith(w);
    w.append(pre, blockActions(copyButton(pre.textContent)));
  }
  const raw = el("pre", "raw", text);
  raw.hidden = true;
  const toggle = iconButton("raw", "Show the Markdown source");
  toggle.onclick = () => {
    const showRaw = raw.hidden;
    raw.hidden = !showRaw;
    rendered.hidden = showRaw;
    if (showRaw) setIcon(toggle, "rendered", "Show the rendered Markdown");
    else setIcon(toggle, "raw", "Show the Markdown source");
  };
  box.append(rendered, raw, blockActions(toggle, copyButton(text)));
}

function toolSummary(name, input) {
  const i = input || {};
  const arg = i.command || i.file_path || i.path || i.pattern || i.url || i.description || "";
  return arg ? `${name}: ${arg}` : name;
}

// A Bash call: the summary has the description and the start of the command;
// the details have the full command. Other tools: the input as JSON.
const PREVIEW_LINES = 3;
const PREVIEW_CHARS = 360;

function preview(text) {
  let p = text.split("\n").slice(0, PREVIEW_LINES).join("\n");
  if (p.length > PREVIEW_CHARS) p = p.slice(0, PREVIEW_CHARS);
  return p.length < text.length ? p + "…" : p;
}

const bashHead = (i) => (i.description ? `Bash: ${i.description}` : "Bash");

function renderToolUse(name, input) {
  const i = input || {};
  if (name !== "Bash" || typeof i.command !== "string") return details(toolSummary(name, input), JSON.stringify(input, null, 2));
  const d = el("details", "bash");
  const summary = d.appendChild(el("summary", "", bashHead(i)));
  summary.append(el("div", "cmd-preview", preview(i.command)));
  d.append(copyable(el("pre", "", i.command), i.command));
  return d;
}

function resultText(content) {
  if (typeof content === "string") return content;
  if (Array.isArray(content)) return content.map((c) => (c.type === "text" ? c.text : `[${c.type}]`)).join("\n");
  return JSON.stringify(content, null, 2);
}

function render(entry) {
  const d = entry.data;
  if (entry.src === "agent") return renderExit(d);
  if (entry.src === "input") return renderInput(d);
  switch (d.type) {
    case "system":
      if (d.subtype === "init") add(el("div", "msg info", `Claude started · ${d.model || ""} · ${d.cwd || ""} · session ${d.session_id}`));
      break;
    case "user":
      if (typeof d.message.content === "string") break; // an echo of an input that is already shown
      for (const c of d.message.content) {
        if (c.type === "tool_result") {
          const box = add(el("div", "msg tool-result" + (c.is_error ? " error" : "")));
          box.append(details(c.is_error ? "Tool error" : "Tool result", resultText(c.content)));
        }
      }
      break;
    case "assistant":
      for (const c of d.message.content) {
        if (c.type === "text") renderAssistantText(c.text);
        else if (c.type === "tool_use") {
          const box = el("div", "msg tool tool-call");
          // For the summary of a tool group: the same head as the call's own
          // summary, with the start of a Bash command under it.
          const bash = c.name === "Bash" && typeof c.input?.command === "string";
          box.dataset.summary = bash ? bashHead(c.input) : preview(toolSummary(c.name, c.input));
          if (bash) box.dataset.preview = preview(c.input.command);
          add(box).append(renderToolUse(c.name, c.input));
        } else if (c.type === "thinking" && c.thinking) add(el("div", "msg tool thinking")).append(details("Thinking", c.thinking));
      }
      break;
    case "result": {
      refreshSoon();
      if (d.is_error && Array.isArray(d.errors) && d.errors.length) add(el("div", "msg info error", `Claude reported: ${d.errors.join("; ")}`));
      workStart = null;
      let cost = "";
      if (typeof d.total_cost_usd === "number") { // the total of this claude process
        const turn = d.total_cost_usd - (partCosts.get(entryPart) || 0);
        partCosts.set(entryPart, d.total_cost_usd);
        cost = ` · $${turn.toFixed(2)} · session $${sessionCost().toFixed(2)}`;
        updateHeader();
      }
      const dur = d.duration_ms ? ` · ${formatDuration(d.duration_ms / 1000)}` : "";
      add(el("div", "msg info", `Turn ended (${d.subtype || d.stop_reason || "done"})${dur}${cost}`));
      break;
    }
    case "control_request":
      if (d.request && d.request.subtype === "can_use_tool") renderPermission(d.request_id, d.request);
      refreshSoon();
      break;
    case "control_response": // claude's answer to a hub request
      renderControlResponse(d.response);
      break;
    case "control_cancel_request":
      markAnswered(d.request_id, "Cancelled");
      break;
    case "agent_text":
      add(el("div", "msg tool", d.text));
      break;
  }
}

// --- Rendered views (the render-html skill) ---
//
// Claude's HTML is untrusted. It runs in an iframe with sandbox="allow-scripts"
// and no allow-same-origin: the document has an opaque origin, so its scripts
// cannot reach this page (DOM, variables), the hub's cookie or storage, and
// its requests to the hub API carry no credentials. The policy below also
// cuts its network access. The only channel to this page is postMessage,
// used for the height.

const VIEW_BLOCK = /```hub-html[^\n]*\n([\s\S]*?)\n```/g;
const VIEW_MAX_HEIGHT = 800;
const VIEW_HEAD = `<!doctype html><meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data: blob:; media-src data: blob:; font-src data:; form-action 'none'; base-uri 'none'">
<style>:root { color-scheme: light dark; } body { margin: 8px; font: 14px/1.45 system-ui, sans-serif; }</style>
<script>new ResizeObserver(() => parent.postMessage({ hubViewHeight: document.documentElement.scrollHeight }, "*")).observe(document.documentElement);</script>
`;

function renderAssistantText(text) {
  let last = 0;
  for (const m of text.matchAll(VIEW_BLOCK)) {
    const before = text.slice(last, m.index).trim();
    if (before) addMarkdown(before);
    renderView(m[1]);
    last = m.index + m[0].length;
  }
  const rest = last ? text.slice(last).trim() : text;
  if (rest) addMarkdown(rest);
}

function renderView(html) {
  const card = add(el("div", "msg view"));
  const frame = card.appendChild(el("iframe"));
  frame.setAttribute("sandbox", "allow-scripts"); // never add allow-same-origin
  frame.referrerPolicy = "no-referrer";
  frame.title = "View rendered from Claude's reply";
  frame.srcdoc = VIEW_HEAD + html;
  card.append(details("HTML source", html));
}

// A view reports its height. The message is untrusted: only a number is used.
window.addEventListener("message", (ev) => {
  const h = ev.data && typeof ev.data === "object" ? ev.data.hubViewHeight : null;
  if (typeof h !== "number" || !(h > 0)) return;
  for (const frame of document.querySelectorAll(".view iframe")) {
    if (frame.contentWindow === ev.source) frame.style.height = `${Math.min(Math.ceil(h), VIEW_MAX_HEIGHT)}px`;
  }
});

// What the hub sent to claude: user messages, permission answers, interrupts.
function renderInput(d) {
  if (d.type === "user") {
    const c = d.message.content;
    const text = typeof c === "string" ? c : resultText(c);
    add(el("div", "msg user has-actions", text)).append(blockActions(copyButton(text)));
    workStart = entryTime || null;
  } else if (d.type === "control_response") {
    const r = d.response.response || {};
    const answers = r.updatedInput && r.updatedInput.answers;
    let text = `Denied${r.message ? ": " + r.message : ""}`;
    if (r.behavior === "allow") {
      text = answers ? "Answered: " + Object.entries(answers).map(([q, a]) => `${q} → ${a}`).join("; ") : "Allowed";
    }
    markAnswered(d.response.request_id, text);
  } else if (d.type === "control_request" && d.request.subtype === "interrupt") {
    add(el("div", "msg info", "Interrupted by the user"));
  } else if (d.type === "control_request") {
    controlRequests.set(d.request_id, d.request);
  }
  refreshSoon();
}

// Claude's answer to a model or permission mode change.
function renderControlResponse(r) {
  const req = controlRequests.get(r.request_id);
  if (!req) return;
  controlRequests.delete(r.request_id);
  const what = req.subtype === "set_model" ? "model" : req.subtype === "set_permission_mode" ? "permission mode" : null;
  if (!what) return;
  const res = r.response || {};
  const text = r.subtype === "success"
    ? `The ${what} is now ${res.model || res.mode || req.model || req.mode}`
    : `Could not change the ${what} to ${req.model || req.mode}: ${r.error || "error"}`;
  add(el("div", "msg info" + (r.subtype === "success" ? "" : " error"), text));
  refreshSoon();
}

// A session that was started with a Claude session id to resume, and whose
// Claude refused it: say which Claude, and what it answered.
function renderResumeError(id, refusal) {
  const s = byId(id);
  if (!s || !s.resume) return;
  const unknown = /no conversation found/i.test(refusal);
  const card = add(el("div", "msg resume-error"));
  card.append(el("strong", "", unknown
    ? `Resume failed: Claude on agent “${s.agent}” does not know this conversation`
    : `Resume failed: Claude on agent “${s.agent}” could not resume this conversation`));
  card.append(el("div", "", `Claude's answer: ${refusal}`));
  const where = [`conversation ${s.resume}`, `directory ${s.cwd || "the agent's own"}`, s.claude && `command ${s.claude}`];
  card.append(el("div", "muted", `${where.filter(Boolean).join(" · ")}. Claude finds a conversation only where it was held: the same agent (the same user and files) and the same directory. Nothing was changed; this session has ended.`));
}

function renderExit(d) {
  for (const id of [...permissionCards.keys()]) markAnswered(id, "Session ended");
  add(el("div", "msg info", `Session ended (code ${d.code}${d.error ? ": " + d.error : ""})`));
  refreshSoon();
}

// Answers a can_use_tool request: {allow, message} or {allow, updated_input}.
async function answerRequest(requestId, body) {
  try {
    await api("POST", `/api/sessions/${encodeURIComponent(current)}/permissions/${encodeURIComponent(requestId)}`, body);
  } catch (err) {
    report(err);
  }
}

// Shows, in the card, a field for an optional reason, then denies. Cancel
// keeps the request open.
function denyRequest(card, requestId, question, label) {
  const buttons = card.querySelector(".buttons");
  if (card.querySelector(".deny-form")) return card.querySelector(".deny-form textarea").focus();
  const box = el("div", "deny-form");
  const text = box.appendChild(el("textarea"));
  text.rows = 2;
  text.placeholder = question;
  const row = box.appendChild(el("div", "buttons"));
  const send = row.appendChild(el("button", "danger", label));
  send.type = "button";
  const cancel = row.appendChild(el("button", "", "Cancel"));
  cancel.type = "button";
  const close = () => { box.remove(); buttons.hidden = false; };
  send.onclick = () => answerRequest(requestId, { allow: false, message: text.value.trim() });
  cancel.onclick = close;
  text.onkeydown = (ev) => {
    if (isShortcut(ev, "Enter")) { ev.preventDefault(); send.click(); }
    if (isShortcut(ev, "Escape")) { ev.stopPropagation(); close(); } // closes this form only, not the page's Escape
  };
  buttons.hidden = true;
  buttons.after(box);
  text.focus();
}

function renderPermission(requestId, req) {
  const input = req.input || {};
  if (req.tool_name === "AskUserQuestion" && Array.isArray(input.questions)) return renderQuestion(requestId, req);
  const card = el("div", "msg permission");
  const plan = req.tool_name === "ExitPlanMode" && typeof input.plan === "string";
  card.append(el("strong", "", plan ? "Claude proposes a plan" : `Permission: ${req.display_name || req.tool_name}`));
  if (req.description) card.append(el("div", "", req.description));
  if (req.decision_reason) card.append(el("div", "muted", req.decision_reason));
  if (plan) card.append(copyable(el("div", "plan", input.plan), input.plan));
  else card.append(copyable(el("pre", "", JSON.stringify(req.input, null, 2)), JSON.stringify(req.input, null, 2)));
  const buttons = card.appendChild(el("div", "buttons"));
  const allow = buttons.appendChild(el("button", "", plan ? "Approve" : "Allow"));
  allow.onclick = () => answerRequest(requestId, { allow: true });
  const deny = buttons.appendChild(el("button", "", plan ? "Reject" : "Deny"));
  deny.onclick = () => denyRequest(card, requestId, plan ? "What should Claude change? (optional)" : "Reason for Claude (optional)", plan ? "Reject" : "Deny");
  addRequest(requestId, card, plan ? "Claude proposes a plan (see below)" : `Permission requested: ${req.display_name || req.tool_name} (see below)`);
}

// Fits a textarea to its text; the CSS max-height caps it (then it scrolls).
function autoGrow(t) {
  t.style.height = "auto";
  t.style.height = `${t.scrollHeight + t.offsetHeight - t.clientHeight}px`;
}

// A question of Claude (the AskUserQuestion tool). The answer is the tool
// input with one more field: answers, {question text: chosen label(s) or text}.
function renderQuestion(requestId, req) {
  const questions = req.input.questions;
  const card = el("form", "msg permission question");
  card.append(el("strong", "", "Claude asks"));
  questions.forEach((q, i) => {
    const options = Array.isArray(q.options) ? q.options : [];
    const set = card.appendChild(el("fieldset"));
    set.append(el("legend", "", q.header || `Question ${i + 1}`), el("div", "q-text", q.question));
    for (const o of options) {
      const label = set.appendChild(el("label"));
      const box = label.appendChild(el("input"));
      box.type = q.multiSelect ? "checkbox" : "radio";
      box.name = `q${i}`;
      box.value = o.label;
      label.append(el("span", "", o.label));
      if (o.description) label.append(el("span", "muted", ` — ${o.description}`));
    }
    const other = set.appendChild(el("textarea", "other"));
    other.name = `other${i}`;
    other.rows = 1;
    other.placeholder = options.length ? "Other answer" : "Answer";
    other.addEventListener("input", () => autoGrow(other));
    if (!q.multiSelect) { // a typed answer replaces the selected option
      other.addEventListener("input", () => {
        if (other.value.trim()) for (const b of set.querySelectorAll("input[type=radio]")) b.checked = false;
      });
      set.onchange = (ev) => {
        if (ev.target.type === "radio") { other.value = ""; autoGrow(other); }
      };
    }
  });
  card.addEventListener("input", (ev) => ev.target.closest("fieldset")?.classList.remove("missing"));
  const buttons = card.appendChild(el("div", "buttons"));
  buttons.append(el("button", "", "Answer"));
  const dismiss = buttons.appendChild(el("button", "", "Decline"));
  dismiss.type = "button";
  dismiss.onclick = () => denyRequest(card, requestId, "Message for Claude instead of an answer (optional)", "Decline");
  card.onsubmit = (ev) => {
    ev.preventDefault();
    const data = new FormData(card);
    const answers = {};
    for (let i = 0; i < questions.length; i++) {
      const picked = data.getAll(`q${i}`);
      const other = (data.get(`other${i}`) || "").trim();
      if (other) picked.push(other);
      if (picked.length === 0) {
        const set = card.querySelectorAll("fieldset")[i];
        set.classList.add("missing");
        set.scrollIntoView({ block: "nearest" });
        return toast(`No answer for: ${questions[i].question}`, "error");
      }
      answers[questions[i].question] = picked.join(", ");
    }
    answerRequest(requestId, { allow: true, updated_input: { ...req.input, answers } });
  };
  addRequest(requestId, card, "Claude asks a question (see below)");
}

// A request waits for its answer below the transcript, above the composer.
// A mark keeps its place in the transcript; the answered card goes there.
function addRequest(requestId, card, label) {
  requestMarks.set(requestId, add(el("div", "msg info", label)));
  permissionCards.set(requestId, card);
  $("#requests").append(card);
}

function markAnswered(requestId, text) {
  const card = permissionCards.get(requestId);
  if (!card) return;
  permissionCards.delete(requestId);
  card.classList.add("answered");
  for (const c of card.querySelectorAll("input, textarea")) c.disabled = true;
  card.querySelector(".deny-form")?.remove();
  const buttons = card.querySelector(".buttons");
  buttons.hidden = false;
  buttons.replaceChildren(el("em", "", text));
  const mark = requestMarks.get(requestId);
  requestMarks.delete(requestId);
  if (mark) mark.replaceWith(card);
}

// --- Forms and buttons ---

// The permission modes of Claude, for the new-session dialog ("" is the
// default of the session) and the drop-down of a live session.
const PERMISSION_MODES = ["default", "acceptEdits", "plan", "auto", "dontAsk", "bypassPermissions"];
$("#new-session select[name=permission_mode]").replaceChildren(...PERMISSION_MODES.map((m) => modelOption(m === "default" ? "" : m, m)));
$("#permission-mode").replaceChildren(...PERMISSION_MODES.map((m) => modelOption(m, m)));

// Opens the dialog of the session options, for a session on that agent.
async function openNewSession(agent) {
  await refresh();
  const select = $("#new-session select[name=agent]");
  if (agentList.some((a) => a.name === agent)) select.value = agent;
  resetClaudeField();
  $("#new-session-advanced").open = false;
  updateRecentDirs();
  $("#new-session-dialog").showModal();
  // The past conversations add their directories, when the agents answer.
  api("GET", "/api/conversations").then((c) => {
    pastConversations = c;
    updateRecentDirs();
  }).catch(() => {});
}
$("#new-session-cancel").onclick = () => $("#new-session-dialog").close();
$("#new-session select[name=agent]").onchange = () => {
  resetClaudeField();
  updateRecentDirs();
};

// The directories of the chosen agent, the most recent first: of its
// sessions, then of its past conversations.
function updateRecentDirs() {
  const agent = $("#new-session select[name=agent]").value;
  const dirs = [
    ...sessions.filter((s) => s.agent === agent).reverse().map((s) => s.cwd),
    ...pastConversations.conversations.filter((c) => c.agent === agent)
      .sort((a, b) => (b.modified || "").localeCompare(a.modified || "")).map((c) => c.cwd),
  ].filter(Boolean);
  $("#recent-dirs").replaceChildren(...[...new Set(dirs)].slice(0, 20).map((d) => modelOption(d, "")));
}

$("#new-session").onsubmit = async (ev) => {
  ev.preventDefault();
  const body = Object.fromEntries(new FormData(ev.target));
  const a = agentList.find((x) => x.name === body.agent);
  body.claude = body.claude.trim();
  if (a && body.claude === a.claude) body.claude = ""; // the agent's default
  try {
    const { id } = await api("POST", "/api/sessions", body);
    $("#new-session-dialog").close();
    await refresh();
    select(id);
  } catch (err) {
    report(err);
  }
};

$("#composer").onsubmit = async (ev) => {
  ev.preventDefault();
  const box = ev.target.elements.text;
  const text = box.value.trim();
  const id = current;
  if (!text || !id) return;
  if (text === "/resume") { // claude has no /resume in this mode: the hub's history takes its place
    box.value = "";
    return openHistory(byId(id)?.agent ?? null);
  }
  if (document.body.classList.contains("offline")) {
    box.value = "";
    return queueMessage(id, text);
  }
  try {
    await api("POST", `/api/sessions/${encodeURIComponent(id)}/messages`, { text });
    // The user may have gone to another session while the message was sent.
    if (current === id) box.value = "";
    else drafts.delete(id);
  } catch (err) {
    if (!(err instanceof TypeError)) return report(err);
    // No answer from the hub (fetch fails with a TypeError): queue it.
    if (current === id) box.value = "";
    else drafts.delete(id);
    queueMessage(id, text);
  }
};

$("#composer textarea").onkeydown = (ev) => {
  if (isShortcut(ev, "Enter")) {
    ev.preventDefault();
    $("#composer").requestSubmit();
  }
};

$("#interrupt").onclick = () => api("POST", `/api/sessions/${encodeURIComponent(current)}/interrupt`).catch(report);

$("#stop").onclick = async () => {
  const s = byId(current);
  if (!s) return;
  const busy = s.state === "working" ? " Claude is working: its turn is lost." : "";
  if (!await ask({
    title: `End session “${sessionName(s)}”?`,
    text: `The claude process stops.${busy} Resume brings the conversation back later.`,
    ok: "End session",
    danger: true,
  })) return;
  api("POST", `/api/sessions/${encodeURIComponent(s.id)}/stop`).catch(report);
};

$("#resume").onclick = async () => {
  const s = sessions.find((x) => x.id === current);
  if (!s) return;
  try {
    const { id } = await api("POST", `/api/sessions/${encodeURIComponent(s.id)}/resume`);
    // The draft goes on with the session.
    const box = $("#composer textarea");
    if (current === s.id && box.value) drafts.set(id, box.value);
    await refresh();
    select(id);
    drafts.delete(s.id);
  } catch (err) {
    report(err);
  }
};

// --- History: the past conversations of Claude, on each agent ---
//
// The hub lists what each agent finds in Claude's store, and what it has
// seen itself in a session. A conversation is resumed on the agent that
// holds it, in its directory.

let pastConversations = { conversations: [], skipped: [] };
let historyAgent = null;  // the agent whose conversations are shown; null: all the agents
let historyOrigin = null; // the agent whose History… opened the list: a link goes back to it

function scopeHistory(agent) {
  historyAgent = agent;
  $("#history-title").textContent = agent ? `Past conversations on agent ${agent}` : "Past conversations";
  const link = $("#history-scope");
  link.hidden = !historyOrigin;
  link.textContent = agent ? "Show the conversations of all the agents" : `Show only the conversations of agent ${historyOrigin}`;
  $("#history-filter").placeholder = `Filter: name, first message, directory${agent ? "" : ", agent"}`;
}

async function openHistory(agent = null) {
  historyOrigin = agent;
  scopeHistory(agent);
  const dialog = $("#history-dialog");
  if (!dialog.open) dialog.showModal();
  $("#history-notes").replaceChildren();
  $("#history-list").replaceChildren(el("li", "muted", "Asking the agents…"));
  try {
    await refresh();
    pastConversations = await api("GET", "/api/conversations");
    renderHistory();
    $("#history-filter").focus();
  } catch (err) {
    $("#history-list").replaceChildren(el("li", "muted", err.message));
  }
}

function timeAgo(iso) {
  const s = (Date.now() - Date.parse(iso)) / 1000;
  if (!(s >= 0)) return "";
  if (s < 90) return "just now";
  if (s < 5400) return `${Math.round(s / 60)} min ago`;
  if (s < 129600) return `${Math.round(s / 3600)} h ago`;
  return `${Math.round(s / 86400)} days ago`;
}

// What the button of a conversation does: open the session that runs it,
// continue the ended session that the hub knows (the transcript goes on),
// or start a session that resumes it.
function historyAction(c) {
  const head = c.session ? byId(headOf(c.session)) : null;
  if (head && head.state !== "exited") return { label: "Open", run: async () => head.id };
  if (!agentList.some((a) => a.name === c.agent)) return { label: "Resume", off: `Agent ${c.agent} is not connected` };
  if (head) return { label: "Resume", run: async () => (await api("POST", `/api/sessions/${encodeURIComponent(head.id)}/resume`)).id };
  return { label: "Resume", run: async () => (await api("POST", "/api/sessions", { agent: c.agent, cwd: c.cwd, resume: c.id })).id };
}

function renderHistory() {
  const words = $("#history-filter").value.toLowerCase().split(/\s+/).filter(Boolean);
  const scoped = pastConversations.conversations.filter((c) => !historyAgent || c.agent === historyAgent);
  const shown = scoped.filter((c) => {
    const text = [c.title, c.prompt, c.cwd, c.agent, c.id].join("\n").toLowerCase();
    return words.every((w) => text.includes(w));
  });
  const skipped = pastConversations.skipped.filter((n) => !historyAgent || n.agent === historyAgent);
  $("#history-notes").replaceChildren(...skipped.map((n) =>
    el("div", "", `Agent ${n.agent} gave no list of its conversations: ${n.error}. Only the ones seen in a session of this hub are shown for it.`)));
  $("#history-list").replaceChildren(...shown.map((c) => conversationItem(c, () => $("#history-dialog").close())));
  if (shown.length === 0) $("#history-list").append(el("li", "muted", scoped.length ? "No conversation matches the filter" : "No past conversation"));
}

// A past conversation, with its Open or Resume button. done runs before
// the session is shown.
function conversationItem(c, done) {
  const li = el("li");
  const what = li.appendChild(el("div", "what"));
  what.append(el("div", "name", c.title || c.prompt || c.id));
  if (c.title && c.prompt) what.append(el("div", "muted ellipsis", c.prompt));
  const where = what.appendChild(el("div", "muted ellipsis"));
  where.append("agent ", el("span", "agent", c.agent), [` · ${c.cwd || "the agent's directory"}`, c.modified && timeAgo(c.modified), c.id].filter(Boolean).join(" · "));
  li.title = [c.title, c.prompt, `agent: ${c.agent}`, `directory: ${c.cwd}`, c.modified && `last change: ${new Date(c.modified).toLocaleString()}`, `conversation: ${c.id}`].filter(Boolean).join("\n");
  const action = historyAction(c);
  const button = li.appendChild(el("button", "", action.label));
  button.type = "button";
  if (action.off) {
    button.disabled = true;
    button.title = action.off;
  }
  button.onclick = async () => {
    button.disabled = true;
    try {
      const id = await action.run();
      done();
      await refresh();
      select(id);
    } catch (err) {
      report(err);
      button.disabled = false;
    }
  };
  return li;
}

$("#history-open").onclick = () => openHistory();
$("#history-scope").onclick = () => {
  scopeHistory(historyAgent ? null : historyOrigin);
  renderHistory();
};
$("#history-close").onclick = () => $("#history-dialog").close();
$("#history-filter").oninput = renderHistory;

// --- Start page: what the main pane shows with no session ---
//
// The agents, with their History… and + New… buttons, and the recent past
// conversations, with Open or Resume. The conversations are asked for once
// each time the page shows; the agents follow each refresh.

const START_RECENT = 8;

function showStart() {
  const t = $("#transcript");
  const page = el("div", "start");
  page.append(
    el("h2", "", "Start a session"), el("ul", "start-agents"),
    el("h2", "", "Recent conversations"), el("ul", "start-recent", "", el("li", "muted", "Asking the agents…")));
  const all = page.appendChild(el("button", "link", "View all past conversations…"));
  all.type = "button";
  all.onclick = () => openHistory();
  t.replaceChildren(page);
  renderStartAgents();
  api("GET", "/api/conversations").then((c) => {
    pastConversations = c;
    renderStartRecent();
  }).catch((err) => {
    $(".start-recent")?.replaceChildren(el("li", "muted", err.message));
  });
}

function renderStartAgents() {
  const ul = $("#transcript .start-agents");
  if (!ul) return;
  ul.replaceChildren(...agentList.map((a) => {
    const li = el("li");
    li.append(el("div", "what", "", el("div", "name", a.name), el("div", "muted", `${a.host} · ${plural(a.sessions, "session running", "sessions running")}`)));
    const past = li.appendChild(el("button", "", "History…"));
    past.type = "button";
    past.onclick = () => openHistory(a.name);
    const fresh = li.appendChild(el("button", "new-session-open", "+ New…"));
    fresh.type = "button";
    fresh.onclick = () => openNewSession(a.name);
    return li;
  }));
  if (!agentList.length) ul.append(el("li", "muted", "No agent connected: start one with claude-hub agent, or claude-hub vk"));
}

function renderStartRecent() {
  const ul = $("#transcript .start-recent");
  if (!ul) return;
  const recent = [...pastConversations.conversations]
    .sort((a, b) => (b.modified || "").localeCompare(a.modified || "")).slice(0, START_RECENT);
  ul.replaceChildren(...recent.map((c) => conversationItem(c, () => {})));
  if (!recent.length) ul.append(el("li", "muted", "No past conversation"));
}

// --- Side bar: width, rail, drawer ---
//
// On a wide window, the side bar is resized by its right edge (220 to 480
// px, kept in this browser), and collapses to a rail of session marks. On a
// narrow one (< 760 px), it is a drawer over the transcript. Ctrl+B toggles
// the rail, or the drawer.

const SIDE_WIDTH_KEY = "claude-hub.side-width";
const SIDE_RAIL_KEY = "claude-hub.side-rail";
const SIDE_MIN = 220, SIDE_MAX = 480;
const narrow = window.matchMedia("(max-width: 759px)");

function setSideWidth(w) {
  if (w) document.documentElement.style.setProperty("--side-width", `${Math.min(SIDE_MAX, Math.max(SIDE_MIN, w))}px`);
  else document.documentElement.style.removeProperty("--side-width");
}
setSideWidth(Number(localStorage.getItem(SIDE_WIDTH_KEY)) || 0);

function setRail(on) {
  document.body.classList.toggle("rail", on);
  localStorage.setItem(SIDE_RAIL_KEY, on ? "1" : "");
  const b = $("#side-collapse");
  b.querySelector("i").className = `fa-solid ${on ? "fa-angles-right" : "fa-angles-left"}`;
  b.title = `${on ? "Expand" : "Collapse"} the side bar (Ctrl+B)`;
  b.setAttribute("aria-label", `${on ? "Expand" : "Collapse"} the side bar`);
}
setRail(localStorage.getItem(SIDE_RAIL_KEY) === "1");

const setDrawer = (open) => document.body.classList.toggle("drawer", open);
const toggleSide = () => (narrow.matches ? setDrawer(!document.body.classList.contains("drawer")) : setRail(!document.body.classList.contains("rail")));

$("#side-collapse").onclick = toggleSide;
$("#drawer-open").onclick = () => setDrawer(true);
$("#drawer-close").onclick = () => setDrawer(false);
$("#scrim").onclick = () => setDrawer(false);
narrow.addEventListener("change", () => setDrawer(false));

{
  const grip = $("#side-grip");
  let startX = 0, startW = 0;
  grip.addEventListener("pointerdown", (ev) => {
    startX = ev.clientX;
    startW = $("aside").offsetWidth;
    grip.setPointerCapture(ev.pointerId);
    grip.classList.add("dragging");
    ev.preventDefault();
  });
  grip.addEventListener("pointermove", (ev) => {
    if (grip.hasPointerCapture(ev.pointerId)) setSideWidth(startW + ev.clientX - startX);
  });
  const end = (ev) => {
    if (!grip.hasPointerCapture(ev.pointerId)) return;
    grip.releasePointerCapture(ev.pointerId);
    grip.classList.remove("dragging");
    localStorage.setItem(SIDE_WIDTH_KEY, String($("aside").offsetWidth));
  };
  grip.addEventListener("pointerup", end);
  grip.addEventListener("pointercancel", end);
  grip.ondblclick = () => {
    setSideWidth(0);
    localStorage.removeItem(SIDE_WIDTH_KEY);
  };
}

// --- Keyboard ---
//
// Ctrl+K (⌘K): go to a session, with a filter. Alt+Up/Down: the previous or
// next session of the side bar. "/": the message box. Ctrl+. (⌘.): interrupt
// Claude (with no dialog open). The session rows take the focus: Enter
// shows one.


const isEditable = (t) => t instanceof HTMLElement && (t.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(t.tagName));
const anyDialogOpen = () => [...document.querySelectorAll("dialog")].some((d) => d.open);

// Whether a key event is exactly a shortcut: the key with these modifiers
// and no other, so that Ctrl+Shift+K (the console of Firefox) is not Ctrl+K.
// mod is Ctrl, or ⌘ on a Mac. shift: null for either (the key needs Shift
// on some layouts). The handlers stop only the shortcuts that they act on:
// any other key goes on to the browser.
function isShortcut(ev, key, { mod = false, shift = false, alt = false } = {}) {
  if (ev.isComposing) return false;
  const k = ev.key.length === 1 ? ev.key.toLowerCase() : ev.key;
  return k === key && (ev.ctrlKey || ev.metaKey) === mod && !(ev.ctrlKey && ev.metaKey) &&
    (shift === null || ev.shiftKey === shift) && ev.altKey === alt;
}

document.addEventListener("keydown", (ev) => {
  if (anyDialogOpen()) return; // the dialogs have their own keys
  if (isShortcut(ev, "k", { mod: true })) {
    ev.preventDefault();
    openSwitcher();
  } else if (isShortcut(ev, "b", { mod: true })) {
    ev.preventDefault();
    toggleSide();
  } else if (isShortcut(ev, "Escape") && document.body.classList.contains("drawer")) {
    ev.preventDefault();
    setDrawer(false);
  } else if (isShortcut(ev, "ArrowUp", { alt: true }) || isShortcut(ev, "ArrowDown", { alt: true })) {
    const order = sideBarOrder();
    if (!order.length) return;
    ev.preventDefault();
    const i = order.indexOf(current);
    const next = i < 0 ? 0 : Math.min(order.length - 1, Math.max(0, i + (ev.key === "ArrowUp" ? -1 : 1)));
    if (order[next] !== current) select(order[next]);
  } else if (isShortcut(ev, "/", { shift: null }) && !isEditable(ev.target) && !$("#composer textarea").disabled) {
    ev.preventDefault();
    $("#composer textarea").focus();
  } else if (isShortcut(ev, ".", { mod: true }) && !$("#interrupt").disabled) {
    // Not Escape: in a browser it leaves what has the focus. Not Shift+Escape:
    // Chrome and Firefox keep it for their task manager.
    ev.preventDefault();
    $("#interrupt").click();
  }
});

let switchChoices = [];
let switchIndex = 0;

function openSwitcher() {
  $("#switch-filter").value = "";
  switchIndex = 0;
  renderSwitcher();
  $("#switch-dialog").showModal();
  $("#switch-filter").focus();
}

function renderSwitcher() {
  const words = $("#switch-filter").value.toLowerCase().split(/\s+/).filter(Boolean);
  switchChoices = sideBarOrder().map(byId).filter(Boolean).filter((s) => {
    const text = [sessionName(s), s.agent, s.cwd, s.id, s.model].join("\n").toLowerCase();
    return words.every((w) => text.includes(w));
  });
  $("#switch-list").replaceChildren(...switchChoices.map((s, i) => {
    const li = el("li", (i === switchIndex ? "active " : "") + `state-${s.state}`);
    li.append(el("div", "name", "", el("span", `dot ${s.state}`), sessionName(s)), el("div", "muted ellipsis", `${place(s)} · ${stateLabel(s)}`));
    li.onclick = () => chooseSwitch(i);
    return li;
  }));
  if (!switchChoices.length) $("#switch-list").append(el("li", "muted", "No session matches"));
  $("#switch-list .active")?.scrollIntoView({ block: "nearest" });
}

function chooseSwitch(i) {
  const s = switchChoices[i];
  $("#switch-dialog").close();
  if (s) select(s.id);
}

$("#switch-filter").oninput = () => {
  switchIndex = 0;
  renderSwitcher();
};
$("#switch-filter").onkeydown = (ev) => {
  if (isShortcut(ev, "ArrowDown") || isShortcut(ev, "ArrowUp")) {
    ev.preventDefault();
    const n = switchChoices.length;
    if (n) switchIndex = (switchIndex + (ev.key === "ArrowDown" ? 1 : n - 1)) % n;
    $("#switch-list").querySelectorAll("li").forEach((li, i) => li.classList.toggle("active", i === switchIndex));
    $("#switch-list .active")?.scrollIntoView({ block: "nearest" });
  } else if (isShortcut(ev, "Enter")) {
    ev.preventDefault();
    chooseSwitch(switchIndex);
  }
};
$("#switch-dialog").onclick = (ev) => { if (ev.target === $("#switch-dialog")) $("#switch-dialog").close(); };

// --- Upgrade: the hub hands over to a new build of claude-hub, or back to
// the previous one ---

// The build that served this page. When another build serves, after an
// upgrade or a revert from the GUI, the command line or another page, the
// page reloads to get the code of that build. The selected session is in
// the URL; the drafts go through the session storage.
let pageBuild = null;

function reloadOnNewBuild(build) {
  if (pageBuild === null) pageBuild = build;
  if (!build || build === pageBuild) return false;
  // Not while a dialog is open: the user may be typing. The next check tells.
  if ([...document.querySelectorAll("dialog")].some((d) => d.open)) return false;
  const all = Object.fromEntries(drafts);
  const box = $("#composer textarea");
  if (current && box.value) all[current] = box.value;
  try {
    sessionStorage.setItem("claude-hub.drafts", JSON.stringify(all));
  } catch { /* the drafts are lost */ }
  location.reload();
  return true;
}

async function refreshVersion() {
  try {
    const v = await api("GET", "/api/version");
    if (reloadOnNewBuild(v.build)) return;
    const changed = !hubVersion || hubVersion.build !== v.build;
    hubVersion = v;
    if (changed) renderAgents(agentList); // the agents' upgrade buttons depend on the hub's build
    const button = $("#upgrade");
    // A hub without --allow-self-upgrade refuses both: no button.
    button.hidden = !(v.self_upgrade && v.upgrade_available);
    button.title = !button.hidden
      ? `The hub runs build ${v.build}. Start build ${v.upgrade_build} (${v.upgrade_from}) in its place; the sessions continue.`
      : "";
    const revert = $("#revert");
    revert.hidden = !(v.self_upgrade && v.revert_available);
    revert.title = !revert.hidden
      ? `The hub runs build ${v.build}. Start the build that ran before the last upgrade, ${v.previous_build}, in its place; the sessions continue.`
      : "";
  } catch (err) {
    // The hub is restarting: the next call tells.
  }
}

// Starts an upgrade or a revert. The call returns when the new hub begins
// the takeover: the page asks often until it serves, then reloads.
async function handOver(button, path) {
  button.disabled = true;
  try {
    await api("POST", path);
    for (const end = Date.now() + 60000; Date.now() < end;) {
      await new Promise((r) => setTimeout(r, 300));
      await refreshVersion();
    }
  } catch (err) {
    report(err);
  } finally {
    button.disabled = false;
    refreshVersion();
  }
}

$("#upgrade").onclick = () => handOver($("#upgrade"), "/api/upgrade");
$("#revert").onclick = async () => {
  if (!hubVersion?.self_upgrade || !hubVersion.revert_available) return;
  if (!await ask({
    title: `Revert the hub to build ${hubVersion.previous_build}?`,
    text: `The hub runs build ${hubVersion.build}. The sessions continue. The agents keep their build: upgrade them from their cards if needed.`,
    ok: "Revert",
  })) return;
  handOver($("#revert"), "/api/revert");
};

refreshVersion();
setInterval(refreshVersion, 2000);

refresh().then(() => {
  const id = location.hash.slice(1);
  if (id && sessions.some((s) => s.id === id)) select(id);
  else showStart();
});
setInterval(refresh, 2000);
