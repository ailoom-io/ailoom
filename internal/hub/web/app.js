(() => {
  const $ = (id) => document.getElementById(id);
  const views = ["overview", "nodes", "models", "deployments", "services", "upstreams", "keys", "playground", "logs", "ext"];
  const titles = {
    overview: "Overview",
    nodes: "Compute Nodes & Actions",
    models: "Model Registry",
    deployments: "Service Deployments",
    services: "Unified Services",
    upstreams: "External Upstreams",
    keys: "API Keys & Unified Gateway",
    playground: "Live Inference Playground",
    logs: "Hub & Agent Runtime Logs",
  };

  const formatEngines = {
    gguf: ["llama_cpp", "ollama", "lmstudio"],
    safetensors: ["vllm", "triton", "custom"],
    onnx: ["triton", "custom"],
    ollama: ["ollama"],
    custom: ["vllm", "llama_cpp", "ollama", "lmstudio", "triton", "custom"],
  };

  let currentView = "overview";
  let currentAbort = null;
  let cachedNodes = [];
  let cachedModels = [];
  let cachedDeployments = [];
  let cachedServices = [];
  let cachedUpstreams = [];
  let cachedEndpoints = [];
  let cachedKeys = [];
  let cachedAlertsData = { alerts: [], counts: {} };
  let activeLoginTab = "admin";
  let activeModelTab = "url";
  let editingServiceID = "";
  let editingEndpointID = "";

  const PAGE_SIZE = 10;
  const pageState = {
    nodes: 1,
    models: 1,
    deployments: 1,
    services: 1,
    upstreams: 1,
    keys: 1,
    alerts: 1,
  };

  function slicePage(listKey, items, pagerId, onChange, pageSize = PAGE_SIZE) {
    const total = items.length;
    const pager = $(pagerId);
    if (total === 0) {
      if (pager) pager.innerHTML = "";
      return [];
    }
    const totalPages = Math.max(1, Math.ceil(total / pageSize));
    if (pageState[listKey] > totalPages) pageState[listKey] = totalPages;
    if (pageState[listKey] < 1) pageState[listKey] = 1;
    const page = pageState[listKey];
    const start = (page - 1) * pageSize;
    const end = Math.min(start + pageSize, total);

    if (pager) {
      pager.innerHTML = "";
      if (total > pageSize) {
        const info = document.createElement("span");
        info.textContent = `Showing ${start + 1}–${end} of ${total}`;
        const btns = document.createElement("div");
        btns.className = "pager-btns";
        const prev = document.createElement("button");
        prev.className = "btn btn-secondary btn-xs";
        prev.textContent = "Prev";
        prev.disabled = page <= 1;
        prev.addEventListener("click", () => { pageState[listKey] = page - 1; onChange(); });
        const cur = document.createElement("span");
        cur.textContent = `${page} / ${totalPages}`;
        const next = document.createElement("button");
        next.className = "btn btn-secondary btn-xs";
        next.textContent = "Next";
        next.disabled = page >= totalPages;
        next.addEventListener("click", () => { pageState[listKey] = page + 1; onChange(); });
        btns.appendChild(prev);
        btns.appendChild(cur);
        btns.appendChild(next);
        pager.appendChild(info);
        pager.appendChild(btns);
      }
    }
    return items.slice(start, end);
  }

  function setLoginTab(tab) {
    activeLoginTab = tab === "key" ? "key" : "admin";
    document.querySelectorAll(".login-tab").forEach((btn) => {
      const active = btn.dataset.authTab === activeLoginTab;
      btn.classList.toggle("active", active);
      btn.setAttribute("aria-selected", active ? "true" : "false");
    });
    $("login-pane-admin").classList.toggle("hidden", activeLoginTab !== "admin");
    $("login-pane-key").classList.toggle("hidden", activeLoginTab !== "key");
    $("login-err").textContent = "";
    const target = activeLoginTab === "key" ? $("login-key") : $("login-user");
    if (target && !$("login-page").classList.contains("hidden")) {
      target.focus();
    }
  }

  function showLoginPage(auth) {
    $("app-shell").classList.add("hidden");
    $("login-page").classList.remove("hidden");
    $("password-change-box").classList.add("hidden");
    $("login-auth-box").classList.remove("hidden");
    if (auth && auth.security_mode) {
      $("login-security-badge").textContent = auth.security_mode.toUpperCase();
    }
    if (auth && auth.admin_login === false) {
      setLoginTab("key");
    } else {
      setLoginTab(activeLoginTab);
    }
  }

  function showPasswordChangePage(auth) {
    $("app-shell").classList.add("hidden");
    $("login-page").classList.remove("hidden");
    $("login-auth-box").classList.add("hidden");
    $("password-change-box").classList.remove("hidden");
    $("pw-err").textContent = "";
    if (auth && auth.security_mode) {
      $("login-security-badge").textContent = auth.security_mode.toUpperCase();
    }
    $("pw-current").focus();
  }

  function showAppShell() {
    $("login-page").classList.add("hidden");
    $("app-shell").classList.remove("hidden");
  }

  function getToken() {
    return sessionStorage.getItem("ailoom_token") || "";
  }

  function setToken(t) {
    if (t) sessionStorage.setItem("ailoom_token", t);
    else sessionStorage.removeItem("ailoom_token");
  }

  function apiFetch(url, opts = {}) {
    const headers = Object.assign({}, opts.headers || {});
    const tok = getToken();
    if (tok) headers["Authorization"] = "Bearer " + tok;
    opts.headers = headers;
    return fetch(url, opts);
  }

  function switchView(name, extTitle, extPath) {
    currentView = name;
    views.forEach((v) => {
      const pane = $("view-" + v);
      if (pane) pane.classList.toggle("hidden", v !== name);
    });
    document.querySelectorAll(".nav-item").forEach((btn) => {
      btn.classList.toggle("active", btn.dataset.view === name);
    });
    $("view-title").textContent = name === "ext" ? (extTitle || "Extension") : (titles[name] || name);
    if (name === "ext" && extPath) {
      if ($("ext-frame").getAttribute("src") !== extPath) {
        $("ext-frame").setAttribute("src", extPath);
      }
    }
    if (name === "logs") fetchLogs();
  }

  document.querySelectorAll(".nav-item[data-view]").forEach((btn) => {
    btn.addEventListener("click", () => switchView(btn.dataset.view));
  });

  async function checkAuthAndRefresh() {
    try {
      const res = await apiFetch("/api/v1/auth/status");
      const auth = await res.json();
      $("auth-badge").textContent = auth.auth_enabled
        ? (auth.authenticated ? "Auth: Verified" : "Auth: Required")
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

  async function refreshAll() {
    const [statusR, nodesR, modelsR, regMdlR, depR, svcR, keysR, upR, epsR, extR, metricsR, alertsR] = await Promise.all([
      apiFetch("/api/v1/status"),
      apiFetch("/api/v1/nodes"),
      apiFetch("/v1/models"),
      apiFetch("/api/v1/models"),
      apiFetch("/api/v1/deployments"),
      apiFetch("/api/v1/services"),
      apiFetch("/api/v1/keys"),
      apiFetch("/api/v1/upstreams"),
      apiFetch("/api/v1/endpoints"),
      apiFetch("/api/v1/extensions"),
      apiFetch("/api/v1/metrics"),
      apiFetch("/api/v1/alerts"),
    ]);
    if (statusR.status === 401) {
      setToken("");
      showLoginPage();
      return;
    }

    const status = await statusR.json();
    const nodesData = await nodesR.json();
    const openAIModels = await modelsR.json();
    const regModels = await regMdlR.json();
    const deps = await depR.json();
    const svcs = await svcR.json();
    const keys = await keysR.json();
    const ups = await upR.json();
    const eps = await epsR.json();
    const exts = await extR.json();
    const metrics = await metricsR.json();
    const alerts = await alertsR.json();

    cachedNodes = nodesData.nodes || [];
    cachedDeployments = deps.deployments || [];
    cachedServices = svcs.services || [];
    cachedUpstreams = ups.upstreams || [];
    cachedEndpoints = eps.endpoints || [];
    cachedKeys = keys.keys || [];
    cachedAlertsData = alerts || { alerts: [], counts: {} };
    renderStatus(status);
    renderNodes(cachedNodes);
    renderLogSources(cachedNodes);
    renderModelSelect(openAIModels.data || []);
    renderRegisteredModels(regModels.models || []);
    renderDeployments(cachedDeployments);
    renderServices(cachedServices);
    renderAPIKeys(cachedKeys);
    renderUnifiedUpstreams(cachedUpstreams, cachedEndpoints);
    renderExtensions(exts.extensions || []);
    renderMetrics(metrics);
    renderAlerts(cachedAlertsData);
    renderCurlSnippet(cachedKeys, openAIModels.data || []);
  }

  function renderStatus(s) {
    $("version-badge").textContent = "v" + (s.version || "dev");
    const sec = s.security_protocol || "unknown";
    $("security-badge").textContent = "Security: " + sec;
    $("security-badge").className = "badge " + (sec === "tls" ? "badge-green" : "badge-amber");

    $("stat-nodes").textContent = String(s.online_nodes ?? 0);
    $("stat-models").textContent = String(s.available_models ?? 0);
    $("stat-deployments").textContent = String(s.deployments_count ?? 0);
    $("stat-gpus").textContent = String(s.total_accelerators ?? 0);
    $("stat-grpc").textContent = s.grpc_addr || "--";
    $("stat-upstreams").textContent = String(s.upstreams_count ?? 0);
    $("stat-reg-models").textContent = String(s.registered_models ?? 0);
    $("stat-endpoints").textContent = `${s.endpoints_online ?? 0} / ${s.endpoints_count ?? 0}`;
    $("unified-endpoint").textContent = window.location.origin + "/v1/chat/completions";
  }

  function renderNodes(nodes) {
    const box = $("nodes-container");
    box.innerHTML = "";
    if (!nodes.length) {
      const empty = document.createElement("div");
      empty.className = "empty-state";
      empty.textContent = "No compute nodes connected yet. Start ailoom-agent to connect.";
      box.appendChild(empty);
      if ($("nodes-pager")) $("nodes-pager").innerHTML = "";
      return;
    }
    slicePage("nodes", nodes, "nodes-pager", () => renderNodes(cachedNodes), 8).forEach((node) => {
      const card = document.createElement("div");
      card.className = "node-card";

      const top = document.createElement("div");
      top.className = "node-top";
      const idEl = document.createElement("span");
      idEl.className = "node-id";
      idEl.textContent = node.node_id;

      const badges = document.createElement("div");
      badges.className = "badge-row";
      const addBadge = (text, cls) => {
        const b = document.createElement("span");
        b.className = "badge " + cls;
        b.textContent = text;
        badges.appendChild(b);
      };
      addBadge("online", "badge-green");
      addBadge(node.inference_ready ? "inference ready" : "control only", node.inference_ready ? "badge-blue" : "badge-amber");
      addBadge("role:" + (node.role || "edge"), node.role === "cloud" ? "badge-blue" : "badge-neutral");
      if (node.capabilities && node.capabilities.length) {
        addBadge("caps:" + node.capabilities.join(","), "badge-neutral");
      }
      if (node.gpu_allow && node.gpu_allow.length) {
        addBadge("gpu pool:" + node.gpu_allow.join(","), "badge-neutral");
      }
      if (node.active_inferences > 0) {
        addBadge("inflight:" + node.active_inferences, "badge-neutral");
      }
      if (node.labels) {
        Object.entries(node.labels).forEach(([k, v]) => addBadge(`${k}=${v}`, "badge-neutral"));
      }
      top.appendChild(idEl);
      top.appendChild(badges);
      card.appendChild(top);

      if (node.gpus && node.gpus.length) {
        const gSec = document.createElement("div");
        const t = document.createElement("div");
        t.className = "sub-section-title";
        t.textContent = "Accelerators";
        gSec.appendChild(t);
        node.gpus.forEach((g) => {
          const item = document.createElement("div");
          item.className = "gpu-item";
          const pct = g.vram_total_mb > 0 ? Math.min(100, Math.round((g.vram_used_mb / g.vram_total_mb) * 100)) : 0;
          item.textContent = `#${g.index} ${g.name} · VRAM ${g.vram_used_mb}/${g.vram_total_mb} MB (${pct}%) · Util ${g.utilization_percent.toFixed(0)}% · ${g.temperature_c.toFixed(0)}C`;
          const track = document.createElement("div");
          track.className = "progress-track";
          const fill = document.createElement("div");
          fill.className = "progress-fill";
          fill.style.width = pct + "%";
          track.appendChild(fill);
          item.appendChild(track);
          gSec.appendChild(item);
        });
        card.appendChild(gSec);
      }

      if (node.models && node.models.length) {
        const iSec = document.createElement("div");
        const t = document.createElement("div");
        t.className = "sub-section-title";
        t.textContent = "Inference Instances";
        iSec.appendChild(t);
        node.models.forEach((m) => {
          const item = document.createElement("div");
          item.className = "gpu-item";
          const models = (m.models && m.models.length ? m.models : [m.model_id]).join(", ");
          const status = m.status || "ready";
          const inst = m.instance_id || `${node.node_id}/${m.model_id}`;
          const head = document.createElement("div");
          head.className = "badge-row";
          const idBadge = document.createElement("span");
          idBadge.className = "badge badge-neutral";
          idBadge.textContent = inst;
          const stBadge = document.createElement("span");
          stBadge.className = "badge " + (status === "ready" ? "badge-green" : "badge-amber");
          stBadge.textContent = status;
          head.appendChild(idBadge);
          head.appendChild(stBadge);
          item.appendChild(head);
          const meta = document.createElement("div");
          meta.textContent = `engine:${m.engine || m.backend || "custom"} · protocol:${m.protocol || "openai_http"} · models:${models} · concurrency:${m.max_concurrency || "-"}`;
          item.appendChild(meta);
          iSec.appendChild(item);
        });
        card.appendChild(iSec);
      }

      if (node.actions && node.actions.length) {
        const aSec = document.createElement("div");
        const t = document.createElement("div");
        t.className = "sub-section-title";
        t.textContent = "Whitelisted Actions";
        aSec.appendChild(t);
        const chips = document.createElement("div");
        chips.className = "action-chips";
        node.actions.forEach((act) => {
          const btn = document.createElement("button");
          btn.className = "btn btn-secondary";
          btn.textContent = "Run: " + act.name;
          btn.addEventListener("click", () => invokeAction(node.node_id, act));
          chips.appendChild(btn);
        });
        aSec.appendChild(chips);
        card.appendChild(aSec);
      }

      const logBtn = document.createElement("button");
      logBtn.className = "btn btn-ghost";
      logBtn.textContent = "Inspect Agent Logs →";
      logBtn.addEventListener("click", () => {
        $("log-source-select").value = "node:" + node.node_id;
        switchView("logs");
      });
      card.appendChild(logBtn);
      box.appendChild(card);
    });
  }

  function formatBytes(n) {
    if (!n || n <= 0) return "";
    const units = ["B", "KB", "MB", "GB", "TB"];
    let val = n;
    let i = 0;
    while (val >= 1024 && i < units.length - 1) { val /= 1024; i++; }
    return `${val.toFixed(i === 0 ? 0 : 1)} ${units[i]}`;
  }

  function renderRegisteredModels(models) {
    cachedModels = models || [];
    const box = $("models-list");
    box.innerHTML = "";
    // 同步更新部署弹框的已注册模型下拉选项
    const sel = $("dep-model-select");
    if (sel) {
      const prev = sel.value;
      sel.innerHTML = '<option value="">-- Custom Model ID --</option>';
      cachedModels.forEach((m) => {
        const opt = document.createElement("option");
        opt.value = m.name;
        opt.textContent = `${m.name} (${m.version} · ${m.format || "custom"})`;
        sel.appendChild(opt);
      });
      sel.value = prev;
    }
    if (!cachedModels.length) {
      box.innerHTML = '<div class="empty-state">No registered models yet. Click "+ Register Model" to upload or link a model.</div>';
      if ($("models-pager")) $("models-pager").innerHTML = "";
      return;
    }
    slicePage("models", cachedModels, "models-pager", () => renderRegisteredModels(cachedModels)).forEach((m) => {
      const row = document.createElement("div");
      row.className = "item-row";
      const left = document.createElement("div");
      const titleRow = document.createElement("div");
      titleRow.className = "badge-row";
      const title = document.createElement("strong");
      title.textContent = `${m.name} (${m.version})`;
      titleRow.appendChild(title);
      titleRow.appendChild(badge(m.format || "custom", "badge-blue"));
      if (m.source_type) titleRow.appendChild(badge(m.source_type, "badge-neutral"));
      if (m.size_bytes) titleRow.appendChild(badge(formatBytes(m.size_bytes), "badge-neutral"));

      const meta = document.createElement("div");
      meta.className = "item-meta";
      const parts = [
        `id=${m.id}`,
        m.sha256 ? `sha256=${m.sha256.slice(0, 12)}...` : "",
        m.source_url ? m.source_url : "",
        m.description ? m.description : "",
      ].filter(Boolean);
      meta.textContent = parts.join(" · ");
      left.appendChild(titleRow);
      left.appendChild(meta);

      const actions = document.createElement("div");
      actions.className = "action-row";
      const depBtn = document.createElement("button");
      depBtn.className = "btn btn-secondary";
      depBtn.textContent = "Deploy";
      depBtn.addEventListener("click", () => openDeployModal(m));
      actions.appendChild(depBtn);

      const del = document.createElement("button");
      del.className = "btn btn-danger";
      del.textContent = "Delete";
      del.addEventListener("click", async () => {
        await apiFetch(`/api/v1/models?id=${encodeURIComponent(m.id)}`, { method: "DELETE" });
        refreshAll();
      });
      actions.appendChild(del);

      row.appendChild(left);
      row.appendChild(actions);
      box.appendChild(row);
    });
  }

  function renderDeployments(deps) {
    const box = $("deployments-list");
    box.innerHTML = "";
    if (!deps.length) {
      box.innerHTML = '<div class="empty-state">No deployments created yet.</div>';
      if ($("deployments-pager")) $("deployments-pager").innerHTML = "";
      return;
    }
    slicePage("deployments", deps, "deployments-pager", () => renderDeployments(cachedDeployments)).forEach((d) => {
      const row = document.createElement("div");
      row.className = "item-row";
      const left = document.createElement("div");
      const title = document.createElement("div");
      title.textContent = `${d.name} → ${d.model_id}`;
      const meta = document.createElement("div");
      meta.className = "item-meta";
      const parts = [
        `target=${d.target_node}`,
        d.node_id ? `node=${d.node_id}` : "",
        d.engine ? `engine=${d.engine}` : "",
        `status=${d.status}${d.degraded ? " (degraded)" : ""}`,
        `replicas=${d.replicas}`,
        `weight=${d.weight}`,
        d.strategy ? `strategy=${d.strategy}` : "",
        d.revision ? `rev=${d.revision}` : "",
        d.runtime ? `runtime=${d.runtime}` : "",
      ].filter(Boolean);
      meta.textContent = parts.join(" · ");
      left.appendChild(title);
      left.appendChild(meta);
      const replicas = d.replica_set || [];
      if (replicas.length) {
        const rep = document.createElement("div");
        rep.className = "item-meta";
        rep.textContent = "副本: " + replicas
          .map((r) => `${r.node_id}:${r.status}${r.port ? "@" + r.port : ""}`)
          .join(" | ");
        left.appendChild(rep);
      }
      if (d.last_error) {
        const err = document.createElement("div");
        err.className = "item-meta";
        err.textContent = "error: " + d.last_error;
        left.appendChild(err);
      }

      const actions = document.createElement("div");
      actions.className = "action-row";
      if (d.status !== "stopped") {
        // 权重 0 = 该部署的副本暂时不接流量，用于灰度放量与快速回退
        const weightInput = document.createElement("input");
        weightInput.className = "weight-input";
        weightInput.type = "number";
        weightInput.min = "0";
        weightInput.max = "100";
        weightInput.value = String(d.weight);
        weightInput.title = "灰度权重 0-100（0 = 不接流量）";
        weightInput.addEventListener("change", async () => {
          const weight = parseInt(weightInput.value, 10);
          if (Number.isNaN(weight) || weight < 0 || weight > 100) return;
          await apiFetch("/api/v1/deployments/weight", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ id: d.id, weight }),
          });
          refreshAll();
        });
        actions.appendChild(weightInput);
      }
      if (d.status === "running") {
        const restart = document.createElement("button");
        restart.className = "btn btn-secondary";
        restart.textContent = "Rolling Restart";
        restart.addEventListener("click", async () => {
          await apiFetch("/api/v1/deployments/restart", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ id: d.id }),
          });
          refreshAll();
        });
        actions.appendChild(restart);
      }
      if (d.status === "running" || d.status === "deploying" || d.status === "failed") {
        const stop = document.createElement("button");
        stop.className = "btn btn-secondary";
        stop.textContent = "Stop";
        stop.addEventListener("click", async () => {
          await apiFetch(`/api/v1/deployments?id=${encodeURIComponent(d.id)}`, { method: "DELETE" });
          refreshAll();
        });
        actions.appendChild(stop);
      }
      if (d.status === "stopped") {
        const purge = document.createElement("button");
        purge.className = "btn btn-danger";
        purge.textContent = "Remove";
        purge.addEventListener("click", async () => {
          await apiFetch(`/api/v1/deployments?id=${encodeURIComponent(d.id)}&purge=1`, { method: "DELETE" });
          refreshAll();
        });
        actions.appendChild(purge);
      }
      row.appendChild(left);
      row.appendChild(actions);
      box.appendChild(row);
    });
  }

  function renderServices(services) {
    const box = $("services-list");
    if (!box) return;
    box.innerHTML = "";
    if (!services.length) {
      box.innerHTML = '<div class="empty-state">No unified services yet. Click "+ New Service" to map one unified name across nodes, deployments, or upstreams.</div>';
      if ($("services-pager")) $("services-pager").innerHTML = "";
      return;
    }
    slicePage("services", services, "services-pager", () => renderServices(cachedServices)).forEach((svc) => {
      const row = document.createElement("div");
      row.className = "item-row";
      const left = document.createElement("div");
      const titleRow = document.createElement("div");
      titleRow.className = "badge-row";
      const title = document.createElement("strong");
      title.textContent = svc.name;
      titleRow.appendChild(title);
      const h = svc.health || (svc.enabled ? "healthy" : "disabled");
      const hCls = h === "healthy" ? "badge-green" : (h === "degraded" ? "badge-amber" : (h === "unavailable" ? "badge-red" : "badge-neutral"));
      titleRow.appendChild(badge(h, hCls));
      const avail = typeof svc.available_targets === "number" ? svc.available_targets : (svc.targets || []).length;
      const total = typeof svc.total_targets === "number" ? svc.total_targets : (svc.targets || []).length;
      titleRow.appendChild(badge(`${avail}/${total} targets ready`, "badge-blue"));

      const meta = document.createElement("div");
      meta.className = "item-meta";
      const routes = (svc.targets || [])
        .map((t) => `[P${t.priority}/W${t.weight}] ${t.type}:${t.target_id || "auto"}${t.target_model ? " → " + t.target_model : ""}`)
        .join(" | ");
      meta.textContent = (svc.description ? svc.description + " · " : "") + routes;
      left.appendChild(titleRow);
      left.appendChild(meta);

      const actions = document.createElement("div");
      actions.className = "action-row";
      const editBtn = document.createElement("button");
      editBtn.className = "btn btn-secondary";
      editBtn.textContent = "Edit";
      editBtn.addEventListener("click", () => openSvcModal(svc));
      actions.appendChild(editBtn);

      const del = document.createElement("button");
      del.className = "btn btn-danger";
      del.textContent = "Delete";
      del.addEventListener("click", async () => {
        await apiFetch(`/api/v1/services?id=${encodeURIComponent(svc.id)}`, { method: "DELETE" });
        refreshAll();
      });
      actions.appendChild(del);

      row.appendChild(left);
      row.appendChild(actions);
      box.appendChild(row);
    });
  }

  function renderAPIKeys(keys) {
    const box = $("keys-list");
    box.innerHTML = "";
    if (!keys.length) {
      box.innerHTML = '<div class="empty-state">No dynamically issued API keys yet.</div>';
      if ($("keys-pager")) $("keys-pager").innerHTML = "";
      return;
    }
    slicePage("keys", keys, "keys-pager", () => renderAPIKeys(cachedKeys)).forEach((k) => {
      const row = document.createElement("div");
      row.className = "item-row";
      const left = document.createElement("div");
      const titleRow = document.createElement("div");
      titleRow.className = "badge-row";
      const title = document.createElement("strong");
      title.textContent = k.name;
      titleRow.appendChild(title);
      titleRow.appendChild(badge(`QPS: ${k.qps_limit}`, "badge-neutral"));
      const hasScope = k.allowed_services && k.allowed_services.length > 0;
      titleRow.appendChild(badge(hasScope ? "scope: " + k.allowed_services.join(", ") : "scope: all", hasScope ? "badge-blue" : "badge-green"));

      const code = document.createElement("code");
      code.textContent = `${k.key_prefix}…${k.key_last4}`;
      const meta = document.createElement("div");
      meta.className = "item-meta";
      const reqs = k.request_count || 0;
      const errs = k.error_count || 0;
      const toks = k.total_tokens || 0;
      const lastUsed = k.last_used_at ? k.last_used_at.replace("T", " ") : "never";
      meta.textContent = `id=${k.id} · requests=${reqs} · errors=${errs} · tokens=${toks} · last_used=${lastUsed} · created ${k.created_at}`;
      left.appendChild(titleRow);
      left.appendChild(code);
      left.appendChild(meta);

      const right = document.createElement("div");
      right.className = "action-row";
      const delBtn = document.createElement("button");
      delBtn.className = "btn btn-danger";
      delBtn.textContent = "Revoke";
      delBtn.addEventListener("click", async () => {
        await apiFetch(`/api/v1/keys?id=${encodeURIComponent(k.id)}`, { method: "DELETE" });
        refreshAll();
      });
      right.appendChild(delBtn);
      row.appendChild(left);
      row.appendChild(right);
      box.appendChild(row);
    });
  }

  function renderUnifiedUpstreams(ups, eps) {
    const box = $("upstreams-list");
    if (!box) return;
    box.innerHTML = "";
    const combined = [
      ...(ups || []).map((u) => ({ kind: "cloud_api", item: u })),
      ...(eps || []).map((ep) => ({ kind: "self_hosted", item: ep })),
    ];
    if (!combined.length) {
      box.innerHTML = '<div class="empty-state">No external upstreams configured. Click "+ Add Upstream" to add a Cloud API or Self-Hosted endpoint.</div>';
      if ($("upstreams-pager")) $("upstreams-pager").innerHTML = "";
      return;
    }
    slicePage("upstreams", combined, "upstreams-pager", () => renderUnifiedUpstreams(cachedUpstreams, cachedEndpoints)).forEach((entry) => {
      if (entry.kind === "cloud_api") {
        const u = entry.item;
        const row = document.createElement("div");
        row.className = "item-row";
        const left = document.createElement("div");
        const titleRow = document.createElement("div");
        titleRow.className = "badge-row";
        const title = document.createElement("strong");
        title.textContent = u.name;
        titleRow.appendChild(title);
        titleRow.appendChild(badge("Cloud API", "badge-blue"));
        const meta = document.createElement("div");
        meta.className = "item-meta";
        meta.textContent = `${u.base_url} · models: ${(u.models || []).join(", ") || "(none)"}`;
        left.appendChild(titleRow);
        left.appendChild(meta);

        const actions = document.createElement("div");
        actions.className = "action-row";
        const editBtn = document.createElement("button");
        editBtn.className = "btn btn-secondary";
        editBtn.textContent = "Edit";
        editBtn.addEventListener("click", () => openUpModal({ kind: "cloud_api", item: u }));
        actions.appendChild(editBtn);

        const del = document.createElement("button");
        del.className = "btn btn-danger";
        del.textContent = "Delete";
        del.addEventListener("click", async () => {
          await apiFetch(`/api/v1/upstreams?name=${encodeURIComponent(u.name)}`, { method: "DELETE" });
          refreshAll();
        });
        actions.appendChild(del);
        row.appendChild(left);
        row.appendChild(actions);
        box.appendChild(row);
        return;
      }

      const ep = entry.item;
      const row = document.createElement("div");
      row.className = "item-row";
      const left = document.createElement("div");
      const titleRow = document.createElement("div");
      titleRow.className = "badge-row";
      const title = document.createElement("strong");
      title.textContent = ep.name;
      titleRow.appendChild(title);
      titleRow.appendChild(badge("Self-Hosted", "badge-neutral"));
      const statusCls = ep.status === "online" ? "badge-green" : (ep.status === "offline" ? "badge-red" : "badge-amber");
      titleRow.appendChild(badge(ep.status || "unknown", statusCls));
      if (typeof ep.last_latency_ms === "number" && ep.last_latency_ms > 0) {
        titleRow.appendChild(badge(ep.last_latency_ms + "ms", "badge-neutral"));
      }
      const meta = document.createElement("div");
      meta.className = "item-meta";
      meta.textContent = `${ep.base_url} · models: ${(ep.models || []).join(", ") || "(any)"}` +
        (ep.last_check_at ? ` · checked ${ep.last_check_at}` : "");
      left.appendChild(titleRow);
      left.appendChild(meta);
      if (ep.last_error) {
        const err = document.createElement("div");
        err.className = "item-meta";
        err.textContent = "error: " + ep.last_error;
        left.appendChild(err);
      }

      const actions = document.createElement("div");
      actions.className = "action-row";
      const editBtn = document.createElement("button");
      editBtn.className = "btn btn-secondary";
      editBtn.textContent = "Edit";
      editBtn.addEventListener("click", () => openUpModal({ kind: "self_hosted", item: ep }));
      actions.appendChild(editBtn);

      const del = document.createElement("button");
      del.className = "btn btn-danger";
      del.textContent = "Delete";
      del.addEventListener("click", async () => {
        await apiFetch(`/api/v1/endpoints?id=${encodeURIComponent(ep.id)}`, { method: "DELETE" });
        refreshAll();
      });
      actions.appendChild(del);
      row.appendChild(left);
      row.appendChild(actions);
      box.appendChild(row);
    });
  }

  const SERIES_COLORS = ["#3b82f6", "#10b981", "#f59e0b", "#a855f7", "#ef4444", "#22d3ee"];
  const SVG_NS = "http://www.w3.org/2000/svg";

  function svgNode(tag, attrs) {
    const el = document.createElementNS(SVG_NS, tag);
    Object.entries(attrs || {}).forEach(([k, v]) => el.setAttribute(k, String(v)));
    return el;
  }

  function badge(text, cls) {
    const b = document.createElement("span");
    b.className = "badge " + (cls || "badge-neutral");
    b.textContent = text;
    return b;
  }

  function badgeRow(items) {
    const row = document.createElement("div");
    row.className = "badge-row";
    items.forEach(([text, cls]) => row.appendChild(badge(text, cls)));
    return row;
  }

  function renderEndpoints(eps) {
    const box = $("endpoints-list");
    box.innerHTML = "";
    if (!eps.length) {
      box.innerHTML = '<div class="empty-state">No external endpoints registered. Already-running vLLM / OpenAI-compatible services can be added without installing an agent.</div>';
      return;
    }
    eps.forEach((ep) => {
      const row = document.createElement("div");
      row.className = "item-row";
      const left = document.createElement("div");
      const title = document.createElement("div");
      title.textContent = `${ep.name} (${ep.base_url})`;
      const statusCls = ep.status === "online" ? "badge-green" : (ep.status === "offline" ? "badge-red" : "badge-amber");
      const badges = [["status:" + (ep.status || "unknown"), statusCls], ["protocol:" + (ep.protocol || "openai_http"), "badge-neutral"]];
      if (typeof ep.last_latency_ms === "number" && ep.last_latency_ms > 0) {
        badges.push(["latency:" + ep.last_latency_ms + "ms", "badge-neutral"]);
      }
      const meta = document.createElement("div");
      meta.className = "item-meta";
      meta.textContent = `id=${ep.id} · models: ${(ep.models || []).join(", ") || "(any)"}` +
        (ep.last_check_at ? ` · checked ${ep.last_check_at}` : "");
      left.appendChild(title);
      left.appendChild(badgeRow(badges));
      left.appendChild(meta);
      if (ep.last_error) {
        const err = document.createElement("div");
        err.className = "item-meta";
        err.textContent = "error: " + ep.last_error;
        left.appendChild(err);
      }

      const del = document.createElement("button");
      del.className = "btn btn-danger";
      del.textContent = "Remove";
      del.addEventListener("click", async () => {
        await apiFetch(`/api/v1/endpoints?id=${encodeURIComponent(ep.id)}`, { method: "DELETE" });
        refreshAll();
      });
      row.appendChild(left);
      row.appendChild(del);
      box.appendChild(row);
    });
  }

  function renderMetrics(m) {
    const k = m.kpis || {};
    $("stat-gpu-util").textContent = k.online_nodes ? Math.round(k.avg_gpu_util || 0) + "%" : "--";
    $("stat-p95").textContent = k.latency_samples ? Math.round(k.latency_p95_ms || 0) + " ms" : "--";
    renderGPUChart(m.series || {}, m.sample_interval_sec || 15);
  }

  function renderGPUChart(series, intervalSec) {
    const svg = $("gpu-chart");
    const legend = $("gpu-legend");
    while (svg.firstChild) svg.removeChild(svg.firstChild);
    legend.innerHTML = "";
    const nodes = series.nodes || [];
    const timestamps = series.timestamps || [];
    if (!nodes.length || timestamps.length < 1) {
      const text = svgNode("text", { x: 320, y: 84, "text-anchor": "middle", fill: "#8b9bb4", "font-size": 12 });
      text.textContent = "No GPU samples yet (nodes offline or sampling just started)";
      svg.appendChild(text);
      return;
    }
    const W = 640, H = 160, padL = 32, padR = 10, padT = 12, padB = 20;
    const xAt = (i) => padL + (W - padL - padR) * (timestamps.length <= 1 ? 0.5 : i / (timestamps.length - 1));
    const yAt = (v) => padT + (H - padT - padB) * (1 - Math.max(0, Math.min(100, v)) / 100);
    [0, 50, 100].forEach((v) => {
      svg.appendChild(svgNode("line", { x1: padL, y1: yAt(v), x2: W - padR, y2: yAt(v), stroke: "#243047", "stroke-width": 1 }));
      const label = svgNode("text", { x: 4, y: yAt(v) + 4, fill: "#8b9bb4", "font-size": 10 });
      label.textContent = v + "%";
      svg.appendChild(label);
    });
    nodes.forEach((node, idx) => {
      const color = SERIES_COLORS[idx % SERIES_COLORS.length];
      const values = node.gpu_util || [];
      let d = "";
      let open = false;
      let validPts = 0;
      let lastX = 0, lastY = 0;
      values.forEach((v, i) => {
        if (v < 0) {
          open = false;
          return;
        }
        lastX = xAt(i);
        lastY = yAt(v);
        validPts++;
        d += (open ? "L" : "M") + lastX.toFixed(1) + " " + lastY.toFixed(1) + " ";
        open = true;
      });
      if (validPts >= 2 && d) {
        svg.appendChild(svgNode("path", { d, fill: "none", stroke: color, "stroke-width": 2, "stroke-linejoin": "round" }));
      } else if (validPts === 1) {
        svg.appendChild(svgNode("circle", { cx: lastX.toFixed(1), cy: lastY.toFixed(1), r: 4, fill: color }));
      }
      const item = document.createElement("span");
      const dot = document.createElement("span");
      dot.className = "legend-dot";
      dot.style.background = color;
      item.appendChild(dot);
      const online = values.filter((v) => v >= 0);
      const last = online.length ? online[online.length - 1] : null;
      item.appendChild(document.createTextNode(node.node_id + (last === null ? " · offline" : " · " + last.toFixed(0) + "%")));
      legend.appendChild(item);
    });
    $("gpu-chart-hint").textContent = `${intervalSec}s samples · ${timestamps.length} points · last 30 min`;
  }

  function renderAlerts(data) {
    const box = $("alerts-list");
    box.innerHTML = "";
    const alerts = data.alerts || [];
    const counts = data.counts || {};
    $("alert-counts").textContent =
      `firing ${counts.firing || 0} · acked ${counts.acked || 0} · resolved ${counts.resolved || 0}`;
    if (!alerts.length) {
      box.innerHTML = '<div class="empty-state">No alerts recorded. Rules: node offline, GPU overload, deploy failure, latency P95 SLA.</div>';
      if ($("alerts-pager")) $("alerts-pager").innerHTML = "";
      return;
    }
    slicePage("alerts", alerts, "alerts-pager", () => renderAlerts(cachedAlertsData), 10).forEach((a) => {
      const row = document.createElement("div");
      row.className = "alert-row";

      const main = document.createElement("div");
      main.className = "alert-main";
      const statusCls = a.status === "firing" ? "badge-red" : (a.status === "acked" ? "badge-amber" : "badge-neutral");
      main.appendChild(badge(a.status, statusCls));
      main.appendChild(badge(a.severity, a.severity === "critical" ? "badge-red" : "badge-amber"));
      const title = document.createElement("span");
      title.className = "alert-title";
      title.textContent = `${a.category} · ${a.target}`;
      main.appendChild(title);
      const msg = document.createElement("span");
      msg.className = "alert-msg";
      msg.textContent = a.message || "";
      msg.title = a.message || "";
      main.appendChild(msg);

      const right = document.createElement("div");
      right.className = "alert-right";
      if (a.count > 1) {
        right.appendChild(badge("x" + a.count, "badge-neutral"));
      }
      if (a.last_seen_at) {
        const ts = document.createElement("span");
        ts.className = "alert-time";
        ts.textContent = a.last_seen_at.replace("T", " ");
        right.appendChild(ts);
      }
      if (a.status === "firing") {
        const ack = document.createElement("button");
        ack.className = "btn btn-secondary btn-xs";
        ack.textContent = "Ack";
        ack.addEventListener("click", async () => {
          await apiFetch("/api/v1/alerts/ack", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ id: a.id }),
          });
          refreshAll();
        });
        right.appendChild(ack);
      }
      row.appendChild(main);
      row.appendChild(right);
      box.appendChild(row);
    });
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

  function renderModelSelect(models) {
    const sel = $("model-select");
    const prev = sel.value;
    sel.innerHTML = "";
    if (!models.length) {
      const o = document.createElement("option");
      o.value = "";
      o.textContent = "No models available";
      sel.appendChild(o);
      return;
    }
    models.forEach((m) => {
      const o = document.createElement("option");
      o.value = m.id;
      o.textContent = `${m.id} (${m.owned_by})`;
      sel.appendChild(o);
    });
    if (prev && Array.from(sel.options).some((o) => o.value === prev)) sel.value = prev;
  }

  function renderLogSources(nodes) {
    const sel = $("log-source-select");
    const prev = sel.value;
    sel.innerHTML = "";
    const hubOpt = document.createElement("option");
    hubOpt.value = "hub";
    hubOpt.textContent = "Hub Server Logs";
    sel.appendChild(hubOpt);
    nodes.forEach((n) => {
      const o = document.createElement("option");
      o.value = "node:" + n.node_id;
      o.textContent = `Agent: ${n.node_id}`;
      sel.appendChild(o);
    });
    if (prev && Array.from(sel.options).some((o) => o.value === prev)) sel.value = prev;
  }

  function renderCurlSnippet(keys, models) {
    // 明文 Key 只在创建时返回一次，示例统一用占位符。
    const key = "<YOUR_API_KEY>";
    const model = models.length ? models[0].id : "qwen2.5:14b";
    $("curl-snippet").textContent =
      `curl -N -X POST ${window.location.origin}/v1/chat/completions \\\n` +
      `  -H "Authorization: Bearer ${key}" \\\n` +
      `  -H "Content-Type: application/json" \\\n` +
      `  -d '{"model":"${model}","stream":true,"messages":[{"role":"user","content":"Hello AILoom"}]}'`;
  }

  async function invokeAction(nodeId, act) {
    const params = {};
    if (act.param_names && act.param_names.length) {
      for (const p of act.param_names) {
        const v = window.prompt(`Parameter "${p}" for ${act.name}:`, "");
        if (v === null) return;
        params[p] = v;
      }
    }
    $("action-output").textContent = `Running ${act.name} on ${nodeId}...`;
    const res = await apiFetch(`/api/v1/nodes/${encodeURIComponent(nodeId)}/actions`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ action: act.name, params }),
    });
    const data = await res.json();
    $("action-output").textContent =
      `node=${nodeId} action=${act.name} exit_code=${data.exit_code ?? res.status}\n` +
      (data.error_message ? `error: ${data.error_message}\n` : "") +
      (data.stdout ? `\n--- stdout ---\n${data.stdout}` : "") +
      (data.stderr ? `\n--- stderr ---\n${data.stderr}` : "");
  }

  async function fetchLogs() {
    const src = $("log-source-select").value || "hub";
    const url = src.startsWith("node:")
      ? `/api/v1/nodes/${encodeURIComponent(src.slice(5))}/logs?limit=200`
      : "/api/v1/logs?limit=200";
    $("logs-terminal").textContent = "Loading logs...";
    try {
      const res = await apiFetch(url);
      const data = await res.json();
      if (!res.ok) {
        $("logs-terminal").textContent = "Error: " + (data.error || res.status);
        return;
      }
      const lines = (data.logs || []).map((e) => `${e.timestamp} [${e.level}] [${e.source}] ${e.message}`);
      $("logs-terminal").textContent = lines.length ? lines.join("\n") : "(no log entries yet)";
      $("logs-terminal").scrollTop = $("logs-terminal").scrollHeight;
    } catch (err) {
      $("logs-terminal").textContent = "Failed to fetch logs: " + err.message;
    }
  }

  async function sendInference() {
    const model = $("model-select").value;
    const prompt = $("prompt-input").value.trim();
    if (!model || !prompt) return;
    currentAbort = new AbortController();
    $("send-btn").disabled = true;
    $("stop-btn").disabled = false;
    $("infer-output").textContent = "";
    $("infer-think").textContent = "";
    $("infer-think-box").classList.add("hidden");
    $("infer-raw").textContent = "";
    $("infer-meta").textContent = "";

    const appendThink = (txt) => {
      if (!txt) return;
      $("infer-think-box").classList.remove("hidden");
      $("infer-think").textContent += txt;
      $("infer-think").scrollTop = $("infer-think").scrollHeight;
    };
    const appendAnswer = (txt) => {
      if (!txt) return;
      $("infer-output").textContent += txt;
      $("infer-output").scrollTop = $("infer-output").scrollHeight;
    };

    // 状态机：兼容把思考过程包在 <think>...</think> 里的本地模型（LM Studio / Ollama / Qwen / DeepSeek）
    let inThinkTag = false;
    let tagBuf = "";
    const routeContentText = (chunk) => {
      tagBuf += chunk;
      while (tagBuf.length > 0) {
        if (!inThinkTag) {
          const openIdx = tagBuf.indexOf("<think>");
          if (openIdx >= 0) {
            appendAnswer(tagBuf.slice(0, openIdx));
            tagBuf = tagBuf.slice(openIdx + 7);
            inThinkTag = true;
            continue;
          }
          // 保留末尾可能是不完整的 "<think" 片段等待下一个 chunk
          const safeLen = Math.max(0, tagBuf.length - 6);
          if (safeLen > 0) {
            appendAnswer(tagBuf.slice(0, safeLen));
            tagBuf = tagBuf.slice(safeLen);
          }
          break;
        } else {
          const closeIdx = tagBuf.indexOf("</think>");
          if (closeIdx >= 0) {
            appendThink(tagBuf.slice(0, closeIdx));
            tagBuf = tagBuf.slice(closeIdx + 8);
            inThinkTag = false;
            continue;
          }
          const safeLen = Math.max(0, tagBuf.length - 7);
          if (safeLen > 0) {
            appendThink(tagBuf.slice(0, safeLen));
            tagBuf = tagBuf.slice(safeLen);
          }
          break;
        }
      }
    };
    const flushTagBuf = () => {
      if (!tagBuf) return;
      if (inThinkTag) appendThink(tagBuf);
      else appendAnswer(tagBuf);
      tagBuf = "";
    };

    const handleParsedChunk = (obj) => {
      const choice = obj && obj.choices && obj.choices[0];
      if (!choice) return;
      const delta = choice.delta || choice.message || {};
      const reasoning = delta.reasoning_content || delta.reasoning || "";
      if (reasoning) appendThink(reasoning);
      if (delta.content) routeContentText(delta.content);
    };

    try {
      const res = await apiFetch("/v1/chat/completions", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        signal: currentAbort.signal,
        body: JSON.stringify({ model, stream: true, messages: [{ role: "user", content: prompt }] }),
      });
      const routeParts = [
        res.headers.get("X-AILoom-Service") ? "service=" + res.headers.get("X-AILoom-Service") : "",
        res.headers.get("X-AILoom-Node-ID") ? "node=" + res.headers.get("X-AILoom-Node-ID") : "",
        res.headers.get("X-AILoom-Instance-ID") ? "instance=" + res.headers.get("X-AILoom-Instance-ID") : "",
        res.headers.get("X-AILoom-Upstream") ? "upstream=" + res.headers.get("X-AILoom-Upstream") : "",
        res.headers.get("X-AILoom-Endpoint-ID") ? "endpoint=" + res.headers.get("X-AILoom-Endpoint-ID") : "",
      ].filter(Boolean);
      if (routeParts.length) $("infer-meta").textContent = "routed: " + routeParts.join(" · ");

      if (!res.ok) {
        $("infer-output").textContent = `HTTP ${res.status}: ` + (await res.text());
        return;
      }

      const ct = (res.headers.get("Content-Type") || "").toLowerCase();
      if (ct.includes("application/json") && !ct.includes("event-stream")) {
        const rawText = await res.text();
        $("infer-raw").textContent = rawText;
        try {
          handleParsedChunk(JSON.parse(rawText));
          flushTagBuf();
        } catch (_) {
          appendAnswer(rawText);
        }
        return;
      }

      const reader = res.body.getReader();
      const decoder = new TextDecoder();
      let sseBuf = "";
      let parsedAny = false;

      const processLine = (line) => {
        const trimmed = line.trim();
        if (!trimmed || !trimmed.startsWith("data:")) return;
        const dataStr = trimmed.slice(5).trim();
        if (!dataStr || dataStr === "[DONE]") return;
        try {
          handleParsedChunk(JSON.parse(dataStr));
          parsedAny = true;
        } catch (_) {}
      };

      while (true) {
        const { done, value } = await reader.read();
        if (done) break;
        const text = decoder.decode(value, { stream: true });
        $("infer-raw").textContent += text;
        if (!$("infer-raw").classList.contains("hidden")) {
          $("infer-raw").scrollTop = $("infer-raw").scrollHeight;
        }
        sseBuf += text;
        const lines = sseBuf.split(/\r?\n/);
        sseBuf = lines.pop() || "";
        lines.forEach(processLine);
      }
      if (sseBuf.trim()) processLine(sseBuf);
      flushTagBuf();
      if (!parsedAny && !$("infer-output").textContent && !$("infer-think").textContent) {
        appendAnswer($("infer-raw").textContent);
      }
    } catch (err) {
      flushTagBuf();
      appendAnswer(err.name === "AbortError" ? "\n[cancelled]" : "\n[error] " + err.message);
    } finally {
      currentAbort = null;
      $("send-btn").disabled = false;
      $("stop-btn").disabled = true;
    }
  }

  // Event wiring
  $("refresh-btn").addEventListener("click", checkAuthAndRefresh);
  $("clear-action-btn").addEventListener("click", () => { $("action-output").textContent = ""; });
  $("send-btn").addEventListener("click", sendInference);
  $("stop-btn").addEventListener("click", () => { if (currentAbort) currentAbort.abort(); });
  $("infer-raw-toggle").addEventListener("change", () => {
    $("infer-raw").classList.toggle("hidden", !$("infer-raw-toggle").checked);
  });
  $("fetch-logs-btn").addEventListener("click", fetchLogs);
  $("log-source-select").addEventListener("change", fetchLogs);

  document.querySelectorAll(".login-tab").forEach((btn) => {
    btn.addEventListener("click", () => setLoginTab(btn.dataset.authTab));
  });

  async function performLogout() {
    try { await apiFetch("/api/v1/auth/logout", { method: "POST" }); } catch (_) {}
    setToken("");
    cachedNodes = [];
    $("pw-current").value = "";
    $("pw-new").value = "";
    $("pw-confirm").value = "";
    checkAuthAndRefresh();
  }

  $("logout-btn").addEventListener("click", performLogout);
  $("pw-logout-btn").addEventListener("click", performLogout);

  $("pw-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    $("pw-err").textContent = "";
    const current_password = $("pw-current").value;
    const new_password = $("pw-new").value;
    const confirm = $("pw-confirm").value;
    if (!current_password || !new_password) {
      $("pw-err").textContent = "Please fill in all fields";
      return;
    }
    if (new_password.length < 8) {
      $("pw-err").textContent = "New password must be at least 8 characters";
      return;
    }
    if (new_password !== confirm) {
      $("pw-err").textContent = "New passwords do not match";
      return;
    }
    const btn = $("pw-submit-btn");
    btn.disabled = true;
    btn.textContent = "Updating...";
    try {
      const res = await apiFetch("/api/v1/auth/password", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ current_password, new_password }),
      });
      const data = await res.json();
      if (!res.ok) {
        $("pw-err").textContent = data.error || "Failed to update password";
        return;
      }
      $("pw-current").value = "";
      $("pw-new").value = "";
      $("pw-confirm").value = "";
      await checkAuthAndRefresh();
    } catch (err) {
      $("pw-err").textContent = "Network error: " + err.message;
    } finally {
      btn.disabled = false;
      btn.textContent = "Update Password";
    }
  });

  $("login-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    $("login-err").textContent = "";
    const payload = activeLoginTab === "key"
      ? { api_key: $("login-key").value.trim() }
      : { username: $("login-user").value.trim(), password: $("login-pass").value };

    if (activeLoginTab === "key" && !payload.api_key) {
      $("login-err").textContent = "Please enter an API Key";
      return;
    }
    if (activeLoginTab === "admin" && (!payload.username || !payload.password)) {
      $("login-err").textContent = "Please enter username and password";
      return;
    }

    const submitBtn = $("login-submit-btn");
    submitBtn.disabled = true;
    submitBtn.textContent = "Signing In...";
    try {
      const res = await fetch("/api/v1/auth/login", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      const data = await res.json();
      if (!res.ok) {
        $("login-err").textContent = data.error || "Login failed";
        return;
      }
      setToken(data.token);
      $("login-pass").value = "";
      $("login-key").value = "";
      await checkAuthAndRefresh();
    } catch (err) {
      $("login-err").textContent = "Network error: " + err.message;
    } finally {
      submitBtn.disabled = false;
      submitBtn.textContent = "Sign In";
    }
  });

  function setModelTab(tab) {
    activeModelTab = tab === "upload" ? "upload" : "url";
    document.querySelectorAll("[data-model-tab]").forEach((btn) => {
      btn.classList.toggle("active", btn.dataset.modelTab === activeModelTab);
    });
    $("mdl-pane-url").classList.toggle("hidden", activeModelTab !== "url");
    $("mdl-pane-upload").classList.toggle("hidden", activeModelTab !== "upload");
    $("save-model-btn").textContent = activeModelTab === "upload" ? "Upload Model" : "Register Model";
    $("mdl-modal-err").textContent = "";
  }

  function openModelModal() {
    $("mdl-modal-err").textContent = "";
    setModelTab("url");
    $("model-modal").classList.remove("hidden");
  }

  function closeModelModal() {
    $("model-modal").classList.add("hidden");
  }

  function applyModelCompatibility(modelObj) {
    const engineSelect = $("dep-engine");
    const hint = $("dep-engine-hint");
    const fmt = modelObj && modelObj.format ? modelObj.format : "";
    const allowed = fmt && formatEngines[fmt] ? formatEngines[fmt] : formatEngines.custom;
    Array.from(engineSelect.options).forEach((opt) => {
      opt.disabled = !allowed.includes(opt.value);
    });
    if (!allowed.includes(engineSelect.value)) {
      engineSelect.value = allowed[0];
    }
    hint.textContent = fmt
      ? `Format "${fmt}" compatible engines: ${allowed.join(", ")}`
      : "";
  }

  function openDeployModal(prefillModel) {
    $("dep-modal-err").textContent = "";
    // 刷新目标节点建议列表
    const dl = $("deploy-node-options");
    if (dl) {
      dl.innerHTML = '<option value="auto"></option>';
      cachedNodes.forEach((n) => {
        if ((n.capabilities || []).includes("deploy")) {
          const opt = document.createElement("option");
          opt.value = n.node_id;
          dl.appendChild(opt);
        }
      });
    }
    if (prefillModel) {
      $("dep-model-select").value = prefillModel.name;
      $("dep-model").value = prefillModel.name;
      $("dep-name").value = `svc-${prefillModel.name.replace(/[^a-zA-Z0-9-]/g, "-").slice(0, 24)}`;
      $("dep-url").value = prefillModel.source_url || "";
      $("dep-sha").value = prefillModel.sha256 || "";
      applyModelCompatibility(prefillModel);
    } else {
      $("dep-model-select").value = "";
      $("dep-model").value = "";
      $("dep-name").value = "";
      $("dep-url").value = "";
      $("dep-sha").value = "";
      applyModelCompatibility(null);
    }
    $("deploy-modal").classList.remove("hidden");
  }

  function closeDeployModal() {
    $("deploy-modal").classList.add("hidden");
  }

  document.querySelectorAll("[data-model-tab]").forEach((btn) => {
    btn.addEventListener("click", () => setModelTab(btn.dataset.modelTab));
  });
  $("open-model-modal-btn").addEventListener("click", openModelModal);
  $("close-model-modal-btn").addEventListener("click", closeModelModal);
  $("cancel-model-modal-btn").addEventListener("click", closeModelModal);
  $("open-deploy-modal-btn").addEventListener("click", () => openDeployModal(null));
  $("close-deploy-modal-btn").addEventListener("click", closeDeployModal);
  $("cancel-deploy-modal-btn").addEventListener("click", closeDeployModal);

  async function resolveModelURL() {
    const raw = $("mdl-url").value.trim();
    const hint = $("mdl-parse-hint");
    if (!raw) {
      hint.textContent = "";
      return;
    }
    hint.textContent = "Parsing URL...";
    try {
      const res = await apiFetch("/api/v1/models/resolve", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ url: raw }),
      });
      if (!res.ok) {
        hint.textContent = "";
        return;
      }
      const meta = await res.json();
      if (meta.name) $("mdl-name").value = meta.name;
      if (meta.version) $("mdl-version").value = meta.version;
      if (meta.format) $("mdl-format").value = meta.format;
      if (meta.sha256) $("mdl-sha").value = meta.sha256;
      const parts = [
        meta.source_type ? `source: ${meta.source_type}` : "",
        meta.format ? `format: ${meta.format}` : "",
        meta.size_bytes ? formatBytes(meta.size_bytes) : "",
        meta.sha256 ? "SHA-256 detected" : "",
      ].filter(Boolean);
      hint.textContent = parts.length ? "Parsed: " + parts.join(" · ") : "";
    } catch (_) {
      hint.textContent = "";
    }
  }

  $("parse-mdl-url-btn").addEventListener("click", resolveModelURL);
  $("mdl-url").addEventListener("paste", () => setTimeout(resolveModelURL, 0));
  $("mdl-url").addEventListener("change", resolveModelURL);

  $("mdl-file").addEventListener("change", () => {
    const f = $("mdl-file").files[0];
    if (!f) return;
    if (!$("mdl-up-name").value.trim()) {
      $("mdl-up-name").value = f.name.replace(/\.[^.]+$/, "");
    }
    const lower = f.name.toLowerCase();
    if (lower.endsWith(".gguf")) $("mdl-up-format").value = "gguf";
    else if (lower.endsWith(".safetensors")) $("mdl-up-format").value = "safetensors";
    else if (lower.endsWith(".onnx")) $("mdl-up-format").value = "onnx";
  });

  $("dep-model-select").addEventListener("change", () => {
    const val = $("dep-model-select").value;
    const found = cachedModels.find((m) => m.name === val) || null;
    if (found) {
      $("dep-model").value = found.name;
      $("dep-url").value = found.source_url || "";
      $("dep-sha").value = found.sha256 || "";
    }
    applyModelCompatibility(found);
  });

  $("model-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    $("mdl-modal-err").textContent = "";
    const btn = $("save-model-btn");
    btn.disabled = true;
    try {
      let res;
      if (activeModelTab === "upload") {
        const file = $("mdl-file").files[0];
        if (!file) {
          $("mdl-modal-err").textContent = "Please choose a model file to upload";
          return;
        }
        btn.textContent = "Uploading...";
        const fd = new FormData();
        fd.append("file", file);
        fd.append("name", $("mdl-up-name").value.trim());
        fd.append("version", $("mdl-up-version").value.trim() || "v1.0.0");
        fd.append("format", $("mdl-up-format").value);
        fd.append("description", $("mdl-up-desc").value.trim());
        res = await apiFetch("/api/v1/models/upload", { method: "POST", body: fd });
      } else {
        const name = $("mdl-name").value.trim();
        if (!name) {
          $("mdl-modal-err").textContent = "Model name is required";
          return;
        }
        res = await apiFetch("/api/v1/models", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            name,
            version: $("mdl-version").value.trim() || "v1.0.0",
            format: $("mdl-format").value,
            source_url: $("mdl-url").value.trim(),
            sha256: $("mdl-sha").value.trim(),
            description: $("mdl-desc").value.trim(),
          }),
        });
      }
      const data = await res.json();
      if (!res.ok) {
        $("mdl-modal-err").textContent = data.error || "Failed to register model";
        return;
      }
      $("mdl-name").value = "";
      $("mdl-url").value = "";
      $("mdl-sha").value = "";
      $("mdl-desc").value = "";
      $("mdl-file").value = "";
      $("mdl-up-name").value = "";
      $("mdl-up-desc").value = "";
      closeModelModal();
      await refreshAll();
    } catch (err) {
      $("mdl-modal-err").textContent = "Error: " + err.message;
    } finally {
      btn.disabled = false;
      btn.textContent = activeModelTab === "upload" ? "Upload Model" : "Register Model";
    }
  });

  $("deploy-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    $("dep-modal-err").textContent = "";
    const name = $("dep-name").value.trim();
    const model_id = $("dep-model").value.trim();
    if (!name || !model_id) {
      $("dep-modal-err").textContent = "Service name and Model ID are required";
      return;
    }
    const btn = $("save-dep-btn");
    btn.disabled = true;
    try {
      const res = await apiFetch("/api/v1/deployments", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          name,
          model_id,
          engine: $("dep-engine").value,
          target_node: $("dep-target").value.trim() || "auto",
          replicas: parseInt($("dep-replicas").value, 10) || 1,
          strategy: $("dep-strategy").value || "spread",
          weight: parseInt($("dep-weight").value, 10) || 100,
          source_url: $("dep-url").value.trim(),
          sha256: $("dep-sha").value.trim(),
        }),
      });
      const data = await res.json();
      if (!res.ok) {
        $("dep-modal-err").textContent = data.error || "Failed to create deployment";
        return;
      }
      closeDeployModal();
      switchView("deployments");
      await refreshAll();
    } catch (err) {
      $("dep-modal-err").textContent = "Error: " + err.message;
    } finally {
      btn.disabled = false;
    }
  });

  function populateTargetOptions(row, typeVal, selectedID) {
    const idSel = row.querySelector(".svc-t-id");
    const modelInput = row.querySelector(".svc-t-model");
    idSel.innerHTML = "";
    const items = [];
    if (typeVal === "deployment") {
      cachedDeployments.forEach((d) => {
        if (d.status !== "stopped") {
          items.push({
            value: d.name,
            realType: "deployment",
            label: `[Deploy] ${d.name} (${d.model_id})`,
            defaultModel: d.model_id,
          });
        }
      });
      // 同时列出在线计算节点自带的现成实例（如本机 LM Studio / Ollama），无需重复部署即可纳入统一服务
      cachedNodes.forEach((n) => {
        (n.models || []).forEach((inst) => {
          const list = (inst.models && inst.models.length) ? inst.models : (inst.model_id ? [inst.model_id] : []);
          list.forEach((mdl) => {
            items.push({
              value: n.node_id,
              realType: "node",
              label: `[Node] ${n.node_id} · ${mdl}${inst.engine ? " (" + inst.engine + ")" : ""}`,
              defaultModel: mdl,
            });
          });
        });
      });
    } else {
      cachedUpstreams.forEach((u) => {
        items.push({
          value: u.name,
          realType: "upstream",
          label: `[Cloud] ${u.name}`,
          defaultModel: (u.models && u.models[0]) || "",
        });
      });
      cachedEndpoints.forEach((ep) => {
        items.push({
          value: ep.id,
          realType: "upstream",
          label: `[Self-Hosted] ${ep.name}`,
          defaultModel: (ep.models && ep.models[0]) || "",
        });
      });
    }
    if (!items.length) {
      const opt = document.createElement("option");
      opt.value = "";
      opt.textContent = typeVal === "deployment" ? "(No deployments or node models)" : "(No upstreams configured)";
      idSel.appendChild(opt);
      return;
    }
    items.forEach((it) => {
      const opt = document.createElement("option");
      opt.value = it.value;
      opt.textContent = it.label;
      opt.dataset.realType = it.realType;
      opt.dataset.defaultModel = it.defaultModel || "";
      idSel.appendChild(opt);
    });
    if (selectedID) idSel.value = selectedID;
    const chosen = idSel.selectedOptions[0];
    if (chosen && !modelInput.value.trim() && chosen.dataset.defaultModel) {
      modelInput.value = chosen.dataset.defaultModel;
    }
  }

  function appendServiceTargetRow(init = {}) {
    const container = $("svc-targets-container");
    const row = document.createElement("div");
    row.className = "svc-target-row";
    row.innerHTML = `
      <select class="svc-t-type">
        <option value="deployment">Deployment / Node</option>
        <option value="upstream">Upstream</option>
      </select>
      <select class="svc-t-id"></select>
      <input class="svc-t-model" placeholder="Target model rewrite" />
      <input class="svc-t-prio" type="number" min="1" value="1" title="Priority (1=highest)" />
      <input class="svc-t-weight" type="number" min="1" max="100" value="100" title="Weight (1-100)" />
      <button type="button" class="btn btn-ghost btn-xs svc-t-rm">✕</button>
    `;
    const typeSel = row.querySelector(".svc-t-type");
    const idSel = row.querySelector(".svc-t-id");
    const modelInput = row.querySelector(".svc-t-model");
    if (init.type === "upstream" || init.type === "deployment") typeSel.value = init.type;
    if (init.target_model) modelInput.value = init.target_model;
    if (init.priority) row.querySelector(".svc-t-prio").value = String(init.priority);
    if (init.weight) row.querySelector(".svc-t-weight").value = String(init.weight);

    populateTargetOptions(row, typeSel.value, init.target_id || "");
    typeSel.addEventListener("change", () => {
      modelInput.value = "";
      populateTargetOptions(row, typeSel.value, "");
    });
    idSel.addEventListener("change", () => {
      const chosen = idSel.selectedOptions[0];
      if (chosen && chosen.dataset.defaultModel) {
        modelInput.value = chosen.dataset.defaultModel;
      }
    });
    row.querySelector(".svc-t-rm").addEventListener("click", () => {
      if (container.children.length > 1) row.remove();
    });
    container.appendChild(row);
  }

  function openSvcModal(existing) {
    $("svc-modal-err").textContent = "";
    editingServiceID = existing ? (existing.id || "") : "";
    $("service-modal").querySelector("h3").textContent = existing ? "Edit Unified Service" : "Create Unified Service";
    $("svc-name").value = existing ? (existing.name || "") : "";
    $("svc-desc").value = existing ? (existing.description || "") : "";
    $("svc-targets-container").innerHTML = "";
    if (existing && existing.targets && existing.targets.length) {
      existing.targets.forEach((t) => {
        const uiType = (t.type === "upstream" || t.type === "endpoint") ? "upstream" : "deployment";
        appendServiceTargetRow({
          type: uiType,
          target_id: t.target_id,
          target_model: t.target_model,
          priority: t.priority,
          weight: t.weight,
        });
      });
    } else {
      const hasLocal = cachedDeployments.some((d) => d.status !== "stopped") ||
        cachedNodes.some((n) => (n.models || []).length > 0);
      appendServiceTargetRow({ type: hasLocal ? "deployment" : "upstream", priority: 1, weight: 100 });
    }
    $("service-modal").classList.remove("hidden");
    $("svc-name").focus();
  }
  function closeSvcModal() { $("service-modal").classList.add("hidden"); }

  $("open-svc-modal-btn").addEventListener("click", () => openSvcModal(null));
  $("close-svc-modal-btn").addEventListener("click", closeSvcModal);
  $("cancel-svc-modal-btn").addEventListener("click", closeSvcModal);
  $("add-svc-target-btn").addEventListener("click", () => appendServiceTargetRow({ type: "upstream", priority: 2, weight: 100 }));

  $("service-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    $("svc-modal-err").textContent = "";
    const name = $("svc-name").value.trim();
    if (!name) {
      $("svc-modal-err").textContent = "Service name is required";
      return;
    }
    const targets = Array.from($("svc-targets-container").querySelectorAll(".svc-target-row")).map((row) => {
      const idSel = row.querySelector(".svc-t-id");
      const chosen = idSel.selectedOptions[0];
      const realType = (chosen && chosen.dataset.realType) || row.querySelector(".svc-t-type").value;
      return {
        type: realType,
        target_id: idSel.value.trim(),
        target_model: row.querySelector(".svc-t-model").value.trim(),
        priority: parseInt(row.querySelector(".svc-t-prio").value, 10) || 1,
        weight: parseInt(row.querySelector(".svc-t-weight").value, 10) || 100,
      };
    });
    const res = await apiFetch("/api/v1/services", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        id: editingServiceID,
        name,
        description: $("svc-desc").value.trim(),
        enabled: true,
        targets,
      }),
    });
    const data = await res.json();
    if (!res.ok) {
      $("svc-modal-err").textContent = data.error || "Failed to save service";
      return;
    }
    closeSvcModal();
    refreshAll();
  });

  function openKeyModal() {
    $("key-modal-err").textContent = "";
    const box = $("key-services-list");
    box.innerHTML = "";
    if (!cachedServices.length) {
      box.innerHTML = '<span class="hint">No unified services yet — key will allow all models.</span>';
    } else {
      cachedServices.forEach((svc) => {
        const lbl = document.createElement("label");
        lbl.className = "check-chip";
        const cb = document.createElement("input");
        cb.type = "checkbox";
        cb.value = svc.name;
        lbl.appendChild(cb);
        lbl.appendChild(document.createTextNode(svc.name));
        box.appendChild(lbl);
      });
    }
    $("key-modal").classList.remove("hidden");
    $("key-name").focus();
  }
  function closeKeyModal() { $("key-modal").classList.add("hidden"); }

  function openUpModal(existing) {
    $("up-modal-err").textContent = "";
    $("up-probe-msg").textContent = "";
    editingEndpointID = "";
    $("upstream-modal").querySelector("h3").textContent = existing ? "Edit External Upstream" : "Add External Upstream";
    if (existing && existing.item) {
      $("up-kind").value = existing.kind;
      $("up-kind").disabled = true;
      $("up-name").value = existing.item.name || "";
      $("up-url").value = existing.item.base_url || "";
      $("up-key").value = "";
      $("up-models").value = (existing.item.models || []).join(", ");
      if (existing.kind === "self_hosted") editingEndpointID = existing.item.id || "";
    } else {
      $("up-kind").disabled = false;
      $("up-kind").value = "cloud_api";
      $("up-name").value = "";
      $("up-url").value = "";
      $("up-key").value = "";
      $("up-models").value = "";
    }
    $("upstream-modal").classList.remove("hidden");
    $("up-name").focus();
  }
  function closeUpModal() { $("upstream-modal").classList.add("hidden"); }

  $("open-key-modal-btn").addEventListener("click", openKeyModal);
  $("close-key-modal-btn").addEventListener("click", closeKeyModal);
  $("cancel-key-modal-btn").addEventListener("click", closeKeyModal);

  $("open-up-modal-btn").addEventListener("click", () => openUpModal(null));
  $("close-up-modal-btn").addEventListener("click", closeUpModal);
  $("cancel-up-modal-btn").addEventListener("click", closeUpModal);

  async function openWebhookModal() {
    $("webhook-err").textContent = "";
    $("webhook-msg").textContent = "";
    try {
      const res = await apiFetch("/api/v1/alerts/webhook");
      if (res.ok) {
        const data = await res.json();
        $("webhook-url").value = data.url || "";
      }
    } catch (_) {}
    $("webhook-modal").classList.remove("hidden");
    $("webhook-url").focus();
  }
  function closeWebhookModal() { $("webhook-modal").classList.add("hidden"); }
  $("open-webhook-modal-btn").addEventListener("click", openWebhookModal);
  $("close-webhook-modal-btn").addEventListener("click", closeWebhookModal);
  $("cancel-webhook-modal-btn").addEventListener("click", closeWebhookModal);

  $("test-webhook-btn").addEventListener("click", async () => {
    $("webhook-err").textContent = "";
    $("webhook-msg").textContent = "Sending test...";
    const res = await apiFetch("/api/v1/alerts/webhook", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ url: $("webhook-url").value.trim(), test: true }),
    });
    const data = await res.json();
    if (!res.ok) {
      $("webhook-msg").textContent = "";
      $("webhook-err").textContent = data.error || "Test failed";
      return;
    }
    $("webhook-msg").textContent = (data.ok ? "OK: " : "Failed: ") + (data.message || "");
  });

  $("webhook-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    $("webhook-err").textContent = "";
    const res = await apiFetch("/api/v1/alerts/webhook", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ url: $("webhook-url").value.trim(), test: false }),
    });
    const data = await res.json();
    if (!res.ok) {
      $("webhook-err").textContent = data.error || "Failed to save webhook";
      return;
    }
    closeWebhookModal();
  });

  $("key-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    $("key-modal-err").textContent = "";
    const name = $("key-name").value.trim() || "app-client";
    const qps_limit = parseInt($("key-qps").value, 10) || 60;
    const allowed_services = Array.from($("key-services-list").querySelectorAll("input[type=checkbox]:checked"))
      .map((cb) => cb.value);
    const res = await apiFetch("/api/v1/keys", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name, qps_limit, allowed_services }),
    });
    const data = await res.json();
    if (!res.ok) {
      $("key-modal-err").textContent = data.error || "Failed to issue API key";
      return;
    }
    if (data.secret) {
      $("new-key-value").textContent = data.secret;
      $("new-key-box").classList.remove("hidden");
    }
    $("key-name").value = "";
    closeKeyModal();
    refreshAll();
  });

  $("copy-new-key").addEventListener("click", () => {
    const value = $("new-key-value").textContent;
    if (value && navigator.clipboard) navigator.clipboard.writeText(value);
  });

  $("test-up-btn").addEventListener("click", async () => {
    $("up-probe-msg").textContent = "Probing...";
    const kind = $("up-kind").value;
    const base_url = $("up-url").value.trim();
    const api_key = $("up-key").value.trim();
    let res;
    if (kind === "self_hosted") {
      res = await apiFetch("/api/v1/endpoints", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          name: $("up-name").value.trim() || "probe",
          base_url,
          api_key,
          protocol: "openai_http",
          test: true,
        }),
      });
    } else {
      res = await apiFetch("/api/v1/upstreams/test", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ base_url, api_key }),
      });
    }
    const data = await res.json();
    if (!res.ok) {
      $("up-probe-msg").textContent = "Error: " + (data.error || res.status);
      return;
    }
    $("up-probe-msg").textContent = (data.reachable ? "Reachable: " : "Unreachable: ") +
      (data.message || "") + ((data.models || []).length ? " · models: " + data.models.join(", ") : "");
  });

  $("upstream-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    $("up-modal-err").textContent = "";
    const kind = $("up-kind").value;
    const name = $("up-name").value.trim();
    const base_url = $("up-url").value.trim();
    if (!name || !base_url) {
      $("up-modal-err").textContent = "Name and Base URL are required";
      return;
    }
    const models = $("up-models").value.split(",").map((s) => s.trim()).filter(Boolean);
    const api_key = $("up-key").value.trim();
    let res;
    if (kind === "self_hosted") {
      res = await apiFetch("/api/v1/endpoints", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ id: editingEndpointID, name, base_url, api_key, models, protocol: "openai_http", test: false }),
      });
    } else {
      res = await apiFetch("/api/v1/upstreams", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ name, base_url, api_key, models }),
      });
    }
    const data = await res.json();
    if (!res.ok) {
      $("up-modal-err").textContent = data.error || ("Error: " + res.status);
      return;
    }
    $("up-name").value = "";
    $("up-url").value = "";
    $("up-key").value = "";
    $("up-models").value = "";
    closeUpModal();
    refreshAll();
  });

  checkAuthAndRefresh();
  setInterval(() => {
    const loginPage = $("login-page");
    if (currentView !== "ext" && (!loginPage || loginPage.classList.contains("hidden"))) {
      checkAuthAndRefresh();
    }
  }, 5000);
})();
