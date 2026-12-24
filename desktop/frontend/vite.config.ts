import {defineConfig} from 'vite'
import react from '@vitejs/plugin-react'
import { fileURLToPath } from 'node:url'

export default defineConfig({
  plugins: [react()],
  resolve: {
    alias: { '@shared': fileURLToPath(new URL('../../shared', import.meta.url)) },
    // shared/ has its own node_modules: without this, two Reacts get bundled and hooks crash.
    dedupe: ['react', 'react-dom', 'i18next', 'react-i18next'],
  },
})
