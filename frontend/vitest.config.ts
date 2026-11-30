import { defineConfig } from 'vitest/config'
import react from '@vitejs/plugin-react'

// vitest 配置与 vite.config.ts 分开：测试环境是 jsdom（不是 WebView2），
// 且不需要 Wails 的 bindings 插件——测试只覆盖纯前端逻辑与组件，
// 不加载 Go 绑定（绑定对象只在 Wails 运行时存在）。
export default defineConfig({
  plugins: [react()],
  test: {
    environment: 'jsdom',
    globals: true,
    setupFiles: ['./src/test/setup.ts'],
    include: ['src/**/*.test.{ts,tsx}'],
    // 组件测试彼此隔离，避免 jsdom 全局状态（document/window）串味。
    restoreMocks: true,
    css: false,
  },
})
