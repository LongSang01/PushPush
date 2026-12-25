<template>
  <div class="gms-wrap">
    <label v-for="g in groups" :key="g.id" class="gms-item" :class="{ active: selected.has(g.id) }">
      <input type="checkbox" :checked="selected.has(g.id)" @change="toggle(g.id)" />
      <span>{{ g.name }}</span>
      <em v-if="g.is_default" class="gms-tag">默认</em>
    </label>
    <span v-if="!groups.length" class="muted" style="font-size:13px">暂无分组，请先在「设备管理」中创建分组</span>
  </div>
</template>

<script setup>
import { computed } from 'vue'

const props = defineProps({
  groups: { type: Array, default: () => [] },
  modelValue: { type: Array, default: () => [] }
})
const emit = defineEmits(['update:modelValue'])

const selected = computed(() => new Set((props.modelValue || []).map(Number)))

function toggle(id) {
  const cur = Array.isArray(props.modelValue) ? [...props.modelValue] : []
  const idx = cur.indexOf(id)
  if (idx >= 0) cur.splice(idx, 1)
  else cur.push(id)
  emit('update:modelValue', cur)
}
</script>

<style scoped>
.gms-wrap { display: flex; flex-wrap: wrap; gap: 8px; }
.gms-item {
  display: inline-flex; align-items: center; gap: 6px; padding: 6px 12px;
  border: 1px solid var(--border); border-radius: 999px; background: #fff;
  cursor: pointer; font-size: 13px; user-select: none; transition: all .15s;
}
.gms-item input { width: auto; margin: 0; accent-color: var(--primary); }
.gms-item.active { border-color: var(--primary); background: #eff6ff; color: #1d4ed8; font-weight: 600; }
.gms-tag { font-style: normal; font-size: 11px; color: #b45309; background: #fef3c7; border-radius: 4px; padding: 0 4px; }
</style>
