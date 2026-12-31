import { $, copyToClipboard, showToast, bindInlineConfirm, formatTimestamp } from "./dom.js";
import { apiFetch } from "./api.js";
import { state, slicePage, navigateToView, triggerRefresh } from "./state.js";

let openActionHelp = {}; // nodeId -> actionName
let activeDetailNodeID = "";
let pendingActionCtx = null;

function collectNodeModels(node) {
  const out = [];
  const seen = new Set();
  (node.models || []).forEach((m) => {
    const list = m.models && m.models.length ? m.models : m.model_id ? [m.model_id] : [];
    list.forEach((name) => {
      if (name && !seen.has(name)) {
        seen.add(name);
        out.push(name);
      }
    });
  });
  return out;
}

function filterNodes(nodes) {
  const q = ($("node-search-input")?.value || "").trim().toLowerCase();
  const role = ($("node-role-filter")?.value || "").trim().toLowerCase();
  return (nodes || []).filter((n) => {
    if (role && (n.role || "edge").toLowerCase() !== role) return false;
    if (!q) return true;
    const hay = [
      n.node_id,
      n.role || "edge",
      ...(n.capabilities || []),
      ...Object.entries(n.labels || {}).map(([k, v]) => `${k}=${v}`),
      ...(n.gpus || []).map((g) => g.name),
      ...collectNodeModels(n),
    ]
      .join(" ")
      .toLowerCase();
    return hay.includes(q);
  });
}

export function renderNodes(nodes) {
  const tbody = $("nodes-tbody");
  if (!tbody) return;
  tbody.innerHTML = "";

  const filtered = filterNodes(nodes);
  if (!filtered.length) {
    const tr = document.createElement("tr");
    const td = document.createElement("td");
    td.colSpan = 5;
    td.className = "empty-state";
    td.textContent = nodes.length
      ? "No compute nodes match your filter."
      : 'No compute nodes connected yet. Click "+ Add Node" to enroll a node.';
    tr.appendChild(td);
    tbody.appendChild(tr);
    if ($("nodes-pager")) $("nodes-pager").innerHTML = "";
    refreshOpenNodeDetail();
    return;
  }

  slicePage("nodes", filtered, "nodes-pager", () => renderNodes(state.nodes), 12).forEach((node) => {
    const tr = document.createElement("tr");

    // 1. Node identity & status
    const tdNode = document.createElement("td");
    const topLine = document.createElement("div");
    topLine.className = "badge-row";
    const nameBtn = document.createElement("button");
    nameBtn.type = "button";
    nameBtn.className = "node-link-btn";
    nameBtn.textContent = node.node_id;
    nameBtn.addEventListener("click", () => openNodeDetailModal(node.node_id));
    topLine.appendChild(nameBtn);

    const roleB = document.createElement("span");
    roleB.className = "badge " + (node.role === "cloud" ? "badge-blue" : "badge-neutral");
    roleB.textContent = node.role || "edge";
    topLine.appendChild(roleB);

    const statusB = document.createElement("span");
    statusB.className = "badge " + (node.inference_ready ? "badge-green" : "badge-amber");
    statusB.textContent = node.inference_ready ? "ready" : "control";
    topLine.appendChild(statusB);
    tdNode.appendChild(topLine);

    if (node.labels && Object.keys(node.labels).length) {
      const sub = document.createElement("div");
      sub.className = "item-meta";
      sub.textContent = Object.entries(node.labels)
        .map(([k, v]) => `${k}=${v}`)
        .join(" · ");
      tdNode.appendChild(sub);
    }
    tr.appendChild(tdNode);

    // 2. Accelerators summary
    const tdGPU = document.createElement("td");
    const gpus = node.gpus || [];
    if (!gpus.length) {
      tdGPU.innerHTML = '<span class="hint">CPU only / no GPU</span>';
    } else {
      const wrap = document.createElement("div");
      wrap.className = "mini-gpu-cell";
      let usedMB = 0;
      let totalMB = 0;
      let utilSum = 0;
      let maxTemp = 0;
      gpus.forEach((g) => {
        usedMB += g.vram_used_mb || 0;
        totalMB += g.vram_total_mb || 0;
        utilSum += g.utilization_percent || 0;
        if ((g.temperature_c || 0) > maxTemp) maxTemp = g.temperature_c || 0;
      });
      const pct = totalMB > 0 ? Math.min(100, Math.round((usedMB / totalMB) * 100)) : 0;
      const avgUtil = Math.round(utilSum / gpus.length);
      const line1 = document.createElement("div");
      line1.textContent = `${gpus.length}× ${gpus[0].name}`;
      const line2 = document.createElement("div");
      line2.className = "item-meta";
      line2.textContent = `VRAM ${pct}% · Util ${avgUtil}% · ${Math.round(maxTemp)}°C`;
      const track = document.createElement("div");
      track.className = "progress-track";
      const fill = document.createElement("div");
      fill.className = "progress-fill" + (pct >= 95 ? " warn" : "");
      fill.style.width = pct + "%";
      track.appendChild(fill);
      wrap.appendChild(line1);
      wrap.appendChild(line2);
      wrap.appendChild(track);
      tdGPU.appendChild(wrap);
    }
    tr.appendChild(tdGPU);

    // 3. Instances / Models summary
    const tdInst = document.createElement("td");
    const insts = node.models || [];
    const readyCount = insts.filter((m) => (m.status || "ready") === "ready").length;
    const allModels = collectNodeModels(node);
    const instTop = document.createElement("div");
    instTop.className = "badge-row";
    const iBadge = document.createElement("span");
    iBadge.className = "badge " + (readyCount > 0 ? "badge-green" : "badge-neutral");
    iBadge.textContent = `${readyCount}/${insts.length} ready`;
    instTop.appendChild(iBadge);
    const mCount = document.createElement("span");
    mCount.className = "hint";
    mCount.textContent = `${allModels.length} model(s)`;
    instTop.appendChild(mCount);
    tdInst.appendChild(instTop);
    if (allModels.length) {
      const preview = document.createElement("div");
      preview.className = "item-meta";
      preview.textContent =
        allModels.slice(0, 2).join(", ") + (allModels.length > 2 ? ` +${allModels.length - 2} more` : "");
      tdInst.appendChild(preview);
    }
    tr.appendChild(tdInst);

    // 4. Whitelisted Actions count
    const tdAct = document.createElement("td");
    const acts = node.actions || [];
    tdAct.innerHTML = `<span class="badge badge-neutral">${acts.length} action(s)</span>`;
    tr.appendChild(tdAct);

    // 5. Operations
    const tdOps = document.createElement("td");
    const ops = document.createElement("div");
    ops.className = "action-row";
    ops.style.justifyContent = "flex-end";

    const manageBtn = document.createElement("button");
    manageBtn.type = "button";
    manageBtn.className = "btn btn-primary btn-xs";
    manageBtn.textContent = "Manage";
    manageBtn.addEventListener("click", () => openNodeDetailModal(node.node_id));
    ops.appendChild(manageBtn);

    const logBtn = document.createElement("button");
    logBtn.type = "button";
    logBtn.className = "btn btn-secondary btn-xs";
    logBtn.textContent = "Logs";
    logBtn.addEventListener("click", () => {
      $("log-source-select").value = "node:" + node.node_id;
      navigateToView("logs");
    });
    ops.appendChild(logBtn);

    const revokeBtn = document.createElement("button");
    revokeBtn.type = "button";
    revokeBtn.className = "btn btn-danger btn-xs";
    revokeBtn.textContent = "Revoke";
    bindInlineConfirm(
      revokeBtn,
      async () => {
        const res = await apiFetch(`/api/v1/nodes/${encodeURIComponent(node.node_id)}/revoke`, { method: "POST" });
        if (res.ok) {
          showToast(`Revoked & disconnected node "${node.node_id}"`, "success");
          if (activeDetailNodeID === node.node_id) closeNodeDetailModal();
          triggerRefresh();
        } else {
          showToast("Failed to revoke node", "error");
        }
      },
      "Confirm?",
    );
    ops.appendChild(revokeBtn);

    tdOps.appendChild(ops);
    tr.appendChild(tdOps);
    tbody.appendChild(tr);
  });

  refreshOpenNodeDetail();
}

function openNodeDetailModal(nodeId) {
  activeDetailNodeID = nodeId;
  renderNodeDetailModal(nodeId);
  $("node-detail-modal").classList.remove("hidden");
}

function closeNodeDetailModal() {
  activeDetailNodeID = "";
  $("node-detail-modal").classList.add("hidden");
}

function refreshOpenNodeDetail() {
  const modal = $("node-detail-modal");
  if (!activeDetailNodeID || !modal || modal.classList.contains("hidden")) return;
  renderNodeDetailModal(activeDetailNodeID);
}

function renderNodeDetailModal(nodeId) {
  const node = (state.nodes || []).find((n) => n.node_id === nodeId);
  const titleEl = $("node-detail-title");
  const badgesEl = $("node-detail-badges");
  const bodyEl = $("node-detail-content");
  if (!titleEl || !badgesEl || !bodyEl) return;

  titleEl.textContent = nodeId;
  badgesEl.innerHTML = "";
  bodyEl.innerHTML = "";

  if (!node) {
    bodyEl.innerHTML = '<div class="empty-state">This node is currently offline.</div>';
    return;
  }

  const addBadge = (text, cls) => {
    const b = document.createElement("span");
    b.className = "badge " + cls;
    b.textContent = text;
    badgesEl.appendChild(b);
  };
  addBadge("online", "badge-green");
  addBadge(node.inference_ready ? "inference ready" : "control only", node.inference_ready ? "badge-blue" : "badge-amber");
  addBadge("role:" + (node.role || "edge"), node.role === "cloud" ? "badge-blue" : "badge-neutral");
  if (node.capabilities && node.capabilities.length) addBadge("caps:" + node.capabilities.join(","), "badge-neutral");
  if (node.gpu_allow && node.gpu_allow.length) addBadge("gpu pool:" + node.gpu_allow.join(","), "badge-neutral");
  if (node.active_inferences > 0) addBadge("inflight:" + node.active_inferences, "badge-neutral");
  if (node.labels) {
    Object.entries(node.labels).forEach(([k, v]) => addBadge(`${k}=${v}`, "badge-neutral"));
  }

  // 1. Accelerators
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
      item.textContent = `#${g.index} ${g.name} · VRAM ${g.vram_used_mb}/${g.vram_total_mb} MB (${pct}%) · Util ${g.utilization_percent.toFixed(0)}% · ${g.temperature_c.toFixed(0)}°C`;
      const track = document.createElement("div");
      track.className = "progress-track";
      const fill = document.createElement("div");
      fill.className = "progress-fill";
      fill.style.width = pct + "%";
      track.appendChild(fill);
      item.appendChild(track);
      gSec.appendChild(item);
    });
    bodyEl.appendChild(gSec);
  }

  // 2. Inference Instances with clean scrollable model pills
  if (node.models && node.models.length) {
    const iSec = document.createElement("div");
    const t = document.createElement("div");
    t.className = "sub-section-title";
    t.textContent = "Inference Instances";
    iSec.appendChild(t);
    node.models.forEach((m) => {
      const item = document.createElement("div");
      item.className = "gpu-item";
      const models = m.models && m.models.length ? m.models : m.model_id ? [m.model_id] : [];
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
      const engBadge = document.createElement("span");
      engBadge.className = "hint";
      engBadge.textContent = `engine:${m.engine || m.backend || "custom"} · protocol:${m.protocol || "openai_http"} · concurrency:${m.max_concurrency || "-"}`;
      head.appendChild(idBadge);
      head.appendChild(stBadge);
      head.appendChild(engBadge);
      item.appendChild(head);

      if (models.length) {
        const tagsBox = document.createElement("div");
        tagsBox.className = "model-tags-box";
        models.forEach((name) => {
          const pill = document.createElement("span");
          pill.className = "model-tag-pill";
          pill.textContent = name;
          tagsBox.appendChild(pill);
        });
        item.appendChild(tagsBox);
      }
      iSec.appendChild(item);
    });
    bodyEl.appendChild(iSec);
  }

  // 3. Whitelisted Actions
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
        renderNodeDetailModal(node.node_id);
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
      params.forEach((p) => {
        sampleParams[p] = `<${p}>`;
      });
      const payload = params.length ? { action: act.name, params: sampleParams } : { action: act.name };
      const apiPre = document.createElement("div");
      apiPre.className = "action-help-api";
      apiPre.textContent = `POST /api/v1/nodes/${node.node_id}/actions  ${JSON.stringify(payload)}`;
      box.appendChild(apiPre);
      helpHost.appendChild(box);
    };

    const activeHelpName = openActionHelp[node.node_id];
    let activeHelpAct = null;

    node.actions.forEach((act) => {
      const chip = document.createElement("div");
      chip.className = "action-chip";

      const runBtn = document.createElement("button");
      runBtn.type = "button";
      runBtn.className = "action-chip-run";
      runBtn.textContent = act.name;
      runBtn.addEventListener("click", () => {
        if (act.param_names && act.param_names.length) {
          openActionModal(node.node_id, act);
        } else {
          executeAction(node.node_id, act.name, {}, 0);
        }
      });

      const helpBtn = document.createElement("button");
      helpBtn.type = "button";
      helpBtn.className = "action-chip-help" + (activeHelpName === act.name ? " active" : "");
      helpBtn.textContent = "?";
      helpBtn.setAttribute("aria-label", `Inspect ${act.name}`);
      helpBtn.addEventListener("click", (e) => {
        e.stopPropagation();
        if (openActionHelp[node.node_id] === act.name) {
          delete openActionHelp[node.node_id];
        } else {
          openActionHelp[node.node_id] = act.name;
        }
        renderNodeDetailModal(node.node_id);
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
    bodyEl.appendChild(aSec);
  }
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

function paramPlaceholder(paramName) {
  switch (paramName) {
    case "model":
      return "e.g. google/gemma-4-12b or qwen2.5:7b";
    case "container":
      return "e.g. ailoom-vllm-0";
    case "namespace":
      return "e.g. ailoom";
    case "deployment":
      return "e.g. ailoom-qwen";
    default:
      return `Enter ${paramName}`;
  }
}

function openActionModal(nodeId, act) {
  pendingActionCtx = { nodeId, act };
  $("act-modal-title").textContent = `${act.name} @ ${nodeId}`;
  $("act-modal-desc").textContent = act.description || "Fill required whitelisted parameters before executing.";
  $("act-modal-err").textContent = "";
  $("act-timeout-sec").value = "";
  const container = $("act-params-container");
  container.innerHTML = "";
  (act.param_names || []).forEach((pName) => {
    const row = document.createElement("div");
    row.className = "form-row";
    const lbl = document.createElement("label");
    lbl.textContent = `${pName} *`;
    const inp = document.createElement("input");
    inp.dataset.paramName = pName;
    inp.required = true;
    inp.placeholder = paramPlaceholder(pName);
    row.appendChild(lbl);
    row.appendChild(inp);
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
    const lines = (data.logs || []).map((e) => `${formatTimestamp(e.timestamp)} [${e.level}] [${e.source}] ${e.message}`);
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
      meta.textContent = `${tok.token_prefix}… · expires ${tok.expires_at ? formatTimestamp(tok.expires_at) : "-"} · created ${tok.created_at ? formatTimestamp(tok.created_at) : "-"}`;
      left.appendChild(meta);

      const delBtn = document.createElement("button");
      delBtn.type = "button";
      delBtn.className = "btn btn-danger btn-xs";
      delBtn.textContent = "Revoke";
      bindInlineConfirm(delBtn, async () => {
        await apiFetch(`/api/v1/enrollment-tokens?id=${encodeURIComponent(tok.id)}`, { method: "DELETE" });
        showToast("Enrollment token revoked", "success");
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
  if ($("clear-action-btn")) {
    $("clear-action-btn").addEventListener("click", () => {
      $("action-output").textContent = "";
    });
  }
  if ($("close-node-detail-btn")) {
    $("close-node-detail-btn").addEventListener("click", closeNodeDetailModal);
  }
  if ($("node-search-input")) {
    $("node-search-input").addEventListener("input", () => renderNodes(state.nodes));
  }
  if ($("node-role-filter")) {
    $("node-role-filter").addEventListener("change", () => renderNodes(state.nodes));
  }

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
      showToast("Generated node join command", "success");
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
