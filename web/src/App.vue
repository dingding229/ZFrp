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
import { clearRouteLoadError, routeLoadError } from '@/router/routeLoadState'
import { useThemeStore } from '@/stores/theme'

const theme = useThemeStore()
const router = useRouter()

function retryRootRoute() {
  const target = routeLoadError.value?.targetPath || '/'
  clearRouteLoadError()
  void router.push(target).catch(() => undefined)
}

function reloadRootRoute() {
  const target = routeLoadError.value?.targetPath || '/'
  window.location.assign(target)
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
            @close="clearRouteLoadError"
          >
            <p style="margin: 0 0 12px">{{ routeLoadError.message }}</p>
            <NSpace size="small">
              <NButton size="small" type="primary" @click="retryRootRoute">重试打开</NButton>
              <NButton size="small" secondary @click="reloadRootRoute">刷新页面</NButton>
            </NSpace>
          </NAlert>
        </div>
        <RouterView />
      </NDialogProvider>
    </NMessageProvider>
  </NConfigProvider>
</template>
