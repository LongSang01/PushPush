<template>
  <div>
    <div class="alert info doc-tip-bar">
      <div>
        <strong>快速接入提示：</strong>使用 API Key 调用 <span class="mono">POST {{ publicBase }}/v1/send</span> 即可向该 Key 绑定的目标分组设备推送消息（当前接入地址已自动包含部署子路径）。
      </div>
      <button type="button" class="btn sm primary" @click="openDocs()">查看接入文档</button>
    </div>

    <div class="card">
      <h3>
        <span>新建发送 API Key</span>
        <button type="button" class="btn sm" @click="openDocs()">接入文档</button>
      </h3>
      <form @submit.prevent="createKey">
        <div class="grid cols-3">
          <label class="field"><span>用途标签（如 CI 部署、NAS 告警）</span><input v-model.trim="createForm.label" required maxlength="64" placeholder="例如：Jenkins 构建通知" /></label>
          <label class="field"><span>速率限制（条/秒，0 用全局默认）</span><input v-model.number="createForm.rate_limit" type="number" step="1" min="0" max="1000" required /></label>
          <label class="field"><span>突发容量（0 用全局默认，0~10000）</span><input v-model.number="createForm.burst" type="number" step="1" min="0" max="10000" required /></label>
        </div>
        <div class="grid cols-2">
          <label class="field"><span>每日发送上限（0 不限，最大 10000000）</span><input v-model.number="createForm.daily_limit" type="number" step="1" min="0" max="10000000" required /></label>
          <label class="field"><span>来源 IP 白名单（逗号分隔 IP 或 CIDR，留空不限）</span><input v-model.trim="createForm.ip_allowlist" maxlength="512" placeholder="逗号分隔 IP 或 CIDR，留空不限" /></label>
        </div>
        <div class="field mb12">
          <div class="muted" style="font-size:13px;margin-bottom:6px">可推送分组（必选，至少 1 个；该 Key 只能向选中的分组推送）</div>
          <GroupMultiSelect v-model="createForm.group_ids" :groups="groups" />
        </div>
        <button class="btn primary" type="submit" :disabled="busy">创建 Key</button>
      </form>
    </div>

    <div class="card">
      <h3>已有 Key（共 {{ total }} 个 · 服务端只保存哈希，完整密钥仅在创建时显示一次）</h3>
      <div class="table-wrap">
        <table>
          <thead><tr><th>标签</th><th>Key 前缀</th><th>可推送分组</th><th>状态</th><th>限流配置</th><th>IP 白名单</th><th>最近使用</th><th>操作</th></tr></thead>
          <tbody>
            <tr v-for="k in items" :key="k.id">
              <td style="font-weight:600">{{ k.label }}</td>
              <td class="mono">{{ k.prefix }}…</td>
              <td><span v-for="g in groupNamesFor(k.group_ids)" :key="g" class="badge blue" style="margin-right:4px">{{ g }}</span></td>
              <td><span class="badge" :class="k.enabled ? 'green' : 'red'">{{ k.enabled ? '启用中' : '已禁用' }}</span></td>
              <td class="muted">{{ k.rate_limit > 0 ? k.rate_limit + '/s' : '默认' }} · 突发 {{ k.burst || '默认' }} · 日限 {{ k.daily_limit || '不限' }}</td>
              <td class="mono">{{ k.ip_allowlist || '不限' }}</td>
              <td class="muted">{{ k.last_used_at ? fmtTime(k.last_used_at) : '从未使用' }}</td>
              <td>
                <div class="actions">
                  <button class="btn sm" @click="openDocs()">接入</button>
                  <button class="btn sm" @click="openEdit(k)">编辑</button>
                  <button class="btn sm" @click="toggleEnabled(k)">{{ k.enabled ? '禁用' : '启用' }}</button>
                  <button class="btn sm danger" @click="removeKey(k)">吊销</button>
                </div>
              </td>
            </tr>
            <tr v-if="!items.length"><td colspan="8" class="muted" style="text-align:center;padding:24px">尚未创建发送 Key</td></tr>
          </tbody>
        </table>
      </div>
      <Pager :total="total" :page="page" :page-size="20" @change="onPageChange" />
    </div>

    <!-- 一次性完整 Key 展示弹窗 -->
    <div v-if="created" class="modal-mask" @click.self="created = null">
      <div class="modal" style="max-width:640px">
        <h3>Key 创建成功（请立即保存）</h3>
        <div class="alert">出于安全考虑，完整 Key 只显示这一次，关闭窗口后无法再查看。如果遗失请重新创建并吊销旧 Key。</div>
        <div class="token-box">{{ created.token }}</div>
        <div class="actions mb12">
          <button class="btn primary" @click="copyText(created.token)">复制完整 Key</button>
          <button class="btn" @click="copyCreatedExample">复制 curl 调用示例</button>
        </div>
        <div class="muted mb12">curl 调用示例（每次测试请更换幂等键；同一 Key 下重复幂等键会返回 duplicate:true 不重复推送）：</div>
        <div class="curl-box">{{ curlExample }}</div>
        <div class="actions mt16" style="justify-content:space-between">
          <button type="button" class="btn sm" @click="openDocs(created.token)">查看 Python / JS 接入示例</button>
          <button class="btn" @click="created = null">我已妥善保存</button>
        </div>
      </div>
    </div>

    <!-- 接入文档弹窗 -->
    <div v-if="showDocs" class="modal-mask doc-modal-mask" @click.self="showDocs = false">
      <div class="modal doc-modal">
        <div class="doc-head">
          <h3 style="margin:0">API 接入文档 · 发送通知</h3>
          <button type="button" class="btn sm" @click="showDocs = false">关闭</button>
        </div>

        <label class="field">
          <span>填入你的 API Key 可自动替换下方示例（仅在浏览器本地生成示例，不会上传）</span>
          <input v-model.trim="docKeyInput" class="mono" type="password" autocomplete="off" placeholder="sk_live_...（未填时显示占位符）" />
        </label>

        <div class="doc-endpoint">
          <div><span class="badge blue">POST</span> <span class="mono">{{ publicBase }}/v1/send</span></div>
          <button type="button" class="btn sm" @click="copyText(publicBase + '/v1/send')">复制接口地址</button>
        </div>

        <div class="doc-tabs">
          <button
            v-for="t in docTabs" :key="t.key" type="button"
            class="btn sm" :class="{ primary: docTab === t.key }"
            @click="docTab = t.key"
          >{{ t.label }}</button>
        </div>
        <div class="doc-code-wrap">
          <button type="button" class="btn sm doc-copy-btn" @click="copyDocExample">复制示例</button>
          <pre class="doc-code">{{ activeExample }}</pre>
        </div>

        <h4 class="doc-subtitle">请求参数说明（请求头必须包含 Authorization 与 Content-Type: application/json）</h4>
        <div class="table-wrap">
          <table class="doc-param-table">
            <thead><tr><th>参数</th><th>类型</th><th>必填</th><th>说明</th></tr></thead>
            <tbody>
              <tr><td class="mono">Authorization</td><td>请求头</td><td>是</td><td class="mono">Bearer sk_live_你的Key</td></tr>
              <tr><td class="mono">Idempotency-Key</td><td>请求头</td><td>否</td><td>幂等键（≤128字符，按 API Key 隔离）；每次测试请更换幂等键，同一 Key 下重复幂等键会返回 duplicate:true 不重复推送；也可用 JSON 字段 idempotency_key</td></tr>
              <tr><td class="mono">title</td><td>string</td><td>条件</td><td>标题，≤256 字节；title 与 body 至少填一项，只填 body 时默认标题「推送通知」</td></tr>
              <tr><td class="mono">body</td><td>string</td><td>条件</td><td>纯文本正文，≤8192 字节</td></tr>
              <tr><td class="mono">priority</td><td>int</td><td>否</td><td>1~5，默认 3：1-2 低优先级静默，3 普通，4 高优先级（震动），5 紧急</td></tr>
              <tr><td class="mono">tag</td><td>string</td><td>否</td><td>折叠标签（≤64字符，字母数字及 -_.: ）；相同 tag 的新消息会覆盖旧通知</td></tr>
              <tr><td class="mono">click_url</td><td>string</td><td>否</td><td>点击通知后跳转的链接，仅允许 https:// 地址</td></tr>
            </tbody>
          </table>
        </div>

        <div class="muted doc-resp-note">
          <div><strong>响应说明：</strong>202 表示已入库并扇出；200 且 duplicate=true 表示命中幂等键（未重复推送）；401 表示 Key 无效/已吊销或误用了设备 Token；400 表示参数格式或链接不符合要求；429 表示触发限流或当日限额。</div>
          <div class="mt8"><strong>推送范围：</strong>消息只会推送给该 Key 绑定的分组内设备；/v1/send 不接受也不识别请求体中的 group_ids，跨组推送请为对应分组创建专用 Key。</div>
          <div class="mt8"><strong>安全提示：</strong>发送接口不支持 GET 请求；API Key 仅具备发送权限，无法读取设备列表或其他消息。管理后台「系统设置 → 公网访问地址覆盖」可修改二维码等对外地址。</div>
        </div>
      </div>
    </div>

    <!-- 编辑弹窗 -->
    <div v-if="edit" class="modal-mask" @click.self="edit = null">
      <div class="modal" style="max-width:560px">
        <h3>编辑 Key · {{ edit.prefix }}…</h3>
        <form @submit.prevent="saveEdit">
          <label class="field"><span>标签</span><input v-model.trim="edit.label" required maxlength="64" /></label>
          <div class="grid cols-2">
            <label class="field"><span>速率限制（条/秒，0~1000）</span><input v-model.number="edit.rate_limit" type="number" step="1" min="0" max="1000" required /></label>
            <label class="field"><span>突发容量（0~10000）</span><input v-model.number="edit.burst" type="number" step="1" min="0" max="10000" required /></label>
          </div>
          <div class="grid cols-2">
            <label class="field"><span>每日上限（0 不限）</span><input v-model.number="edit.daily_limit" type="number" step="1" min="0" max="10000000" required /></label>
            <label class="field"><span>是否启用</span>
              <select v-model="edit.enabled"><option :value="true">启用</option><option :value="false">禁用</option></select>
            </label>
          </div>
          <label class="field"><span>IP 白名单（逗号分隔 IP 或 CIDR，留空不限）</span><input v-model.trim="edit.ip_allowlist" maxlength="512" placeholder="逗号分隔 IP 或 CIDR，留空不限" /></label>
          <div class="field mb12">
            <div class="muted" style="font-size:13px;margin-bottom:6px">可推送分组（至少选择 1 个，修改立即生效）</div>
            <GroupMultiSelect v-model="edit.group_ids" :groups="groups" />
          </div>
          <div class="actions" style="justify-content:flex-end">
            <button type="button" class="btn" @click="edit = null">取消</button>
            <button type="submit" class="btn primary">保存</button>
          </div>
        </form>
      </div>
    </div>
  </div>
</template>

<script setup>
import { ref, computed, onMounted } from 'vue'
import { api, toast, fmtTime, copyText, publicBaseUrl, subPathPrefix } from '../api.js'
import GroupMultiSelect from '../GroupMultiSelect.vue'
import Pager from '../Pager.vue'

const items = ref([])
const busy = ref(false)
const groups = ref([])
const createForm = ref({ label: '', rate_limit: 0, burst: 0, daily_limit: 0, ip_allowlist: '', group_ids: [] })
const created = ref(null)
const edit = ref(null)
const showDocs = ref(false)
const docKeyInput = ref('')
const docTab = ref('curl')
const docTabs = [
  { key: 'curl', label: 'curl' },
  { key: 'python', label: 'Python' },
  { key: 'js', label: 'JavaScript (fetch)' }
]

function newIdemKey(prefix) {
  return `${prefix}-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`
}
const docIdemKey = ref(newIdemKey('build'))
const createdIdemKey = ref(newIdemKey('demo'))

const sampleKey = computed(() => docKeyInput.value || 'sk_live_在这里粘贴你的API_Key')
const publicBase = ref(publicBaseUrl())

const examplePayload = {
  title: 'CI 构建完成',
  body: '版本 v1.2.3 已部署到生产环境',
  priority: 4,
  tag: 'ci-build',
  click_url: 'https://ci.example.com/build/123'
}

const curlDocExample = computed(() =>
  `curl -X POST '${publicBase.value}/v1/send' \\\n  -H 'Authorization: Bearer ${sampleKey.value}' \\\n  -H 'Content-Type: application/json' \\\n  -H 'Idempotency-Key: ${docIdemKey.value}' \\\n  -d '${JSON.stringify(examplePayload)}'`
)

const pythonDocExample = computed(() => `import requests

resp = requests.post(
    "${publicBase.value}/v1/send",
    headers={"Authorization": "Bearer ${sampleKey.value}"},
    json=${JSON.stringify(examplePayload, null, 4)},
    timeout=10,
)
print(resp.status_code, resp.json())`)

const jsDocExample = computed(() => `const resp = await fetch("${publicBase.value}/v1/send", {
  method: "POST",
  headers: {
    "Authorization": "Bearer ${sampleKey.value}",
    "Content-Type": "application/json",
    "Idempotency-Key": "${docIdemKey.value}"
  },
  body: JSON.stringify(${JSON.stringify(examplePayload, null, 2)})
})
console.log(resp.status, await resp.json())`)

const activeExample = computed(() => {
  if (docTab.value === 'python') return pythonDocExample.value
  if (docTab.value === 'js') return jsDocExample.value
  return curlDocExample.value
})

async function copyDocExample() {
  await copyText(activeExample.value)
  docIdemKey.value = newIdemKey('build')
}

function openDocs(token = '') {
  docKeyInput.value = token || ''
  docIdemKey.value = newIdemKey('build')
  docTab.value = 'curl'
  showDocs.value = true
}

const curlExample = computed(() => {
  if (!created.value) return ''
  return `curl -X POST '${publicBase.value}/v1/send' \\\n  -H 'Authorization: Bearer ${created.value.token}' \\\n  -H 'Content-Type: application/json' \\\n  -H 'Idempotency-Key: ${createdIdemKey.value}' \\\n  -d '{"title":"部署完成","body":"生产环境已更新","priority":4}'`
})

async function copyCreatedExample() {
  await copyText(curlExample.value)
  createdIdemKey.value = newIdemKey('demo')
}

async function loadPublicBase() {
  try {
    const res = await api('/admin/api/settings')
    const pub = (res.settings?.public_url || '').trim()
    if (!pub) return
    const u = new URL(pub)
    // 与后端 publicBaseURL 一致：已含非根子路径则直接用，否则补当前部署前缀
    if (u.pathname && u.pathname !== '/') publicBase.value = pub.replace(/\/+$/, '')
    else publicBase.value = `${u.protocol}//${u.host}${subPathPrefix()}`
  } catch (_) { /* 获取失败时保留 window.location.origin + subPathPrefix() 回退值 */ }
}

const total = ref(0)
const page = ref(1)

async function load() {
  const reqPage = page.value
  try {
    const res = await api(`/admin/api/keys?page=${reqPage}&page_size=20`)
    if (reqPage !== page.value) return
    const list = res.items || []
    const t = res.total || 0
    total.value = t
    if (!list.length && reqPage > 1) {
      page.value = Math.max(1, Math.ceil(t / 20))
      return load()
    }
    items.value = list
  } catch (e) { toast(e.message, 'error') }
}

function onPageChange(p) { page.value = p; load() }

async function loadGroups() {
  try {
    const res = await api('/admin/api/groups?page_size=500')
    groups.value = res.items || []
    if (!createForm.value.group_ids.length && groups.value.length) {
      const def = groups.value.find(g => g.is_default) || groups.value[0]
      createForm.value.group_ids = [def.id]
    }
  } catch (e) { toast(e.message, 'error') }
}

function groupNamesFor(ids) {
  if (!Array.isArray(ids)) return []
  return ids.map(id => groups.value.find(g => g.id === id)?.name || ('分组#' + id))
}

function normalizeKeyNumbers(form) {
  const num = (v, max, integer = false) => {
    let n = (v === '' || v === null || v === undefined) ? 0 : Number(v)
    if (!Number.isFinite(n)) n = 0
    n = Math.min(max, Math.max(0, n))
    return integer ? Math.round(n) : n
  }
  return {
    ...form,
    rate_limit: num(form.rate_limit, 1000),
    burst: num(form.burst, 10000, true),
    daily_limit: num(form.daily_limit, 10000000, true)
  }
}

async function createKey() {
  if (!createForm.value.group_ids || !createForm.value.group_ids.length) {
    toast('请至少选择一个可推送分组', 'error'); return
  }
  busy.value = true
  try {
    created.value = await api('/admin/api/keys', 'POST', normalizeKeyNumbers(createForm.value))
    const prevGroups = [...createForm.value.group_ids]
    createForm.value = { label: '', rate_limit: 0, burst: 0, daily_limit: 0, ip_allowlist: '', group_ids: prevGroups }
    createdIdemKey.value = newIdemKey('demo')
    load()
  } catch (e) { toast(e.message, 'error') } finally { busy.value = false }
}

function openEdit(k) {
  edit.value = { id: k.id, prefix: k.prefix, label: k.label, enabled: k.enabled, rate_limit: k.rate_limit, burst: k.burst, daily_limit: k.daily_limit, ip_allowlist: k.ip_allowlist, group_ids: [...(k.group_ids || [])] }
}

async function saveEdit() {
  if (!edit.value) return
  if (!edit.value.group_ids || !edit.value.group_ids.length) { toast('请至少选择一个可推送分组', 'error'); return }
  try {
    await api(`/admin/api/keys/${edit.value.id}/update`, 'POST', normalizeKeyNumbers(edit.value))
    toast('已保存', 'success')
    edit.value = null
    load()
  } catch (e) { toast(e.message, 'error') }
}

async function toggleEnabled(k) {
  try {
    await api(`/admin/api/keys/${k.id}/update`, 'POST', {
      label: k.label, enabled: !k.enabled, rate_limit: k.rate_limit, burst: k.burst,
      daily_limit: k.daily_limit, ip_allowlist: k.ip_allowlist, group_ids: k.group_ids || []
    })
    load()
  } catch (e) { toast(e.message, 'error') }
}

async function removeKey(k) {
  if (!window.confirm(`确定永久吊销 Key「${k.label}」？使用该 Key 的脚本将立即无法推送。`)) return
  try {
    await api(`/admin/api/keys/${k.id}/delete`, 'POST', {})
    toast('已吊销', 'success')
    load()
  } catch (e) { toast(e.message, 'error') }
}

onMounted(() => { loadGroups(); load(); loadPublicBase() })
</script>

<style scoped>
.doc-tip-bar { display: flex; align-items: center; justify-content: space-between; gap: 16px; flex-wrap: wrap; }
.doc-modal-mask { z-index: 1200; }
.doc-modal { max-width: 860px; max-height: 90vh; overflow-y: auto; }
.doc-head { display: flex; align-items: center; justify-content: space-between; margin-bottom: 16px; }
.doc-endpoint {
  display: flex; align-items: center; justify-content: space-between; gap: 12px;
  padding: 10px 12px; border: 1px solid #e2e8f0; border-radius: 8px; background: #f8fafc; margin-bottom: 14px; flex-wrap: wrap;
}
.doc-tabs { display: flex; gap: 8px; margin-bottom: 8px; flex-wrap: wrap; }
.doc-code-wrap { position: relative; margin-bottom: 16px; }
.doc-code {
  margin: 0; padding: 14px; border-radius: 8px; background: #0f172a; color: #e2e8f0;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 12px; line-height: 1.6;
  white-space: pre-wrap; word-break: break-all;
}
.doc-copy-btn { position: absolute; top: 8px; right: 8px; }
.doc-subtitle { margin: 0 0 10px; font-size: 14px; }
.doc-param-table td { font-size: 12px; }
.doc-resp-note { margin-top: 14px; font-size: 12px; line-height: 1.7; }
</style>
