import type { RouteRecordRaw } from 'vue-router'

export type NavGroup = 'core' | 'monitor' | 'system'

/** 主布局内的页面，同时用于生成导航菜单。 */
export const pages = [
  { path: '', name: 'overview', component: () => import('@/views/OverviewView.vue'), meta: { title: '总览', group: 'core' as NavGroup } },
  { path: 'frps', name: 'frps', component: () => import('@/views/FrpsView.vue'), meta: { title: '服务端', group: 'core' as NavGroup } },
  { path: 'devices', name: 'devices', component: () => import('@/views/DevicesView.vue'), meta: { title: '设备', group: 'core' as NavGroup } },
  { path: 'tunnels', name: 'tunnels', component: () => import('@/views/TunnelsView.vue'), meta: { title: '隧道', group: 'core' as NavGroup } },
  { path: 'stats', name: 'stats', component: () => import('@/views/StatsView.vue'), meta: { title: '流量', group: 'monitor' as NavGroup } },
  { path: 'logs', name: 'logs', component: () => import('@/views/LogsView.vue'), meta: { title: '日志', group: 'monitor' as NavGroup } },
  { path: 'alerts', name: 'alerts', component: () => import('@/views/AlertsView.vue'), meta: { title: '告警', group: 'monitor' as NavGroup } },
  { path: 'releases', name: 'releases', component: () => import('@/views/ReleasesView.vue'), meta: { title: 'frp 版本', group: 'system' as NavGroup } },
  { path: 'backups', name: 'backups', component: () => import('@/views/BackupsView.vue'), meta: { title: '备份', group: 'system' as NavGroup } },
  { path: 'settings', name: 'settings', component: () => import('@/views/SettingsView.vue'), meta: { title: '设置', group: 'system' as NavGroup } },
] satisfies RouteRecordRaw[]
