<template>
  <div>
    <div class="grid cols-4">
      <div class="card stat-card accent-green">
        <div class="stat-label">在线设备</div>
        <div class="stat-val">{{ ov.online_devices ?? 0 }} <span class="muted" style="font-size:15px;font-weight:500">/ {{ ov.total_devices ?? 0 }} 台</span></div>
        <div class="muted stat-note">实时长连接在线设备数</div>
      </div>
      <div class="card stat-card accent-blue">
        <div class="stat-label">近 24 小时发送</div>
        <div class="stat-val">{{ ov.sent_24h ?? 0 }} <span class="muted" style="font-size:15px;font-weight:500">条</span></div>
        <div class="muted stat-note">预计投递 {{ ov.expected_deliveries ?? 0 }} 次</div>
      </div>
      <div class="card stat-card accent-purple">
        <div class="stat-label">到达 / 展示 / 点击</div>
        <div class="stat-val" style="font-size:23px">{{ ov.arrived_24h ?? 0 }} / {{ ov.displayed_24h ?? 0 }} / {{ ov.clicked_24h ?? 0 }}</div>
        <div class="muted stat-note">到达率 {{ (ov.arrival_rate || 0).toFixed(1) }}%</div>
      </div>
      <div class="card stat-card accent-amber">
        <div class="stat-label">实时推送延迟</div>
        <div class="stat-val" style="font-size:26px">{{ ov.avg_latency_ms ?? 0 }} <span style="font-size:14px;font-weight:500">ms</span></div>
        <div class="muted stat-note">P95 延迟 {{ ov.p95_latency_ms ?? 0 }} ms</div>
      </div>
    </div>

    <div class="grid cols-2">
      <div class="card">
        <h3>运行状态</h3>
        <div class="kv" v-if="sys">
          <div>部署模式</div><div>{{ sys.mode === 'standalone_ssl' ? '独立 SSL 直连' : 'Nginx 反向代理' }}</div>
          <div>进程监听</div><div class="mono">{{ sys.listen }}</div>
          <div>外部访问地址</div><div class="mono">{{ sys.public_url }}</div>
          <div>运行时长</div><div>{{ Math.floor(sys.uptime_sec / 3600) }} 小时 {{ Math.floor(sys.uptime_sec % 3600 / 60) }} 分</div>
          <div>内存占用 (RSS)</div><div>{{ sys.rss_mb?.toFixed(1) }} MB（Go 堆 {{ sys.go_heap_mb?.toFixed(1) }} MB）</div>
          <div>数据库体积</div><div>{{ sys.db_size_mb?.toFixed(2) }} MB</div>
          <div>全局最新游标</div><div class="mono">seq = {{ sys.latest_seq }}</div>
        </div>
      </div>
      <div class="card">
        <h3>快速测试 <button class="btn sm primary" @click="$emit('go-messages')">进入完整发送台</button></h3>
        <form @submit.prevent="quickSend">
          <div class="row">
            <input v-model.trim="title" placeholder="标题（默认：推送通知）" style="flex:1" />
            <select v-model.number="priority" style="width:110px">
              <option :value="1">P1 低</option><option :value="2">P2</option><option :value="3">P3 普通</option>
              <option :value="4">P4 高</option><option :value="5">P5 紧急</option>
            </select>
          </div>
          <textarea v-model="body" class="mt8" placeholder="输入测试通知正文…" required></textarea>
          <div class="mt8">
            <div class="muted" style="font-size:13px;margin-bottom:6px">目标分组（至少选择 1 个）：</div>
            <GroupMultiSelect v-model="groupIds" :groups="groups" />
          </div>
          <div class="actions mt8">
            <button class="btn primary" type="submit" :disabled="sending">{{ sending ? '发送中…' : '发送到选定分组' }}</button>
            <span class="muted" v-if="lastSeq">已发送至 {{ lastTargets }}（seq={{ lastSeq }}），可在消息记录查看逐台到达情况</span>
          </div>
        </form>
      </div>
    </div>

    <div class="card">
      <h3>最近消息 <span class="muted" style="font-size:12px">实时自动刷新</span></h3>
      <div class="table-wrap">
        <table>
          <thead><tr><th>seq</th><th>时间</th><th>标题</th><th>来源</th><th>目标分组</th><th>优先级</th><th>到达 / 展示 / 点击</th></tr></thead>
          <tbody>
            <tr v-for="m in recent" :key="m.seq">
              <td class="mono">{{ m.seq }}</td>
              <td class="muted">{{ fmtTime(m.created_at) }}</td>
              <td>{{ m.title }}</td>
              <td><span class="badge">{{ sourceLabel(m) }}</span></td>
              <td><span v-for="n in (m.group_names || [])" :key="n" class="badge blue" style="margin-right:4px">{{ n }}</span></td>
              <td>P{{ m.priority }}</td>
              <td>{{ m.arrived_count }} / {{ m.displayed_count }} / {{ m.clicked_count }}</td>
            </tr>
            <tr v-if="!recent.length"><td colspan="7" class="muted" style="text-align:center;padding:24px">暂无消息</td></tr>
          </tbody>
        </table>
      </div>
    </div>
  </div>
</template>

<script setup>
import { ref, onMounted, onUnmounted } from 'vue'
import { api, toast, fmtTime } from '../api.js'
import GroupMultiSelect from '../GroupMultiSelect.vue'

defineEmits(['go-messages'])
const ov = ref({})
const sys = ref(null)
const recent = ref([])
const groups = ref([])
const groupIds = ref([])
const title = ref('')
const body = ref('')
const priority = ref(3)
const sending = ref(false)
const lastSeq = ref(null)
const lastTargets = ref('')

let refreshTimer = null
function scheduleRefresh() {
  if (refreshTimer) return
  refreshTimer = setTimeout(() => { refreshTimer = null; load() }, 800)
}

function sourceLabel(m) {
  return m.api_key_id > 0 ? (m.key_label || '已删除 Key') : '管理后台'
}

async function loadGroups() {
  try {
    const res = await api('/admin/api/groups?page_size=500')
    groups.value = res.items || []
    if (!groupIds.value.length && groups.value.length) {
      const def = groups.value.find(g => g.is_default) || groups.value[0]
      groupIds.value = [def.id]
    }
  } catch (_) {}
}

let loadSeq = 0
async function load() {
  const seq = ++loadSeq
  try {
    const res = await api('/admin/api/dashboard')
    if (seq !== loadSeq) return
    ov.value = res.overview || {}
    sys.value = res.system || {}
    recent.value = res.recent || []
  } catch (e) {
    if (seq === loadSeq) toast(e.message, 'error')
  }
}

async function quickSend() {
  if (!groupIds.value.length) { toast('请至少选择一个目标分组', 'error'); return }
  sending.value = true
  try {
    const res = await api('/admin/api/test-send', 'POST', { title: title.value, body: body.value, priority: priority.value, group_ids: groupIds.value })
    lastSeq.value = res.seq
    lastTargets.value = (res.target_groups || []).join('、')
    body.value = ''
    toast(`测试消息已发送至「${lastTargets.value}」`, 'success')
    load()
  } catch (e) {
    toast(e.message, 'error')
  } finally {
    sending.value = false
  }
}

function onSSE(ev) {
  if (ev.detail?.type === 'device') loadGroups()
  scheduleRefresh()
}
let poll = null
onMounted(() => {
  loadGroups()
  load()
  poll = setInterval(load, 15000)
  window.addEventListener('push-admin-sse', onSSE)
})
onUnmounted(() => {
  loadSeq++
  clearInterval(poll)
  clearTimeout(refreshTimer)
  window.removeEventListener('push-admin-sse', onSSE)
})
</script>

<style scoped>
.stat-card { position: relative; overflow: hidden; border-left: 4px solid transparent; margin-bottom: 16px; }
.stat-card.accent-green { border-left-color: #16a34a; }
.stat-card.accent-blue { border-left-color: #2563eb; }
.stat-card.accent-purple { border-left-color: #7c3aed; }
.stat-card.accent-amber { border-left-color: #d97706; }
.stat-note { margin-top: 8px; font-size: 12px; }
</style>
