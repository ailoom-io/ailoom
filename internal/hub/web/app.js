(() => {
  const $ = (id) => document.getElementById(id);
  const views = ["overview", "nodes", "models", "serving", "playground", "logs", "ext"];
  const titles = {
    overview: "Overview",
    nodes: "Edge Nodes & Actions",
    models: "Models & Deployments",
    serving: "Unified Serving, Auth & Upstreams",
    playground: "Live Inference Playground",
    logs: "Hub & Agent Runtime Logs",
  };

  let currentView = "overview";
  let currentAbort = null;
  let cachedNodes = [];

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
      // 登录态：已验证（或无鉴权模式）时隐藏 Sign In，仅在有本地凭据时显示 Sign Out
      $("login-open-btn").classList.toggle("hidden", auth.authenticated);
      $("logout-btn").classList.toggle("hidden", !getToken());

      if (auth.auth_enabled && !auth.authenticated) {
        $("login-modal").classList.remove("hidden");
        return;
      }
      await refreshAll();
    } catch (err) {
      $("action-output").textContent = "Failed to connect Hub: " + err.message;
    }
  }

  async function refreshAll() {
    const [statusR, nodesR, modelsR, regMdlR, depR, keysR, upR, epsR, extR, metricsR, alertsR] = await Promise.all([
      apiFetch("/api/v1/status"),
      apiFetch("/api/v1/nodes"),
      apiFetch("/v1/models"),
      apiFetch("/api/v1/models"),
      apiFetch("/api/v1/deployments"),
      apiFetch("/api/v1/keys"),
      apiFetch("/api/v1/upstreams"),
      apiFetch("/api/v1/endpoints"),
      apiFetch("/api/v1/extensions"),
      apiFetch("/api/v1/metrics"),
      apiFetch("/api/v1/alerts"),
    ]);
    if (statusR.status === 401) {
      $("login-modal").classList.remove("hidden");
      return;
    }

    const status = await statusR.json();
    const nodesData = await nodesR.json();
    const openAIModels = await modelsR.json();
    const regModels = await regMdlR.json();
    const deps = await depR.json();
    const keys = await keysR.json();
    const ups = await upR.json();
    const eps = await epsR.json();
    const exts = await extR.json();
    const metrics = await metricsR.json();
    const alerts = await alertsR.json();

    cachedNodes = nodesData.nodes || [];
    renderStatus(status);
    renderNodes(cachedNodes);
    renderLogSources(cachedNodes);
    renderModelSelect(openAIModels.data || []);
    renderRegisteredModels(regModels.models || []);
    renderDeployments(deps.deployments || []);
    renderAPIKeys(keys.keys || []);
    renderUpstreams(ups.upstreams || []);
    renderEndpoints(eps.endpoints || []);
    renderExtensions(exts.extensions || []);
    renderMetrics(metrics);
    renderAlerts(alerts);
    renderCurlSnippet(keys.keys || [], openAIModels.data || []);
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
      empty.textContent = "No edge nodes connected yet. Start ailoom-agent to connect.";
      box.appendChild(empty);
      return;
    }
    nodes.forEach((node) => {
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

  function renderRegisteredModels(models) {
    const box = $("models-list");
    box.innerHTML = "";
    if (!models.length) {
      box.innerHTML = '<div class="empty-state">No registered models yet.</div>';
      return;
    }
    models.forEach((m) => {
      const row = document.createElement("div");
      row.className = "item-row";
      const left = document.createElement("div");
      const title = document.createElement("div");
      title.textContent = `${m.name} (${m.version})`;
      const meta = document.createElement("div");
      meta.className = "item-meta";
      meta.textContent = `id=${m.id} · framework=${m.framework}` + (m.source_url ? ` · ${m.source_url}` : "");
      left.appendChild(title);
      left.appendChild(meta);

      const del = document.createElement("button");
      del.className = "btn btn-danger";
      del.textContent = "Delete";
      del.addEventListener("click", async () => {
        await apiFetch(`/api/v1/models?id=${encodeURIComponent(m.id)}`, { method: "DELETE" });
        refreshAll();
      });
      row.appendChild(left);
      row.appendChild(del);
      box.appendChild(row);
    });
  }

  function renderDeployments(deps) {
    const box = $("deployments-list");
    box.innerHTML = "";
    if (!deps.length) {
      box.innerHTML = '<div class="empty-state">No deployments created yet.</div>';
      return;
    }
    deps.forEach((d) => {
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

  function renderAPIKeys(keys) {
    const box = $("keys-list");
    box.innerHTML = "";
    if (!keys.length) {
      box.innerHTML = '<div class="empty-state">No dynamically issued API keys yet.</div>';
      return;
    }
    keys.forEach((k) => {
      const row = document.createElement("div");
      row.className = "item-row";
      const left = document.createElement("div");
      const title = document.createElement("div");
      title.textContent = `${k.name} (QPS: ${k.qps_limit})`;
      const code = document.createElement("code");
      code.textContent = `${k.key_prefix}…${k.key_last4}`;
      const meta = document.createElement("div");
      meta.className = "item-meta";
      meta.textContent = `id=${k.id} · hash-only storage · created ${k.created_at}`;
      left.appendChild(title);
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

  function renderUpstreams(ups) {
    const box = $("upstreams-list");
    box.innerHTML = "";
    if (!ups.length) {
      box.innerHTML = '<div class="empty-state">No third-party upstream providers configured.</div>';
      return;
    }
    ups.forEach((u) => {
      const row = document.createElement("div");
      row.className = "item-row";
      const left = document.createElement("div");
      const title = document.createElement("div");
      title.textContent = `${u.name} (${u.base_url})`;
      const meta = document.createElement("div");
      meta.className = "item-meta";
      meta.textContent = `models: ${(u.models || []).join(", ")}`;
      left.appendChild(title);
      left.appendChild(meta);

      const del = document.createElement("button");
      del.className = "btn btn-danger";
      del.textContent = "Delete";
      del.addEventListener("click", async () => {
        await apiFetch(`/api/v1/upstreams?name=${encodeURIComponent(u.name)}`, { method: "DELETE" });
        refreshAll();
      });
      row.appendChild(left);
      row.appendChild(del);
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

  function badgeRow(items) {
    const row = document.createElement("div");
    row.className = "badge-row";
    items.forEach(([text, cls]) => {
      const b = document.createElement("span");
      b.className = "badge " + cls;
      b.textContent = text;
      row.appendChild(b);
    });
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
    if (!nodes.length || timestamps.length < 2) {
      const text = svgNode("text", { x: 320, y: 84, "text-anchor": "middle", fill: "#8b9bb4", "font-size": 12 });
      text.textContent = "No GPU samples yet (nodes offline or sampling just started)";
      svg.appendChild(text);
      return;
    }
    const W = 640, H = 160, padL = 32, padR = 10, padT = 12, padB = 20;
    const xAt = (i) => padL + (W - padL - padR) * (timestamps.length <= 1 ? 0 : i / (timestamps.length - 1));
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
      values.forEach((v, i) => {
        if (v < 0) {
          open = false;
          return;
        }
        d += (open ? "L" : "M") + xAt(i).toFixed(1) + " " + yAt(v).toFixed(1) + " ";
        open = true;
      });
      if (d) {
        svg.appendChild(svgNode("path", { d, fill: "none", stroke: color, "stroke-width": 2, "stroke-linejoin": "round" }));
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
      return;
    }
    alerts.slice(0, 40).forEach((a) => {
      const row = document.createElement("div");
      row.className = "item-row";
      const left = document.createElement("div");
      const title = document.createElement("div");
      title.textContent = `${a.category} · ${a.target}`;
      const statusCls = a.status === "firing" ? "badge-red" : (a.status === "acked" ? "badge-amber" : "badge-neutral");
      const badges = [[a.status, statusCls], [a.severity, a.severity === "critical" ? "badge-red" : "badge-amber"]];
      if (a.count > 1) badges.push(["x" + a.count, "badge-neutral"]);
      const meta = document.createElement("div");
      meta.className = "item-meta";
      meta.textContent = `${a.message} · last seen ${a.last_seen_at}`;
      left.appendChild(title);
      left.appendChild(badgeRow(badges));
      left.appendChild(meta);

      const actions = document.createElement("div");
      actions.className = "action-row";
      if (a.status === "firing") {
        const ack = document.createElement("button");
        ack.className = "btn btn-secondary";
        ack.textContent = "Ack";
        ack.addEventListener("click", async () => {
          await apiFetch("/api/v1/alerts/ack", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ id: a.id }),
          });
          refreshAll();
        });
        actions.appendChild(ack);
      }
      row.appendChild(left);
      row.appendChild(actions);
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
    try {
      const res = await apiFetch("/v1/chat/completions", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        signal: currentAbort.signal,
        body: JSON.stringify({ model, stream: true, messages: [{ role: "user", content: prompt }] }),
      });
      if (!res.ok) {
        $("infer-output").textContent = `HTTP ${res.status}: ` + (await res.text());
        return;
      }
      const reader = res.body.getReader();
      const decoder = new TextDecoder();
      while (true) {
        const { done, value } = await reader.read();
        if (done) break;
        $("infer-output").textContent += decoder.decode(value, { stream: true });
        $("infer-output").scrollTop = $("infer-output").scrollHeight;
      }
    } catch (err) {
      $("infer-output").textContent += err.name === "AbortError" ? "\n[cancelled]" : "\n[error] " + err.message;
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
  $("fetch-logs-btn").addEventListener("click", fetchLogs);
  $("log-source-select").addEventListener("change", fetchLogs);

  $("login-open-btn").addEventListener("click", () => $("login-modal").classList.remove("hidden"));
  $("login-cancel-btn").addEventListener("click", () => $("login-modal").classList.add("hidden"));
  $("logout-btn").addEventListener("click", async () => {
    try { await apiFetch("/api/v1/auth/logout", { method: "POST" }); } catch (_) {}
    setToken("");
    checkAuthAndRefresh();
  });
  $("login-submit-btn").addEventListener("click", async () => {
    $("login-err").textContent = "";
    const payload = {
      username: $("login-user").value.trim(),
      password: $("login-pass").value,
      api_key: $("login-key").value.trim(),
    };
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
    $("login-modal").classList.add("hidden");
    $("login-pass").value = "";
    $("login-key").value = "";
    checkAuthAndRefresh();
  });

  $("add-model-btn").addEventListener("click", async () => {
    const name = $("mdl-name").value.trim();
    if (!name) return;
    await apiFetch("/api/v1/models", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        name,
        version: $("mdl-version").value.trim() || "v1.0.0",
        framework: $("mdl-framework").value,
        source_url: $("mdl-url").value.trim(),
      }),
    });
    $("mdl-name").value = "";
    refreshAll();
  });

  $("add-dep-btn").addEventListener("click", async () => {
    const name = $("dep-name").value.trim();
    const model_id = $("dep-model").value.trim();
    if (!name || !model_id) return;
    await apiFetch("/api/v1/deployments", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        name,
        model_id,
        engine: $("dep-engine").value.trim() || "vllm",
        target_node: $("dep-target").value.trim() || "auto",
        replicas: parseInt($("dep-replicas").value, 10) || 1,
        strategy: $("dep-strategy").value || "spread",
        weight: parseInt($("dep-weight").value, 10) || 100,
        sha256: $("dep-sha").value.trim(),
      }),
    });
    $("dep-name").value = "";
    refreshAll();
  });

  $("create-key-btn").addEventListener("click", async () => {
    const name = $("key-name").value.trim() || "app-client";
    const qps_limit = parseInt($("key-qps").value, 10) || 60;
    const res = await apiFetch("/api/v1/keys", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name, qps_limit }),
    });
    const data = await res.json();
    if (res.ok && data.secret) {
      $("new-key-value").textContent = data.secret;
      $("new-key-box").classList.remove("hidden");
    }
    $("key-name").value = "";
    refreshAll();
  });

  $("copy-new-key").addEventListener("click", () => {
    const value = $("new-key-value").textContent;
    if (value && navigator.clipboard) navigator.clipboard.writeText(value);
  });

  $("test-up-btn").addEventListener("click", async () => {
    $("up-probe-msg").textContent = "Probing...";
    const res = await apiFetch("/api/v1/upstreams/test", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ base_url: $("up-url").value.trim(), api_key: $("up-key").value.trim() }),
    });
    const data = await res.json();
    $("up-probe-msg").textContent = (data.reachable ? "Reachable: " : "Unreachable: ") + (data.message || "");
  });

  $("add-up-btn").addEventListener("click", async () => {
    const name = $("up-name").value.trim();
    const base_url = $("up-url").value.trim();
    if (!name || !base_url) return;
    const models = $("up-models").value.split(",").map((s) => s.trim()).filter(Boolean);
    await apiFetch("/api/v1/upstreams", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name, base_url, api_key: $("up-key").value.trim(), models }),
    });
    $("up-name").value = "";
    $("up-key").value = "";
    refreshAll();
  });

  function endpointPayload(test) {
    return {
      name: $("ep-name").value.trim() || "probe",
      base_url: $("ep-url").value.trim(),
      api_key: $("ep-key").value.trim(),
      models: $("ep-models").value.split(",").map((s) => s.trim()).filter(Boolean),
      protocol: "openai_http",
      test,
    };
  }

  $("test-ep-btn").addEventListener("click", async () => {
    $("ep-probe-msg").textContent = "Probing...";
    const res = await apiFetch("/api/v1/endpoints", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(endpointPayload(true)),
    });
    const data = await res.json();
    if (!res.ok) {
      $("ep-probe-msg").textContent = "Error: " + (data.error || res.status);
      return;
    }
    $("ep-probe-msg").textContent = (data.reachable ? "Reachable: " : "Unreachable: ") +
      (data.message || "") + ((data.models || []).length ? " · models: " + data.models.join(", ") : "");
  });

  $("add-ep-btn").addEventListener("click", async () => {
    const payload = endpointPayload(false);
    if (!payload.name || !payload.base_url) return;
    const res = await apiFetch("/api/v1/endpoints", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload),
    });
    const data = await res.json();
    $("ep-probe-msg").textContent = res.ok
      ? `Registered ${data.name} (status: ${data.status})`
      : "Error: " + (data.error || res.status);
    if (res.ok) {
      $("ep-name").value = "";
      $("ep-key").value = "";
    }
    refreshAll();
  });

  checkAuthAndRefresh();
  setInterval(() => {
    if (currentView !== "ext" && $("login-modal").classList.contains("hidden")) {
      checkAuthAndRefresh();
    }
  }, 5000);
})();
