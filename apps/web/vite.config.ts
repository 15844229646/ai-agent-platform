import { fileURLToPath, URL } from 'node:url'
import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'

export default defineConfig({
  plugins: [vue()],
  resolve: {
    alias: {
      '@': fileURLToPath(new URL('./src', import.meta.url)),
    },
  },
  server: {
    host: '127.0.0.1',
    port: 5173,
    strictPort: true,
    proxy: {
      // 开发期把 /api 与健康检查代理到 Hub，避免前端处理跨域与环境切换。
      '/api': {
        target: 'http://127.0.0.1:8765',
        changeOrigin: false,
        ws: true,
      },
      '/healthz': 'http://127.0.0.1:8765',
      '/readyz': 'http://127.0.0.1:8765',
    },
  },
  build: {
    outDir: 'dist',
    sourcemap: true,
  },
})
