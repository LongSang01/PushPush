<template>
  <canvas ref="cv" :width="size" :height="size" class="qr-canvas"></canvas>
</template>

<script setup>
import { ref, watch, onMounted } from 'vue'
import qrcode from 'qrcode-generator'

const props = defineProps({
  text: { type: String, required: true },
  size: { type: Number, default: 240 }
})
const cv = ref(null)

function draw() {
  if (!cv.value || !props.text) return
  try {
    const qr = qrcode(0, 'M')
    qr.addData(props.text)
    qr.make()
    const count = qr.getModuleCount()
    const canvas = cv.value
    const ctx = canvas.getContext('2d')
    const pad = 16
    const cell = (props.size - pad * 2) / count
    ctx.fillStyle = '#ffffff'
    ctx.fillRect(0, 0, props.size, props.size)
    ctx.fillStyle = '#0f172a'
    for (let r = 0; r < count; r++) {
      for (let c = 0; c < count; c++) {
        if (qr.isDark(r, c)) {
          ctx.fillRect(pad + c * cell, pad + r * cell, Math.ceil(cell), Math.ceil(cell))
        }
      }
    }
  } catch (e) {
    console.error('QR 绘制失败', e)
  }
}

onMounted(draw)
watch(() => props.text, draw)
</script>
