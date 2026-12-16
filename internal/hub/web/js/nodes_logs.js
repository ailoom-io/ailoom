import { $ } from "./dom.js";
import { apiFetch } from "./api.js";
import { state, slicePage, navigateToView } from "./state.js";

export function renderNodes(nodes) {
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
  slicePage("nodes", nodes, "nodes-pager", () => renderNodes(state.nodes), 8).forEach((node) => {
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
        const models = (m.models && m.models.length ? m.models : (m.model_id ? [m.model_id] : ["(none)"])).join(", ");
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
      navigateToView("logs");
    });
    card.appendChild(logBtn);
    box.appendChild(card);
  });
}

export function renderLogSources(nodes) {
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

export async function fetchLogs() {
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

export function initNodesAndLogsEvents() {
  $("clear-action-btn").addEventListener("click", () => {
    $("action-output").textContent = "";
  });
  $("fetch-logs-btn").addEventListener("click", fetchLogs);
  $("log-source-select").addEventListener("change", fetchLogs);
}
