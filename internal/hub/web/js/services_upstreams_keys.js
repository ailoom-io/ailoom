import { $, badge, copyToClipboard, showToast, bindInlineConfirm, formatTimestamp } from "./dom.js";
import { apiFetch } from "./api.js";
import { state, slicePage, triggerRefresh, navigateToView } from "./state.js";

// 仅在当前浏览器标签页内存中临时保存刚签发的明文 Key（刷新即销毁，绝不落盘），方便生成后在列表中再次复制。
const sessionKeySecrets = new Map();

export function renderServices(services) {
  const tbody = $("services-tbody");
  if (!tbody) return;
  tbody.innerHTML = "";

  const q = ($("svc-search-input")?.value || "").trim().toLowerCase();
  const filtered = (services || []).filter((svc) => {
    if (!q) return true;
    const targets = (svc.targets || []).map((t) => `${t.type}:${t.target_id} ${t.target_model}`).join(" ");
    return [svc.name, svc.description, targets].join(" ").toLowerCase().includes(q);
  });
  if (!filtered.length) {
    tbody.innerHTML = `<tr><td colspan="4" class="empty-state">${services.length ? "No services match your search." : 'No unified services yet. Click "+ New Service" to map one unified name across nodes, deployments, or upstreams.'}</td></tr>`;
    if ($("services-pager")) $("services-pager").innerHTML = "";
    return;
  }

  slicePage("services", filtered, "services-pager", () => renderServices(state.services), 12).forEach((svc) => {
    const tr = document.createElement("tr");

    const tdName = document.createElement("td");
    const title = document.createElement("strong");
    title.textContent = svc.name;
    tdName.appendChild(title);
    if (svc.description) {
      const desc = document.createElement("div");
      desc.className = "item-meta cell-truncate";
      desc.textContent = svc.description;
      desc.title = svc.description;
      tdName.appendChild(desc);
    }
    tr.appendChild(tdName);

    const tdHealth = document.createElement("td");
    const hRow = document.createElement("div");
    hRow.className = "badge-row";
    const h = svc.health || (svc.enabled ? "healthy" : "disabled");
    const hCls =
      h === "healthy" ? "badge-green" : h === "degraded" ? "badge-amber" : h === "unavailable" ? "badge-red" : "badge-neutral";
    hRow.appendChild(badge(h, hCls));
    const avail = typeof svc.available_targets === "number" ? svc.available_targets : (svc.targets || []).length;
    const total = typeof svc.total_targets === "number" ? svc.total_targets : (svc.targets || []).length;
    hRow.appendChild(badge(`${avail}/${total} ready`, "badge-blue"));
    if (svc.enabled && svc.disabled_targets > 0) {
      hRow.appendChild(badge(`${svc.disabled_targets} upstream disabled`, "badge-neutral"));
    }
    tdHealth.appendChild(hRow);
    tr.appendChild(tdHealth);

    const tdRoutes = document.createElement("td");
    tdRoutes.className = "cell-truncate";
    const targetList = (svc.targets || []).map(
      (t) => `[P${t.priority}/W${t.weight}] ${t.type}:${t.target_id || "auto"}${t.target_model ? " → " + t.target_model : ""}`,
    );
    tdRoutes.textContent =
      targetList.slice(0, 2).join(" | ") + (targetList.length > 2 ? ` (+${targetList.length - 2} more)` : "") || "--";
    tdRoutes.title = targetList.join("\n");
    tr.appendChild(tdRoutes);

    const tdOps = document.createElement("td");
    const actions = document.createElement("div");
    actions.className = "action-row";
    actions.style.justifyContent = "flex-end";
    const testBtn = document.createElement("button");
    testBtn.className = "btn btn-secondary btn-xs";
    testBtn.textContent = "Test";
    testBtn.addEventListener("click", () => {
      const sel = $("model-select");
      if (sel) {
        if (!Array.from(sel.options).some((o) => o.value === svc.name)) {
          const opt = document.createElement("option");
          opt.value = svc.name;
          opt.textContent = svc.name;
          sel.appendChild(opt);
        }
        sel.value = svc.name;
      }
      navigateToView("playground");
      $("prompt-input")?.focus();
    });
    actions.appendChild(testBtn);

    const toggleBtn = document.createElement("button");
    toggleBtn.className = "btn btn-secondary btn-xs";
    toggleBtn.textContent = svc.enabled ? "Disable" : "Enable";
    toggleBtn.addEventListener("click", async () => {
      const nextEnabled = !svc.enabled;
      const res = await apiFetch("/api/v1/services", {
        method: "PATCH",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ id: svc.id, enabled: nextEnabled }),
      });
      if (!res.ok) {
        const err = await res.json().catch(() => ({}));
        showToast(err.error || "Failed to update service", "error");
        return;
      }
      showToast(`${nextEnabled ? "Enabled" : "Disabled"} service "${svc.name}"`, "success");
      triggerRefresh();
    });
    actions.appendChild(toggleBtn);

    const editBtn = document.createElement("button");
    editBtn.className = "btn btn-secondary btn-xs";
    editBtn.textContent = "Edit";
    editBtn.addEventListener("click", () => openSvcModal(svc));
    actions.appendChild(editBtn);

    const del = document.createElement("button");
    del.className = "btn btn-danger btn-xs";
    del.textContent = "Delete";
    bindInlineConfirm(del, async () => {
      await apiFetch(`/api/v1/services?id=${encodeURIComponent(svc.id)}`, { method: "DELETE" });
      showToast(`Deleted service "${svc.name}"`, "success");
      triggerRefresh();
    });
    actions.appendChild(del);
    tdOps.appendChild(actions);
    tr.appendChild(tdOps);
    tbody.appendChild(tr);
  });
}

export function renderUnifiedUpstreams(items) {
  const tbody = $("upstreams-tbody");
  if (!tbody) return;
  tbody.innerHTML = "";
  const list = items || [];

  const q = ($("up-search-input")?.value || "").trim().toLowerCase();
  const kindF = ($("up-kind-filter")?.value || "").trim().toLowerCase();
  const filtered = list.filter((item) => {
    if (kindF && (item.kind || "self_hosted").toLowerCase() !== kindF) return false;
    if (!q) return true;
    return [item.name, item.base_url, item.kind, ...(item.models || [])].join(" ").toLowerCase().includes(q);
  });
  if (!filtered.length) {
    tbody.innerHTML = `<tr><td colspan="5" class="empty-state">${list.length ? "No upstreams match your filter." : 'No external upstreams configured. Click "+ Add Upstream" to add a Cloud API or Self-Hosted endpoint.'}</td></tr>`;
    if ($("upstreams-pager")) $("upstreams-pager").innerHTML = "";
    return;
  }

  slicePage("upstreams", filtered, "upstreams-pager", () => renderUnifiedUpstreams(state.upstreams), 12).forEach((item) => {
    const isCloud = item.kind === "cloud_api";
    const tr = document.createElement("tr");

    const tdName = document.createElement("td");
    const nRow = document.createElement("div");
    nRow.className = "badge-row";
    const title = document.createElement("strong");
    title.textContent = item.name;
    nRow.appendChild(title);
    nRow.appendChild(badge(isCloud ? "Cloud API" : "Self-Hosted", isCloud ? "badge-blue" : "badge-neutral"));
    tdName.appendChild(nRow);
    tr.appendChild(tdName);

    const tdStatus = document.createElement("td");
    const sRow = document.createElement("div");
    sRow.className = "badge-row";
    if (item.disabled) {
      sRow.appendChild(badge("disabled", "badge-neutral"));
    } else if (!isCloud || item.health_check) {
      const statusCls = item.status === "online" ? "badge-green" : item.status === "offline" ? "badge-red" : "badge-amber";
      sRow.appendChild(badge(item.status || "unknown", statusCls));
      if (typeof item.last_latency_ms === "number" && item.last_latency_ms > 0) {
        sRow.appendChild(badge(item.last_latency_ms + "ms", "badge-neutral"));
      }
    } else {
      sRow.appendChild(badge("active", "badge-green"));
    }
    tdStatus.appendChild(sRow);
    if (item.disabled) {
      const paused = document.createElement("div");
      paused.className = "item-meta";
      paused.textContent = "health check paused · excluded from routing";
      tdStatus.appendChild(paused);
    } else if (item.last_error) {
      const err = document.createElement("div");
      err.className = "item-meta cell-truncate";
      err.textContent = item.last_error;
      err.title = item.last_error;
      tdStatus.appendChild(err);
    }
    tr.appendChild(tdStatus);

    const tdURL = document.createElement("td");
    tdURL.className = "cell-truncate";
    const urlCode = document.createElement("code");
    urlCode.textContent = item.base_url;
    tdURL.appendChild(urlCode);
    tdURL.title = item.base_url;
    tr.appendChild(tdURL);

    const tdModels = document.createElement("td");
    const mdls = item.models || [];
    if (!mdls.length) {
      tdModels.innerHTML = `<span class="hint">${isCloud ? "(none)" : "(any)"}</span>`;
    } else {
      const prev = mdls.slice(0, 2).join(", ") + (mdls.length > 2 ? ` +${mdls.length - 2}` : "");
      tdModels.textContent = prev;
      tdModels.title = mdls.join(", ");
    }
    tr.appendChild(tdModels);

    const tdOps = document.createElement("td");
    const actions = document.createElement("div");
    actions.className = "action-row";
    actions.style.justifyContent = "flex-end";

    const referencingSvcs = (state.services || [])
      .filter((svc) =>
        (svc.targets || []).some(
          (t) => (t.type === "upstream" || t.type === "endpoint") && (t.target_id === item.id || t.target_id === item.name),
        ),
      )
      .map((svc) => svc.name);

    const toggleUp = async () => {
      const nextEnabled = Boolean(item.disabled);
      const res = await apiFetch("/api/v1/upstreams", {
        method: "PATCH",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ id: item.id, name: item.name, enabled: nextEnabled }),
      });
      const data = await res.json().catch(() => ({}));
      if (!res.ok) {
        showToast(data.error || "Failed to update upstream", "error");
        return;
      }
      const affected = data.affected_services || [];
      if (!nextEnabled && affected.length) {
        showToast(`Disabled "${item.name}" (removed from routing: ${affected.join(", ")})`, "info");
      } else {
        showToast(`${nextEnabled ? "Enabled" : "Disabled"} upstream "${item.name}"`, "success");
      }
      triggerRefresh();
    };

    const toggleBtn = document.createElement("button");
    toggleBtn.className = "btn btn-secondary btn-xs";
    toggleBtn.textContent = item.disabled ? "Enable" : "Disable";
    if (!item.disabled && referencingSvcs.length > 0) {
      toggleBtn.title = `Referenced by service(s): ${referencingSvcs.join(", ")}`;
      toggleBtn.addEventListener("click", () => {
        if (toggleBtn.dataset.confirmArmed !== "1") {
          showToast(`Referenced by ${referencingSvcs.join(", ")} — click again to disable & exclude from routing`, "info");
        }
      });
      bindInlineConfirm(toggleBtn, toggleUp, "Disable?");
    } else {
      toggleBtn.addEventListener("click", toggleUp);
    }
    actions.appendChild(toggleBtn);

    const editBtn = document.createElement("button");
    editBtn.className = "btn btn-secondary btn-xs";
    editBtn.textContent = "Edit";
    editBtn.addEventListener("click", () => openUpModal(item));
    actions.appendChild(editBtn);

    const del = document.createElement("button");
    del.className = "btn btn-danger btn-xs";
    del.textContent = "Delete";
    bindInlineConfirm(del, async () => {
      const key = item.id ? `id=${encodeURIComponent(item.id)}` : `name=${encodeURIComponent(item.name)}`;
      await apiFetch(`/api/v1/upstreams?${key}`, { method: "DELETE" });
      showToast(`Deleted upstream "${item.name}"`, "success");
      triggerRefresh();
    });
    actions.appendChild(del);
    tdOps.appendChild(actions);
    tr.appendChild(tdOps);
    tbody.appendChild(tr);
  });
}

export function renderAPIKeys(keys) {
  const tbody = $("keys-tbody");
  if (!tbody) return;
  tbody.innerHTML = "";

  const q = ($("key-search-input")?.value || "").trim().toLowerCase();
  const filtered = (keys || []).filter((k) => {
    if (!q) return true;
    return [k.name, k.id, k.key_prefix, k.key_last4, ...(k.allowed_services || [])].join(" ").toLowerCase().includes(q);
  });
  if (!filtered.length) {
    tbody.innerHTML = `<tr><td colspan="5" class="empty-state">${keys.length ? "No API keys match your search." : "No dynamically issued API keys yet."}</td></tr>`;
    if ($("keys-pager")) $("keys-pager").innerHTML = "";
    return;
  }

  slicePage("keys", filtered, "keys-pager", () => renderAPIKeys(state.keys), 12).forEach((k) => {
    const tr = document.createElement("tr");

    // 1. Key name & masked secret
    const tdKey = document.createElement("td");
    const nameEl = document.createElement("strong");
    nameEl.textContent = k.name;
    const codeRow = document.createElement("div");
    codeRow.className = "inline-copy-row";
    codeRow.style.marginTop = "3px";
    const code = document.createElement("code");
    code.textContent = `${k.key_prefix}…${k.key_last4}`;
    codeRow.appendChild(code);
    const cachedSecret = sessionKeySecrets.get(k.id);
    if (cachedSecret) {
      const copyBtn = document.createElement("button");
      copyBtn.type = "button";
      copyBtn.className = "btn btn-ghost btn-xs";
      copyBtn.textContent = "Copy";
      copyBtn.addEventListener("click", () => copyToClipboard(cachedSecret, copyBtn));
      codeRow.appendChild(copyBtn);
    }
    tdKey.appendChild(nameEl);
    tdKey.appendChild(codeRow);
    tr.appendChild(tdKey);

    // 2. Scope & QPS
    const tdScope = document.createElement("td");
    const sRow = document.createElement("div");
    sRow.className = "badge-row";
    sRow.appendChild(badge(`${k.qps_limit} QPS`, "badge-neutral"));
    const hasScope = k.allowed_services && k.allowed_services.length > 0;
    const scopeLabel = hasScope
      ? k.allowed_services.slice(0, 2).join(", ") + (k.allowed_services.length > 2 ? ` +${k.allowed_services.length - 2}` : "")
      : "all";
    const sb = badge(scopeLabel, hasScope ? "badge-blue" : "badge-green");
    if (hasScope) sb.title = k.allowed_services.join(", ");
    sRow.appendChild(sb);
    tdScope.appendChild(sRow);
    tr.appendChild(tdScope);

    // 3. Usage summary
    const tdUsage = document.createElement("td");
    const reqs = k.request_count || 0;
    const errs = k.error_count || 0;
    const toks = k.total_tokens || 0;
    const lastUsed = k.last_used_at ? formatTimestamp(k.last_used_at) : "never";
    tdUsage.innerHTML = `<div>${formatNum(reqs)} req · ${formatNum(toks)} tok${errs > 0 ? ` · ${errs} err` : ""}</div><div class="item-meta">last: ${lastUsed}</div>`;
    tr.appendChild(tdUsage);

    // 4. Quota
    const tdQuota = document.createElement("td");
    const dLim = k.daily_token_limit || 0;
    const mLim = k.monthly_token_limit || 0;
    if (dLim <= 0 && mLim <= 0) {
      tdQuota.innerHTML = '<span class="hint">Unlimited</span>';
    } else {
      const addMiniBar = (label, used, limit) => {
        if (!limit || limit <= 0) return;
        const pct = Math.min(100, Math.round((used / limit) * 100));
        const item = document.createElement("div");
        item.className = "quota-bar-item";
        item.style.minWidth = "130px";
        item.textContent = `${label}: ${formatNum(used)}/${formatNum(limit)} (${pct}%)`;
        const track = document.createElement("div");
        track.className = "progress-track";
        const fill = document.createElement("div");
        fill.className = "progress-fill" + (pct >= 100 ? " danger" : pct >= 80 ? " warn" : "");
        fill.style.width = pct + "%";
        track.appendChild(fill);
        item.appendChild(track);
        tdQuota.appendChild(item);
      };
      addMiniBar("Day", k.daily_tokens || 0, dLim);
      addMiniBar("Month", k.monthly_tokens || 0, mLim);
    }
    tr.appendChild(tdQuota);

    // 5. Operations
    const tdOps = document.createElement("td");
    const right = document.createElement("div");
    right.className = "action-row";
    right.style.justifyContent = "flex-end";

    const statsBtn = document.createElement("button");
    statsBtn.type = "button";
    statsBtn.className = "btn btn-secondary btn-xs";
    statsBtn.textContent = "Stats";
    statsBtn.addEventListener("click", () => openKeyStatsModal(k));
    right.appendChild(statsBtn);

    const quotaBtn = document.createElement("button");
    quotaBtn.type = "button";
    quotaBtn.className = "btn btn-secondary btn-xs";
    quotaBtn.textContent = "Quota";
    quotaBtn.addEventListener("click", () => openQuotaModal(k));
    right.appendChild(quotaBtn);

    const delBtn = document.createElement("button");
    delBtn.className = "btn btn-danger btn-xs";
    delBtn.textContent = "Revoke";
    bindInlineConfirm(delBtn, async () => {
      await apiFetch(`/api/v1/keys?id=${encodeURIComponent(k.id)}`, { method: "DELETE" });
      sessionKeySecrets.delete(k.id);
      showToast(`Revoked API key "${k.name}"`, "success");
      triggerRefresh();
    });
    right.appendChild(delBtn);

    tdOps.appendChild(right);
    tr.appendChild(tdOps);
    tbody.appendChild(tr);
  });
}

export function renderCurlSnippet(models) {
  const key = "<YOUR_API_KEY>";
  const model = models.length ? models[0].id : "qwen2.5:14b";
  const baseOrigin = state.publicHTTPURL || window.location.origin;
  $("curl-snippet").textContent =
    `curl -N -X POST ${baseOrigin}/v1/chat/completions \\\n` +
    `  -H "Authorization: Bearer ${key}" \\\n` +
    `  -H "Content-Type: application/json" \\\n` +
    `  -d '{"model":"${model}","stream":true,"messages":[{"role":"user","content":"Hello AILoom"}]}'`;
}

function populateTargetOptions(row, typeVal, selectedID) {
  const idSel = row.querySelector(".svc-t-id");
  const modelInput = row.querySelector(".svc-t-model");
  idSel.innerHTML = "";
  const items = [];
  if (typeVal === "deployment") {
    state.deployments.forEach((d) => {
      if (d.status !== "stopped") {
        items.push({
          value: d.name,
          aliases: [d.id, d.name],
          realType: "deployment",
          label: `[Deploy] ${d.name} (${d.model_id})`,
          defaultModel: d.model_id,
        });
      }
    });
    state.nodes.forEach((n) => {
      (n.models || []).forEach((inst) => {
        const list = inst.models && inst.models.length ? inst.models : inst.model_id ? [inst.model_id] : [];
        list.forEach((mdl) => {
          items.push({
            value: n.node_id,
            aliases: [n.node_id],
            realType: "node",
            label: `[Node] ${n.node_id} · ${mdl}${inst.engine ? " (" + inst.engine + ")" : ""}`,
            defaultModel: mdl,
          });
        });
      });
    });
  } else {
    state.upstreams.forEach((u) => {
      const tag = u.kind === "cloud_api" ? "[Cloud]" : "[Self-Hosted]";
      items.push({
        value: u.id || u.name,
        aliases: [u.id, u.name].filter(Boolean),
        realType: "upstream",
        label: `${tag} ${u.name}`,
        defaultModel: (u.models && u.models[0]) || "",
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
    opt.dataset.aliases = (it.aliases || []).join(",");
    idSel.appendChild(opt);
  });
  if (selectedID) {
    const match = Array.from(idSel.options).find(
      (opt) => opt.value === selectedID || (opt.dataset.aliases || "").split(",").includes(selectedID),
    );
    if (match) idSel.value = match.value;
  }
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
  state.editingServiceID = existing ? existing.id || "" : "";
  state.editingServiceEnabled = existing ? Boolean(existing.enabled) : true;
  $("service-modal").querySelector("h3").textContent = existing ? "Edit Unified Service" : "Create Unified Service";
  $("svc-name").value = existing ? existing.name || "" : "";
  $("svc-desc").value = existing ? existing.description || "" : "";
  $("svc-targets-container").innerHTML = "";
  if (existing && existing.targets && existing.targets.length) {
    existing.targets.forEach((t) => {
      const uiType = t.type === "upstream" || t.type === "endpoint" ? "upstream" : "deployment";
      appendServiceTargetRow({
        type: uiType,
        target_id: t.target_id,
        target_model: t.target_model,
        priority: t.priority,
        weight: t.weight,
      });
    });
  } else {
    const hasLocal =
      state.deployments.some((d) => d.status !== "stopped") || state.nodes.some((n) => (n.models || []).length > 0);
    appendServiceTargetRow({ type: hasLocal ? "deployment" : "upstream", priority: 1, weight: 100 });
  }
  $("service-modal").classList.remove("hidden");
  $("svc-name").focus();
}

function closeSvcModal() {
  $("service-modal").classList.add("hidden");
}

function openKeyModal() {
  $("key-modal-err").textContent = "";
  const box = $("key-services-list");
  box.innerHTML = "";
  if (!state.services.length) {
    box.innerHTML = '<span class="hint">No unified services yet — key will allow all models.</span>';
  } else {
    state.services.forEach((svc) => {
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

function closeKeyModal() {
  $("key-modal").classList.add("hidden");
}

function openUpModal(existing) {
  $("up-modal-err").textContent = "";
  $("up-probe-msg").textContent = "";
  state.editingUpstreamID = existing ? existing.id || "" : "";
  $("upstream-modal").querySelector("h3").textContent = existing ? "Edit External Upstream" : "Add External Upstream";
  if (existing) {
    $("up-kind").value = existing.kind || "cloud_api";
    $("up-name").value = existing.name || "";
    $("up-url").value = existing.base_url || "";
    $("up-key").value = "";
    $("up-models").value = (existing.models || []).join(", ");
  } else {
    $("up-kind").value = "cloud_api";
    $("up-name").value = "";
    $("up-url").value = "";
    $("up-key").value = "";
    $("up-models").value = "";
  }
  $("upstream-modal").classList.remove("hidden");
  $("up-name").focus();
}

function closeUpModal() {
  $("upstream-modal").classList.add("hidden");
}

export function initServicesUpstreamsKeysEvents() {
  if ($("svc-search-input")) {
    $("svc-search-input").addEventListener("input", () => renderServices(state.services));
  }
  if ($("up-search-input")) {
    $("up-search-input").addEventListener("input", () => renderUnifiedUpstreams(state.upstreams));
  }
  if ($("up-kind-filter")) {
    $("up-kind-filter").addEventListener("change", () => renderUnifiedUpstreams(state.upstreams));
  }
  if ($("key-search-input")) {
    $("key-search-input").addEventListener("input", () => renderAPIKeys(state.keys));
  }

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
        id: state.editingServiceID,
        name,
        description: $("svc-desc").value.trim(),
        enabled: state.editingServiceID ? Boolean(state.editingServiceEnabled) : true,
        targets,
      }),
    });
    const data = await res.json();
    if (!res.ok) {
      $("svc-modal-err").textContent = data.error || "Failed to save service";
      return;
    }
    closeSvcModal();
    triggerRefresh();
  });

  $("open-key-modal-btn").addEventListener("click", openKeyModal);
  $("close-key-modal-btn").addEventListener("click", closeKeyModal);
  $("cancel-key-modal-btn").addEventListener("click", closeKeyModal);

  $("key-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    $("key-modal-err").textContent = "";
    const name = $("key-name").value.trim() || "app-client";
    const qps_limit = parseInt($("key-qps").value, 10) || 60;
    const daily_token_limit = Math.max(0, parseInt($("key-daily-limit")?.value || "0", 10) || 0);
    const monthly_token_limit = Math.max(0, parseInt($("key-monthly-limit")?.value || "0", 10) || 0);
    const allowed_services = Array.from($("key-services-list").querySelectorAll("input[type=checkbox]:checked")).map(
      (cb) => cb.value,
    );
    const res = await apiFetch("/api/v1/keys", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name, qps_limit, daily_token_limit, monthly_token_limit, allowed_services }),
    });
    const data = await res.json();
    if (!res.ok) {
      $("key-modal-err").textContent = data.error || "Failed to issue API key";
      return;
    }
    if (data.secret) {
      if (data.id) sessionKeySecrets.set(data.id, data.secret);
      $("new-key-value").textContent = data.secret;
      $("new-key-box").classList.remove("hidden");
    }
    $("key-name").value = "";
    if ($("key-daily-limit")) $("key-daily-limit").value = "0";
    if ($("key-monthly-limit")) $("key-monthly-limit").value = "0";
    closeKeyModal();
    showToast(`Issued API key "${name}"`, "success");
    triggerRefresh();
  });

  if ($("close-quota-modal-btn")) {
    $("close-quota-modal-btn").addEventListener("click", closeQuotaModal);
    $("cancel-quota-modal-btn").addEventListener("click", closeQuotaModal);
    $("key-quota-form").addEventListener("submit", async (e) => {
      e.preventDefault();
      if (!editingQuotaKeyID) return;
      $("quota-modal-err").textContent = "";
      const daily_token_limit = Math.max(0, parseInt($("quota-daily-limit").value || "0", 10) || 0);
      const monthly_token_limit = Math.max(0, parseInt($("quota-monthly-limit").value || "0", 10) || 0);
      const res = await apiFetch("/api/v1/keys", {
        method: "PATCH",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ id: editingQuotaKeyID, daily_token_limit, monthly_token_limit }),
      });
      const data = await res.json();
      if (!res.ok) {
        $("quota-modal-err").textContent = data.error || "Failed to update quota";
        return;
      }
      closeQuotaModal();
      showToast("API key quota updated", "success");
      triggerRefresh();
    });
  }

  if ($("close-key-stats-btn")) {
    $("close-key-stats-btn").addEventListener("click", closeKeyStatsModal);
    $("ok-key-stats-btn").addEventListener("click", closeKeyStatsModal);
    $("key-stats-days").addEventListener("change", () => {
      if (activeStatsKey) loadKeyStats(activeStatsKey);
    });
    $("key-stats-view-logs-btn").addEventListener("click", () => {
      if (!activeStatsKey) return;
      const caller = activeStatsKey.name || activeStatsKey.id;
      closeKeyStatsModal();
      if ($("reqlog-caller")) $("reqlog-caller").value = caller;
      navigateToView("requests");
    });
  }

  if ($("usage-days-select")) {
    $("usage-days-select").addEventListener("change", fetchUsageAnalytics);
    $("refresh-usage-btn").addEventListener("click", fetchUsageAnalytics);
  }

  const openGatewayGuide = () => $("gateway-guide-modal")?.classList.remove("hidden");
  const closeGatewayGuide = () => $("gateway-guide-modal")?.classList.add("hidden");
  if ($("open-gateway-guide-ov-btn")) $("open-gateway-guide-ov-btn").addEventListener("click", openGatewayGuide);
  if ($("open-gateway-guide-key-btn")) $("open-gateway-guide-key-btn").addEventListener("click", openGatewayGuide);
  if ($("open-gateway-guide-svc-btn")) $("open-gateway-guide-svc-btn").addEventListener("click", openGatewayGuide);
  if ($("close-gateway-guide-btn")) $("close-gateway-guide-btn").addEventListener("click", closeGatewayGuide);
  if ($("ok-gateway-guide-btn")) $("ok-gateway-guide-btn").addEventListener("click", closeGatewayGuide);
  if ($("copy-curl-snippet-btn")) {
    $("copy-curl-snippet-btn").addEventListener("click", () => {
      copyToClipboard($("curl-snippet").textContent, $("copy-curl-snippet-btn"));
    });
  }

  $("copy-new-key").addEventListener("click", () => {
    const value = $("new-key-value").textContent;
    copyToClipboard(value, $("copy-new-key"));
  });

  $("open-up-modal-btn").addEventListener("click", () => openUpModal(null));
  $("close-up-modal-btn").addEventListener("click", closeUpModal);
  $("cancel-up-modal-btn").addEventListener("click", closeUpModal);

  $("test-up-btn").addEventListener("click", async () => {
    $("up-probe-msg").textContent = "Probing...";
    const res = await apiFetch("/api/v1/upstreams", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        id: state.editingUpstreamID,
        kind: $("up-kind").value,
        name: $("up-name").value.trim() || "probe",
        base_url: $("up-url").value.trim(),
        api_key: $("up-key").value.trim(),
        protocol: "openai_http",
        test: true,
      }),
    });
    const data = await res.json();
    if (!res.ok) {
      $("up-probe-msg").textContent = "Error: " + (data.error || res.status);
      return;
    }
    $("up-probe-msg").textContent =
      (data.reachable ? "Reachable: " : "Unreachable: ") +
      (data.message || "") +
      ((data.models || []).length ? " · models: " + data.models.join(", ") : "");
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
    const models = $("up-models").value
      .split(",")
      .map((s) => s.trim())
      .filter(Boolean);
    const res = await apiFetch("/api/v1/upstreams", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        id: state.editingUpstreamID,
        kind,
        name,
        base_url,
        api_key: $("up-key").value.trim(),
        models,
        protocol: "openai_http",
        test: false,
      }),
    });
    const data = await res.json();
    if (!res.ok) {
      $("up-modal-err").textContent = data.error || "Error: " + res.status;
      return;
    }
    $("up-name").value = "";
    $("up-url").value = "";
    $("up-key").value = "";
    $("up-models").value = "";
    closeUpModal();
    triggerRefresh();
  });
}

let editingQuotaKeyID = "";
let activeStatsKey = null;

function formatNum(n) {
  const num = Number(n || 0);
  if (num >= 1_000_000) return (num / 1_000_000).toFixed(2) + "M";
  if (num >= 10_000) return (num / 1_000).toFixed(1) + "k";
  return num.toLocaleString();
}

function openQuotaModal(k) {
  editingQuotaKeyID = k.id;
  $("quota-modal-title").textContent = `Edit Quota — ${k.name}`;
  $("quota-daily-limit").value = String(k.daily_token_limit || 0);
  $("quota-monthly-limit").value = String(k.monthly_token_limit || 0);
  $("quota-modal-err").textContent = "";
  $("key-quota-modal").classList.remove("hidden");
}

function closeQuotaModal() {
  editingQuotaKeyID = "";
  $("key-quota-modal").classList.add("hidden");
}

function openKeyStatsModal(k) {
  activeStatsKey = k;
  $("key-stats-title").textContent = `API Key Stats — ${k.name}`;
  $("key-stats-modal").classList.remove("hidden");
  loadKeyStats(k);
}

function closeKeyStatsModal() {
  activeStatsKey = null;
  $("key-stats-modal").classList.add("hidden");
}

async function loadKeyStats(k) {
  const days = parseInt($("key-stats-days")?.value || "7", 10) || 7;
  try {
    const res = await apiFetch(`/api/v1/usage?days=${days}&key_id=${encodeURIComponent(k.id)}`);
    if (!res.ok) return;
    const report = await res.json();
    renderKeyStatsModal(k, report);
  } catch {
    // ignore transient error
  }
}

function renderDailyBars(chartEl, report) {
  chartEl.innerHTML = "";
  const daily = report.daily || [];
  const maxMetric = Math.max(1, ...daily.map((d) => (report.total_tokens > 0 ? d.total_tokens : d.requests)));
  daily.forEach((d) => {
    const metric = report.total_tokens > 0 ? d.total_tokens : d.requests;
    const pct = Math.max(2, Math.round((metric / maxMetric) * 100));
    const col = document.createElement("div");
    col.className = "usage-bar-col";
    col.title = `${d.date}: ${d.requests} reqs, ${d.errors} errs, ${d.total_tokens} tokens`;

    const val = document.createElement("div");
    val.className = "usage-bar-val";
    val.textContent = metric > 0 ? formatNum(metric) : "";
    const track = document.createElement("div");
    track.className = "usage-bar-track";
    const fill = document.createElement("div");
    fill.className = "usage-bar-fill";
    fill.style.height = (metric > 0 ? pct : 2) + "%";
    if (metric === 0) fill.style.opacity = "0.25";
    track.appendChild(fill);
    const lbl = document.createElement("div");
    lbl.className = "usage-bar-date";
    lbl.textContent = d.date.slice(5);
    col.appendChild(val);
    col.appendChild(track);
    col.appendChild(lbl);
    chartEl.appendChild(col);
  });
}

function renderKeyStatsModal(k, report) {
  const summaryEl = $("key-stats-summary");
  const quotaEl = $("key-stats-quota");
  const chartEl = $("key-stats-chart");
  const svcsEl = $("key-stats-services");
  summaryEl.innerHTML = "";
  quotaEl.innerHTML = "";
  svcsEl.innerHTML = "";

  const keyStat = (report.by_key || [])[0];
  const todayTok = keyStat ? keyStat.daily_tokens : k.daily_tokens || 0;
  const monthTok = keyStat ? keyStat.monthly_tokens : k.monthly_tokens || 0;
  const errRate = report.total_requests > 0 ? ((report.total_errors / report.total_requests) * 100).toFixed(1) : "0.0";

  [
    ["Period Reqs", formatNum(report.total_requests || 0)],
    ["Period Tokens", formatNum(report.total_tokens || 0)],
    ["Errors", `${report.total_errors || 0} (${errRate}%)`],
    ["Today", formatNum(todayTok)],
    ["This Month", formatNum(monthTok)],
  ].forEach(([label, val]) => {
    const chip = document.createElement("div");
    chip.className = "usage-stat-chip";
    chip.textContent = label;
    const strong = document.createElement("strong");
    strong.textContent = val;
    chip.appendChild(strong);
    summaryEl.appendChild(chip);
  });

  if ((k.daily_token_limit || 0) > 0 || (k.monthly_token_limit || 0) > 0) {
    const qWrap = document.createElement("div");
    qWrap.className = "quota-bars";
    const addBar = (label, used, limit) => {
      if (!limit || limit <= 0) return;
      const pct = Math.min(100, Math.round((used / limit) * 100));
      const item = document.createElement("div");
      item.className = "quota-bar-item";
      item.textContent = `${label} Quota: ${formatNum(used)} / ${formatNum(limit)} (${pct}%)`;
      const track = document.createElement("div");
      track.className = "progress-track";
      const fill = document.createElement("div");
      fill.className = "progress-fill" + (pct >= 100 ? " danger" : pct >= 80 ? " warn" : "");
      fill.style.width = pct + "%";
      track.appendChild(fill);
      item.appendChild(track);
      qWrap.appendChild(item);
    };
    addBar("Daily", todayTok, k.daily_token_limit || 0);
    addBar("Monthly", monthTok, k.monthly_token_limit || 0);
    quotaEl.appendChild(qWrap);
  }

  renderDailyBars(chartEl, report);

  const bySvc = report.by_service || [];
  if (!bySvc.length) {
    const empty = document.createElement("div");
    empty.className = "empty-state";
    empty.textContent = "No inference calls recorded for this key in this period.";
    svcsEl.appendChild(empty);
    return;
  }
  bySvc.slice(0, 8).forEach((s) => {
    const row = document.createElement("div");
    row.className = "item-row";
    const left = document.createElement("div");
    left.className = "item-main";
    const strong = document.createElement("strong");
    strong.textContent = s.service;
    const meta = document.createElement("div");
    meta.className = "item-meta";
    meta.textContent = `requests=${formatNum(s.requests)} · errors=${s.errors} · tokens=${formatNum(s.total_tokens)}`;
    left.appendChild(strong);
    left.appendChild(meta);
    row.appendChild(left);
    svcsEl.appendChild(row);
  });
}

export async function fetchUsageAnalytics() {
  const summaryEl = $("usage-summary-row");
  const chartEl = $("usage-daily-chart");
  const svcsEl = $("usage-services-list");
  if (!summaryEl || !chartEl || !svcsEl) return;
  const days = parseInt($("usage-days-select")?.value || "7", 10) || 7;
  try {
    const res = await apiFetch(`/api/v1/usage?days=${days}`);
    if (!res.ok) return;
    const report = await res.json();
    renderUsageAnalytics(report);
  } catch {
    // ignore transient refresh errors
  }
}

function renderUsageAnalytics(report) {
  const summaryEl = $("usage-summary-row");
  const chartEl = $("usage-daily-chart");
  const svcsEl = $("usage-services-list");
  summaryEl.innerHTML = "";
  svcsEl.innerHTML = "";
  const hintEl = $("usage-chart-hint");
  if (hintEl) {
    hintEl.textContent = report.timezone
      ? `Inference volume & token consumption · Hub TZ: ${report.timezone}`
      : "Inference volume & token consumption";
  }

  const errRate = report.total_requests > 0 ? ((report.total_errors / report.total_requests) * 100).toFixed(1) : "0.0";
  [
    ["Reqs", formatNum(report.total_requests || 0)],
    ["Tokens", formatNum(report.total_tokens || 0)],
    ["Errors", `${report.total_errors || 0} (${errRate}%)`],
    ["Keys", String((report.by_key || []).length)],
  ].forEach(([label, val]) => {
    const chip = document.createElement("div");
    chip.className = "usage-stat-chip";
    chip.textContent = label;
    const strong = document.createElement("strong");
    strong.textContent = val;
    chip.appendChild(strong);
    summaryEl.appendChild(chip);
  });

  renderDailyBars(chartEl, report);

  const bySvc = report.by_service || [];
  if (!bySvc.length) {
    const pill = document.createElement("span");
    pill.className = "hint";
    pill.textContent = "No inference traffic in this period.";
    svcsEl.appendChild(pill);
    return;
  }
  bySvc.slice(0, 5).forEach((s) => {
    const pill = document.createElement("span");
    pill.className = "usage-svc-pill";
    const strong = document.createElement("strong");
    strong.textContent = s.service;
    pill.appendChild(strong);
    pill.appendChild(document.createTextNode(`${formatNum(s.total_tokens)} tok · ${formatNum(s.requests)} req`));
    svcsEl.appendChild(pill);
  });
}
