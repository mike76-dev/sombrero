import { writeFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

// Vite empties dist before every build, which would take the placeholder with
// it. The placeholder is what keeps the directory in git, so that the Go embed
// of dist still compiles in a clone where the UI has never been built. Put it
// back once the build is done.
const keepPlaceholder = {
  name: 'sombrero-keep-placeholder',
  closeBundle() {
    writeFileSync(fileURLToPath(new URL('./dist/.gitkeep', import.meta.url)), '')
  },
}

// The UI is three single-page apps, the root, /admin and /renter, each served by the server;
// in development the API paths are proxied unchanged to it, at SOMBRERO_API_URL where set.
export default defineConfig({
  plugins: [react(), keepPlaceholder],
  build: {
    rollupOptions: {
      input: {
        root: fileURLToPath(new URL('./index.html', import.meta.url)),
        admin: fileURLToPath(new URL('./admin/index.html', import.meta.url)),
        renter: fileURLToPath(new URL('./renter/index.html', import.meta.url)),
      },
    },
  },
  server: {
    proxy: {
      '/api': {
        target: process.env.SOMBRERO_API_URL || 'http://localhost:9999',
        changeOrigin: true,
      },
      '/files': {
        target: process.env.SOMBRERO_API_URL || 'http://localhost:9999',
        changeOrigin: true,
      },
      '/renter/api': {
        target: process.env.SOMBRERO_API_URL || 'http://localhost:9999',
        changeOrigin: true,
      },
    },
  },
})
