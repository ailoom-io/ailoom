import { $ } from "./dom.js";
import { apiFetch, setToken } from "./api.js";
import { state, triggerAuthCheck } from "./state.js";

export function setLoginTab(tab) {
  state.activeLoginTab = tab === "key" ? "key" : "admin";
  document.querySelectorAll(".login-tab[data-auth-tab]").forEach((btn) => {
    const active = btn.dataset.authTab === state.activeLoginTab;
    btn.classList.toggle("active", active);
    btn.setAttribute("aria-selected", active ? "true" : "false");
  });
  $("login-pane-admin").classList.toggle("hidden", state.activeLoginTab !== "admin");
  $("login-pane-key").classList.toggle("hidden", state.activeLoginTab !== "key");
  $("login-err").textContent = "";
  const target = state.activeLoginTab === "key" ? $("login-key") : $("login-user");
  if (target && !$("login-page").classList.contains("hidden")) {
    target.focus();
  }
}

export function showLoginPage(auth) {
  $("app-shell").classList.add("hidden");
  $("login-page").classList.remove("hidden");
  $("password-change-box").classList.add("hidden");
  $("login-auth-box").classList.remove("hidden");
  if (auth && auth.security_mode) {
    $("login-security-badge").textContent = auth.security_mode.toUpperCase();
  }
  if (auth && auth.admin_login === false) {
    setLoginTab("key");
  } else {
    setLoginTab(state.activeLoginTab);
  }
}

export function showPasswordChangePage(auth) {
  $("app-shell").classList.add("hidden");
  $("login-page").classList.remove("hidden");
  $("login-auth-box").classList.add("hidden");
  $("password-change-box").classList.remove("hidden");
  $("pw-err").textContent = "";
  if (auth && auth.security_mode) {
    $("login-security-badge").textContent = auth.security_mode.toUpperCase();
  }
  $("pw-current").focus();
}

export function showAppShell() {
  $("login-page").classList.add("hidden");
  $("app-shell").classList.remove("hidden");
}

export async function performLogout() {
  try {
    await apiFetch("/api/v1/auth/logout", { method: "POST" });
  } catch (_) {}
  setToken("");
  state.nodes = [];
  $("pw-current").value = "";
  $("pw-new").value = "";
  $("pw-confirm").value = "";
  triggerAuthCheck();
}

export function initAuthEvents() {
  document.querySelectorAll(".login-tab[data-auth-tab]").forEach((btn) => {
    btn.addEventListener("click", () => setLoginTab(btn.dataset.authTab));
  });

  $("logout-btn").addEventListener("click", performLogout);
  $("pw-logout-btn").addEventListener("click", performLogout);

  $("pw-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    $("pw-err").textContent = "";
    const current_password = $("pw-current").value;
    const new_password = $("pw-new").value;
    const confirm = $("pw-confirm").value;
    if (!current_password || !new_password) {
      $("pw-err").textContent = "Please fill in all fields";
      return;
    }
    if (new_password.length < 8) {
      $("pw-err").textContent = "New password must be at least 8 characters";
      return;
    }
    if (new_password !== confirm) {
      $("pw-err").textContent = "New passwords do not match";
      return;
    }
    const btn = $("pw-submit-btn");
    btn.disabled = true;
    btn.textContent = "Updating...";
    try {
      const res = await apiFetch("/api/v1/auth/password", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ current_password, new_password }),
      });
      const data = await res.json();
      if (!res.ok) {
        $("pw-err").textContent = data.error || "Failed to update password";
        return;
      }
      $("pw-current").value = "";
      $("pw-new").value = "";
      $("pw-confirm").value = "";
      await triggerAuthCheck();
    } catch (err) {
      $("pw-err").textContent = "Network error: " + err.message;
    } finally {
      btn.disabled = false;
      btn.textContent = "Update Password";
    }
  });

  $("login-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    $("login-err").textContent = "";
    const payload =
      state.activeLoginTab === "key"
        ? { api_key: $("login-key").value.trim() }
        : { username: $("login-user").value.trim(), password: $("login-pass").value };

    if (state.activeLoginTab === "key" && !payload.api_key) {
      $("login-err").textContent = "Please enter a root API Key";
      return;
    }
    if (state.activeLoginTab === "admin" && (!payload.username || !payload.password)) {
      $("login-err").textContent = "Please enter username and password";
      return;
    }

    const submitBtn = $("login-submit-btn");
    submitBtn.disabled = true;
    submitBtn.textContent = "Signing In...";
    try {
      const res = await fetch("/api/v1/auth/login", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      const data = await res.json();
      if (!res.ok) {
        $("login-err").textContent = data.error || "Login failed";
        return;
      }
      setToken(data.token);
      $("login-pass").value = "";
      $("login-key").value = "";
      await triggerAuthCheck();
    } catch (err) {
      $("login-err").textContent = "Network error: " + err.message;
    } finally {
      submitBtn.disabled = false;
      submitBtn.textContent = "Sign In";
    }
  });
}
