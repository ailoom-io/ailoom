import { $, badge, formatTimestamp, updateTimeZoneUI } from "./dom.js";
import { apiFetch } from "./api.js";

const REQ_LOG_PAGE_SIZE = 20;
let reqLogPage = 1;

function buildQueryParams() {
  const params = new URLSearchParams();
  const model = ($("reqlog-model").value || "").trim();
  const caller = ($("reqlog-caller").value || "").trim();
  const status = $("reqlog-status").value || "";
  const path = $("reqlog-path").value || "";
  if (model) params.set("model", model);
  if (caller) params.set("caller", caller);
  if (status) params.set("status", status);
  if (path) params.set("path", path);
  params.set("limit", String(REQ_LOG_PAGE_SIZE));
  params.set("offset", String((reqLogPage - 1) * REQ_LOG_PAGE_SIZE));
  return params.toString();
}

export async function fetchRequestLogs() {
  const tbody = $("reqlog-tbody");
  const pager = $("reqlog-pager");
  if (!tbody) return;
  try {
    const res = await apiFetch("/api/v1/request-logs?" + buildQueryParams());
    if (!res.ok) {
      const err = await res.json().catch(() => ({}));
      tbody.innerHTML = `<tr><td colspan="7" class="empty-state">Error: ${err.error || res.status}</td></tr>`;
      return;
    }
    const data = await res.json();
    const items = data.logs || [];
    const total = data.total || 0;
    $("reqlog-total").textContent = `${total} record(s)`;
    updateTimeZoneUI();

    tbody.innerHTML = "";
    if (!items.length) {
      tbody.innerHTML = '<tr><td colspan="7" class="empty-state">No matching gateway requests recorded yet.</td></tr>';
      if (pager) pager.innerHTML = "";
      return;
    }

    items.forEach((entry) => {
      const tr = document.createElement("tr");

      // 1. Time
      const tdTime = document.createElement("td");
      tdTime.className = "mono-cell";
      tdTime.textContent = formatTimestamp(entry.timestamp);
      if (entry.timestamp) tdTime.title = `UTC: ${entry.timestamp}`;
      tr.appendChild(tdTime);

      // 2. Status
      const tdStatus = document.createElement("td");
      const stCls = entry.status >= 500 ? "badge-red" : entry.status >= 400 ? "badge-amber" : "badge-green";
      tdStatus.appendChild(badge(String(entry.status || 0), stCls));
      tr.appendChild(tdStatus);

      // 3. Caller
      const tdCaller = document.createElement("td");
      const callerTag = entry.caller_type === "api_key" ? "key" : entry.caller_type || "anon";
      tdCaller.appendChild(badge(`${callerTag}:${entry.caller_name || "-"}`, entry.caller_type === "api_key" ? "badge-blue" : "badge-neutral"));
      if (entry.client_ip) {
        const ip = document.createElement("div");
        ip.className = "item-meta";
        ip.textContent = entry.client_ip;
        tdCaller.appendChild(ip);
      }
      tr.appendChild(tdCaller);

      // 4. Endpoint & Model
      const tdModel = document.createElement("td");
      const mMain = document.createElement("div");
      mMain.textContent = entry.model || entry.path;
      tdModel.appendChild(mMain);
      const mSub = document.createElement("div");
      mSub.className = "item-meta";
      mSub.textContent = `${entry.method} ${entry.path}` + (entry.stream ? " · stream" : "");
      tdModel.appendChild(mSub);
      tr.appendChild(tdModel);

      // 5. Route target / error
      const tdTarget = document.createElement("td");
      const tgt = [
        entry.service ? `svc:${entry.service}` : "",
        entry.target || "",
      ].filter(Boolean).join(" → ");
      tdTarget.textContent = tgt || "-";
      if (entry.error) {
        const errEl = document.createElement("div");
        errEl.className = "err-text";
        errEl.textContent = entry.error;
        tdTarget.appendChild(errEl);
      }
      tr.appendChild(tdTarget);

      // 6. Latency
      const tdLat = document.createElement("td");
      tdLat.className = "mono-cell";
      tdLat.textContent = `${entry.latency_ms ?? 0} ms`;
      tr.appendChild(tdLat);

      // 7. Tokens
      const tdTok = document.createElement("td");
      tdTok.className = "mono-cell";
      if (entry.total_tokens > 0) {
        tdTok.textContent = `${entry.prompt_tokens || 0} / ${entry.completion_tokens || 0} (${entry.total_tokens})`;
      } else {
        tdTok.textContent = "-";
      }
      tr.appendChild(tdTok);

      tbody.appendChild(tr);
    });

    renderReqLogPager(total);
  } catch (err) {
    tbody.innerHTML = `<tr><td colspan="7" class="empty-state">Failed to load request logs: ${err.message}</td></tr>`;
  }
}

function renderReqLogPager(total) {
  const pager = $("reqlog-pager");
  if (!pager) return;
  pager.innerHTML = "";
  const totalPages = Math.max(1, Math.ceil(total / REQ_LOG_PAGE_SIZE));
  if (reqLogPage > totalPages) reqLogPage = totalPages;
  if (total <= REQ_LOG_PAGE_SIZE) return;

  const start = (reqLogPage - 1) * REQ_LOG_PAGE_SIZE + 1;
  const end = Math.min(reqLogPage * REQ_LOG_PAGE_SIZE, total);
  const info = document.createElement("span");
  info.textContent = `Showing ${start}–${end} of ${total}`;

  const btns = document.createElement("div");
  btns.className = "pager-btns";
  const prev = document.createElement("button");
  prev.className = "btn btn-secondary btn-xs";
  prev.textContent = "Prev";
  prev.disabled = reqLogPage <= 1;
  prev.addEventListener("click", () => {
    reqLogPage--;
    fetchRequestLogs();
  });
  const cur = document.createElement("span");
  cur.textContent = `${reqLogPage} / ${totalPages}`;
  const next = document.createElement("button");
  next.className = "btn btn-secondary btn-xs";
  next.textContent = "Next";
  next.disabled = reqLogPage >= totalPages;
  next.addEventListener("click", () => {
    reqLogPage++;
    fetchRequestLogs();
  });
  btns.appendChild(prev);
  btns.appendChild(cur);
  btns.appendChild(next);
  pager.appendChild(info);
  pager.appendChild(btns);
}

export function initRequestLogsEvents() {
  const apply = () => {
    reqLogPage = 1;
    fetchRequestLogs();
  };
  $("reqlog-filter-btn").addEventListener("click", apply);
  $("reqlog-status").addEventListener("change", apply);
  $("reqlog-path").addEventListener("change", apply);
  $("reqlog-model").addEventListener("keydown", (e) => {
    if (e.key === "Enter") apply();
  });
  $("reqlog-caller").addEventListener("keydown", (e) => {
    if (e.key === "Enter") apply();
  });
  $("reqlog-reset-btn").addEventListener("click", () => {
    $("reqlog-model").value = "";
    $("reqlog-caller").value = "";
    $("reqlog-status").value = "";
    $("reqlog-path").value = "";
    apply();
  });
}
