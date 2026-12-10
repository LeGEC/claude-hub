"use strict";
// claude-hub GUI. All untrusted text is inserted with textContent, never as HTML.

const $ = (sel) => document.querySelector(sel);
let sessions = [];
let current = null;    // selected session id
let source = null;     // EventSource of the selected session
let lastSeq = 0;       // EventSource reconnects replay the log: skip what we have
const permissionCards = new Map(); // request_id -> card element

function el(tag, cls, text) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text !== undefined) e.textContent = text;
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
  alert(err.message);
}

// --- Side bar ---

async function refresh() {
  try {
    const [agents, list] = await Promise.all([api("GET", "/api/agents"), api("GET", "/api/sessions")]);
    sessions = list;
    renderAgents(agents);
    renderSessions();
  } catch (err) {
    console.error(err);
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
  const ul = $("#agents");
  ul.replaceChildren(...agents.map((a) => {
    const li = el("li", "", a.name);
    li.append(el("div", "muted", `${a.host} · ${a.sessions} running`));
    return li;
  }));
  if (agents.length === 0) ul.append(el("li", "muted", "No agent connected"));
  const select = $("#new-session select[name=agent]");
  const chosen = select.value;
  select.replaceChildren(...agents.map((a) => el("option", "", a.name)));
  if (agents.some((a) => a.name === chosen)) select.value = chosen;
}

const STATE_LABEL = {
  idle: "waits for a message",
  working: "working",
  permission: "waits for a permission",
  disconnected: "agent disconnected",
  exited: "ended",
};

function renderSessions() {
  const ul = $("#sessions");
  ul.replaceChildren(...sessions.slice().reverse().map((s) => {
    const li = el("li", `state-${s.state}` + (s.id === current ? " selected" : ""));
    li.append(el("span", `dot ${s.state}`), el("span", "", `${s.agent}: ${s.cwd || "~"}`));
    li.append(el("div", "muted", `${s.id} · ${STATE_LABEL[s.state] || s.state}`));
    li.onclick = () => select(s.id);
    return li;
  }));
  updateHeader();
}

function updateHeader() {
  const s = sessions.find((x) => x.id === current);
  $("#session-title").textContent = s ? `${s.agent}: ${s.cwd || "~"} (${STATE_LABEL[s.state] || s.state})` : "No session selected";
  const live = s && s.state !== "exited" && s.state !== "disconnected";
  $("#stop").hidden = !live;
  $("#interrupt").hidden = !(s && (s.state === "working" || s.state === "permission"));
  $("#resume").hidden = !(s && s.state === "exited" && s.claude_session_id);
  for (const c of $("#composer").elements) c.disabled = !live;
  $("#transcript").classList.toggle("working", !!s && s.state === "working");
}

// --- Transcript ---

function select(id) {
  if (source) source.close();
  current = id;
  lastSeq = 0;
  permissionCards.clear();
  location.hash = id;
  $("#transcript").replaceChildren();
  renderSessions();
  source = new EventSource(`/api/sessions/${encodeURIComponent(id)}/events`);
  source.onmessage = (ev) => {
    const entry = JSON.parse(ev.data);
    if (entry.seq <= lastSeq) return;
    lastSeq = entry.seq;
    const t = $("#transcript");
    const atBottom = t.scrollHeight - t.scrollTop - t.clientHeight < 40;
    render(entry);
    if (atBottom) t.scrollTop = t.scrollHeight;
  };
}

function add(node) {
  $("#transcript").append(node);
  return node;
}

function details(summary, body) {
  const d = el("details");
  d.append(el("summary", "", summary), el("pre", "", body));
  return d;
}

function toolSummary(name, input) {
  const i = input || {};
  const arg = i.command || i.file_path || i.path || i.pattern || i.url || i.description || "";
  return arg ? `${name}: ${arg}` : name;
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
        if (c.type === "text") add(el("div", "msg assistant", c.text));
        else if (c.type === "tool_use") add(el("div", "msg tool")).append(details(toolSummary(c.name, c.input), JSON.stringify(c.input, null, 2)));
        else if (c.type === "thinking" && c.thinking) add(el("div", "msg tool")).append(details("Thinking", c.thinking));
      }
      break;
    case "result": {
      refreshSoon();
      const cost = typeof d.total_cost_usd === "number" ? ` · $${d.total_cost_usd.toFixed(4)}` : "";
      const dur = d.duration_ms ? ` · ${(d.duration_ms / 1000).toFixed(1)} s` : "";
      add(el("div", "msg info", `Turn ended (${d.subtype || d.stop_reason || "done"})${dur}${cost}`));
      break;
    }
    case "control_request":
      if (d.request && d.request.subtype === "can_use_tool") renderPermission(d.request_id, d.request);
      refreshSoon();
      break;
    case "control_response": // claude's answer to a hub request (interrupt)
      break;
    case "control_cancel_request":
      markAnswered(d.request_id, "Cancelled");
      break;
    case "agent_text":
      add(el("div", "msg tool", d.text));
      break;
  }
}

// What the hub sent to claude: user messages, permission answers, interrupts.
function renderInput(d) {
  if (d.type === "user") {
    const c = d.message.content;
    add(el("div", "msg user", typeof c === "string" ? c : resultText(c)));
  } else if (d.type === "control_response") {
    const r = d.response.response || {};
    markAnswered(d.response.request_id, r.behavior === "allow" ? "Allowed" : `Denied${r.message ? ": " + r.message : ""}`);
  } else if (d.type === "control_request" && d.request.subtype === "interrupt") {
    add(el("div", "msg info", "Interrupted by the user"));
  }
  refreshSoon();
}

function renderExit(d) {
  for (const id of [...permissionCards.keys()]) markAnswered(id, "Session ended");
  add(el("div", "msg info", `Session ended (code ${d.code}${d.error ? ": " + d.error : ""})`));
  refreshSoon();
}

function renderPermission(requestId, req) {
  const card = add(el("div", "msg permission"));
  card.append(el("strong", "", `Permission: ${req.display_name || req.tool_name}`));
  if (req.description) card.append(el("div", "", req.description));
  if (req.decision_reason) card.append(el("div", "muted", req.decision_reason));
  card.append(el("pre", "", JSON.stringify(req.input, null, 2)));
  const buttons = card.appendChild(el("div", "buttons"));
  const answer = (allow) => async () => {
    let message = "";
    if (!allow) {
      message = prompt("Reason for Claude (optional):", "") ?? "";
    }
    try {
      await api("POST", `/api/sessions/${encodeURIComponent(current)}/permissions/${encodeURIComponent(requestId)}`, { allow, message });
    } catch (err) {
      report(err);
    }
  };
  const allow = buttons.appendChild(el("button", "", "Allow"));
  allow.onclick = answer(true);
  const deny = buttons.appendChild(el("button", "", "Deny"));
  deny.onclick = answer(false);
  permissionCards.set(requestId, card);
}

function markAnswered(requestId, text) {
  const card = permissionCards.get(requestId);
  if (!card) return;
  permissionCards.delete(requestId);
  card.classList.add("answered");
  card.querySelector(".buttons").replaceChildren(el("em", "", text));
}

// --- Forms and buttons ---

$("#new-session").onsubmit = async (ev) => {
  ev.preventDefault();
  const body = Object.fromEntries(new FormData(ev.target));
  try {
    const { id } = await api("POST", "/api/sessions", body);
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
  if (!text || !current) return;
  try {
    await api("POST", `/api/sessions/${encodeURIComponent(current)}/messages`, { text });
    box.value = "";
  } catch (err) {
    report(err);
  }
};

$("#composer textarea").onkeydown = (ev) => {
  if (ev.key === "Enter" && !ev.shiftKey && !ev.isComposing) {
    ev.preventDefault();
    $("#composer").requestSubmit();
  }
};

$("#interrupt").onclick = () => api("POST", `/api/sessions/${encodeURIComponent(current)}/interrupt`).catch(report);

$("#stop").onclick = () => api("POST", `/api/sessions/${encodeURIComponent(current)}/stop`).catch(report);

$("#resume").onclick = async () => {
  const s = sessions.find((x) => x.id === current);
  if (!s) return;
  try {
    const { id } = await api("POST", "/api/sessions", { agent: s.agent, cwd: s.cwd, resume: s.claude_session_id });
    await refresh();
    select(id);
  } catch (err) {
    report(err);
  }
};

refresh().then(() => {
  const id = location.hash.slice(1);
  if (id && sessions.some((s) => s.id === id)) select(id);
});
setInterval(refresh, 2000);
