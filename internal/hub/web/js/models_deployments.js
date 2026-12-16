import { $, badge, formatBytes, formatEngines, showToast, bindInlineConfirm } from "./dom.js";
import { apiFetch } from "./api.js";
import { state, slicePage, triggerRefresh, navigateToView } from "./state.js";

export function renderRegisteredModels(models) {
  state.models = models || [];
  const box = $("models-list");
  box.innerHTML = "";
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
  if (!state.models.length) {
    box.innerHTML = '<div class="empty-state">No registered models yet. Click "+ Register Model" to upload or link a model.</div>';
    if ($("models-pager")) $("models-pager").innerHTML = "";
    return;
  }
  slicePage("models", state.models, "models-pager", () => renderRegisteredModels(state.models)).forEach((m) => {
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
    bindInlineConfirm(del, async () => {
      await apiFetch(`/api/v1/models?id=${encodeURIComponent(m.id)}`, { method: "DELETE" });
      showToast(`Deleted model "${m.name}"`, "success");
      triggerRefresh();
    });
    actions.appendChild(del);

    row.appendChild(left);
    row.appendChild(actions);
    box.appendChild(row);
  });
}

export function renderDeployments(deps) {
  const box = $("deployments-list");
  box.innerHTML = "";
  if (!deps.length) {
    box.innerHTML = '<div class="empty-state">No deployments created yet.</div>';
    if ($("deployments-pager")) $("deployments-pager").innerHTML = "";
    return;
  }
  slicePage("deployments", deps, "deployments-pager", () => renderDeployments(state.deployments)).forEach((d) => {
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
      rep.textContent =
        "副本: " +
        replicas.map((r) => `${r.node_id}:${r.status}${r.port ? "@" + r.port : ""}`).join(" | ");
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
        triggerRefresh();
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
        triggerRefresh();
      });
      actions.appendChild(restart);
    }
    if (d.status === "running" || d.status === "deploying" || d.status === "failed") {
      const stop = document.createElement("button");
      stop.className = "btn btn-secondary";
      stop.textContent = "Stop";
      stop.addEventListener("click", async () => {
        await apiFetch(`/api/v1/deployments?id=${encodeURIComponent(d.id)}`, { method: "DELETE" });
        triggerRefresh();
      });
      actions.appendChild(stop);
    }
    if (d.status === "stopped") {
      const purge = document.createElement("button");
      purge.className = "btn btn-danger";
      purge.textContent = "Remove";
      purge.addEventListener("click", async () => {
        await apiFetch(`/api/v1/deployments?id=${encodeURIComponent(d.id)}&purge=1`, { method: "DELETE" });
        triggerRefresh();
      });
      actions.appendChild(purge);
    }
    row.appendChild(left);
    row.appendChild(actions);
    box.appendChild(row);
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
}
