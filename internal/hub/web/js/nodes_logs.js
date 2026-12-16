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
        if (act.description) btn.title = act.description;
        btn.addEventListener("click", () => {
          if (act.param_names && act.param_names.length) {
            openActionModal(node.node_id, act);
          } else {
            executeAction(node.node_id, act.name, {}, 0);
          }
        });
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

let pendingActionCtx = null;

function paramPlaceholder(paramName) {
  switch (paramName) {
    case "model":
      return "e.g. google/gemma-4-12b or qwen2.5:7b";
    case "container":
      return "e.g. ailoom-edge-gpu-01-qwen-0";
    case "tail":
      return "e.g. 100";
    case "namespace":
      return "e.g. ailoom";
    case "pod":
      return "e.g. ailoom-edge-gpu-01-qwen-0-xxx";
    default:
      return `Enter ${paramName}`;
  }
}

function openActionModal(nodeId, act) {
  pendingActionCtx = { nodeId, act };
  $("act-modal-title").textContent = `Run Action: ${act.name}`;
  $("act-modal-desc").textContent = `Node: ${nodeId}` + (act.description ? ` · ${act.description}` : "");
  $("act-modal-err").textContent = "";
  $("act-timeout-sec").value = "";
  const container = $("act-params-container");
  container.innerHTML = "";
  (act.param_names || []).forEach((p) => {
    const row = document.createElement("div");
    row.className = "form-row";
    const lbl = document.createElement("label");
    lbl.textContent = `${p} *`;
    const input = document.createElement("input");
    input.dataset.paramName = p;
    input.placeholder = paramPlaceholder(p);
    if (p === "tail") input.value = "100";
    if (p === "namespace") input.value = "ailoom";
    row.appendChild(lbl);
    row.appendChild(input);
    container.appendChild(row);
  });
  $("action-modal").classList.remove("hidden");
  const firstInput = container.querySelector("input");
  if (firstInput) firstInput.focus();
}

function closeActionModal() {
  $("action-modal").classList.add("hidden");
  pendingActionCtx = null;
}

async function executeAction(nodeId, actionName, params, timeoutMs) {
  $("action-output").textContent = `Running ${actionName} on ${nodeId}...`;
  const payload = { action: actionName, params };
  if (timeoutMs > 0) payload.timeout_ms = timeoutMs;
  const res = await apiFetch(`/api/v1/nodes/${encodeURIComponent(nodeId)}/actions`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(payload),
  });
  const data = await res.json();
  $("action-output").textContent =
    `node=${nodeId} action=${actionName} exit_code=${data.exit_code ?? res.status}\n` +
    (data.error ? `error: ${data.error}\n` : "") +
    (!data.error && data.error_message ? `error: ${data.error_message}\n` : "") +
    (data.stdout ? `\n--- stdout ---\n${data.stdout}` : "") +
    (data.stderr ? `\n--- stderr ---\n${data.stderr}` : "");
  return { ok: res.ok, status: res.status, data };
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

  $("close-act-modal-btn").addEventListener("click", closeActionModal);
  $("cancel-act-modal-btn").addEventListener("click", closeActionModal);
  $("action-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    if (!pendingActionCtx) return;
    $("act-modal-err").textContent = "";
    const params = {};
    const inputs = Array.from($("act-params-container").querySelectorAll("input[data-param-name]"));
    for (const inp of inputs) {
      const val = inp.value.trim();
      if (!val) {
        $("act-modal-err").textContent = `Parameter "${inp.dataset.paramName}" is required`;
        inp.focus();
        return;
      }
      params[inp.dataset.paramName] = val;
    }
    const rawTimeout = parseInt($("act-timeout-sec").value, 10);
    const timeoutMs = !Number.isNaN(rawTimeout) && rawTimeout > 0 ? rawTimeout * 1000 : 0;

    const btn = $("run-act-submit-btn");
    btn.disabled = true;
    btn.textContent = "Running...";
    try {
      const { ok, data } = await executeAction(pendingActionCtx.nodeId, pendingActionCtx.act.name, params, timeoutMs);
      if (!ok) {
        $("act-modal-err").textContent = data.error || data.error_message || "Action validation failed";
        return;
      }
      closeActionModal();
    } catch (err) {
      $("act-modal-err").textContent = "Network error: " + err.message;
    } finally {
      btn.disabled = false;
      btn.textContent = "Run Action";
    }
  });
}
