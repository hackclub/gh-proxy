import {defineConfig} from 'vite'

export default defineConfig({
  publicDir: 'frontend/public',
  build: {
    outDir: 'internal/server/assets',
    emptyOutDir: true,
    cssCodeSplit: false,
    rolldownOptions: {
      input: 'frontend/main.tsx',
      output: {
        entryFileNames: 'app.js',
        assetFileNames: 'app.[ext]',
      },
    },
  },
})
