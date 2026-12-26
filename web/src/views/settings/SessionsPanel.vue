<script setup lang="ts">
import { LogOut, RefreshCw, ShieldCheck } from 'lucide-vue-next'
import { NButton, NIcon, useMessage, type DataTableColumns } from 'naive-ui'
import { computed, h, onMounted, ref } from 'vue'
import { api, unwrap, type Schemas } from '@/api/client'
import { ConfirmDialog, ErrorAlert, ResponsiveTable, StatusBadge } from '@/components'
import { useConfirm } from '@/composables/useConfirm'
import { formatDateTime, formatRelativeTime } from '@/utils/format'

type SessionItem = Schemas['Session']

const message = useMessage()
const confirm = useConfirm()

const loading = ref(false)
const revokingId = ref<string | null>(null)
const revokingAll = ref(false)
const showRevokeAll = ref(false)
const revokeAllError = ref<unknown>(null)
const error = ref<unknown>(null)
const sessions = ref<SessionItem[]>([])

const hasOtherSessions = computed(() => sessions.value.some((s) => !s.current))

async function fetchSessions() {
  loading.value = true
  error.value = null
  try {
    const res = await unwrap(api.GET('/auth/sessions'))
    sessions.value = res.items
  } catch (err) {
    error.value = err
  } finally {
    loading.value = false
  }
}

async function revokeOne(item: SessionItem) {
  const ok = await confirm({
    title: '退出指定会话',
    content: `确认强制下线来自 ${item.ip} 的登录会话？`,
    confirmText: '下线',
    danger: true,
  })
  if (!ok) return

  revokingId.value = item.id
  try {
    await unwrap(api.DELETE('/auth/sessions/{id}', { params: { path: { id: item.id } } }))
    sessions.value = sessions.value.filter((s) => s.id !== item.id)
    message.success('已下线该会话')
  } catch (err) {
    error.value = err
  } finally {
    revokingId.value = null
  }
}

function openRevokeAllDialog() {
  revokeAllError.value = null
  showRevokeAll.value = true
}

async function revokeAllOthers() {
  revokingAll.value = true
  revokeAllError.value = null
  try {
    await unwrap(api.DELETE('/auth/sessions'))
    sessions.value = sessions.value.filter((s) => s.current)
    showRevokeAll.value = false
    message.success('已退出其他所有会话')
  } catch (err) {
    revokeAllError.value = err
  } finally {
    revokingAll.value = false
  }
}

const columns: DataTableColumns<SessionItem> = [
  {
    title: '状态',
    key: 'current',
    width: 110,
    render: (row) =>
      row.current
        ? h(StatusBadge, { type: 'success', label: '当前会话', icon: ShieldCheck })
        : h('span', { class: 'muted-text' }, '其他会话'),
  },
  {
    title: '来源 IP',
    key: 'ip',
    width: 150,
    render: (row) => h('span', { class: 'mono' }, row.ip || '—'),
  },
  {
    title: '客户端',
    key: 'user_agent',
    ellipsis: { tooltip: true },
    render: (row) => row.user_agent || '—',
  },
  {
    title: '最近活跃',
    key: 'last_seen_at',
    width: 180,
    render: (row) => formatRelativeTime(row.last_seen_at),
  },
  {
    title: '过期时间',
    key: 'expires_at',
    width: 180,
    render: (row) => formatDateTime(row.expires_at),
  },
  {
    title: '操作',
    key: 'actions',
    width: 96,
    render: (row) =>
      row.current
        ? '—'
        : h(
            NButton,
            {
              size: 'small',
              type: 'error',
              quaternary: true,
              loading: revokingId.value === row.id,
              onClick: () => revokeOne(row),
            },
            { default: () => '下线' },
          ),
  },
]

onMounted(() => {
  void fetchSessions()
})

defineExpose({ refresh: fetchSessions })
</script>

<template>
  <div class="sessions-panel">
    <ErrorAlert :error="error" retryable @retry="fetchSessions" />

    <ResponsiveTable
      :columns="columns"
      :data="sessions"
      :row-key="(row) => row.id"
      :loading="loading"
      :scroll-x="780"
      empty-title="暂无活跃会话"
    >
      <template #toolbar>
        <span class="sessions-summary">共 {{ sessions.length }} 个有效登录会话</span>
        <div class="sessions-toolbar-actions">
          <NButton size="small" :loading="loading" @click="fetchSessions">
            <template #icon>
              <NIcon :component="RefreshCw" aria-hidden="true" />
            </template>
            刷新
          </NButton>
          <NButton
            size="small"
            type="error"
            secondary
            :disabled="!hasOtherSessions || loading"
            @click="openRevokeAllDialog"
          >
            <template #icon>
              <NIcon :component="LogOut" aria-hidden="true" />
            </template>
            退出其他所有会话
          </NButton>
        </div>
      </template>

      <template #card="{ item }">
        <div class="session-card-body">
          <div class="session-card-top">
            <span class="mono session-ip">{{ item.ip || '—' }}</span>
            <StatusBadge
              v-if="item.current"
              type="success"
              label="当前会话"
              :icon="ShieldCheck"
            />
          </div>
          <p class="session-ua">{{ item.user_agent || '未知客户端' }}</p>
          <div class="session-meta">
            <span>活跃：{{ formatRelativeTime(item.last_seen_at) }}</span>
            <span>过期：{{ formatDateTime(item.expires_at) }}</span>
          </div>
        </div>
      </template>

      <template #card-actions="{ item }">
        <NButton
          v-if="!item.current"
          size="small"
          type="error"
          secondary
          :loading="revokingId === item.id"
          @click="revokeOne(item)"
        >
          下线此会话
        </NButton>
      </template>
    </ResponsiveTable>

    <ConfirmDialog
      v-model:show="showRevokeAll"
      title="退出其他所有会话"
      description="除当前正在使用的浏览器外，其他所有设备上的登录会话都将立即失效。"
      confirm-text="全部下线"
      danger
      :loading="revokingAll"
      :error="revokeAllError"
      @confirm="revokeAllOthers"
    />
  </div>
</template>

<style scoped>
.sessions-panel {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.sessions-summary {
  font-size: 13px;
  color: var(--zfrp-text-muted);
}

.sessions-toolbar-actions {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.session-card-body {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.session-card-top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.session-ip {
  font-size: 14px;
  font-weight: 600;
}

.session-ua {
  margin: 0;
  font-size: 12px;
  color: var(--zfrp-text-muted);
  overflow-wrap: anywhere;
}

.session-meta {
  display: flex;
  flex-direction: column;
  gap: 2px;
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.muted-text {
  color: var(--zfrp-text-muted);
  font-size: 13px;
}
</style>
