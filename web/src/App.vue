<template>
  <div>
    <!-- 首次初始化向导 -->
    <div v-if="needsSetup" class="auth-wrap">
      <div class="auth-card">
        <div class="auth-logo">
          <svg viewBox="0 0 24 24" width="28" height="28" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M22 2L11 13"/><path d="M22 2l-7 20-4-9-9-4 20-7z"/></svg>
        </div>
        <h1>初始化 PushPush</h1>
        <p class="sub">
          设置管理员账号即可开始使用。初始化码见服务启动日志（journalctl），或服务器上的
          <span class="mono">data/initial_setup_code</span> 文件。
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
        <div class="auth-logo">
          <svg viewBox="0 0 24 24" width="28" height="28" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M22 2L11 13"/><path d="M22 2l-7 20-4-9-9-4 20-7z"/></svg>
        </div>
        <h1>PushPush 管理后台</h1>
        <p class="sub">输入管理员账号和密码，管理消息推送与版本订阅</p>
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
        <div class="brand">
          <span class="brand-mark">
            <svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M22 2L11 13"/><path d="M22 2l-7 20-4-9-9-4 20-7z"/></svg>
          </span>
          <span class="brand-text">PushPush<small>消息推送控制台</small></span>
        </div>
        <nav class="nav-list">
          <div
            v-for="t in tabs"
            :key="t.key"
            class="nav-item"
            :class="{ active: tab === t.key }"
            :title="t.label"
            @click="tab = t.key"
          >
            <svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path :d="t.icon"/></svg>
            <span class="nav-label">{{ t.label }}</span>
          </div>
        </nav>
        <div class="sidebar-foot">PushPush v1.0</div>
      </aside>
      <div class="main">
        <header class="topbar">
          <div class="page-head">
            <h2>{{ currentTitle }}</h2>
            <p class="page-sub">{{ currentDesc }}</p>
          </div>
          <div class="row topbar-right">
            <span class="badge" :class="sseConnected ? 'green' : ''">{{
              sseConnected ? "● 实时通道已连接" : "○ 实时通道未连接"
            }}</span>
            <span class="user-chip">{{ state.username }}</span>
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
          <PullView v-else-if="tab === 'pull'" />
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
import { ref, computed, onMounted, onUnmounted, watchEffect } from "vue";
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
import PullView from "./views/PullView.vue";
import SettingsView from "./views/SettingsView.vue";

const tabs = [
  {
    key: "dashboard",
    label: "概览",
    title: "运行概览",
    desc: "查看设备在线情况、消息到达率和服务器运行状态",
    icon: "M3 3h7v9H3zM14 3h7v5h-7zM14 12h7v9h-7zM3 16h7v5H3z",
  },
  {
    key: "messages",
    label: "消息记录",
    title: "消息记录",
    desc: "查看推送历史和每台设备的到达情况，也可手动发送测试消息",
    icon: "M21 15a2 2 0 0 1-2 2H7l-4 4V5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2zM8 8h8M8 12h5",
  },
  {
    key: "keys",
    label: "API Key",
    title: "API Key 管理",
    desc: "创建和管理用于程序推送的密钥，设置发送速率和目标分组",
    icon: "M21 2l-2 2m-7.61 7.61a5.5 5.5 0 1 1-7.778 7.778 5.5 5.5 0 0 1 7.777-7.777zm0 0L15.5 7.5m0 0l3 3L22 7l-3-3m-3.5 3.5L19 4",
  },
  {
    key: "devices",
    label: "设备管理",
    title: "设备与分组",
    desc: "扫码添加手机接收端、按分组管理设备并查看消息积压",
    icon: "M7 2h10a2 2 0 0 1 2 2v16a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2zM11 18h2",
  },
  {
    key: "pull",
    label: "拉取订阅",
    title: "拉取订阅",
    desc: "定时检查软件是否有新版本，发现更新时自动推送到手机",
    icon: "M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4M7 10l5 5 5-5M12 15V3",
  },
  {
    key: "settings",
    label: "系统设置",
    title: "系统设置",
    desc: "调整全局发送参数、证书和密码安全，查看后台操作日志",
    icon: "M12 15a3 3 0 1 0 0-6 3 3 0 0 0 0 6zM19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 1 1-4 0v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06A1.65 1.65 0 0 0 4.68 15a1.65 1.65 0 0 0-1.51-1H3a2 2 0 1 1 0-4h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06A1.65 1.65 0 0 0 9 4.68a1.65 1.65 0 0 0 1-1.51V3a2 2 0 1 1 4 0v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06A1.65 1.65 0 0 0 19.4 9a1.65 1.65 0 0 0 1.51 1H21a2 2 0 1 1 0 4h-.09a1.65 1.65 0 0 0-1.51 1z",
  },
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

const currentTab = computed(() => tabs.find((t) => t.key === tab.value) || tabs[0]);
const currentTitle = computed(() => currentTab.value.title);
const currentDesc = computed(() => currentTab.value.desc);

watchEffect(() => {
  document.title = loggedIn.value ? `${currentTitle.value} · PushPush` : "PushPush 管理后台";
});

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
