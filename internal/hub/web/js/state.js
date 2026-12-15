import { $ } from "./dom.js";

export const PAGE_SIZE = 10;

export const state = {
  currentView: "overview",
  currentAbort: null,
  nodes: [],
  models: [],
  deployments: [],
  services: [],
  upstreams: [],
  keys: [],
  alertsData: { alerts: [], counts: {} },
  activeLoginTab: "admin",
  activeModelTab: "url",
  editingServiceID: "",
  editingUpstreamID: "",
};

export const pageState = {
  nodes: 1,
  models: 1,
  deployments: 1,
  services: 1,
  upstreams: 1,
  keys: 1,
  alerts: 1,
};

let refreshHandler = async () => {};
let authCheckHandler = async () => {};
let viewSwitchHandler = () => {};

export function registerAppHandlers({ refreshAll, checkAuthAndRefresh, switchView }) {
  if (refreshAll) refreshHandler = refreshAll;
  if (checkAuthAndRefresh) authCheckHandler = checkAuthAndRefresh;
  if (switchView) viewSwitchHandler = switchView;
}

export function triggerRefresh() {
  return refreshHandler();
}

export function triggerAuthCheck() {
  return authCheckHandler();
}

export function navigateToView(name, extTitle, extPath) {
  return viewSwitchHandler(name, extTitle, extPath);
}

export function slicePage(listKey, items, pagerId, onChange, pageSize = PAGE_SIZE) {
  const total = items.length;
  const pager = $(pagerId);
  if (total === 0) {
    if (pager) pager.innerHTML = "";
    return [];
  }
  const totalPages = Math.max(1, Math.ceil(total / pageSize));
  if (pageState[listKey] > totalPages) pageState[listKey] = totalPages;
  if (pageState[listKey] < 1) pageState[listKey] = 1;
  const page = pageState[listKey];
  const start = (page - 1) * pageSize;
  const end = Math.min(start + pageSize, total);

  if (pager) {
    pager.innerHTML = "";
    if (total > pageSize) {
      const info = document.createElement("span");
      info.textContent = `Showing ${start + 1}–${end} of ${total}`;
      const btns = document.createElement("div");
      btns.className = "pager-btns";
      const prev = document.createElement("button");
      prev.className = "btn btn-secondary btn-xs";
      prev.textContent = "Prev";
      prev.disabled = page <= 1;
      prev.addEventListener("click", () => {
        pageState[listKey] = page - 1;
        onChange();
      });
      const cur = document.createElement("span");
      cur.textContent = `${page} / ${totalPages}`;
      const next = document.createElement("button");
      next.className = "btn btn-secondary btn-xs";
      next.textContent = "Next";
      next.disabled = page >= totalPages;
      next.addEventListener("click", () => {
        pageState[listKey] = page + 1;
        onChange();
      });
      btns.appendChild(prev);
      btns.appendChild(cur);
      btns.appendChild(next);
      pager.appendChild(info);
      pager.appendChild(btns);
    }
  }
  return items.slice(start, end);
}
