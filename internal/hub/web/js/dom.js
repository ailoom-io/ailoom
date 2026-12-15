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
  keys: "API Keys & Unified Gateway",
  playground: "Live Inference Playground",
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
