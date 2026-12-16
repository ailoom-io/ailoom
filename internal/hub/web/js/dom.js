export const $ = (id) => document.getElementById(id);

export const views = [
  "overview",
  "nodes",
  "models",
  "deployments",
  "services",
  "upstreams",
  "keys",
  "playground",
  "requests",
  "logs",
  "ext",
];

export const titles = {
  overview: "Overview",
  nodes: "Compute Nodes & Actions",
  models: "Model Registry",
  deployments: "Service Deployments",
  services: "Unified Services",
  upstreams: "External Upstreams",
  keys: "API Keys",
  playground: "Live Inference Playground",
  requests: "Gateway Request Logs",
  logs: "Hub & Agent Runtime Logs",
};

export const formatEngines = {
  gguf: ["llama_cpp", "ollama", "lmstudio"],
  safetensors: ["vllm", "triton", "custom"],
  onnx: ["triton", "custom"],
  ollama: ["ollama"],
  custom: ["vllm", "llama_cpp", "ollama", "lmstudio", "triton", "custom"],
};

export const SERIES_COLORS = ["#3b82f6", "#10b981", "#f59e0b", "#a855f7", "#ef4444", "#22d3ee"];
const SVG_NS = "http://www.w3.org/2000/svg";

export function svgNode(tag, attrs) {
  const el = document.createElementNS(SVG_NS, tag);
  Object.entries(attrs || {}).forEach(([k, v]) => el.setAttribute(k, String(v)));
  return el;
}

export function badge(text, cls) {
  const b = document.createElement("span");
  b.className = "badge " + (cls || "badge-neutral");
  b.textContent = text;
  return b;
}

export function formatBytes(n) {
  if (!n || n <= 0) return "";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let val = n;
  let i = 0;
  while (val >= 1024 && i < units.length - 1) {
    val /= 1024;
    i++;
  }
  return `${val.toFixed(i === 0 ? 0 : 1)} ${units[i]}`;
}

// copyToClipboard 兼容 HTTPS/localhost（Clipboard API）以及局域网 HTTP（textarea 回退），并提供按钮反馈。
export async function copyToClipboard(text, btn) {
  if (!text) return false;
  let ok = false;
  if (navigator.clipboard && window.isSecureContext) {
    try {
      await navigator.clipboard.writeText(text);
      ok = true;
    } catch (_) {}
  }
  if (!ok) {
    try {
      const ta = document.createElement("textarea");
      ta.value = text;
      ta.setAttribute("readonly", "");
      ta.style.position = "fixed";
      ta.style.top = "-9999px";
      ta.style.opacity = "0";
      document.body.appendChild(ta);
      ta.focus();
      ta.select();
      ok = document.execCommand("copy");
      document.body.removeChild(ta);
    } catch (_) {
      ok = false;
    }
  }
  if (btn) {
    const orig = btn.dataset.origText || btn.textContent;
    btn.dataset.origText = orig;
    btn.textContent = ok ? "Copied!" : "Copy failed";
    clearTimeout(btn._copyTimer);
    btn._copyTimer = setTimeout(() => {
      btn.textContent = orig;
    }, 1500);
  }
  return ok;
}

// showToast 在右下角显示一条 2.5 秒自动消失的轻提示。
export function showToast(message, kind = "info") {
  const host = $("toast-host");
  if (!host || !message) return;
  const item = document.createElement("div");
  item.className = "toast-item toast-" + kind;
  item.textContent = message;
  host.appendChild(item);
  setTimeout(() => {
    item.classList.add("toast-out");
    setTimeout(() => item.remove(), 220);
  }, 2400);
}

// bindInlineConfirm 为危险操作按钮提供两段式行内确认（首次点击变为 Confirm?，3 秒内再点才执行）。
export function bindInlineConfirm(btn, onConfirm, confirmLabel = "Confirm?") {
  btn.addEventListener("click", async () => {
    if (btn.dataset.confirmArmed === "1") {
      clearTimeout(btn._confirmTimer);
      btn.dataset.confirmArmed = "";
      btn.classList.remove("btn-confirm-armed");
      if (btn.dataset.origLabel) btn.textContent = btn.dataset.origLabel;
      await onConfirm();
      return;
    }
    btn.dataset.origLabel = btn.textContent;
    btn.dataset.confirmArmed = "1";
    btn.textContent = confirmLabel;
    btn.classList.add("btn-confirm-armed");
    clearTimeout(btn._confirmTimer);
    btn._confirmTimer = setTimeout(() => {
      btn.dataset.confirmArmed = "";
      btn.classList.remove("btn-confirm-armed");
      if (btn.dataset.origLabel) btn.textContent = btn.dataset.origLabel;
    }, 3000);
  });
}
