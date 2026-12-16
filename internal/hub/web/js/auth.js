import { $ } from "./dom.js";
import { apiFetch, setToken } from "./api.js";
import { state, triggerAuthCheck } from "./state.js";

export function showLoginPage(auth) {
  $("app-shell").classList.add("hidden");
  $("login-page").classList.remove("hidden");
  $("password-change-box").classList.add("hidden");
  $("login-auth-box").classList.remove("hidden");
  $("login-err").textContent = "";
  if (auth && auth.security_mode) {
    $("login-security-badge").textContent = auth.security_mode.toUpperCase();
  }
  const userInput = $("login-user");
  if (userInput) userInput.focus();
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
    const username = $("login-user").value.trim();
    const password = $("login-pass").value;

    if (!username || !password) {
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
        body: JSON.stringify({ username, password }),
      });
      const data = await res.json();
      if (!res.ok) {
        $("login-err").textContent = data.error || "Login failed";
        return;
      }
      setToken(data.token);
      $("login-pass").value = "";
      await triggerAuthCheck();
    } catch (err) {
      $("login-err").textContent = "Network error: " + err.message;
    } finally {
      submitBtn.disabled = false;
      submitBtn.textContent = "Sign In";
    }
  });
}
