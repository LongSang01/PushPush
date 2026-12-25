<template>
  <div>
    <!-- 首次初始化向导 -->
    <div v-if="needsSetup" class="auth-wrap">
      <div class="auth-card">
        <h1>初始化 PushPush</h1>
        <p class="sub">
          首次使用请设置管理员账号。一次性初始化码已打印在服务启动日志（journalctl）中，或保存在服务器
          data/initial_setup_code 文件内。
        </p>
        <form @submit.prevent="submitSetup">
          <label class="field"
            ><span>一次性初始化码</span
            ><input
              v-model.trim="setupForm.code"
              required
              autocomplete="off"
              placeholder="粘贴 24 位初始化码"
          /></label>
          <label class="field"
            ><span>管理员用户名</span
            ><input
              v-model.trim="setupForm.username"
              required
              minlength="3"
              maxlength="32"
              autocomplete="username"
              placeholder="3~32 位字母数字"
          /></label>
          <label class="field"
            ><span>管理员密码（12~128 字节）</span
            ><input
              v-model="setupForm.password"
              type="password"
              required
              minlength="12"
              maxlength="128"
              autocomplete="new-password"
          /></label>
          <button class="btn primary" style="width: 100%" :disabled="busy">
            {{ busy ? "创建中…" : "创建管理员并进入后台" }}
          </button>
        </form>
      </div>
    </div>

    <!-- 登录页 -->
    <div v-else-if="!loggedIn && !booting" class="auth-wrap">
      <div class="auth-card">
        <h1>PushPush 管理后台</h1>
        <p class="sub">请使用管理员账号登录。连续失败会触发临时锁定保护。</p>
        <form @submit.prevent="submitLogin">
          <label class="field"
            ><span>用户名</span
            ><input
              v-model.trim="loginForm.username"
              required
              autocomplete="username"
          /></label>
          <label class="field"
            ><span>密码</span
            ><input
              v-model="loginForm.password"
              type="password"
              required
              autocomplete="current-password"
          /></label>
          <label class="field" v-if="showTotp"
            ><span>两步验证码（6 位数字）</span
            ><input
              v-model.trim="loginForm.totp_code"
              maxlength="6"
              inputmode="numeric"
              placeholder="启用 2FA 后必填"
          /></label>
          <button class="btn primary" style="width: 100%" :disabled="busy">
            {{ busy ? "验证中…" : "登 录" }}
          </button>
        </form>
      </div>
    </div>

    <!-- 后台主体 -->
    <div v-else-if="loggedIn" class="layout">
      <aside class="sidebar">
        <div class="brand">PushPush 控制台</div>
        <div
          v-for="t in tabs"
          :key="t.key"
          class="nav-item"
          :class="{ active: tab === t.key }"
          @click="tab = t.key"
        >
          {{ t.label }}
        </div>
        <div class="sidebar-foot">PushPush v1.0</div>
      </aside>
      <div class="main">
        <header class="topbar">
          <h2>{{ currentTitle }}</h2>
          <div class="row">
            <span class="badge" :class="sseConnected ? 'green' : ''">{{
              sseConnected ? "● 实时通道已连接" : "○ 实时通道未连接"
            }}</span>
            <span class="muted">{{ state.username }}</span>
            <button class="btn sm" @click="logout">退出登录</button>
          </div>
        </header>
        <main class="content">
          <Dashboard
            v-if="tab === 'dashboard'"
            @go-messages="tab = 'messages'"
          />
          <Messages v-else-if="tab === 'messages'" />
          <KeysView v-else-if="tab === 'keys'" />
          <DevicesView v-else-if="tab === 'devices'" />
          <SettingsView v-else-if="tab === 'settings'" />
        </main>
      </div>
    </div>

    <div v-else class="auth-wrap">
      <div class="muted" style="color: #fff">加载中…</div>
    </div>

    <div class="toasts">
      <div v-for="t in state.toasts" :key="t.id" class="toast" :class="t.type">
        {{ t.msg }}
      </div>
    </div>
  </div>
</template>

<script setup>
import { ref, computed, onMounted, onUnmounted } from "vue";
import {
  api,
  apiUrl,
  state,
  toast,
  setUnauthorizedHandler,
  passwordByteLengthError,
} from "./api.js";
import Dashboard from "./views/Dashboard.vue";
import Messages from "./views/Messages.vue";
import KeysView from "./views/KeysView.vue";
import DevicesView from "./views/DevicesView.vue";
import SettingsView from "./views/SettingsView.vue";

const tabs = [
  { key: "dashboard", label: "仪表盘", title: "仪表盘" },
  { key: "messages", label: "消息记录", title: "消息记录与投递详情" },
  { key: "keys", label: "API Key", title: "发送 API Key 管理" },
  { key: "devices", label: "设备管理", title: "接收设备管理" },
  { key: "settings", label: "系统设置", title: "系统设置与审计" },
];

const booting = ref(true);
const needsSetup = ref(false);
const loggedIn = ref(false);
const busy = ref(false);
const tab = ref("dashboard");
const sseConnected = ref(false);
const showTotp = ref(false);

const setupForm = ref({ code: "", username: "admin", password: "" });
const loginForm = ref({ username: "", password: "", totp_code: "" });

const currentTitle = computed(
  () => tabs.find((t) => t.key === tab.value)?.title || "",
);

let es = null;
let sseReconnectTimer = null;
let sseRetryDelay = 5000;
let sseGeneration = 0;

function clearSSEReconnect() {
  if (sseReconnectTimer) clearTimeout(sseReconnectTimer);
  sseReconnectTimer = null;
}

function scheduleSSEReconnect(gen) {
  clearSSEReconnect();
  if (!loggedIn.value || gen !== sseGeneration) return;
  const delay = sseRetryDelay;
  sseRetryDelay = Math.min(sseRetryDelay * 2, 60000);
  sseReconnectTimer = setTimeout(async () => {
    sseReconnectTimer = null;
    if (!loggedIn.value || gen !== sseGeneration) return;
    try {
      const s = await api("/admin/api/session");
      if (!loggedIn.value || gen !== sseGeneration) return;
      state.csrf = s.csrf_token;
      state.username = s.username || state.username;
      connectSSE();
    } catch (_) {
      // 401 已由 api.js 触发 unauthorizedHandler 清理状态；429/网络错误继续退避重试
      if (loggedIn.value && gen === sseGeneration) scheduleSSEReconnect(gen);
    }
  }, delay);
}

function connectSSE() {
  if (!loggedIn.value) return;
  const gen = ++sseGeneration;
  clearSSEReconnect();
  if (es) es.close();
  const currentEs = new EventSource(apiUrl("/admin/api/events"), {
    withCredentials: true,
  });
  es = currentEs;
  currentEs.onopen = () => {
    if (gen !== sseGeneration || es !== currentEs) return;
    sseConnected.value = true;
    sseRetryDelay = 5000;
  };
  currentEs.onerror = () => {
    if (gen !== sseGeneration || es !== currentEs) return;
    sseConnected.value = false;
    // 401/429 等 HTTP 错误会使原生 EventSource 永久 CLOSED，需要手动重连
    if (currentEs.readyState === EventSource.CLOSED) {
      currentEs.close();
      if (es === currentEs) es = null;
      scheduleSSEReconnect(gen);
    }
  };
  currentEs.onmessage = (ev) => {
    if (gen !== sseGeneration || es !== currentEs) return;
    try {
      const data = JSON.parse(ev.data);
      window.dispatchEvent(new CustomEvent("push-admin-sse", { detail: data }));
    } catch (_) {}
  };
}
function disconnectSSE() {
  sseGeneration++; // 使所有在途重连回调失效
  clearSSEReconnect();
  if (es) {
    es.close();
    es = null;
  }
  sseConnected.value = false;
  sseRetryDelay = 5000;
}

function clearSessionState() {
  loggedIn.value = false;
  state.csrf = "";
  state.username = "";
  disconnectSSE();
}

async function enterApp() {
  const s = await api("/admin/api/session");
  state.csrf = s.csrf_token;
  state.username = s.username || "";
  loggedIn.value = true;
  needsSetup.value = false;
  connectSSE();
}

async function submitSetup() {
  const pwErr = passwordByteLengthError(setupForm.value.password);
  if (pwErr) {
    toast(pwErr, "error");
    return;
  }
  busy.value = true;
  try {
    const res = await api("/admin/api/setup", "POST", {
      setup_code: setupForm.value.code,
      username: setupForm.value.username,
      password: setupForm.value.password,
    });
    state.csrf = res.csrf_token;
    state.username = res.username || setupForm.value.username;
    setupForm.value.password = "";
    loggedIn.value = true;
    needsSetup.value = false;
    connectSSE();
    toast("初始化完成，欢迎！", "success");
  } catch (e) {
    toast(e.message, "error");
  } finally {
    busy.value = false;
  }
}

async function submitLogin() {
  busy.value = true;
  try {
    const res = await api("/admin/api/login", "POST", loginForm.value);
    loginForm.value.password = "";
    loginForm.value.totp_code = "";
    state.csrf = res.csrf_token;
    state.username = res.username || loginForm.value.username;
    loggedIn.value = true;
    connectSSE();
  } catch (e) {
    if (e.code === "totp_required" || showTotp.value) showTotp.value = true;
    toast(e.message, "error");
  } finally {
    busy.value = false;
  }
}

async function logout() {
  try {
    await api("/admin/api/logout", "POST", {});
    clearSessionState();
  } catch (err) {
    if (err.code === "csrf") {
      // 多标签页可能导致本地 CSRF 过期，先刷新 session 再重试一次
      try {
        const s = await api("/admin/api/session");
        state.csrf = s.csrf_token;
        if (s.username) state.username = s.username;
        await api("/admin/api/logout", "POST", {});
        clearSessionState();
        return;
      } catch (retryErr) {
        if (retryErr.status === 401) {
          clearSessionState();
          return;
        }
        toast("退出失败，请重试", "error");
        return;
      }
    }
    // 401 已由 api.js 触发 unauthorizedHandler 清理；这里幂等兜底
    if (err.status === 401) {
      clearSessionState();
      return;
    }
    toast("退出失败，请重试", "error");
  }
}

setUnauthorizedHandler(() => {
  const wasLoggedIn = loggedIn.value;
  clearSessionState();
  if (wasLoggedIn) toast("登录状态已失效，请重新登录", "error");
});

onMounted(async () => {
  try {
    const st = await api("/admin/api/setup/status");
    if (st.needs_setup) {
      needsSetup.value = true;
    } else {
      try {
        await enterApp();
      } catch (_) {
        clearSessionState();
      }
    }
  } catch (e) {
    toast("无法连接服务端: " + e.message, "error");
  } finally {
    booting.value = false;
  }
});
onUnmounted(() => {
  disconnectSSE();
  setUnauthorizedHandler(null);
});
</script>
