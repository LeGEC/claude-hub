"use strict";
// claude-hub GUI. All untrusted text is inserted with textContent, never as HTML.

const $ = (sel) => document.querySelector(sel);
let sessions = [];
let current = null;    // selected session id
let source = null;     // EventSource of the selected session
let lastSeq = 0;       // EventSource reconnects replay the log: skip what we have
let agentList = [];
const permissionCards = new Map(); // request_id -> card element, while it waits for an answer
const requestMarks = new Map();    // request_id -> its place in the transcript
const controlRequests = new Map(); // request_id -> hub control request (set_model, ...) without an answer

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
  agentList = agents;
  const ul = $("#agents");
  ul.replaceChildren(...agents.map((a) => {
    const li = el("li", "", a.name);
    li.append(el("div", "muted", `${a.host} · ${a.sessions} running`));
    if (a.claude) li.title = `claude command: ${a.claude}`;
    return li;
  }));
  if (agents.length === 0) ul.append(el("li", "muted", "No agent connected"));
  const select = $("#new-session select[name=agent]");
  const chosen = select.value;
  select.replaceChildren(...agents.map((a) => el("option", "", a.name)));
  if (agents.some((a) => a.name === chosen)) select.value = chosen;
  if (!$("#new-session-dialog").open) resetClaudeField();
}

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

// The session name (/rename), else where it runs.
const place = (s) => `${s.agent}: ${s.cwd || "~"}`;
const sessionName = (s) => s.title || place(s);
const stateLabel = (s) => STATE_LABEL[s.state] || s.state;

function renderSessions() {
  const ul = $("#sessions");
  ul.replaceChildren(...sessions.slice().reverse().map((s) => {
    const li = el("li", `state-${s.state}` + (s.id === current ? " selected" : ""));
    const name = li.appendChild(el("div", "name"));
    name.append(el("span", `dot ${s.state}`), sessionName(s));
    if (s.title) li.append(el("div", "muted ellipsis", place(s)));
    li.append(el("div", "muted ellipsis", `${s.id} · ${stateLabel(s)}`));
    const config = [s.model, s.permission_mode].filter(Boolean).join(" · ");
    if (config) li.append(el("div", "muted ellipsis", config));
    li.title = [s.title, place(s), s.model && `model: ${s.model}`, s.permission_mode && `permissions: ${s.permission_mode}`]
      .filter(Boolean).join("\n");
    li.onclick = () => select(s.id);
    return li;
  }));
  updateHeader();
}

function updateHeader() {
  const s = sessions.find((x) => x.id === current);
  const live = s && s.state !== "exited" && s.state !== "disconnected";
  const title = $("#session-title");
  if (s) {
    const name = el("span", "name", sessionName(s));
    name.title = sessionName(s);
    // A live session shows its model and mode in the drop-downs.
    const detail = [s.title && place(s), !live && s.model, !live && s.permission_mode, stateLabel(s)];
    title.replaceChildren(name, el("span", "muted", detail.filter(Boolean).join(" · ")));
    document.title = `${sessionName(s)} · claude-hub`;
  } else {
    title.replaceChildren("No session selected");
    document.title = "claude-hub";
  }
  updateConfigSelects(live ? s : null);
  $("#stop").hidden = !live;
  $("#interrupt").hidden = !(s && (s.state === "working" || s.state === "permission" || s.state === "question"));
  $("#resume").hidden = !(s && s.state === "exited" && s.claude_session_id);
  for (const c of $("#composer").elements) c.disabled = !live;
  $("#transcript").classList.toggle("working", !!s && s.state === "working");
}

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
  if (model === OTHER_MODEL) model = (prompt("Model (an alias or a full model name):", "") || "").trim();
  ev.target.blur();
  if (!model) return updateHeader();
  api("POST", `/api/sessions/${encodeURIComponent(current)}/model`, { model }).catch((err) => { report(err); updateHeader(); });
};

$("#permission-mode").onchange = (ev) => {
  const mode = ev.target.value;
  ev.target.blur();
  api("POST", `/api/sessions/${encodeURIComponent(current)}/permission-mode`, { mode }).catch((err) => { report(err); updateHeader(); });
};

// --- Transcript ---

function select(id) {
  if (source) source.close();
  current = id;
  lastSeq = 0;
  permissionCards.clear();
  requestMarks.clear();
  controlRequests.clear();
  location.hash = id;
  $("#transcript").replaceChildren();
  $("#requests").replaceChildren();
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

function copyButton(text) {
  const b = el("button", "", "Copy");
  b.type = "button";
  b.title = "Copy this block";
  b.onclick = async (ev) => {
    ev.preventDefault();
    ev.stopPropagation();
    try {
      await copyText(text);
      b.textContent = "Copied";
    } catch (err) {
      console.error(err);
      b.textContent = "Copy failed";
    }
    setTimeout(() => { b.textContent = "Copy"; }, 1200);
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
  const toggle = el("button", "", "Raw");
  toggle.type = "button";
  toggle.title = "Show the Markdown source";
  toggle.onclick = () => {
    const showRaw = raw.hidden;
    raw.hidden = !showRaw;
    rendered.hidden = showRaw;
    toggle.textContent = showRaw ? "Rendered" : "Raw";
    toggle.title = showRaw ? "Show the rendered Markdown" : "Show the Markdown source";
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

function renderToolUse(name, input) {
  const i = input || {};
  if (name !== "Bash" || typeof i.command !== "string") return details(toolSummary(name, input), JSON.stringify(input, null, 2));
  const d = el("details", "bash");
  const summary = d.appendChild(el("summary", "", i.description ? `Bash: ${i.description}` : "Bash"));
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
        else if (c.type === "tool_use") add(el("div", "msg tool")).append(renderToolUse(c.name, c.input));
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

// Asks for an optional reason, then denies. Cancel keeps the request open.
function denyRequest(requestId, question) {
  const message = prompt(question, "");
  if (message !== null) answerRequest(requestId, { allow: false, message });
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
  deny.onclick = () => denyRequest(requestId, plan ? "What should Claude change? (optional)" : "Reason for Claude (optional):");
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
  const buttons = card.appendChild(el("div", "buttons"));
  buttons.append(el("button", "", "Answer"));
  const dismiss = buttons.appendChild(el("button", "", "Decline"));
  dismiss.type = "button";
  dismiss.onclick = () => denyRequest(requestId, "Message for Claude instead of an answer (optional):");
  card.onsubmit = (ev) => {
    ev.preventDefault();
    const data = new FormData(card);
    const answers = {};
    for (let i = 0; i < questions.length; i++) {
      const picked = data.getAll(`q${i}`);
      const other = (data.get(`other${i}`) || "").trim();
      if (other) picked.push(other);
      if (picked.length === 0) return alert(`No answer for: ${questions[i].question}`);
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
  card.querySelector(".buttons").replaceChildren(el("em", "", text));
  const mark = requestMarks.get(requestId);
  requestMarks.delete(requestId);
  if (mark) mark.replaceWith(card);
}

// --- Forms and buttons ---

$("#new-session-open").onclick = async () => {
  await refresh();
  resetClaudeField();
  $("#new-session-dialog").showModal();
};
$("#new-session-cancel").onclick = () => $("#new-session-dialog").close();
$("#new-session select[name=agent]").onchange = resetClaudeField;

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
    const { id } = await api("POST", "/api/sessions", { agent: s.agent, cwd: s.cwd, claude: s.claude, resume: s.claude_session_id });
    await refresh();
    select(id);
  } catch (err) {
    report(err);
  }
};

// --- Upgrade: the hub hands over to a new build of claude-hub ---

async function refreshVersion() {
  try {
    const v = await api("GET", "/api/version");
    const button = $("#upgrade");
    button.hidden = !v.upgrade_available;
    button.title = v.upgrade_available
      ? `The hub runs build ${v.build}. Start build ${v.upgrade_build} (${v.upgrade_from}) in its place; the sessions continue.`
      : "";
  } catch (err) {
    // The hub is restarting: the next call tells.
  }
}

$("#upgrade").onclick = async () => {
  const button = $("#upgrade");
  button.disabled = true;
  try {
    await api("POST", "/api/upgrade");
  } catch (err) {
    report(err);
  } finally {
    button.disabled = false;
    refreshVersion();
  }
};

refreshVersion();
setInterval(refreshVersion, 5000);

refresh().then(() => {
  const id = location.hash.slice(1);
  if (id && sessions.some((s) => s.id === id)) select(id);
});
setInterval(refresh, 2000);
