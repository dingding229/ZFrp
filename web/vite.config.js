import { fileURLToPath } from 'node:url'
import vue from '@vitejs/plugin-vue'
import { defineConfig } from 'vite'

/** 将生产包内的静态相对动态 import("./xxx.js") 包装为可重试调用，绕过浏览器对 404 模块的永久错误缓存。 */
function retryableDynamicImportPlugin() {
  return {
    name: 'zfrp-retryable-dynamic-import',
    enforce: 'post',
    renderChunk(code, chunk, outputOptions) {
      if (outputOptions.format !== 'es') return null
      // 匹配 Vite 产出的静态相对路径 import("./chunk.js")，跳过带变量/注释的 @vite-ignore 兜底导入
      const re = /\bimport\((["'])(\.\/[^"']+\.js)\1\)/g
      if (!re.test(code)) return null
      re.lastIndex = 0
      const updated = code.replace(re, (match, quote, spec) => {
        const quoted = `${quote}${spec}${quote}`
        return `(globalThis.__zfrpRetryImport?globalThis.__zfrpRetryImport(()=>${match},${quoted},import.meta.url):${match})`
      })
      return { code: updated, map: null }
    },
  }
}

export default defineConfig({
  plugins: [vue(), retryableDynamicImportPlugin()],
  resolve: { alias: { '@': fileURLToPath(new URL('./src', import.meta.url)) } },
  server: {
    proxy: { '/api': { target: 'http://127.0.0.1:8080', ws: true } },
  },
})
