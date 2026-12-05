import { writeFileSync } from 'node:fs';
import { resolve } from 'node:path';
import react from '@vitejs/plugin-react';
import { defineConfig } from 'vite';

const root = import.meta.dirname;
const outDir = resolve(root, '../internal/web/dist');
const api = process.env.WE_DEV_API ?? 'http://localhost:8480';

const keepPlaceholder = {
  name: 'keep-embed-placeholder',
  closeBundle() {
    writeFileSync(resolve(outDir, '.gitkeep'), 'placeholder so that go:embed has a file before the web application is built\n');
  },
};

export default defineConfig({
  plugins: [react(), keepPlaceholder],
  resolve: { alias: { '@wrongendpoint/sdk': resolve(root, '../sdk/typescript/src/index.ts') } },
  build: { outDir, emptyOutDir: true, sourcemap: false, chunkSizeWarningLimit: 900 },
  server: {
    port: 5273,
    proxy: {
      '/api': { target: api, changeOrigin: false },
      '/in': { target: api },
      '/mock': { target: api },
      '/demo': { target: api },
    },
  },
});
