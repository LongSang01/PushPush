<template>
  <div>
    <!-- 设备分组管理 -->
    <div class="card">
      <h3>
        <span>设备分组 <span class="muted" style="font-size:12px;font-weight:400">（新配对设备默认进入「{{ defaultGroup?.name || '默认分组' }}」）</span></span>
      </h3>
      <form class="row mb12" style="align-items:flex-start" @submit.prevent="createGroup">
        <input v-model.trim="newGroupName" placeholder="新分组名称（1~32 字符）" maxlength="32" style="max-width:280px" />
        <button class="btn primary" type="submit">+ 新建分组</button>
      </form>
      <div class="group-list">
        <div v-for="g in groups" :key="g.id" class="group-chip" :class="{ active: groupFilter === g.id }" @click="filterByGroup(g.id)">
          <div class="group-chip-head">
            <strong>{{ g.name }}</strong>
            <span v-if="g.is_default" class="badge amber">默认</span>
          </div>
          <div class="muted" style="font-size:12px;margin:4px 0 8px">设备 {{ g.device_count }} · 在线 {{ g.online_count }} · 关联 Key {{ g.key_count }}</div>
          <div class="actions" @click.stop>
            <button class="btn sm" @click="openGroupRename(g)">重命名</button>
            <button v-if="!g.is_default" class="btn sm danger" @click="openGroupDelete(g)">删除</button>
          </div>
        </div>
      </div>
    </div>

    <div class="card">
      <h3>
        <span>接收设备（Android App，共 {{ total }} 台）</span>
        <button class="btn primary" @click="openPairing">+ 添加设备（扫码配对）</button>
      </h3>
      <div class="row mb12" style="justify-content:space-between">
        <div class="muted">积压数 = 当前设备所属分组内尚未确认的消息数，积压为 0 说明设备已收齐本组全部消息。</div>
        <div class="row">
          <span class="muted">按分组筛选：</span>
          <select v-model.number="groupFilter" style="width:170px" @change="search">
            <option :value="0">全部分组</option>
            <option v-for="g in groups" :key="g.id" :value="g.id">{{ g.name }}</option>
          </select>
        </div>
      </div>
      <div class="table-wrap">
        <table>
          <thead><tr><th>设备名称</th><th>所属分组</th><th>在线状态</th><th>已确认游标</th><th>待同步积压</th><th>启用状态</th><th>最近活跃</th><th>操作</th></tr></thead>
          <tbody>
            <tr v-for="d in items" :key="d.id">
              <td style="font-weight:600">{{ d.name }}</td>
              <td>
                <select :value="d.group_id" style="min-width:130px;width:auto;padding:5px 8px" @change="changeGroup(d, Number($event.target.value))">
                  <option v-for="g in groups" :key="g.id" :value="g.id">{{ g.name }}</option>
                  <option v-if="!groups.some(g => g.id === d.group_id)" :value="d.group_id">{{ d.group_name || ('分组#' + d.group_id) }}</option>
                </select>
              </td>
              <td><span class="badge" :class="d.online ? 'green' : ''">{{ d.online ? '● 在线' : '○ 离线' }}</span></td>
              <td class="mono">{{ d.last_ack_seq }}</td>
              <td><span class="badge" :class="d.backlog > 0 ? 'amber' : 'green'">{{ d.backlog }}</span></td>
              <td><span class="badge" :class="d.enabled ? 'blue' : 'red'">{{ d.enabled ? '启用' : '禁用' }}</span></td>
              <td class="muted">{{ d.last_seen_at ? fmtTime(d.last_seen_at) : '—' }}</td>
              <td style="white-space:nowrap;min-width:200px">
                <div class="actions" style="flex-wrap:nowrap">
                  <button class="btn sm" @click="renameDevice(d)">改名</button>
                  <button class="btn sm" @click="toggleDevice(d)">{{ d.enabled ? '禁用' : '启用' }}</button>
                  <button class="btn sm danger" @click="removeDevice(d)">解绑</button>
                </div>
              </td>
            </tr>
            <tr v-if="!items.length"><td colspan="8" class="muted" style="text-align:center;padding:24px">该筛选条件下还没有设备，点击右上角“添加设备”生成配对二维码</td></tr>
          </tbody>
        </table>
      </div>
      <Pager :total="total" :page="page" :page-size="20" @change="onPageChange" />
    </div>

    <!-- 配对弹窗 -->
    <div v-if="pair" class="modal-mask" @click.self="closePair">
      <div class="modal" style="max-width:520px">
        <h3>用手机 App 扫码配对</h3>
        <div class="row" style="justify-content:center;flex-direction:column">
          <QrCanvas :text="pair.qr_payload" :size="260" />
          <div class="mt16 muted" style="font-size:13px">请在 App 内点击「扫码配对」，或手动输入配对码</div>
          <div class="token-box" style="text-align:center;font-size:16px;margin:12px 0">{{ pair.code }}</div>
          <div class="mono muted">服务器地址：{{ pair.server }}</div>
          <div class="mt8 muted" style="font-size:12px">配对成功后将自动加入默认分组「{{ defaultGroup?.name || '默认分组' }}」，可在上方修改所属分组</div>
          <div class="mt8 badge amber">剩余有效时间：{{ countdown }} 秒（一次性使用）</div>
          <div class="actions mt16">
            <button class="btn" @click="copyText(pair.server)">复制服务器地址</button>
            <button class="btn" @click="copyText(pair.code)">复制配对码</button>
            <button class="btn sm" @click="closePair">关闭</button>
          </div>
        </div>
      </div>
    </div>

    <!-- 改名/改组弹窗 -->
    <div v-if="edit" class="modal-mask" @click.self="edit = null">
      <div class="modal" style="max-width:420px">
        <h3>修改设备信息</h3>
        <label class="field"><span>设备名称</span><input v-model.trim="edit.name" maxlength="128" placeholder="1~128 字节" /></label>
        <label class="field"><span>所属分组</span>
          <select v-model.number="edit.group_id">
            <option v-for="g in groups" :key="g.id" :value="g.id">{{ g.name }}</option>
          </select>
        </label>
        <div class="actions mt16" style="justify-content:flex-end">
          <button class="btn" @click="edit = null">取消</button>
          <button class="btn primary" @click="saveName">保存</button>
        </div>
      </div>
    </div>

    <!-- 分组重命名弹窗 -->
    <div v-if="groupRename" class="modal-mask" @click.self="groupRename = null">
      <div class="modal" style="max-width:400px">
        <h3>重命名分组</h3>
        <label class="field"><span>分组名称</span><input v-model.trim="groupRename.name" maxlength="32" @keyup.enter="saveGroupRename" /></label>
        <div class="actions mt16" style="justify-content:flex-end">
          <button class="btn" @click="groupRename = null">取消</button>
          <button class="btn primary" @click="saveGroupRename">保存</button>
        </div>
      </div>
    </div>

    <!-- 删除分组弹窗 -->
    <div v-if="groupDelete" class="modal-mask" @click.self="groupDelete = null">
      <div class="modal" style="max-width:440px">
        <h3>删除分组「{{ groupDelete.name }}」</h3>
        <div class="alert">组内 {{ groupDelete.device_count }} 台设备将迁移到所选分组。若某个 Key 仅绑定了此分组，需先为该 Key 添加其它分组才能删除。</div>
        <label class="field"><span>组内设备迁移至</span>
          <select v-model.number="groupDelete.move_to_group_id">
            <option v-for="g in groups.filter(x => x.id !== groupDelete.id)" :key="g.id" :value="g.id">{{ g.name }}</option>
          </select>
        </label>
        <div class="actions mt16" style="justify-content:flex-end">
          <button class="btn" @click="groupDelete = null">取消</button>
          <button class="btn primary" @click="confirmDeleteGroup">确认删除并迁移</button>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup>
import { ref, computed, onMounted, onUnmounted } from 'vue'
import { api, toast, fmtTime, copyText, utf8Bytes } from '../api.js'
import QrCanvas from '../QrCanvas.vue'
import Pager from '../Pager.vue'

const items = ref([])
const total = ref(0)
const page = ref(1)
const groups = ref([])
const groupFilter = ref(0)
const newGroupName = ref('')
const groupRename = ref(null)
const groupDelete = ref(null)
const pair = ref(null)
const countdown = ref(0)
const edit = ref(null)
let timer = null

const defaultGroup = computed(() => groups.value.find(g => g.is_default) || groups.value[0])

let loadSeq = 0
async function loadGroups() {
  try {
    const res = await api('/admin/api/groups?page_size=500')
    groups.value = res.items || []
  } catch (e) { toast(e.message, 'error') }
}
async function load() {
  const seq = ++loadSeq
  const reqPage = page.value
  const reqGroup = groupFilter.value
  try {
    const params = new URLSearchParams({ page: String(reqPage), page_size: '20' })
    if (reqGroup > 0) params.set('group_id', String(reqGroup))
    const res = await api('/admin/api/devices?' + params.toString())
    if (seq !== loadSeq || reqPage !== page.value || reqGroup !== groupFilter.value) return
    const list = res.items || []
    const t = res.total || 0
    total.value = t
    if (!list.length && reqPage > 1) {
      page.value = Math.max(1, Math.ceil(t / 20))
      return load()
    }
    items.value = list
  } catch (e) { if (seq === loadSeq) toast(e.message, 'error') }
}
function onPageChange(p) { page.value = p; load() }
function search() { page.value = 1; load() }
function reloadAll() { loadGroups(); load() }
function filterByGroup(id) {
  groupFilter.value = groupFilter.value === id ? 0 : id
  search()
}

async function createGroup() {
  const name = newGroupName.value.trim()
  if (!name) { toast('请输入分组名称', 'error'); return }
  try {
    await api('/admin/api/groups', 'POST', { name })
    newGroupName.value = ''
    toast('分组已创建', 'success')
    loadGroups()
  } catch (e) { toast(e.message, 'error') }
}
function openGroupRename(g) {
  groupRename.value = { id: g.id, name: g.name }
}
async function saveGroupRename() {
  if (!groupRename.value || !groupRename.value.name.trim()) return
  try {
    await api(`/admin/api/groups/${groupRename.value.id}/update`, 'POST', { name: groupRename.value.name.trim() })
    groupRename.value = null
    toast('分组已重命名', 'success')
    reloadAll()
  } catch (e) { toast(e.message, 'error') }
}
function openGroupDelete(g) {
  groupDelete.value = { id: g.id, name: g.name, device_count: g.device_count, move_to_group_id: defaultGroup.value?.id || 0 }
}
async function confirmDeleteGroup() {
  if (!groupDelete.value) return
  try {
    await api(`/admin/api/groups/${groupDelete.value.id}/delete`, 'POST', { move_to_group_id: groupDelete.value.move_to_group_id })
    if (groupFilter.value === groupDelete.value.id) groupFilter.value = 0
    groupDelete.value = null
    toast('分组已删除，设备已迁移', 'success')
    reloadAll()
  } catch (e) { toast(e.message, 'error') }
}

async function openPairing() {
  try {
    pair.value = await api('/admin/api/devices/pairing', 'POST', {})
    countdown.value = pair.value.expires_in
    clearInterval(timer)
    timer = setInterval(() => {
      countdown.value--
      if (countdown.value <= 0) closePair()
    }, 1000)
  } catch (e) { toast(e.message, 'error') }
}
function closePair() {
  pair.value = null
  clearInterval(timer)
}

function renameDevice(d) {
  edit.value = { id: d.id, name: d.name, enabled: d.enabled, group_id: d.group_id }
}
async function saveName() {
  if (!edit.value) return
  const name = (edit.value.name || '').trim()
  if (!name) { toast('设备名称不能为空', 'error'); return }
  const bytes = utf8Bytes(name)
  if (bytes > 128) { toast(`设备名称不能超过 128 字节（当前 ${bytes} 字节）`, 'error'); return }
  try {
    await api(`/admin/api/devices/${edit.value.id}/update`, 'POST', { name, enabled: edit.value.enabled, group_id: edit.value.group_id })
    edit.value = null
    reloadAll()
  } catch (e) { toast(e.message, 'error') }
}
async function changeGroup(d, newGroupId) {
  if (!newGroupId || newGroupId === d.group_id) return
  try {
    await api(`/admin/api/devices/${d.id}/update`, 'POST', { name: d.name, enabled: d.enabled, group_id: newGroupId })
    toast(`已将「${d.name}」移至新分组`, 'success')
    reloadAll()
  } catch (e) {
    toast(e.message, 'error')
    load()
  }
}
async function toggleDevice(d) {
  try {
    await api(`/admin/api/devices/${d.id}/update`, 'POST', { name: d.name, enabled: !d.enabled, group_id: d.group_id })
    reloadAll()
  } catch (e) { toast(e.message, 'error') }
}
async function removeDevice(d) {
  if (!window.confirm(`确定解绑设备「${d.name}」？该手机的设备凭证将立即失效并断开连接。`)) return
  try {
    await api(`/admin/api/devices/${d.id}/delete`, 'POST', {})
    reloadAll()
  } catch (e) { toast(e.message, 'error') }
}

function onSSE(ev) {
  if (ev.detail?.type === 'device') reloadAll()
}

onMounted(() => {
  reloadAll()
  window.addEventListener('push-admin-sse', onSSE)
})
onUnmounted(() => {
  loadSeq++
  clearInterval(timer)
  window.removeEventListener('push-admin-sse', onSSE)
})
</script>

<style scoped>
.group-list { display: flex; flex-wrap: wrap; gap: 12px; }
.group-chip { border: 1px solid var(--border); border-radius: 10px; padding: 10px 14px; min-width: 210px; cursor: pointer; transition: border-color .15s; }
.group-chip:hover, .group-chip.active { border-color: var(--primary); background: #f8fbff; }
.group-chip-head { display: flex; align-items: center; gap: 8px; }
</style>
