<template>
  <div class="pager" v-if="total > 0">
    <span class="muted">共 {{ total }} 条 · 第 {{ page }} / {{ pages }} 页</span>
    <button type="button" class="btn sm" :disabled="page <= 1" @click="go(page - 1)">上一页</button>
    <button
      v-for="p in pageNums" :key="p" type="button" class="btn sm"
      :class="{ primary: p === page }" @click="go(p)"
    >{{ p }}</button>
    <button type="button" class="btn sm" :disabled="page >= pages" @click="go(page + 1)">下一页</button>
  </div>
</template>

<script setup>
import { computed } from 'vue'

const props = defineProps({
  total: { type: Number, default: 0 },
  page: { type: Number, default: 1 },
  pageSize: { type: Number, default: 20 },
})
const emit = defineEmits(['change'])

const pages = computed(() => Math.max(1, Math.ceil(props.total / (props.pageSize || 20))))
const pageNums = computed(() => {
  const maxP = pages.value
  const cur = Math.min(Math.max(1, props.page), maxP)
  let start = Math.max(1, cur - 2)
  let end = Math.min(maxP, start + 4)
  start = Math.max(1, end - 4)
  const out = []
  for (let i = start; i <= end; i++) out.push(i)
  return out
})

function go(p) {
  const next = Math.min(pages.value, Math.max(1, p))
  if (next !== props.page) emit('change', next)
}
</script>

<style scoped>
.pager { display: flex; align-items: center; justify-content: flex-end; flex-wrap: wrap; gap: 6px; margin-top: 14px; font-size: 12px; }
.pager .muted { margin-right: 6px; font-size: 12px; }
.pager .btn.sm { min-width: 32px; }
</style>
