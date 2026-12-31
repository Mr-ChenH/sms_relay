import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'

const devHost = process.env.VITE_HOST || '127.0.0.1'

export default defineConfig({
  plugins: [vue()],
  cacheDir: 'node_modules/.vite',
  server: {
    host: devHost,
    port: 5173,
    proxy: {
      '/api': {
        target: 'http://127.0.0.1:8080',
        changeOrigin: true,
        ws: true
      }
    }
  },
  preview: {
    host: devHost
  },
  build: {
    target: ['es2019', 'chrome79', 'edge80', 'firefox78', 'safari13'],
    rollupOptions: {
      output: {
        manualChunks(id) {
          const normalized = id.replace(/\\/g, '/')
          if (normalized.includes('/node_modules/vue/') || normalized.includes('/node_modules/@vue/')) {
            return 'vue'
          }
        }
      }
    }
  }
})
