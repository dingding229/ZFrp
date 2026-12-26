<script setup lang="ts">
import {
  dateZhCN,
  NAlert,
  NButton,
  NConfigProvider,
  NGlobalStyle,
  NMessageProvider,
  NDialogProvider,
  NSpace,
  zhCN,
} from 'naive-ui'
import { useRouter } from 'vue-router'
import {
  clearRouteLoadError,
  hideRouteLoadError,
  markRouteRetryAttempt,
  routeLoadError,
} from '@/router/routeLoadState'
import { useThemeStore } from '@/stores/theme'
import { sanitizeRedirect } from '@/utils/redirect'

const theme = useThemeStore()
const router = useRouter()

function retryRootRoute() {
  const current = routeLoadError.value
  if (!current || current.retryExhausted) return
  const safeTarget = sanitizeRedirect(current.targetPath)
  markRouteRetryAttempt(safeTarget)
  hideRouteLoadError()
  void router.push(safeTarget).catch(() => undefined)
}

function reloadRootRoute() {
  const safeTarget = sanitizeRedirect(routeLoadError.value?.targetPath)
  window.location.assign(safeTarget)
}
</script>

<template>
  <NConfigProvider
    :locale="zhCN"
    :date-locale="dateZhCN"
    :theme="theme.naiveTheme"
    :theme-overrides="theme.themeOverrides"
  >
    <NGlobalStyle />
    <NMessageProvider>
      <NDialogProvider>
        <div
          v-if="routeLoadError"
          style="
            position: fixed;
            top: 16px;
            left: 50%;
            transform: translateX(-50%);
            z-index: 3500;
            width: min(640px, calc(100vw - 24px));
            box-shadow: 0 10px 30px rgba(15, 23, 42, 0.22);
          "
        >
          <NAlert
            type="error"
            title="页面打开失败"
            closable
            @close="clearRouteLoadError()"
          >
            <p style="margin: 0 0 12px">{{ routeLoadError.message }}</p>
            <NSpace size="small">
              <NButton
                v-if="!routeLoadError.retryExhausted"
                size="small"
                type="primary"
                @click="retryRootRoute"
              >
                重试打开
              </NButton>
              <NButton
                size="small"
                :type="routeLoadError.retryExhausted ? 'primary' : 'default'"
                :secondary="!routeLoadError.retryExhausted"
                @click="reloadRootRoute"
              >
                刷新页面
              </NButton>
            </NSpace>
          </NAlert>
        </div>
        <RouterView />
      </NDialogProvider>
    </NMessageProvider>
  </NConfigProvider>
</template>
