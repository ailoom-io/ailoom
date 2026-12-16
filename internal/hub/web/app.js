import { $, views, titles } from "./js/dom.js";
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

function switchView(name, extTitle, extPath) {
  state.currentView = name;
  views.forEach((v) => {
    const pane = $("view-" + v);
    if (pane) pane.classList.toggle("hidden", v !== name);
  });
  document.querySelectorAll(".nav-item").forEach((btn) => {
    btn.classList.toggle("active", btn.dataset.view === name);
  });
  $("view-title").textContent = name === "ext" ? extTitle || "Extension" : titles[name] || name;
  if (name === "ext" && extPath) {
    if ($("ext-frame").getAttribute("src") !== extPath) {
      $("ext-frame").setAttribute("src", extPath);
    }
  }
  if (name === "overview") fetchUsageAnalytics();
  if (name === "logs") fetchLogs();
  if (name === "requests") fetchRequestLogs();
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
    btn.textContent = ext.title;
    btn.addEventListener("click", () => switchView("ext", ext.title, ext.entry_path));
    nav.appendChild(btn);
  });
}

async function refreshAll() {
  const [statusR, nodesR, modelsR, regMdlR, depR, svcR, keysR, upR, extR, metricsR, alertsR] = await Promise.all([
    apiFetch("/api/v1/status"),
    apiFetch("/api/v1/nodes"),
    apiFetch("/v1/models"),
    apiFetch("/api/v1/models"),
    apiFetch("/api/v1/deployments"),
    apiFetch("/api/v1/services"),
    apiFetch("/api/v1/keys"),
    apiFetch("/api/v1/upstreams"),
    apiFetch("/api/v1/extensions"),
    apiFetch("/api/v1/metrics"),
    apiFetch("/api/v1/alerts"),
  ]);
  if (statusR.status === 401 || statusR.status === 403) {
    setToken("");
    showLoginPage();
    return;
  }

  const [status, nodesData, openAIModels, regModels, deps, svcs, keys, ups, exts, metrics, alerts] = await Promise.all([
    statusR.json(),
    nodesR.json(),
    modelsR.json(),
    regMdlR.json(),
    depR.json(),
    svcR.json(),
    keysR.json(),
    upR.json(),
    extR.json(),
    metricsR.json(),
    alertsR.json(),
  ]);

  state.nodes = nodesData.nodes || [];
  state.deployments = deps.deployments || [];
  state.services = svcs.services || [];
  state.upstreams = ups.items || (ups.upstreams || []).map((u) => Object.assign({ kind: "cloud_api" }, u));
  state.keys = keys.keys || [];
  state.alertsData = alerts || { alerts: [], counts: {} };

  renderStatus(status);
  renderNodes(state.nodes);
  renderLogSources(state.nodes);
  renderModelSelect(openAIModels.data || []);
  renderRegisteredModels(regModels.models || []);
  renderDeployments(state.deployments);
  renderServices(state.services);
  renderAPIKeys(state.keys);
  renderUnifiedUpstreams(state.upstreams);
  renderExtensions(exts.extensions || []);
  renderMetrics(metrics);
  renderAlerts(state.alertsData);
  renderCurlSnippet(openAIModels.data || []);
  if (state.currentView === "overview") fetchUsageAnalytics();
  if (state.currentView === "requests") fetchRequestLogs();
}

async function checkAuthAndRefresh() {
  try {
    const res = await apiFetch("/api/v1/auth/status");
    const auth = await res.json();
    $("auth-badge").textContent = auth.auth_enabled
      ? auth.authenticated
        ? "Auth: Verified"
        : "Auth: Required"
      : "Auth: Open (Dev)";
    $("auth-badge").className = "badge " + (auth.authenticated ? "badge-green" : "badge-amber");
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
    await refreshAll();
  } catch (err) {
    showAppShell();
    $("action-output").textContent = "Failed to connect Hub: " + err.message;
  }
}

registerAppHandlers({ refreshAll, checkAuthAndRefresh, switchView });

document.querySelectorAll(".nav-item[data-view]").forEach((btn) => {
  btn.addEventListener("click", () => switchView(btn.dataset.view));
});
$("refresh-btn").addEventListener("click", checkAuthAndRefresh);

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

checkAuthAndRefresh();
setInterval(() => {
  const loginPage = $("login-page");
  if (state.currentView !== "ext" && (!loginPage || loginPage.classList.contains("hidden"))) {
    checkAuthAndRefresh();
  }
}, 5000);
