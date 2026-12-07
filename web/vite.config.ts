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

// The UI is three pages: the root, the administration under /admin and the
// renter area under /renter, each of which the server serves as a single-page
// app of its own.
//
// During development, requests to /api, /files and /renter/api are proxied to
// the Sombrero server (which does not send CORS headers). The paths are passed
// through as they are: the server serves the API under /api and the file API
// under /files and strips the prefixes itself, so development and the embedded
// build see the same URLs. Set SOMBRERO_API_URL to point the proxy at a
// non-default address.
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
