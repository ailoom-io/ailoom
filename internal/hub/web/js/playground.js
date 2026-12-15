import { $ } from "./dom.js";
import { apiFetch } from "./api.js";
import { state } from "./state.js";

export function renderModelSelect(models) {
  const sel = $("model-select");
  const prev = sel.value;
  sel.innerHTML = "";
  if (!models.length) {
    const o = document.createElement("option");
    o.value = "";
    o.textContent = "No models available";
    sel.appendChild(o);
    return;
  }
  models.forEach((m) => {
    const o = document.createElement("option");
    o.value = m.id;
    o.textContent = `${m.id} (${m.owned_by})`;
    sel.appendChild(o);
  });
  if (prev && Array.from(sel.options).some((o) => o.value === prev)) sel.value = prev;
}

export async function sendInference() {
  const model = $("model-select").value;
  const prompt = $("prompt-input").value.trim();
  if (!model || !prompt) return;
  state.currentAbort = new AbortController();
  $("send-btn").disabled = true;
  $("stop-btn").disabled = false;
  $("infer-output").textContent = "";
  $("infer-think").textContent = "";
  $("infer-think-box").classList.add("hidden");
  $("infer-raw").textContent = "";
  $("infer-meta").textContent = "";

  const appendThink = (txt) => {
    if (!txt) return;
    $("infer-think-box").classList.remove("hidden");
    $("infer-think").textContent += txt;
    $("infer-think").scrollTop = $("infer-think").scrollHeight;
  };
  const appendAnswer = (txt) => {
    if (!txt) return;
    $("infer-output").textContent += txt;
    $("infer-output").scrollTop = $("infer-output").scrollHeight;
  };

  let inThinkTag = false;
  let tagBuf = "";
  const routeContentText = (chunk) => {
    tagBuf += chunk;
    while (tagBuf.length > 0) {
      if (!inThinkTag) {
        const openIdx = tagBuf.indexOf("<think>");
        if (openIdx >= 0) {
          appendAnswer(tagBuf.slice(0, openIdx));
          tagBuf = tagBuf.slice(openIdx + 7);
          inThinkTag = true;
          continue;
        }
        const safeLen = Math.max(0, tagBuf.length - 6);
        if (safeLen > 0) {
          appendAnswer(tagBuf.slice(0, safeLen));
          tagBuf = tagBuf.slice(safeLen);
        }
        break;
      } else {
        const closeIdx = tagBuf.indexOf("</think>");
        if (closeIdx >= 0) {
          appendThink(tagBuf.slice(0, closeIdx));
          tagBuf = tagBuf.slice(closeIdx + 8);
          inThinkTag = false;
          continue;
        }
        const safeLen = Math.max(0, tagBuf.length - 7);
        if (safeLen > 0) {
          appendThink(tagBuf.slice(0, safeLen));
          tagBuf = tagBuf.slice(safeLen);
        }
        break;
      }
    }
  };
  const flushTagBuf = () => {
    if (!tagBuf) return;
    if (inThinkTag) appendThink(tagBuf);
    else appendAnswer(tagBuf);
    tagBuf = "";
  };

  const handleParsedChunk = (obj) => {
    const choice = obj && obj.choices && obj.choices[0];
    if (!choice) return;
    const delta = choice.delta || choice.message || {};
    const reasoning = delta.reasoning_content || delta.reasoning || "";
    if (reasoning) appendThink(reasoning);
    if (delta.content) routeContentText(delta.content);
  };

  try {
    const res = await apiFetch("/v1/chat/completions", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      signal: state.currentAbort.signal,
      body: JSON.stringify({ model, stream: true, messages: [{ role: "user", content: prompt }] }),
    });
    const routeParts = [
      res.headers.get("X-AILoom-Service") ? "service=" + res.headers.get("X-AILoom-Service") : "",
      res.headers.get("X-AILoom-Node-ID") ? "node=" + res.headers.get("X-AILoom-Node-ID") : "",
      res.headers.get("X-AILoom-Instance-ID") ? "instance=" + res.headers.get("X-AILoom-Instance-ID") : "",
      res.headers.get("X-AILoom-Upstream") ? "upstream=" + res.headers.get("X-AILoom-Upstream") : "",
      res.headers.get("X-AILoom-Endpoint-ID") ? "endpoint=" + res.headers.get("X-AILoom-Endpoint-ID") : "",
    ].filter(Boolean);
    if (routeParts.length) $("infer-meta").textContent = "routed: " + routeParts.join(" · ");

    if (!res.ok) {
      $("infer-output").textContent = `HTTP ${res.status}: ` + (await res.text());
      return;
    }

    const ct = (res.headers.get("Content-Type") || "").toLowerCase();
    if (ct.includes("application/json") && !ct.includes("event-stream")) {
      const rawText = await res.text();
      $("infer-raw").textContent = rawText;
      try {
        handleParsedChunk(JSON.parse(rawText));
        flushTagBuf();
      } catch (_) {
        appendAnswer(rawText);
      }
      return;
    }

    const reader = res.body.getReader();
    const decoder = new TextDecoder();
    let sseBuf = "";
    let parsedAny = false;

    const processLine = (line) => {
      const trimmed = line.trim();
      if (!trimmed || !trimmed.startsWith("data:")) return;
      const dataStr = trimmed.slice(5).trim();
      if (!dataStr || dataStr === "[DONE]") return;
      try {
        handleParsedChunk(JSON.parse(dataStr));
        parsedAny = true;
      } catch (_) {}
    };

    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      const text = decoder.decode(value, { stream: true });
      $("infer-raw").textContent += text;
      if (!$("infer-raw").classList.contains("hidden")) {
        $("infer-raw").scrollTop = $("infer-raw").scrollHeight;
      }
      sseBuf += text;
      const lines = sseBuf.split(/\r?\n/);
      sseBuf = lines.pop() || "";
      lines.forEach(processLine);
    }
    if (sseBuf.trim()) processLine(sseBuf);
    flushTagBuf();
    if (!parsedAny && !$("infer-output").textContent && !$("infer-think").textContent) {
      appendAnswer($("infer-raw").textContent);
    }
  } catch (err) {
    flushTagBuf();
    appendAnswer(err.name === "AbortError" ? "\n[cancelled]" : "\n[error] " + err.message);
  } finally {
    state.currentAbort = null;
    $("send-btn").disabled = false;
    $("stop-btn").disabled = true;
  }
}

export function initPlaygroundEvents() {
  $("send-btn").addEventListener("click", sendInference);
  $("stop-btn").addEventListener("click", () => {
    if (state.currentAbort) state.currentAbort.abort();
  });
  $("infer-raw-toggle").addEventListener("change", () => {
    $("infer-raw").classList.toggle("hidden", !$("infer-raw-toggle").checked);
  });
}
