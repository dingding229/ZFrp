<script setup lang="ts">
import {
  Activity,
  Archive,
  Bell,
  Cable,
  Cpu,
  FileText,
  LayoutDashboard,
  LogOut,
  Menu,
  Moon,
  Package,
  RefreshCw,
  Server,
  Settings,
  Sun,
  User,
  Wifi,
  WifiOff,
} from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NDrawer,
  NDrawerContent,
  NDropdown,
  NIcon,
  NLayout,
  NLayoutContent,
  NLayoutHeader,
  NLayoutSider,
  NMenu,
  type LayoutInst,
  type MenuOption,
} from 'naive-ui'
import { computed, h, ref, watch, type Component } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import { useRealtimeStore } from '@/api/realtime'
import { provideSidebarCollapsed, useViewport } from '@/composables/useViewport'
import { pages, type NavGroup } from '@/router/pages'
import { useSessionStore } from '@/stores/session'
import { useThemeStore } from '@/stores/theme'
import { getActiveLeaveGuardMessage } from '@/utils/draftGuard'

const route = useRoute()
const router = useRouter()
const session = useSessionStore()
const theme = useThemeStore()
const realtime = useRealtimeStore()
const { isMobile } = useViewport()

const collapsed = ref(false)
provideSidebarCollapsed(collapsed)
const drawerOpen = ref(false)
const contentRef = ref<LayoutInst | null>(null)

const PAGE_ICONS: Record<string, Component> = {
  overview: LayoutDashboard,
  frps: Server,
  devices: Cpu,
  tunnels: Cable,
  stats: Activity,
  logs: FileText,
  alerts: Bell,
  releases: Package,
  backups: Archive,
  settings: Settings,
}

const GROUP_LABELS: Record<NavGroup, string> = {
  core: '网络与隧道',
  monitor: '监控与审计',
  system: '系统管理',
}

function buildMenuOption(page: (typeof pages)[number]): MenuOption {
  const icon = PAGE_ICONS[page.name]
  return {
    key: page.name,
    label: () =>
      h(
        RouterLink,
        {
          to: { name: page.name },
          onClick: () => {
            drawerOpen.value = false
          },
        },
        () => page.meta.title,
      ),
    icon: icon
      ? () => h(NIcon, { 'aria-hidden': 'true' }, { default: () => h(icon) })
      : undefined,
  }
}

const menuOptions = computed<MenuOption[]>(() => {
  const groups: NavGroup[] = ['core', 'monitor', 'system']
  return groups.map((group) => ({
    type: 'group',
    key: `group:${group}`,
    label: GROUP_LABELS[group],
    children: pages.filter((p) => p.meta.group === group).map(buildMenuOption),
  }))
})

const activeKey = computed(() => (typeof route.name === 'string' ? route.name : 'overview'))

const realtimeLabel = computed(() => {
  switch (realtime.status) {
    case 'connected':
      return '实时已连接'
    case 'connecting':
      return '实时连接中'
    case 'reconnecting':
      return '实时重连中'
    default:
      return '实时未连接'
  }
})

const userMenuOptions = computed(() => [
  {
    key: 'settings',
    label: '系统与安全设置',
    icon: () => h(NIcon, { 'aria-hidden': 'true' }, { default: () => h(Settings) }),
  },
  { type: 'divider', key: 'd1' },
  {
    key: 'logout',
    label: '退出登录',
    icon: () => h(NIcon, { 'aria-hidden': 'true' }, { default: () => h(LogOut) }),
  },
])

async function handleUserAction(key: string) {
  if (key === 'settings') {
    await router.push({ name: 'settings' })
    return
  }
  if (key === 'logout') {
    const guardMsg = getActiveLeaveGuardMessage()
    if (guardMsg && !window.confirm(guardMsg)) {
      return
    }
    await session.logout()
    await router.push({ name: 'login' })
  }
}

watch(
  () => route.fullPath,
  () => {
    drawerOpen.value = false
  },
)

watch(
  () => route.path,
  () => {
    contentRef.value?.scrollTo({ top: 0 })
    const scroller = document.querySelector<HTMLElement>(
      '.app-content > .n-layout-scroll-container',
    )
    if (scroller) scroller.scrollTop = 0
    window.scrollTo(0, 0)
  },
  { flush: 'post' },
)

async function retrySession() {
  await session.load(true)
  if (session.status === 'anonymous') {
    const initialized = await session.checkSetup(true)
    if (initialized === false) {
      await router.replace({ name: 'setup' })
      return
    }
    await router.replace({ name: 'login', query: { redirect: route.fullPath } })
  }
}

watch(
  () => session.status,
  (next) => {
    if (next === 'authenticated') {
      realtime.connect()
    } else {
      realtime.disconnect()
    }
  },
  { immediate: true },
)
</script>

<template>
  <a href="#main-content" class="skip-link">跳到主要内容</a>

  <NLayout has-sider class="app-shell">
    <NLayoutSider
      v-if="!isMobile"
      bordered
      collapse-mode="width"
      :collapsed="collapsed"
      :collapsed-width="64"
      :width="224"
      show-trigger="bar"
      class="app-sider"
      @collapse="collapsed = true"
      @expand="collapsed = false"
    >
      <div class="brand-box" :class="{ 'brand-box-collapsed': collapsed }">
        <RouterLink
          to="/"
          class="brand-link"
          :aria-label="collapsed ? 'ZFrp 管理面板 首页' : undefined"
        >
          <span class="brand-mark" aria-hidden="true">ZF</span>
          <span v-if="!collapsed" class="brand-text">
            <strong>ZFrp</strong>
            <small>管理面板</small>
          </span>
        </RouterLink>
      </div>

      <nav aria-label="主导航">
        <NMenu
          :value="activeKey"
          :collapsed="collapsed"
          :collapsed-width="64"
          :collapsed-icon-size="20"
          :options="menuOptions"
          :indent="20"
        />
      </nav>
    </NLayoutSider>

    <NLayout
      class="app-main-layout"
      content-style="display: flex; flex-direction: column; height: 100%; min-width: 0;"
    >
      <NLayoutHeader bordered class="app-header" role="banner">
        <div class="header-left">
          <NButton
            v-if="isMobile"
            quaternary
            class="touch-target header-icon-btn"
            aria-label="打开导航菜单"
            :aria-expanded="drawerOpen"
            @click="drawerOpen = true"
          >
            <template #icon>
              <NIcon :component="Menu" :size="20" aria-hidden="true" />
            </template>
          </NButton>
          <span class="header-page-title">
            {{ isMobile ? route.meta.title || 'ZFrp' : route.meta.title || '总览' }}
          </span>
        </div>

        <div class="header-right">
          <div
            v-if="session.status === 'authenticated'"
            class="realtime-pill"
            :class="`realtime-pill-${realtime.status}`"
            :title="realtimeLabel"
            :aria-label="realtimeLabel"
            role="status"
          >
            <NIcon
              :component="realtime.status === 'connected' ? Wifi : WifiOff"
              :size="14"
              aria-hidden="true"
            />
            <span v-if="!isMobile" class="realtime-pill-text">{{ realtimeLabel }}</span>
          </div>

          <NButton
            quaternary
            class="touch-target header-icon-btn"
            :aria-label="theme.isDark ? '切换到浅色模式' : '切换到深色模式'"
            :title="theme.isDark ? '切换到浅色模式' : '切换到深色模式'"
            @click="theme.toggle()"
          >
            <template #icon>
              <NIcon :component="theme.isDark ? Sun : Moon" :size="18" aria-hidden="true" />
            </template>
          </NButton>

          <NDropdown
            v-if="session.me"
            trigger="click"
            :options="userMenuOptions"
            @select="handleUserAction"
          >
            <NButton
              quaternary
              class="touch-target user-menu-btn"
              :aria-label="
                isMobile || !session.me.username
                  ? '管理员菜单'
                  : `管理员菜单 ${session.me.username}`
              "
            >
              <template #icon>
                <NIcon :component="User" :size="18" aria-hidden="true" />
              </template>
              <span v-if="!isMobile" class="user-menu-name">{{ session.me.username }}</span>
            </NButton>
          </NDropdown>
        </div>
      </NLayoutHeader>

      <NLayoutContent ref="contentRef" class="app-content">
        <main id="main-content" tabindex="-1" class="app-main">
          <NAlert
            v-if="session.status === 'unavailable'"
            type="warning"
            title="暂时无法验证登录状态"
            class="session-banner"
          >
            <div class="session-banner-body">
              <span>
                {{
                  session.error ||
                  '鉴权接口未就绪或网络不可达，请确认面板服务正常后重试。'
                }}
              </span>
              <NButton
                size="small"
                secondary
                :loading="session.loading"
                @click="retrySession"
              >
                <template #icon>
                  <NIcon :component="RefreshCw" aria-hidden="true" />
                </template>
                重试
              </NButton>
            </div>
          </NAlert>
          <NAlert
            v-if="session.status === 'authenticated' && realtime.status === 'reconnecting'"
            type="warning"
            title="实时连接已断开，正在自动重连"
            class="session-banner"
            role="status"
          >
            断线期间面板状态更新可能存在延迟；网络恢复并重连成功后将自动刷新最新状态。
          </NAlert>
          <RouterView />
        </main>
      </NLayoutContent>
    </NLayout>
  </NLayout>

  <NDrawer
    v-if="isMobile"
    v-model:show="drawerOpen"
    placement="left"
    :width="272"
    aria-label="移动端导航抽屉"
  >
    <NDrawerContent body-content-style="padding: 8px 0;" closable>
      <template #header>
        <div class="drawer-brand">
          <span class="brand-mark" aria-hidden="true">ZF</span>
          <span class="brand-text">
            <strong>ZFrp</strong>
            <small>管理面板</small>
          </span>
        </div>
      </template>

      <nav aria-label="移动端主导航">
        <NMenu
          :value="activeKey"
          :options="menuOptions"
          :indent="20"
        />
      </nav>

      <template v-if="session.me" #footer>
        <div class="drawer-footer">
          <div class="drawer-user">
            <NIcon :component="User" :size="16" aria-hidden="true" />
            <span>{{ session.me.username }}</span>
          </div>
          <NButton
            secondary
            type="error"
            size="small"
            class="touch-target"
            @click="handleUserAction('logout')"
          >
            <template #icon>
              <NIcon :component="LogOut" aria-hidden="true" />
            </template>
            退出
          </NButton>
        </div>
      </template>
    </NDrawerContent>
  </NDrawer>
</template>

<style scoped>
.app-shell {
  height: 100vh;
  height: 100dvh;
}

.app-sider {
  height: 100%;
}

.brand-box {
  height: 56px;
  display: flex;
  align-items: center;
  padding: 0 16px;
  border-bottom: 1px solid var(--zfrp-border);
}

.brand-box-collapsed {
  justify-content: center;
  padding: 0;
}

.brand-link,
.drawer-brand {
  display: inline-flex;
  align-items: center;
  gap: 10px;
  text-decoration: none;
  color: var(--zfrp-text);
}

.brand-mark {
  width: 30px;
  height: 30px;
  border-radius: 6px;
  background-color: var(--zfrp-accent);
  color: #ffffff;
  font-size: 13px;
  font-weight: 700;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  letter-spacing: 0.5px;
  flex-shrink: 0;
}

.brand-text {
  display: flex;
  flex-direction: column;
  line-height: 1.15;
}

.brand-text strong {
  font-size: 15px;
  font-weight: 700;
}

.brand-text small {
  font-size: 11px;
  color: var(--zfrp-text-muted);
}

.app-main-layout {
  height: 100%;
  min-width: 0;
}

.app-header {
  flex-shrink: 0;
  height: 56px;
  padding: 0 16px;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
}

.header-left {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}

.header-page-title {
  font-size: 15px;
  font-weight: 600;
  color: var(--zfrp-text);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.header-right {
  display: flex;
  align-items: center;
  gap: 4px;
  flex-shrink: 0;
}

.header-icon-btn {
  padding: 0 10px;
}

.user-menu-btn {
  padding: 0 10px;
}

.user-menu-name {
  max-width: 120px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.realtime-pill {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 4px 10px;
  border-radius: 999px;
  border: 1px solid var(--zfrp-border);
  font-size: 12px;
  color: var(--zfrp-text-muted);
  margin-right: 4px;
}

.realtime-pill-connected {
  color: var(--zfrp-success);
  border-color: color-mix(in srgb, var(--zfrp-success) 35%, var(--zfrp-border));
}

.realtime-pill-reconnecting,
.realtime-pill-connecting {
  color: var(--zfrp-warning);
  border-color: color-mix(in srgb, var(--zfrp-warning) 35%, var(--zfrp-border));
}

.app-content {
  flex: 1 1 auto;
  min-height: 0;
  min-width: 0;
}

.app-main {
  width: 100%;
  max-width: 1440px;
  margin: 0 auto;
  padding: 20px 24px 32px;
  min-width: 0;
  outline: none;
}

.session-banner {
  margin-bottom: 16px;
}

.session-banner-body {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px 12px;
}

.drawer-footer {
  width: 100%;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.drawer-user {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 14px;
  font-weight: 500;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

@media (max-width: 767px) {
  .app-header {
    padding: 0 8px 0 6px;
  }

  .app-main {
    padding: 14px 12px 24px;
  }

  .realtime-pill {
    padding: 6px;
    margin-right: 0;
  }
}
</style>
