import { $, views, titles, getTimeZoneMode, setTimeZoneMode, updateTimeZoneUI } from "./js/dom.js";
import { apiFetch, getToken, setToken } from "./js/api.js";
import { state, registerAppHandlers } from "./js/state.js";
import { showLoginPage, showPasswordChangePage, showAppShell, initAuthEvents } from "./js/auth.js";
import { renderStatus, renderMetrics, renderAlerts, initOverviewEvents } from "./js/overview.js";
import { renderNodes, renderLogSources, fetchLogs, initNodesAndLogsEvents } from "./js/nodes_logs.js";
import { renderRegisteredModels, renderDeployments, initModelsAndDeploymentsEvents } from "./js/models_deployments.js";
import {
  renderServices,
  renderUnifiedUpstreams,
  renderAPIKeys,
  renderCurlSnippet,
  fetchUsageAnalytics,
  initServicesUpstreamsKeysEvents,
} from "./js/services_upstreams_keys.js";
import { renderModelSelect, initPlaygroundEvents } from "./js/playground.js";
import { fetchRequestLogs, initRequestLogsEvents } from "./js/request_logs.js";

let initialLoaded = false;
let lastUsageFetchAt = 0;
let pendingExtID = "";
const USAGE_POLL_INTERVAL_MS = 60_000;

function parseHashRoute() {
  const raw = (window.location.hash || "").replace(/^#\/?/, "").trim();
  if (!raw) return { view: "overview", extId: "" };
  if (raw.startsWith("ext/")) {
    const extId = decodeURIComponent(raw.slice(4));
    return { view: "ext", extId };
  }
  if (views.includes(raw) && raw !== "ext") {
    return { view: raw, extId: "" };
  }
  return { view: "overview", extId: "" };
}

function syncHash(view, extId = "") {
  const target = view === "ext" && extId ? `#/ext/${encodeURIComponent(extId)}` : `#/${view}`;
  if (window.location.hash !== target) {
    window.location.hash = target;
  }
}

function switchView(name, extTitle, extPath, extId = "", skipHash = false) {
  state.currentView = name;
  views.forEach((v) => {
    const pane = $("view-" + v);
    if (pane) pane.classList.toggle("hidden", v !== name);
  });
  document.querySelectorAll(".nav-item").forEach((btn) => {
    if (name === "ext") {
      btn.classList.toggle("active", btn.dataset.view === "ext" && btn.dataset.extId === extId);
    } else {
      btn.classList.toggle("active", btn.dataset.view === name);
    }
  });
  $("view-title").textContent = name === "ext" ? extTitle || "Extension" : titles[name] || name;
  if (!skipHash) {
    syncHash(name, extId);
  }
  if (name === "ext" && extPath) {
    if ($("ext-frame").getAttribute("src") !== extPath) {
      $("ext-frame").setAttribute("src", extPath);
    }
    return;
  }
  if (name === "logs") fetchLogs();
  if (name === "requests") fetchRequestLogs();
  if (initialLoaded) {
    refreshActiveView(name === "overview");
  }
}

function renderExtensions(exts) {
  const group = $("ext-nav-group");
  const nav = $("ext-nav");
  nav.innerHTML = "";
  if (!exts.length) {
    group.classList.add("hidden");
    return;
  }
  group.classList.remove("hidden");
  exts.forEach((ext) => {
    const btn = document.createElement("button");
    btn.className = "nav-item";
    btn.dataset.view = "ext";
    btn.dataset.extId = ext.id;
    btn.textContent = ext.title;
    btn.addEventListener("click", () => switchView("ext", ext.title, ext.entry_path, ext.id));
    nav.appendChild(btn);
    if (pendingExtID && ext.id === pendingExtID) {
      pendingExtID = "";
      switchView("ext", ext.title, ext.entry_path, ext.id, true);
    }
  });
}

async function fetchJSONChecked(path) {
  const res = await apiFetch(path);
  if (res.status === 401 || res.status === 403) {
    setToken("");
    showLoginPage();
    return null;
  }
  return res.json();
}

async function refreshAll(forceUsage = true) {
  const [status, nodesData, openAIModels, regModels, deps, svcs, keys, ups, exts, metrics, alerts] = await Promise.all([
    fetchJSONChecked("/api/v1/status"),
    fetchJSONChecked("/api/v1/nodes"),
    fetchJSONChecked("/v1/models"),
    fetchJSONChecked("/api/v1/models"),
    fetchJSONChecked("/api/v1/deployments"),
    fetchJSONChecked("/api/v1/services"),
    fetchJSONChecked("/api/v1/keys"),
    fetchJSONChecked("/api/v1/upstreams"),
    fetchJSONChecked("/api/v1/extensions"),
    fetchJSONChecked("/api/v1/metrics"),
    fetchJSONChecked("/api/v1/alerts"),
  ]);
  if (!status) return;

  state.nodes = nodesData?.nodes || [];
  state.deployments = deps?.deployments || [];
  state.services = svcs?.services || [];
  state.upstreams = ups?.items || (ups?.upstreams || []).map((u) => Object.assign({ kind: "cloud_api" }, u));
  state.keys = keys?.keys || [];
  state.alertsData = alerts || { alerts: [], counts: {} };

  renderStatus(status);
  renderNodes(state.nodes);
  renderLogSources(state.nodes);
  renderModelSelect(openAIModels?.data || []);
  renderRegisteredModels(regModels?.models || []);
  renderDeployments(state.deployments);
  renderServices(state.services);
  renderAPIKeys(state.keys);
  renderUnifiedUpstreams(state.upstreams);
  renderExtensions(exts?.extensions || []);
  renderMetrics(metrics || {});
  renderAlerts(state.alertsData);
  renderCurlSnippet(openAIModels?.data || []);
  initialLoaded = true;

  if (state.currentView === "overview" && (forceUsage || Date.now() - lastUsageFetchAt >= USAGE_POLL_INTERVAL_MS)) {
    lastUsageFetchAt = Date.now();
    fetchUsageAnalytics();
  }
  if (state.currentView === "requests") fetchRequestLogs();
}

// refreshActiveView 仅拉取当前页面所需接口，降低后台轮询开销。
async function refreshActiveView(forceUsage = false) {
  const view = state.currentView;
  if (view === "ext") return;
  if (!initialLoaded) {
    await refreshAll(true);
    return;
  }

  switch (view) {
    case "overview": {
      const [status, metrics, alerts] = await Promise.all([
        fetchJSONChecked("/api/v1/status"),
        fetchJSONChecked("/api/v1/metrics"),
        fetchJSONChecked("/api/v1/alerts"),
      ]);
      if (!status) return;
      state.alertsData = alerts || { alerts: [], counts: {} };
      renderStatus(status);
      renderMetrics(metrics || {});
      renderAlerts(state.alertsData);
      if (forceUsage || Date.now() - lastUsageFetchAt >= USAGE_POLL_INTERVAL_MS) {
        lastUsageFetchAt = Date.now();
        fetchUsageAnalytics();
      }
      break;
    }
    case "nodes": {
      const nodesData = await fetchJSONChecked("/api/v1/nodes");
      if (!nodesData) return;
      state.nodes = nodesData.nodes || [];
      renderNodes(state.nodes);
      renderLogSources(state.nodes);
      break;
    }
    case "models": {
      const regModels = await fetchJSONChecked("/api/v1/models");
      if (!regModels) return;
      renderRegisteredModels(regModels.models || []);
      break;
    }
    case "deployments": {
      const [deps, nodesData, regModels] = await Promise.all([
        fetchJSONChecked("/api/v1/deployments"),
        fetchJSONChecked("/api/v1/nodes"),
        fetchJSONChecked("/api/v1/models"),
      ]);
      if (!deps) return;
      state.deployments = deps.deployments || [];
      if (nodesData) state.nodes = nodesData.nodes || [];
      renderDeployments(state.deployments);
      if (regModels) renderRegisteredModels(regModels.models || []);
      break;
    }
    case "services": {
      const [svcs, deps, nodesData, ups] = await Promise.all([
        fetchJSONChecked("/api/v1/services"),
        fetchJSONChecked("/api/v1/deployments"),
        fetchJSONChecked("/api/v1/nodes"),
        fetchJSONChecked("/api/v1/upstreams"),
      ]);
      if (!svcs) return;
      state.services = svcs.services || [];
      if (deps) state.deployments = deps.deployments || [];
      if (nodesData) state.nodes = nodesData.nodes || [];
      if (ups) state.upstreams = ups.items || (ups.upstreams || []).map((u) => Object.assign({ kind: "cloud_api" }, u));
      renderServices(state.services);
      break;
    }
    case "upstreams": {
      const ups = await fetchJSONChecked("/api/v1/upstreams");
      if (!ups) return;
      state.upstreams = ups.items || (ups.upstreams || []).map((u) => Object.assign({ kind: "cloud_api" }, u));
      renderUnifiedUpstreams(state.upstreams);
      break;
    }
    case "keys": {
      const [keys, svcs, openAIModels] = await Promise.all([
        fetchJSONChecked("/api/v1/keys"),
        fetchJSONChecked("/api/v1/services"),
        fetchJSONChecked("/v1/models"),
      ]);
      if (!keys) return;
      state.keys = keys.keys || [];
      if (svcs) state.services = svcs.services || [];
      renderAPIKeys(state.keys);
      if (openAIModels) renderCurlSnippet(openAIModels.data || []);
      break;
    }
    case "playground": {
      const openAIModels = await fetchJSONChecked("/v1/models");
      if (!openAIModels) return;
      renderModelSelect(openAIModels.data || []);
      break;
    }
    case "requests": {
      fetchRequestLogs();
      break;
    }
    case "logs": {
      const nodesData = await fetchJSONChecked("/api/v1/nodes");
      if (nodesData) {
        state.nodes = nodesData.nodes || [];
        renderLogSources(state.nodes);
      }
      break;
    }
  }
}

async function checkAuthAndRefresh(full = true) {
  try {
    const res = await apiFetch("/api/v1/auth/status");
    const auth = await res.json();
    const authBadge = $("auth-badge");
    if (authBadge) {
      // 仅在开发免密模式下显示提醒；正常已登录态不重复展示无意义的 "Auth: Verified"
      authBadge.classList.toggle("hidden", Boolean(auth.auth_enabled));
    }
    const userBadge = $("user-badge");
    if (userBadge) {
      if (auth.username) {
        userBadge.textContent = auth.username;
        userBadge.classList.remove("hidden");
      } else {
        userBadge.classList.add("hidden");
      }
    }
    $("logout-btn").classList.toggle("hidden", !getToken());

    if (auth.auth_enabled && !auth.authenticated) {
      showLoginPage(auth);
      return;
    }
    if (auth.must_change_password) {
      showPasswordChangePage(auth);
      return;
    }
    showAppShell();
    if (full || !initialLoaded) {
      await refreshAll(true);
    } else {
      await refreshActiveView(false);
    }
  } catch (err) {
    showAppShell();
    $("action-output").textContent = "Failed to connect Hub: " + err.message;
  }
}

registerAppHandlers({
  refreshAll: () => refreshAll(true),
  checkAuthAndRefresh: () => checkAuthAndRefresh(true),
  switchView,
});

document.querySelectorAll(".nav-item[data-view]").forEach((btn) => {
  btn.addEventListener("click", () => switchView(btn.dataset.view));
});

// Global modal UX: press Esc or click backdrop to close any open modal dialog.
document.addEventListener("keydown", (e) => {
  if (e.key === "Escape") {
    document.querySelectorAll(".dialog-backdrop:not(.hidden)").forEach((el) => el.classList.add("hidden"));
  }
});
document.querySelectorAll(".dialog-backdrop").forEach((backdrop) => {
  backdrop.addEventListener("click", (e) => {
    if (e.target === backdrop) backdrop.classList.add("hidden");
  });
});

initAuthEvents();
initOverviewEvents();
initNodesAndLogsEvents();
initModelsAndDeploymentsEvents();
initServicesUpstreamsKeysEvents();
initPlaygroundEvents();
initRequestLogsEvents();

updateTimeZoneUI();
const tzToggleBtn = $("tz-toggle-btn");
if (tzToggleBtn) {
  tzToggleBtn.addEventListener("click", () => {
    const next = getTimeZoneMode() === "utc" ? "local" : "utc";
    setTimeZoneMode(next);
    updateTimeZoneUI();
    renderAlerts(state.alertsData || { alerts: [], counts: {} });
    renderAPIKeys(state.keys || []);
    if (state.currentView === "requests") fetchRequestLogs();
    if (state.currentView === "logs") fetchLogs();
  });
}

// 根据 URL hash 恢复当前页面，并支持浏览器前进/后退切换菜单。
function applyHashRoute() {
  const { view, extId } = parseHashRoute();
  if (view === "ext" && extId) {
    const btn = document.querySelector(`.nav-item[data-view="ext"][data-ext-id="${CSS.escape(extId)}"]`);
    if (btn) {
      btn.click();
    } else {
      pendingExtID = extId;
    }
    return;
  }
  if (view !== state.currentView || !window.location.hash) {
    switchView(view, "", "", "", false);
  }
}

window.addEventListener("hashchange", applyHashRoute);
applyHashRoute();

checkAuthAndRefresh(true);

// 标签页隐藏时自动暂停轮询，切回标签页时立即刷新一次。
document.addEventListener("visibilitychange", () => {
  const loginPage = $("login-page");
  if (!document.hidden && state.currentView !== "ext" && (!loginPage || loginPage.classList.contains("hidden"))) {
    refreshActiveView(false);
  }
});

setInterval(() => {
  const loginPage = $("login-page");
  if (!document.hidden && state.currentView !== "ext" && (!loginPage || loginPage.classList.contains("hidden"))) {
    refreshActiveView(false);
  }
}, 5000);
