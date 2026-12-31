import { $, badge, svgNode, SERIES_COLORS, copyToClipboard, showToast, formatTimestamp } from "./dom.js";
import { apiFetch } from "./api.js";
import { state, slicePage, triggerRefresh, navigateToView } from "./state.js";

export function renderStatus(s) {
  $("version-badge").textContent = "v" + (s.version || "dev");
  const sec = s.security_protocol || "unknown";
  $("security-badge").textContent = "Security: " + sec;
  $("security-badge").className = "badge " + (sec === "tls" ? "badge-green" : "badge-amber");

  $("stat-nodes").textContent = String(s.online_nodes ?? 0);
  $("stat-models").textContent = String(s.available_models ?? 0);
  $("stat-deployments").textContent = String(s.deployments_count ?? 0);
  $("stat-gpus").textContent = String(s.total_accelerators ?? 0);
  if ($("stat-grpc")) {
    $("stat-grpc").textContent = s.grpc_addr || "--";
    $("stat-grpc").title = s.grpc_addr || "";
  }
  $("stat-upstreams").textContent = String(s.upstreams_count ?? 0);
  $("stat-reg-models").textContent = String(s.registered_models ?? 0);
  $("stat-endpoints").textContent = `${s.endpoints_online ?? 0} / ${s.endpoints_count ?? 0}`;
  const baseOrigin = (s.public_http_url || "").replace(/\/+$/, "") || window.location.origin;
  state.publicHTTPURL = baseOrigin;
  $("unified-endpoint").textContent = baseOrigin + "/v1/chat/completions";
  $("unified-endpoint").title = baseOrigin + "/v1/chat/completions";
}

export function renderMetrics(m) {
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

export function renderAlerts(data) {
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
  slicePage("alerts", alerts, "alerts-pager", () => renderAlerts(state.alertsData), 10).forEach((a) => {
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
      ts.textContent = formatTimestamp(a.last_seen_at);
      ts.title = `UTC: ${a.last_seen_at}`;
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
        triggerRefresh();
      });
      right.appendChild(ack);
    }
    row.appendChild(main);
    row.appendChild(right);
    box.appendChild(row);
  });
}

export function initOverviewEvents() {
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
  function closeWebhookModal() {
    $("webhook-modal").classList.add("hidden");
  }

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
    showToast("Alert webhook saved", "success");
  });

  document.querySelectorAll(".clickable[data-nav]").forEach((el) => {
    el.addEventListener("click", () => navigateToView(el.dataset.nav));
  });

  if ($("copy-unified-endpoint-btn")) {
    $("copy-unified-endpoint-btn").addEventListener("click", () => {
      copyToClipboard($("unified-endpoint").textContent, $("copy-unified-endpoint-btn"));
    });
  }
  if ($("copy-grpc-addr-btn")) {
    $("copy-grpc-addr-btn").addEventListener("click", () => {
      copyToClipboard($("stat-grpc").textContent, $("copy-grpc-addr-btn"));
    });
  }
}
