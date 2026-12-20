import path from 'node:path';
import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';

export default defineConfig({
  plugins: [react()],
  resolve: {
    alias: {
      '@': path.resolve(__dirname, './src'),
    },
  },
  server: {
    port: 5173,
    allowedHosts: true,
    proxy: {
      '/api': {
        target: process.env.VITE_DAEMON_URL || 'http://127.0.0.1:18080',
        changeOrigin: true,
        ws: true,
      },
    },
  },
  build: {
    // The Go binary embeds this directory via //go:embed assets.
    outDir: '../internal/gui/assets',
    emptyOutDir: true,
    rollupOptions: {
      output: {
        // Keep stable entry names: internal/gui/server_test.go checks these paths.
        entryFileNames: 'app.js',
        chunkFileNames: 'assets/[name]-[hash].js',
        assetFileNames: (assetInfo) => {
          if (assetInfo.name && assetInfo.name.endsWith('.css')) return 'app.css';
          return 'assets/[name]-[hash][extname]';
        },
        manualChunks(id) {
          if (id.includes('/src/pages/workers') || id.includes('/src/pages/settings') || id.includes('/src/pages/images') || id.includes('/src/pages/network')) {
            return 'app-pages-ops';
          }
          if (id.includes('/src/pages/')) return 'app-pages-core';
          if (!id.includes('node_modules')) return undefined;
          if (id.includes('@xterm/')) return 'vendor-xterm';
          if (id.includes('@phosphor-icons/') || id.includes('lucide-react')) return 'vendor-icons';
          if (id.includes('@radix-ui/') || id.includes('radix-ui')) return 'vendor-radix';
          if (id.includes('react-dom') || id.includes('/react/') || id.includes('/scheduler/')) return 'vendor-react';
          return undefined;
        },
      },
    },
  },
});
