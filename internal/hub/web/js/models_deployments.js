import { $, badge, formatBytes, formatEngines, showToast, bindInlineConfirm } from "./dom.js";
import { apiFetch } from "./api.js";
import { state, slicePage, triggerRefresh, navigateToView } from "./state.js";

export function renderRegisteredModels(models) {
  state.models = models || [];
  const tbody = $("models-tbody");
  const sel = $("dep-model-select");
  if (sel) {
    const prev = sel.value;
    sel.innerHTML = '<option value="">-- Custom Model ID --</option>';
    state.models.forEach((m) => {
      const opt = document.createElement("option");
      opt.value = m.name;
      opt.textContent = `${m.name} (${m.version} · ${m.format || "custom"})`;
      sel.appendChild(opt);
    });
    sel.value = prev;
  }
  if (!tbody) return;
  tbody.innerHTML = "";

  const q = ($("model-search-input")?.value || "").trim().toLowerCase();
  const filtered = state.models.filter((m) => {
    if (!q) return true;
    return [m.name, m.version, m.format, m.source_type, m.source_url, m.description].join(" ").toLowerCase().includes(q);
  });
  if (!filtered.length) {
    tbody.innerHTML = `<tr><td colspan="5" class="empty-state">${state.models.length ? "No models match your search." : 'No registered models yet. Click "+ Register Model" to upload or link a model.'}</td></tr>`;
    if ($("models-pager")) $("models-pager").innerHTML = "";
    return;
  }

  slicePage("models", filtered, "models-pager", () => renderRegisteredModels(state.models), 12).forEach((m) => {
    const tr = document.createElement("tr");

    const tdName = document.createElement("td");
    const strong = document.createElement("strong");
    strong.textContent = m.name;
    const ver = document.createElement("div");
    ver.className = "item-meta";
    ver.textContent = `${m.version || "v1.0.0"} · ${m.id}`;
    tdName.appendChild(strong);
    tdName.appendChild(ver);
    tr.appendChild(tdName);

    const tdFmt = document.createElement("td");
    const bRow = document.createElement("div");
    bRow.className = "badge-row";
    bRow.appendChild(badge(m.format || "custom", "badge-blue"));
    if (m.source_type) bRow.appendChild(badge(m.source_type, "badge-neutral"));
    tdFmt.appendChild(bRow);
    tr.appendChild(tdFmt);

    const tdSize = document.createElement("td");
    const sz = m.size_bytes ? formatBytes(m.size_bytes) : "--";
    tdSize.innerHTML = `<div>${sz}</div><div class="item-meta">${m.sha256 ? m.sha256.slice(0, 12) + "…" : "no sha256"}</div>`;
    tr.appendChild(tdSize);

    const tdSrc = document.createElement("td");
    tdSrc.className = "cell-truncate";
    const srcText = m.source_url || m.description || "--";
    tdSrc.textContent = srcText;
    tdSrc.title = [m.source_url, m.description].filter(Boolean).join(" — ");
    tr.appendChild(tdSrc);

    const tdOps = document.createElement("td");
    const actions = document.createElement("div");
    actions.className = "action-row";
    actions.style.justifyContent = "flex-end";
    const depBtn = document.createElement("button");
    depBtn.className = "btn btn-secondary btn-xs";
    depBtn.textContent = "Deploy";
    depBtn.addEventListener("click", () => openDeployModal(m));
    actions.appendChild(depBtn);

    const del = document.createElement("button");
    del.className = "btn btn-danger btn-xs";
    del.textContent = "Delete";
    bindInlineConfirm(del, async () => {
      await apiFetch(`/api/v1/models?id=${encodeURIComponent(m.id)}`, { method: "DELETE" });
      showToast(`Deleted model "${m.name}"`, "success");
      triggerRefresh();
    });
    actions.appendChild(del);
    tdOps.appendChild(actions);
    tr.appendChild(tdOps);
    tbody.appendChild(tr);
  });
}

export function renderDeployments(deps) {
  const tbody = $("deployments-tbody");
  if (!tbody) return;
  tbody.innerHTML = "";

  const q = ($("dep-search-input")?.value || "").trim().toLowerCase();
  const stFilter = ($("dep-status-filter")?.value || "").trim().toLowerCase();
  const filtered = (deps || []).filter((d) => {
    if (stFilter && (d.status || "").toLowerCase() !== stFilter) return false;
    if (!q) return true;
    const nodes = (d.replica_set || []).map((r) => r.node_id).join(" ");
    return [d.name, d.model_id, d.engine, d.target_node, d.node_id, nodes].join(" ").toLowerCase().includes(q);
  });
  if (!filtered.length) {
    tbody.innerHTML = `<tr><td colspan="5" class="empty-state">${deps.length ? "No deployments match your filter." : "No deployments created yet."}</td></tr>`;
    if ($("deployments-pager")) $("deployments-pager").innerHTML = "";
    return;
  }

  slicePage("deployments", filtered, "deployments-pager", () => renderDeployments(state.deployments), 12).forEach((d) => {
    const tr = document.createElement("tr");

    const tdName = document.createElement("td");
    const strong = document.createElement("strong");
    strong.textContent = d.name;
    const sub = document.createElement("div");
    sub.className = "item-meta";
    sub.textContent = `${d.model_id} · rev ${d.revision || 1}`;
    tdName.appendChild(strong);
    tdName.appendChild(sub);
    tr.appendChild(tdName);

    const tdStatus = document.createElement("td");
    const stCls =
      d.status === "running"
        ? d.degraded
          ? "badge-amber"
          : "badge-green"
        : d.status === "failed"
          ? "badge-red"
          : d.status === "deploying"
            ? "badge-blue"
            : "badge-neutral";
    const stageLabel =
      d.status === "deploying" && d.stage
        ? d.stage === "downloading" && d.progress > 0
          ? `downloading ${Math.round(d.progress)}%`
          : d.stage
        : d.degraded
          ? `${d.status} (degraded)`
          : d.status;
    tdStatus.appendChild(badge(stageLabel, stCls));
    if (d.status === "deploying") {
      const pct = Math.max(0, Math.min(100, Math.round(d.progress || 0)));
      const pWrap = document.createElement("div");
      pWrap.className = "mini-gpu-cell";
      pWrap.style.marginTop = "4px";
      const pMeta = document.createElement("div");
      pMeta.className = "item-meta cell-truncate";
      const pText = d.progress_msg ? `${d.stage || "deploying"} · ${d.progress_msg}` : `${d.stage || "deploying"} ${pct}%`;
      pMeta.textContent = pText;
      pMeta.title = pText;
      const track = document.createElement("div");
      track.className = "progress-track";
      const fill = document.createElement("div");
      fill.className = "progress-fill";
      fill.style.width = Math.max(3, pct) + "%";
      track.appendChild(fill);
      pWrap.appendChild(pMeta);
      pWrap.appendChild(track);
      tdStatus.appendChild(pWrap);
    }
    if (d.last_error) {
      const err = document.createElement("div");
      err.className = "item-meta cell-truncate";
      err.textContent = d.last_error;
      err.title = d.last_error;
      tdStatus.appendChild(err);
    }
    tr.appendChild(tdStatus);

    const tdRep = document.createElement("td");
    const replicas = d.replica_set || [];
    const runningRep = replicas.filter((r) => r.status === "running").length;
    const line1 = document.createElement("div");
    line1.className = "badge-row";
    if (d.engine) line1.appendChild(badge(d.engine, "badge-neutral"));
    const cnt = document.createElement("span");
    cnt.className = "hint";
    cnt.textContent = `${runningRep}/${d.replicas || replicas.length || 1} running`;
    line1.appendChild(cnt);
    tdRep.appendChild(line1);
    if (replicas.length) {
      const rSub = document.createElement("div");
      rSub.className = "item-meta cell-truncate";
      const summary = replicas.map((r) => `${r.node_id}:${r.status}${r.port ? "@" + r.port : ""}`).join(" · ");
      rSub.textContent = summary;
      rSub.title = summary;
      tdRep.appendChild(rSub);
    }
    tr.appendChild(tdRep);

    const tdWeight = document.createElement("td");
    if (d.status !== "stopped") {
      const weightInput = document.createElement("input");
      weightInput.className = "weight-input";
      weightInput.type = "number";
      weightInput.min = "0";
      weightInput.max = "100";
      weightInput.value = String(d.weight);
      weightInput.title = "Canary traffic weight 0-100 (0 = drained)";
      weightInput.addEventListener("change", async () => {
        const weight = parseInt(weightInput.value, 10);
        if (Number.isNaN(weight) || weight < 0 || weight > 100) return;
        await apiFetch("/api/v1/deployments/weight", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ id: d.id, weight }),
        });
        showToast(`Updated weight for "${d.name}" to ${weight}`, "success");
        triggerRefresh();
      });
      tdWeight.appendChild(weightInput);
    } else {
      tdWeight.innerHTML = '<span class="hint">--</span>';
    }
    tr.appendChild(tdWeight);

    const tdOps = document.createElement("td");
    const actions = document.createElement("div");
    actions.className = "action-row";
    actions.style.justifyContent = "flex-end";
    if (d.status === "failed") {
      const retry = document.createElement("button");
      retry.className = "btn btn-primary btn-xs";
      retry.textContent = "Retry";
      retry.addEventListener("click", async () => {
        const res = await apiFetch("/api/v1/deployments/retry", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ id: d.id }),
        });
        if (res.ok) {
          showToast(`Retrying "${d.name}" (resuming partial download if present)`, "success");
          triggerRefresh();
        } else {
          showToast("Failed to retry deployment", "error");
        }
      });
      actions.appendChild(retry);
    }
    if (d.status === "running") {
      const restart = document.createElement("button");
      restart.className = "btn btn-secondary btn-xs";
      restart.textContent = "Restart";
      restart.addEventListener("click", async () => {
        await apiFetch("/api/v1/deployments/restart", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ id: d.id }),
        });
        showToast(`Rolling restart triggered for "${d.name}"`, "success");
        triggerRefresh();
      });
      actions.appendChild(restart);
    }
    if (d.status === "running" || d.status === "deploying" || d.status === "failed") {
      const stop = document.createElement("button");
      stop.className = "btn btn-secondary btn-xs";
      stop.textContent = "Stop";
      bindInlineConfirm(stop, async () => {
        await apiFetch(`/api/v1/deployments?id=${encodeURIComponent(d.id)}`, { method: "DELETE" });
        showToast(`Stopped deployment "${d.name}"`, "success");
        triggerRefresh();
      });
      actions.appendChild(stop);
    }
    if (d.status === "stopped") {
      const purge = document.createElement("button");
      purge.className = "btn btn-danger btn-xs";
      purge.textContent = "Remove";
      bindInlineConfirm(purge, async () => {
        await apiFetch(`/api/v1/deployments?id=${encodeURIComponent(d.id)}&purge=1`, { method: "DELETE" });
        showToast(`Removed deployment "${d.name}"`, "success");
        triggerRefresh();
      });
      actions.appendChild(purge);
    }
    tdOps.appendChild(actions);
    tr.appendChild(tdOps);
    tbody.appendChild(tr);
  });
}

function setModelTab(tab) {
  state.activeModelTab = tab === "upload" ? "upload" : "url";
  document.querySelectorAll("[data-model-tab]").forEach((btn) => {
    btn.classList.toggle("active", btn.dataset.modelTab === state.activeModelTab);
  });
  $("mdl-pane-url").classList.toggle("hidden", state.activeModelTab !== "url");
  $("mdl-pane-upload").classList.toggle("hidden", state.activeModelTab !== "upload");
  $("save-model-btn").textContent = state.activeModelTab === "upload" ? "Upload Model" : "Register Model";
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
  hint.textContent = fmt ? `Format "${fmt}" compatible engines: ${allowed.join(", ")}` : "";
}

export function openDeployModal(prefillModel) {
  $("dep-modal-err").textContent = "";
  const dl = $("deploy-node-options");
  if (dl) {
    dl.innerHTML = '<option value="auto"></option>';
    state.nodes.forEach((n) => {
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

export function initModelsAndDeploymentsEvents() {
  document.querySelectorAll("[data-model-tab]").forEach((btn) => {
    btn.addEventListener("click", () => setModelTab(btn.dataset.modelTab));
  });
  $("open-model-modal-btn").addEventListener("click", openModelModal);
  $("close-model-modal-btn").addEventListener("click", closeModelModal);
  $("cancel-model-modal-btn").addEventListener("click", closeModelModal);
  $("open-deploy-modal-btn").addEventListener("click", () => openDeployModal(null));
  $("close-deploy-modal-btn").addEventListener("click", closeDeployModal);
  $("cancel-deploy-modal-btn").addEventListener("click", closeDeployModal);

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
    const found = state.models.find((m) => m.name === val) || null;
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
      if (state.activeModelTab === "upload") {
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
      await triggerRefresh();
    } catch (err) {
      $("mdl-modal-err").textContent = "Error: " + err.message;
    } finally {
      btn.disabled = false;
      btn.textContent = state.activeModelTab === "upload" ? "Upload Model" : "Register Model";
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
      navigateToView("deployments");
      await triggerRefresh();
    } catch (err) {
      $("dep-modal-err").textContent = "Error: " + err.message;
    } finally {
      btn.disabled = false;
    }
  });

  if ($("model-search-input")) {
    $("model-search-input").addEventListener("input", () => renderRegisteredModels(state.models));
  }
  if ($("dep-search-input")) {
    $("dep-search-input").addEventListener("input", () => renderDeployments(state.deployments));
  }
  if ($("dep-status-filter")) {
    $("dep-status-filter").addEventListener("change", () => renderDeployments(state.deployments));
  }
}
