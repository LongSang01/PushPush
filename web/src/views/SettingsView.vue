<template>
  <div>
    <!-- 全局业务设置 -->
    <div class="card" v-if="cfg">
      <h3>运行参数（保存在数据库，立即热生效，无需重启服务）</h3>
      <form @submit.prevent="saveSettings">
        <div class="grid cols-3">
          <label class="field"><span>消息与统计保留天数（1~365）</span><input v-model.number="cfg.retention_days" type="number" step="1" min="1" max="365" required /></label>
          <label class="field"><span>客户端心跳间隔（秒，30~3600）</span><input v-model.number="cfg.ping_interval_sec" type="number" step="1" min="30" max="3600" required /></label>
          <label class="field"><span>单设备每分钟最大弹窗数（1~1000）</span><input v-model.number="cfg.popup_per_min" type="number" step="1" min="1" max="1000" required /></label>
        </div>
        <div class="grid cols-3">
          <label class="field"><span>默认发送速率（条/秒/Key，1~10000）</span><input v-model.number="cfg.rate_per_sec" type="number" step="1" min="1" max="10000" required /></label>
          <label class="field"><span>默认突发容量（1~10000）</span><input v-model.number="cfg.burst" type="number" step="1" min="1" max="10000" required /></label>
          <label class="field"><span>全局每日发送上限（0 不限）</span><input v-model.number="cfg.daily_limit" type="number" step="1" min="0" max="10000000" required /></label>
        </div>
        <div class="grid cols-3">
          <label class="field"><span>管理会话闲置超时（分钟）</span><input v-model.number="cfg.session_idle_minutes" type="number" step="1" min="5" max="1440" required /></label>
          <label class="field"><span>管理会话最长时长（小时）</span><input v-model.number="cfg.session_max_hours" type="number" step="1" min="1" max="168" required /></label>
          <label class="field"><span>启用 HSTS（HTTPS 下生效）</span>
            <select v-model="cfg.hsts_enabled"><option :value="true">开启（推荐）</option><option :value="false">关闭</option></select>
          </label>
        </div>
        <label class="field"><span>公网访问地址覆盖 public_url（可选；未填时仅允许 IP/localhost 地址生成配对二维码）</span><input v-model.trim="cfg.public_url" placeholder="https://push.example.com" /></label>
        <div class="row">
          <button class="btn primary" type="submit">保存并热生效</button>
          <span class="muted">提示：修改心跳间隔后在线手机会立即收到 config 帧并调整；请确保 Nginx proxy_read_timeout 大于最大心跳间隔（建议 65m）。</span>
        </div>
      </form>
    </div>

    <div class="grid cols-2">
      <!-- 证书状态 -->
      <div class="card">
        <h3>SSL / TLS 证书状态</h3>
        <div v-if="cert">
          <template v-if="cert.enabled">
            <div class="kv">
              <div>证书路径</div><div class="mono">{{ cert.cert_file }}</div>
              <div>私钥路径</div><div class="mono">{{ cert.key_file }}</div>
              <div>使用者 CN</div><div>{{ cert.subject || '—' }}</div>
              <div>颁发者</div><div>{{ cert.issuer || '—' }}</div>
              <div>SAN 域名</div><div class="mono">{{ (cert.dns_names || []).join(', ') || '—' }}</div>
              <div>到期时间</div><div>{{ cert.not_after || '—' }} <span class="badge" :class="cert.days_left < 15 ? 'red' : 'green'" style="margin-left:6px">剩 {{ cert.days_left }} 天</span></div>
            </div>
            <div class="actions mt16">
              <button class="btn primary sm" @click="reloadCert">从路径重新加载证书</button>
            </div>
            <p class="muted mt8" style="font-size:12px">续期脚本替换同名证书文件后会自动热加载，也可点上方按钮立即重载。修改证书路径请编辑 config.yml 后重启服务。</p>
          </template>
          <div v-else class="alert info">当前为 Nginx 反代模式，公网 TLS 证书由 Nginx 管理。如需独立 SSL，请在 config.yml 中设置 tls_cert / tls_key。</div>
        </div>
      </div>

      <!-- 修改密码 -->
      <div class="card">
        <h3>修改管理员密码</h3>
        <form @submit.prevent="changePassword">
          <label class="field"><span>当前密码</span><input v-model="pw.old_password" type="password" required autocomplete="current-password" /></label>
          <label class="field"><span>新密码（12~128 字节）</span><input v-model="pw.new_password" type="password" required minlength="12" maxlength="128" autocomplete="new-password" /></label>
          <button class="btn primary" type="submit">更新密码（自动注销其他会话）</button>
        </form>
      </div>
    </div>

    <!-- 两步验证 TOTP 与会话管理 -->
    <div class="grid cols-2">
      <div class="card">
        <h3>两步验证（TOTP 验证器 App）</h3>
        <p class="muted">当前状态：<span class="badge" :class="totpEnabled ? 'green' : ''">{{ totpEnabled ? '已开启' : '未开启' }}</span></p>
        <div v-if="!totpEnabled">
          <form v-if="!totpSetup" @submit.prevent="startTOTP">
            <label class="field"><span>输入当前登录密码以验证身份</span><input v-model="totpStartPw" type="password" required autocomplete="current-password" placeholder="当前管理员密码" /></label>
            <button class="btn primary sm" type="submit">验证并生成绑定密钥</button>
          </form>
          <div v-else class="mt16">
            <div class="row">
              <QrCanvas :text="totpSetup.uri" :size="200" />
              <div>
                <p class="muted" style="max-width:230px;font-size:12px">使用 Google Authenticator、Aegis 或 1Password 扫码绑定（SHA-1 / 6 位 / 30 秒标准算法），或手动输入下方密钥：</p>
                <div class="mono" style="word-break:break-all">{{ totpSetup.secret }}</div>
              </div>
            </div>
            <form @submit.prevent="enableTOTP" class="row mt16">
              <input v-model.trim="totpCode" placeholder="输入 6 位验证码" maxlength="6" style="width:180px" required />
              <button class="btn primary" type="submit">确认开启</button>
            </form>
          </div>
        </div>
        <form v-else @submit.prevent="disableTOTP" class="mt16">
          <label class="field"><span>确认密码</span><input v-model="disablePw" type="password" required /></label>
          <label class="field"><span>当前 6 位验证码</span><input v-model.trim="disableCode" maxlength="6" required /></label>
          <button class="btn danger" type="submit">关闭两步验证</button>
        </form>
      </div>

      <div class="card">
        <h3>会话安全</h3>
        <p class="muted">退出所有浏览器上的管理后台登录（包括当前窗口），需要重新输入密码登录。</p>
        <button class="btn danger" @click="revokeAll">注销所有管理会话</button>
      </div>
    </div>

    <!-- 审计日志 -->
    <div class="card">
      <h3><span>安全审计日志（{{ auditTotal }} 条）</span> <button class="btn sm" @click="loadAudit">刷新</button></h3>
      <div class="table-wrap">
        <table>
          <thead><tr><th>时间</th><th>事件</th><th>来源 IP</th><th>摘要（不含密钥）</th></tr></thead>
          <tbody>
            <tr v-for="r in audit" :key="r.id">
              <td class="mono">{{ fmtTime(r.ts) }}</td>
              <td><span class="badge blue">{{ r.event }}</span></td>
              <td class="mono">{{ r.ip }}</td>
              <td>{{ r.detail }}</td>
            </tr>
            <tr v-if="!audit.length"><td colspan="4" class="muted" style="text-align:center">暂无审计日志</td></tr>
          </tbody>
        </table>
      </div>
      <Pager :total="auditTotal" :page="auditPage" :page-size="20" @change="onAuditPageChange" />
    </div>
  </div>
</template>

<script setup>
import { ref, onMounted } from 'vue'
import { api, state, toast, fmtTime, passwordByteLengthError } from '../api.js'
import QrCanvas from '../QrCanvas.vue'
import Pager from '../Pager.vue'

const cfg = ref(null)
const cert = ref(null)
const audit = ref([])
const totpEnabled = ref(false)
const totpSetup = ref(null)
const totpCode = ref('')
const totpStartPw = ref('')
const pw = ref({ old_password: '', new_password: '' })
const disablePw = ref('')
const disableCode = ref('')

async function loadSettings() {
  try {
    const res = await api('/admin/api/settings')
    cfg.value = res.settings
  } catch (e) { toast(e.message, 'error') }
}
const numericRules = [
  ['retention_days', 14, 1, 365],
  ['rate_per_sec', 5, 0.1, 10000],
  ['burst', 20, 1, 10000],
  ['daily_limit', 0, 0, 10000000],
  ['popup_per_min', 30, 1, 1000],
  ['ping_interval_sec', 300, 30, 3600],
  ['session_idle_minutes', 30, 5, 1440],
  ['session_max_hours', 12, 1, 168]
]
async function saveSettings() {
  if (!cfg.value) return
  const payload = { ...cfg.value }
  for (const [key, fallback, min, max] of numericRules) {
    const n = payload[key]
    payload[key] = (n === '' || n === null || n === undefined || !Number.isFinite(Number(n)))
      ? fallback
      : Math.min(max, Math.max(min, Number(n)))
  }
  cfg.value = { ...payload }
  try {
    await api('/admin/api/settings/save', 'POST', payload)
    toast('设置已保存并热生效', 'success')
  } catch (e) { toast(e.message, 'error') }
}
async function loadCert() {
  try { cert.value = await api('/admin/api/cert') } catch (_) {}
}
async function reloadCert() {
  try {
    cert.value = await api('/admin/api/cert/reload', 'POST', {})
    toast('证书重载成功', 'success')
  } catch (e) { toast(e.message, 'error') }
}
async function loadSessionInfo() {
  try {
    const s = await api('/admin/api/session')
    totpEnabled.value = s.totp_enabled
  } catch (_) {}
}
const auditPage = ref(1)
const auditTotal = ref(0)
async function loadAudit() {
  const reqPage = auditPage.value
  try {
    const res = await api(`/admin/api/audit?page=${reqPage}&page_size=20`)
    if (reqPage !== auditPage.value) return
    auditTotal.value = res.total || 0
    audit.value = res.items || []
  } catch (e) { toast(e.message, 'error') }
}
function onAuditPageChange(p) { auditPage.value = p; loadAudit() }
async function changePassword() {
  const pwErr = passwordByteLengthError(pw.value.new_password)
  if (pwErr) { toast(pwErr, 'error'); return }
  try {
    await api('/admin/api/password', 'POST', pw.value)
    pw.value = { old_password: '', new_password: '' }
    toast('密码已更新，其他会话已注销', 'success')
  } catch (e) { toast(e.message, 'error') }
}
async function startTOTP() {
  if (!totpStartPw.value) { toast('请输入当前密码', 'error'); return }
  try {
    totpSetup.value = await api('/admin/api/totp/start', 'POST', { password: totpStartPw.value })
    totpStartPw.value = ''
  } catch (e) { toast(e.message, 'error') }
}
async function enableTOTP() {
  try {
    await api('/admin/api/totp/enable', 'POST', { code: totpCode.value })
    totpEnabled.value = true
    totpSetup.value = null
    totpCode.value = ''
    totpStartPw.value = ''
    toast('两步验证已开启', 'success')
  } catch (e) { toast(e.message, 'error') }
}
async function disableTOTP() {
  try {
    await api('/admin/api/totp/disable', 'POST', { password: disablePw.value, code: disableCode.value })
    totpEnabled.value = false
    disablePw.value = ''
    disableCode.value = ''
    toast('已关闭两步验证', 'success')
  } catch (e) { toast(e.message, 'error') }
}
async function revokeAll() {
  if (!window.confirm('确定注销所有管理会话？你需要重新登录。')) return
  try {
    await api('/admin/api/sessions/revoke-all', 'POST', {})
    state.csrf = ''
    window.location.reload()
  } catch (e) { toast(e.message, 'error') }
}

onMounted(() => { loadSettings(); loadCert(); loadSessionInfo(); loadAudit() })
</script>
