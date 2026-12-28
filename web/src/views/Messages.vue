<template>
  <div>
    <div class="card">
      <h3>测试发送台</h3>
      <form @submit.prevent="send">
        <div class="grid cols-3">
          <label class="field"><span>标题（可留空，≤256 字节）</span><input v-model="form.title" maxlength="256" placeholder="通知标题（默认：推送通知）" /></label>
          <label class="field"><span>优先级 (1 低 ~ 5 紧急)</span>
            <select v-model.number="form.priority">
              <option :value="1">1 - 最低（静默）</option><option :value="2">2 - 较低</option>
              <option :value="3">3 - 普通</option><option :value="4">4 - 高</option><option :value="5">5 - 紧急</option>
            </select>
          </label>
          <label class="field"><span>折叠标签 tag（同类覆盖通知）</span><input v-model.trim="form.tag" maxlength="64" placeholder="如 ci-build（可留空）" /></label>
        </div>
        <div class="field mb12">
          <div class="muted" style="font-size:13px;margin-bottom:6px">目标分组（必选，至少 1 个；仅选中的分组内设备会收到消息）</div>
          <GroupMultiSelect v-model="form.group_ids" :groups="groups" />
        </div>
        <label class="field"><span>正文（纯文本，≤8192 字节，按 UTF-8 计算）</span><textarea v-model="form.body" maxlength="8192" placeholder="支持多行文本（标题或正文至少填一项），客户端安全文本展示"></textarea></label>
        <label class="field"><span>点击跳转链接（仅允许 https://）</span><input v-model.trim="form.click_url" placeholder="https://example.com/build/123" /></label>
        <div class="row">
          <button class="btn primary" type="submit" :disabled="sending">{{ sending ? '发送中…' : '发送到选定分组' }}</button>
          <span class="muted" v-if="lastResult">上次发送：{{ lastResult }}</span>
        </div>
      </form>
    </div>

    <div class="card">
      <h3>
        <span>历史消息</span>
        <div class="row">
          <select v-model.number="groupFilter" style="width:150px" @change="search">
            <option :value="0">全部目标分组</option>
            <option v-for="g in groups" :key="g.id" :value="g.id">{{ g.name }}</option>
          </select>
          <input v-model.trim="tagFilter" placeholder="按 tag 筛选" style="width:160px" @keyup.enter="search" />
          <button class="btn sm" @click="search">筛选</button>
          <button class="btn sm" @click="resetFilter">重置</button>
        </div>
      </h3>
      <div class="table-wrap">
        <table>
          <thead>
            <tr><th>seq</th><th>发送时间</th><th>标题 / 正文摘要</th><th>目标分组</th><th>来源 Key</th><th>tag</th><th>到达</th><th>展示</th><th>点击</th></tr>
          </thead>
          <tbody>
            <tr v-for="m in items" :key="m.seq" class="clickable" @click="openDetail(m.seq)">
              <td class="mono">{{ m.seq }}</td>
              <td class="muted">{{ fmtTime(m.created_at) }}</td>
              <td>
                <div style="font-weight:600">{{ m.title }}</div>
                <div class="muted" style="max-width:360px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap">{{ m.body }}</div>
              </td>
              <td><span v-for="n in (m.group_names || [])" :key="n" class="badge blue" style="margin:0 4px 2px 0">{{ n }}</span></td>
              <td><span class="badge">{{ sourceLabel(m) }}</span></td>
              <td class="mono">{{ m.tag || '—' }}</td>
              <td><span class="badge green">{{ m.arrived_count }}</span></td>
              <td><span class="badge blue">{{ m.displayed_count }}</span></td>
              <td>{{ m.clicked_count }}</td>
            </tr>
            <tr v-if="!items.length"><td colspan="9" class="muted" style="text-align:center;padding:24px">暂无匹配消息</td></tr>
          </tbody>
        </table>
      </div>
      <div class="row mt16" style="justify-content:flex-end">
        <span class="muted">共 {{ total }} 条 · 第 {{ page + 1 }} 页</span>
        <button class="btn sm" :disabled="page === 0" @click="page--; load()">上一页</button>
        <button class="btn sm" :disabled="(page + 1) * pageSize >= total" @click="page++; load()">下一页</button>
      </div>
    </div>

    <!-- 单条消息逐设备投递详情 -->
    <div v-if="detail" class="modal-mask" @click.self="closeDetail">
      <div class="modal" style="max-width:900px">
        <h3>
          <span>#{{ detail.message.seq }} · {{ detail.message.title }}</span>
          <button class="btn sm" @click="closeDetail">关闭</button>
        </h3>
        <div class="curl-box mb12" style="white-space:pre-wrap">{{ detail.message.body }}</div>
        <div class="muted mb12">
          发送于 {{ fmtTime(detail.message.created_at) }} · tag={{ detail.message.tag || '—' }}
          <span v-if="detail.message.click_url"> · 链接：<span class="mono">{{ detail.message.click_url }}</span></span>
        </div>
        <div class="mb12" style="font-size:13px">
          目标分组：<span v-for="n in (detail.target_groups || [])" :key="n" class="badge blue" style="margin-right:6px">{{ n }}</span>
          <span class="muted" style="margin-left:6px">下方仅列出目标分组内的设备（或曾收到该消息的设备）</span>
        </div>
        <div class="table-wrap">
          <table>
            <thead><tr><th>设备</th><th>所属分组</th><th>状态</th><th>通道</th><th>到达时间</th><th>展示时间</th><th>点击</th><th>滑掉</th><th>延迟</th></tr></thead>
            <tbody>
              <tr v-for="d in detail.devices" :key="d.device_id">
                <td>
                  <div>{{ d.name }}</div>
                  <div class="muted" style="font-size:11px">{{ d.online ? '在线' : '离线' }}{{ !d.enabled ? ' · 已禁用' : '' }}</div>
                </td>
                <td><span class="badge">{{ d.group_name || ('分组#' + d.group_id) }}</span></td>
                <td>
                  <span class="badge green" v-if="d.flags & 1">已到达</span>
                  <span class="badge" v-else>未确认</span>
                  <span class="badge blue" v-if="d.flags & 2">已展示</span>
                </td>
                <td><span class="badge" :class="d.via === 1 ? 'green' : ''" v-if="d.via">{{ d.via === 1 ? 'WS 实时' : 'HTTP 补拉' }}</span><span v-else>—</span></td>
                <td class="mono">{{ fmtShortTime(d.arrived_at) }}</td>
                <td class="mono">{{ fmtShortTime(d.displayed_at) }}</td>
                <td>{{ d.clicked_at ? fmtShortTime(d.clicked_at) : '—' }}</td>
                <td>{{ d.dismissed_at ? fmtShortTime(d.dismissed_at) : '—' }}</td>
                <td>{{ d.flags & 1 ? d.latency_ms + ' ms' : '—' }}</td>
              </tr>
              <tr v-if="!detail.devices.length"><td colspan="9" class="muted" style="text-align:center">目标分组内尚未添加接收设备</td></tr>
            </tbody>
          </table>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup>
import { ref, onMounted, onUnmounted } from 'vue'
import { api, toast, fmtTime, fmtShortTime, utf8Bytes } from '../api.js'
import GroupMultiSelect from '../GroupMultiSelect.vue'

const items = ref([])
const groups = ref([])
const groupFilter = ref(0)
const total = ref(0)
const page = ref(0)
const pageSize = 20
const tagFilter = ref('')
const sending = ref(false)
const form = ref({ title: '', body: '', priority: 3, tag: '', click_url: '', group_ids: [] })
const detail = ref(null)
const lastResult = ref('')
let detailSeq = 0
let detailMsgSeq = null
let loadSeq = 0

function sourceLabel(m) {
  return m.api_key_id > 0 ? (m.key_label || '已删除 Key') : '管理后台'
}

async function loadGroups() {
  try {
    const res = await api('/admin/api/groups?page_size=500')
    groups.value = res.items || []
    if (!form.value.group_ids.length && groups.value.length) {
      const def = groups.value.find(g => g.is_default) || groups.value[0]
      form.value.group_ids = [def.id]
    }
  } catch (e) { toast(e.message, 'error') }
}

async function load() {
  const seq = ++loadSeq
  const reqPage = page.value
  const reqTag = tagFilter.value
  const reqGroup = groupFilter.value
  try {
    const res = await api(`/admin/api/messages?limit=${pageSize}&offset=${reqPage * pageSize}&tag=${encodeURIComponent(reqTag)}&group_id=${reqGroup}`)
    if (seq !== loadSeq || reqPage !== page.value || reqTag !== tagFilter.value || reqGroup !== groupFilter.value) return
    items.value = res.items || []
    total.value = res.total || 0
  } catch (e) {
    if (seq === loadSeq) toast(e.message, 'error')
  }
}
function search() { page.value = 0; load() }
function resetFilter() { tagFilter.value = ''; groupFilter.value = 0; search() }

async function send() {
  const titleBytes = utf8Bytes(form.value.title)
  const bodyBytes = utf8Bytes(form.value.body)
  if (titleBytes > 256) { toast(`标题超过 256 字节上限（当前 ${titleBytes} 字节）`, 'error'); return }
  if (bodyBytes > 8192) { toast(`正文超过 8192 字节上限（当前 ${bodyBytes} 字节）`, 'error'); return }
  if (!form.value.title.trim() && !form.value.body.trim()) { toast('标题或正文至少填写一项', 'error'); return }
  if (!form.value.group_ids.length) { toast('请至少选择一个目标分组', 'error'); return }
  sending.value = true
  try {
    const res = await api('/admin/api/test-send', 'POST', { ...form.value, group_ids: form.value.group_ids })
    form.value.body = ''
    lastResult.value = `${(res.target_groups || []).join('、')} · 覆盖启用设备 ${res.target_devices ?? 0} 台（seq=${res.seq}）`
    toast('发送成功 seq=' + res.seq, 'success')
    load()
  } catch (e) { toast(e.message, 'error') } finally { sending.value = false }
}

async function openDetail(seq) {
  detailMsgSeq = seq
  await refreshDetail()
}
async function refreshDetail() {
  const msgSeq = detailMsgSeq
  if (!msgSeq) return
  const seq = ++detailSeq
  try {
    const res = await api('/admin/api/messages/' + msgSeq)
    if (seq === detailSeq && detailMsgSeq === msgSeq) detail.value = res
  } catch (e) {
    if (seq === detailSeq && detailMsgSeq === msgSeq) toast(e.message, 'error')
  }
}
function closeDetail() { detailSeq++; detailMsgSeq = null; detail.value = null }

let timer = null
let detailTimer = null
function onSSE(ev) {
  if (ev.detail?.type === 'device') loadGroups()
  if (ev.detail?.type === 'message') {
    clearTimeout(timer)
    timer = setTimeout(load, 800)
  }
}

onMounted(() => {
  loadGroups()
  load()
  window.addEventListener('push-admin-sse', onSSE)
  detailTimer = setInterval(() => { if (detailMsgSeq) refreshDetail() }, 2000)
})
onUnmounted(() => {
  loadSeq++
  detailSeq++
  clearTimeout(timer)
  clearInterval(detailTimer)
  window.removeEventListener('push-admin-sse', onSSE)
})
</script>
