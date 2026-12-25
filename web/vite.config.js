import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'
import fs from 'node:fs'
import path from 'node:path'
import zlib from 'node:zlib'

// 构建时预压缩静态资源为 .gz，服务端直接输出，运行时零压缩开销
function preGzip() {
  let outDir = ''
  return {
    name: 'pre-gzip',
    configResolved(config) {
      outDir = path.resolve(config.root, config.build.outDir)
    },
    closeBundle() {
      const walk = (dir) => {
        for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
          const full = path.join(dir, entry.name)
          if (entry.isDirectory()) {
            walk(full)
          } else if (/\.(js|css|html|svg|json)$/.test(entry.name)) {
            fs.writeFileSync(full + '.gz', zlib.gzipSync(fs.readFileSync(full), { level: 9 }))
          }
        }
      }
      walk(outDir)
    }
  }
}

export default defineConfig({
  base: './',
  plugins: [vue(), preGzip()],
  build: {
    outDir: '../server/web/dist',
    emptyOutDir: true,
    assetsDir: 'assets',
    sourcemap: false,
    target: 'es2020'
  },
  server: {
    proxy: {
      '/admin/api': 'http://127.0.0.1:8080'
    }
  }
})
