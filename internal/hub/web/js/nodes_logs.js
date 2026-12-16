import { $, copyToClipboard, showToast, bindInlineConfirm } from "./dom.js";
import { apiFetch } from "./api.js";
import { state, slicePage, navigateToView, triggerRefresh } from "./state.js";

let openActionHelp = {}; // nodeId -> actionName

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
      const helpHost = document.createElement("div");

      const renderHelpBox = (act) => {
        helpHost.innerHTML = "";
        if (!act) return;
        const box = document.createElement("div");
        box.className = "action-help-box";
        const head = document.createElement("div");
        head.className = "action-help-head";
        const title = document.createElement("strong");
        title.textContent = act.name;
        const closeBtn = document.createElement("button");
        closeBtn.type = "button";
        closeBtn.className = "btn btn-ghost btn-xs";
        closeBtn.textContent = "✕";
        closeBtn.addEventListener("click", () => {
          delete openActionHelp[node.node_id];
          renderNodes(state.nodes);
        });
        head.appendChild(title);
        head.appendChild(closeBtn);
        box.appendChild(head);

        const desc = document.createElement("div");
        desc.textContent = act.description || "No description provided.";
        box.appendChild(desc);

        const params = act.param_names || [];
        const pLine = document.createElement("div");
        pLine.className = "item-meta";
        pLine.textContent = params.length
          ? `Required params: ${params.join(", ")}`
          : "Parameters: none (1-click execution)";
        box.appendChild(pLine);

        const sampleParams = {};
        params.forEach((p) => { sampleParams[p] = `<${p}>`; });
        const payload = params.length ? { action: act.name, params: sampleParams } : { action: act.name };
        const apiPre = document.createElement("div");
        apiPre.className = "action-help-api";
        apiPre.textContent = `POST /api/v1/nodes/${node.node_id}/actions  ${JSON.stringify(payload)}`;
        box.appendChild(apiPre);
        helpHost.appendChild(box);
      };

      const activeHelpName = openActionHelp[node.node_id] || "";
      let activeHelpAct = null;

      node.actions.forEach((act) => {
        const chip = document.createElement("div");
        chip.className = "action-chip";
        const params = act.param_names || [];

        const runBtn = document.createElement("button");
        runBtn.type = "button";
        runBtn.className = "action-chip-run";
        runBtn.textContent = act.name;
        runBtn.addEventListener("click", () => {
          if (params.length) {
            openActionModal(node.node_id, act);
          } else {
            executeAction(node.node_id, act.name, {}, 0);
          }
        });

        const helpBtn = document.createElement("button");
        helpBtn.type = "button";
        helpBtn.className = "action-chip-help" + (activeHelpName === act.name ? " active" : "");
        helpBtn.textContent = "?";
        helpBtn.title = "Show action description & API usage";
        helpBtn.addEventListener("click", (e) => {
          e.stopPropagation();
          if (openActionHelp[node.node_id] === act.name) {
            delete openActionHelp[node.node_id];
          } else {
            openActionHelp[node.node_id] = act.name;
          }
          renderNodes(state.nodes);
        });

        if (activeHelpName === act.name) {
          activeHelpAct = act;
        }
        chip.appendChild(runBtn);
        chip.appendChild(helpBtn);
        chips.appendChild(chip);
      });

      aSec.appendChild(chips);
      renderHelpBox(activeHelpAct);
      aSec.appendChild(helpHost);
      card.appendChild(aSec);
    }

    const footer = document.createElement("div");
    footer.className = "action-row";
    footer.style.justifyContent = "space-between";
    const logBtn = document.createElement("button");
    logBtn.className = "btn btn-ghost";
    logBtn.textContent = "Inspect Agent Logs →";
    logBtn.addEventListener("click", () => {
      $("log-source-select").value = "node:" + node.node_id;
      navigateToView("logs");
    });
    const revokeBtn = document.createElement("button");
    revokeBtn.className = "btn btn-danger btn-xs";
    revokeBtn.textContent = "Revoke Node";
    bindInlineConfirm(revokeBtn, async () => {
      const res = await apiFetch(`/api/v1/nodes/${encodeURIComponent(node.node_id)}/revoke`, { method: "POST" });
      if (res.ok) {
        showToast(`Revoked & disconnected node "${node.node_id}"`, "success");
        triggerRefresh();
      } else {
        showToast("Failed to revoke node", "error");
      }
    }, "Confirm Revoke?");
    footer.appendChild(logBtn);
    footer.appendChild(revokeBtn);
    card.appendChild(footer);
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

async function refreshEnrollmentTokens() {
  const box = $("enroll-tokens-list");
  if (!box) return;
  try {
    const res = await apiFetch("/api/v1/enrollment-tokens");
    const data = await res.json();
    const list = data.tokens || [];
    box.innerHTML = "";
    if (!list.length) {
      const empty = document.createElement("div");
      empty.className = "empty-state";
      empty.textContent = "No enrollment tokens yet. Generate one above to add a new node.";
      box.appendChild(empty);
      return;
    }
    list.forEach((tok) => {
      const row = document.createElement("div");
      row.className = "item-row";
      const left = document.createElement("div");
      left.className = "item-main";
      const titleRow = document.createElement("div");
      titleRow.className = "badge-row";
      const strong = document.createElement("strong");
      strong.textContent = tok.name || tok.id;
      titleRow.appendChild(strong);
      const roleB = document.createElement("span");
      roleB.className = "badge " + (tok.role === "cloud" ? "badge-blue" : "badge-neutral");
      roleB.textContent = "role:" + (tok.role || "edge");
      titleRow.appendChild(roleB);
      const usesText = tok.max_uses > 0 ? `${tok.used_count}/${tok.max_uses} uses` : `${tok.used_count}/∞ uses`;
      const exhausted = tok.max_uses > 0 && tok.used_count >= tok.max_uses;
      const expired = tok.expires_at && new Date(tok.expires_at).getTime() < Date.now();
      const stB = document.createElement("span");
      stB.className = "badge " + (expired || exhausted ? "badge-amber" : "badge-green");
      stB.textContent = expired ? "expired" : exhausted ? "used" : usesText;
      titleRow.appendChild(stB);
      left.appendChild(titleRow);

      const meta = document.createElement("div");
      meta.className = "item-meta";
      meta.textContent = `${tok.token_prefix}… · expires ${tok.expires_at ? tok.expires_at.replace("T", " ") : "-"} · created ${tok.created_at ? tok.created_at.replace("T", " ") : "-"}`;
      left.appendChild(meta);

      const delBtn = document.createElement("button");
      delBtn.type = "button";
      delBtn.className = "btn btn-danger btn-xs";
      delBtn.textContent = "Revoke";
      delBtn.addEventListener("click", async () => {
        await apiFetch(`/api/v1/enrollment-tokens?id=${encodeURIComponent(tok.id)}`, { method: "DELETE" });
        refreshEnrollmentTokens();
      });
      row.appendChild(left);
      row.appendChild(delBtn);
      box.appendChild(row);
    });
  } catch (err) {
    box.textContent = "Failed to load enrollment tokens: " + err.message;
  }
}

function openEnrollModal() {
  $("enroll-modal-err").textContent = "";
  $("enroll-result-box").classList.add("hidden");
  $("enroll-modal").classList.remove("hidden");
  refreshEnrollmentTokens();
}

function closeEnrollModal() {
  $("enroll-modal").classList.add("hidden");
}

export function initNodesAndLogsEvents() {
  $("clear-action-btn").addEventListener("click", () => {
    $("action-output").textContent = "";
  });
  $("fetch-logs-btn").addEventListener("click", fetchLogs);
  $("log-source-select").addEventListener("change", fetchLogs);

  if ($("open-enroll-modal-btn")) {
    $("open-enroll-modal-btn").addEventListener("click", openEnrollModal);
    $("close-enroll-modal-btn").addEventListener("click", closeEnrollModal);
    $("copy-enroll-cmd").addEventListener("click", () => {
      copyToClipboard($("enroll-cmd-value").textContent, $("copy-enroll-cmd"));
    });
    $("enroll-form").addEventListener("submit", async (e) => {
      e.preventDefault();
      $("enroll-modal-err").textContent = "";
      const name = $("enroll-name").value.trim() || "node-join";
      const role = $("enroll-role").value || "edge";
      const ttl_minutes = parseInt($("enroll-ttl").value, 10) || 30;
      const rawMax = parseInt($("enroll-max-uses").value, 10);
      const max_uses = Number.isNaN(rawMax) ? 1 : rawMax;
      const res = await apiFetch("/api/v1/enrollment-tokens", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ name, role, ttl_minutes, max_uses }),
      });
      const data = await res.json();
      if (!res.ok) {
        $("enroll-modal-err").textContent = data.error || "Failed to generate enrollment token";
        return;
      }
      $("enroll-cmd-value").textContent = data.join_command || "";
      $("enroll-result-box").classList.remove("hidden");
      $("enroll-name").value = "";
      refreshEnrollmentTokens();
    });
  }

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
