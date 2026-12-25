import { reactive } from 'vue'

export const state = reactive({
  csrf: '',
  username: '',
  toasts: []
})

let unauthorizedHandler = null
export function setUnauthorizedHandler(fn) {
  unauthorizedHandler = fn
}

export function toast(msg, type = 'info') {
  const id = Date.now() + Math.random()
  state.toasts.push({ id, msg, type })
  setTimeout(() => {
    const idx = state.toasts.findIndex(t => t.id === id)
    if (idx >= 0) state.toasts.splice(idx, 1)
  }, 3500)
}

// 自动推导挂载子路径（如 /push/admin/ -> /push），根路径部署时返回 ''
export function subPathPrefix() {
  const p = window.location.pathname || '/'
  const m = p.match(/^(.*)\/admin(?:\/|$)/)
  return m && m[1] ? m[1] : ''
}

export function apiUrl(path) {
  if (path.startsWith('/admin')) return subPathPrefix() + path
  return path
}

export function publicBaseUrl() {
  return window.location.origin + subPathPrefix()
}

const textEncoder = new TextEncoder()
export function utf8Bytes(str) {
  return textEncoder.encode(str || '').length
}

export function passwordByteLengthError(password) {
  const n = utf8Bytes(password)
  return n < 12 || n > 128 ? `密码长度需为 12~128 字节（当前 ${n} 字节）` : ''
}

export async function api(path, method = 'GET', body = null) {
  const headers = {}
  if (body !== null) headers['Content-Type'] = 'application/json'
  if (method !== 'GET' && path.startsWith('/admin/api/') && state.csrf) {
    headers['X-CSRF-Token'] = state.csrf
  }
  const resp = await fetch(apiUrl(path), {
    method,
    headers,
    credentials: 'same-origin',
    body: body !== null ? JSON.stringify(body) : undefined
  })
  let data = {}
  try { data = await resp.json() } catch (_) {}
  if (!resp.ok) {
    if (resp.status === 401 && unauthorizedHandler && !path.includes('/login') && !path.includes('/setup')) {
      unauthorizedHandler()
    }
    const msg = data?.error?.message || `请求失败 (HTTP ${resp.status})`
    const err = new Error(msg)
    err.status = resp.status
    err.code = data?.error?.code
    throw err
  }
  return data
}

export function fmtTime(ms) {
  if (!ms) return '—'
  const d = new Date(ms)
  return d.toLocaleString('zh-CN', { hour12: false })
}

export function fmtShortTime(ms) {
  if (!ms) return '—'
  const d = new Date(ms)
  return d.toLocaleTimeString('zh-CN', { hour12: false }) + '.' + String(d.getMilliseconds()).padStart(3, '0')
}

export async function copyText(text) {
  try {
    await navigator.clipboard.writeText(text)
    toast('已复制到剪贴板', 'success')
  } catch (_) {
    toast('复制失败，请手动选中复制', 'error')
  }
}
