"use strict";

const $ = id => document.getElementById(id);
const prefix = "/v1/workspace-sessions";
const tokenKey = "nightshift-browser-bearer";
const pending = new Map();
const labels = {
  starting: "Starting", ready: "Ready", stopping: "Stopping", stopped: "Stopped", failed: "Failed",
};
let bearer = sessionStorage.getItem(tokenKey) || "";
let sessions = [];
let selected = readRoute();
let frameID = "";
let chosen = null;
let menuID = "";
let editing = null;
let timer;
let running = false;
let epoch = 0;
let blocked = "";

function readRoute() {
  return /^\/workspace\/(workspace-[a-f0-9]{24})$/.exec(location.pathname)?.[1] || "";
}

function path(id) {
  return id ? "/workspace/" + id : "/";
}

function notice(text, error = false) {
  clearTimeout(timer);
  $("notice").textContent = text;
  $("notice").classList.toggle("error", error);
  $("notice").hidden = !text;
  if (text && !error) timer = setTimeout(() => notice(""), 3500);
}

async function api(method, relative = "", body) {
  const headers = { Authorization: "Bearer " + bearer };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const response = await fetch(prefix + relative, {
    method, headers, cache: "no-store",
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (!response.ok) {
    const problem = await response.json().catch(() => ({}));
    throw Object.assign(new Error(problem.detail || response.statusText), { status: response.status });
  }
  return response.status === 204 ? null : response.json();
}

function disconnect(message = "") {
  epoch++;
  bearer = "";
  sessionStorage.removeItem(tokenKey);
  sessions = [];
  clearFrame();
  render();
  notice(message, !!message);
}

function clearFrame() {
  frameID = "";
  $("t3").hidden = true;
  $("t3").removeAttribute("src");
}

function navigate(id, push = true) {
  if (push) history.pushState(null, "", path(id));
  selected = id;
  menuID = "";
  blocked = "";
  epoch++;
  clearFrame();
  render();
  void refresh();
}

function element(tag, content, className) {
  const node = document.createElement(tag);
  if (content) node.textContent = content;
  if (className) node.className = className;
  return node;
}

function action(name, fn) {
  const button = element("button", name);
  button.type = "button";
  button.addEventListener("click", fn);
  return button;
}

function renderSidebar() {
  const list = $("session-list");
  list.replaceChildren();
  if (bearer && sessions.length === 0) list.append(element("p", "No sessions yet", "empty"));
  for (const item of sessions) {
    const row = element("div", "", "row" + (item.id === selected ? " selected" : ""));
    const link = element("a");
    link.href = path(item.id);
    link.append(element("strong", item.spec.name), element("span", labels[item.status] || item.status, "status " + item.status));
    if (item.id === selected) link.setAttribute("aria-current", "page");
    link.addEventListener("click", event => {
      if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
      event.preventDefault();
      navigate(item.id);
    });
    const more = action("⋯", () => {
      menuID = menuID === item.id ? "" : item.id;
      renderSidebar();
      if (menuID) list.querySelector(".menu button")?.focus();
    });
    more.className = "more";
    more.setAttribute("aria-label", "Actions for " + item.spec.name);
    more.setAttribute("aria-expanded", String(menuID === item.id));
    row.append(link, more);
    if (menuID === item.id) row.append(sessionMenu(item));
    list.append(row);
  }
}

function sessionMenu(item) {
  const menu = element("div", "", "menu");
  menu.append(
    action("Rename", () => openEditor("rename", item)),
    action("Copy link", async () => {
      try {
        await navigator.clipboard.writeText(new URL(path(item.id), location.origin).href);
        notice("Session link copied");
      } catch {
        notice("Copy the session URL from your address bar.", true);
      }
      menuID = "";
      renderSidebar();
    }),
    action(item.status === "stopped" ? "Reopen" : "Stop", () => {
      void lifecycle(item.id, item.status === "stopped" ? "reopen" : "stop");
    }),
  );
  return menu;
}

function render() {
  $("login").hidden = !!bearer;
  $("home").hidden = !bearer || !!selected;
  $("workspace").hidden = !bearer || !selected;
  $("disconnect").hidden = !bearer;
  $("new-session").disabled = !bearer;
  renderSidebar();
  chosen = sessions.find(item => item.id === selected);
  if (!bearer || !selected) return;
  $("workspace-name").textContent = chosen?.spec.name || "Workspace session";
  const spec = chosen?.spec;
  const resources = chosen?.resources;
  $("workspace-info").textContent = spec ? [spec.repo, spec.ref || "Default ref", spec.size, resources.cpu + " CPU", resources.memory, labels[chosen.status]].join(" · ") : "";
  const ready = chosen?.status === "ready";
  $("add-agent").hidden = !ready;
  $("reconnect").hidden = !ready;
  $("workspace-state").hidden = ready && frameID === selected;
  $("t3").hidden = frameID !== selected || !ready;
  const state = chosen?.status;
  $("state-title").textContent = labels[state] || "Session unavailable";
  $("state-message").textContent = {
    starting: "Provisioning a sandbox and preparing the repository.",
    stopping: "Stopping the sandbox. The workspace will be kept.",
    stopped: "Your workspace and threads are on disk. Reopen to continue.",
    failed: "The sandbox could not start. Stop and reopen it to retry.",
    ready: blocked === selected ? "Could not attach. Use Reconnect to try again." : "Opening T3 Code…",
  }[state] || "The session is not in this server’s workspace list.";
  $("state-action").hidden = state !== "stopped";
  $("state-action").textContent = "Reopen session";
}

function renderSizes(sizes) {
  const select = $("sizes");
  if (Array.from(select.options).map(option => option.value).join() === sizes.map(size => size.name).join()) return;
  select.replaceChildren(...sizes.map(size => new Option(size.name + " · " + size.cpu + " CPU / " + size.memory, size.name)));
}

async function refresh() {
  if (!bearer || running) return;
  running = true;
  const auth = bearer;
  try {
    const data = await api("GET");
    if (bearer !== auth) return;
    sessions = data.sessions;
    renderSizes(data.sizes);
    if (!menuID && !$("editor").open) render();
    for (const item of sessions) {
      if (item.status === "ready" && pending.has(item.id)) await startInitialThread(item.id);
      if (bearer !== auth) return;
    }
    const active = sessions.find(item => item.id === selected);
    if (active?.status === "ready" && !pending.has(selected) && frameID !== selected && blocked !== selected) {
      await openWorkspace(selected, epoch);
    }
  } catch (err) {
    if (bearer !== auth) return;
    if (err.status === 401) disconnect("The API bearer was rejected.");
    else notice(err.message, true);
  } finally {
    running = false;
  }
}

async function startInitialThread(id) {
  const auth = bearer;
  const prompt = pending.get(id);
  pending.delete(id);
  try {
    await api("POST", "/" + id + "/threads", { prompt });
  } catch (err) {
    if (bearer !== auth) return;
    if (err.status === 503) pending.set(id, prompt);
    else notice("Could not start the initial thread: " + err.message, true);
  }
}

async function openWorkspace(id, generation) {
  try {
    const { url } = await api("POST", "/" + id + "/attach");
    if (epoch !== generation) return;
    const target = new URL(url);
    if (target.protocol !== location.protocol || target.host !== id + "." + location.host ||
        target.pathname !== "/_nightshift/attach") throw new Error("Unexpected workspace origin");
    $("t3").src = target.href;
    frameID = id;
  } catch (err) {
    if (epoch !== generation) return;
    blocked = id;
    notice(err.message, true);
  }
  render();
}

async function lifecycle(id, op) {
  menuID = "";
  renderSidebar();
  try {
    await api("POST", "/" + id + "/" + op);
    if (id === selected) {
      epoch++;
      blocked = "";
      clearFrame();
    }
    await refresh();
  } catch (err) {
    notice(err.message, true);
  }
}

function openEditor(mode, item) {
  menuID = "";
  renderSidebar();
  editing = { mode, id: item.id };
  $("editor-title").textContent = mode === "rename" ? "Rename session" : "Add an agent";
  $("editor-submit").textContent = mode === "rename" ? "Save" : "Start agent";
  $("rename-field").hidden = mode !== "rename";
  $("agent-field").hidden = mode !== "agent";
  $("rename-value").value = item.spec.name;
  $("agent-value").value = "";
  $("editor").showModal();
  $(mode === "rename" ? "rename-value" : "agent-value").focus();
}

$("create").addEventListener("submit", async event => {
  event.preventDefault();
  const form = event.currentTarget;
  const { prompt, ...spec } = Object.fromEntries(new FormData(form));
  if (!prompt.trim()) return;
  spec.name = Array.from(prompt.trim().split("\n")[0]).slice(0, 30).join("");
  $("create-submit").disabled = true;
  try {
    const item = await api("POST", "", spec);
    pending.set(item.id, prompt);
    form.reset();
    sessions = [item, ...sessions];
    notice("");
    navigate(item.id);
  } catch (err) {
    notice(err.message, true);
  } finally {
    $("create-submit").disabled = false;
  }
});

$("editor-form").addEventListener("submit", async event => {
  event.preventDefault();
  if (!editing) return;
  const { id, mode } = editing;
  $("editor-submit").disabled = true;
  try {
    if (mode === "rename") await api("PATCH", "/" + id, { name: $("rename-value").value });
    else {
      await api("POST", "/" + id + "/threads", { prompt: $("agent-value").value });
      notice("Agent thread started");
    }
    $("editor").close();
    await refresh();
  } catch (err) {
    notice(err.message, true);
  } finally {
    $("editor-submit").disabled = false;
  }
});

$("login-form").addEventListener("submit", event => {
  event.preventDefault();
  bearer = $("bearer").value.trim();
  $("bearer").value = "";
  sessionStorage.setItem(tokenKey, bearer);
  notice("");
  void refresh();
});
$("home-link").addEventListener("click", event => { event.preventDefault(); navigate(""); });
$("new-session").addEventListener("click", () => { navigate(""); $("prompt").focus(); });
$("disconnect").addEventListener("click", () => disconnect());
$("cancel-editor").addEventListener("click", () => $("editor").close());
$("state-action").addEventListener("click", () => { if (chosen) void lifecycle(chosen.id, "reopen"); });
$("add-agent").addEventListener("click", () => { if (chosen) openEditor("agent", chosen); });
$("reconnect").addEventListener("click", () => {
  blocked = "";
  epoch++;
  clearFrame();
  render();
  void refresh();
});
window.addEventListener("popstate", () => navigate(readRoute(), false));
document.addEventListener("keydown", event => {
  if (event.key === "Escape" && menuID) { menuID = ""; renderSidebar(); }
});
render();
void refresh();
setInterval(() => { void refresh(); }, 2500);
