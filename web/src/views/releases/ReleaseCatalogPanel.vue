<script setup lang="ts">
import { ArrowUpDown, ExternalLink, RefreshCw } from 'lucide-vue-next'
import { NAlert, NButton, NIcon, NSpace, NTag, useMessage, type DataTableColumns } from 'naive-ui'
import { computed, h, ref } from 'vue'
import { api, unwrap, type Schemas } from '@/api/client'
import { ErrorAlert, ResponsiveTable } from '@/components'
import { formatDateTime } from '@/utils/format'
import {
  CACHE_STATUS_META,
  RELEASE_ERROR_REASON_TEXT,
  SUPPORT_META,
  describeReleaseSupportHint,
  findBaselineVersion,
  safeExternalUrl,
  type FrpReleaseListPayload,
  type ReleaseCacheStatus,
  type ReleaseErrorReason,
} from './releaseMeta'

type FrpRelease = Schemas['FrpRelease']

const props = defineProps<{
  releases: FrpRelease[]
  cacheStatus: ReleaseCacheStatus | null
  lastSuccessAt: string | null
  errorReason: ReleaseErrorReason
  loading: boolean
  error: unknown
}>()

const emit = defineEmits<{
  refreshList: []
  updatedCatalog: [payload: FrpReleaseListPayload]
  selectRelease: [release: FrpRelease]
}>()

const message = useMessage()
const refreshingUpstream = ref(false)
const upstreamError = ref<unknown>(null)
const refreshWarning = ref<string | null>(null)

const baselineVersion = computed(() => findBaselineVersion(props.releases))

const statusAlertType = computed<'success' | 'warning' | 'info' | 'error'>(() => {
  if (props.errorReason === 'checksum_changed') return 'error'
  if (props.errorReason || props.cacheStatus === 'stale' || props.cacheStatus === 'empty') {
    return 'warning'
  }
  return 'info'
})

const reasonText = computed(() =>
  props.errorReason ? RELEASE_ERROR_REASON_TEXT[props.errorReason] : null,
)

async function refreshFromUpstream() {
  refreshingUpstream.value = true
  upstreamError.value = null
  refreshWarning.value = null
  try {
    const res = (await unwrap(api.POST('/frp-releases/refresh'))) as FrpReleaseListPayload
    emit('updatedCatalog', res)

    if (res.error_reason === 'partial_refresh') {
      const warnMsg = '仅部分版本同步成功：部分发布附件或校验清单读取失败，当前目录未完整更新。'
      refreshWarning.value = warnMsg
      message.warning(warnMsg)
    } else if (res.error_reason) {
      const warnMsg = RELEASE_ERROR_REASON_TEXT[res.error_reason]
      refreshWarning.value = warnMsg
      message.warning(warnMsg)
    } else if (res.cache_status === 'empty') {
      const warnMsg = '尚未读取到官方发布目录，当前仅基准版本可用。'
      refreshWarning.value = warnMsg
      message.warning(warnMsg)
    } else if (res.cache_status === 'stale') {
      const warnMsg = '目录已更新但缓存状态仍为过期或受限，请留意下方说明。'
      refreshWarning.value = warnMsg
      message.warning(warnMsg)
    } else {
      message.success(`已从官方仓库同步 ${res.items.length} 个 frp 版本`)
    }
  } catch (err) {
    upstreamError.value = err
  } finally {
    refreshingUpstream.value = false
  }
}

const columns: DataTableColumns<FrpRelease> = [
  {
    title: '版本',
    key: 'version',
    width: 140,
    render: (row) =>
      h('div', { class: 'version-cell' }, [
        h('span', { class: 'mono version-num' }, `v${row.version}`),
        row.prerelease
          ? h(NTag, { size: 'small', type: 'warning' }, { default: () => '预发布' })
          : null,
      ]),
  },
  {
    title: '支持等级',
    key: 'support',
    width: 116,
    render: (row) =>
      h(
        NTag,
        { size: 'small', type: SUPPORT_META[row.support].type },
        { default: () => SUPPORT_META[row.support].label },
      ),
  },
  {
    title: '说明',
    key: 'support_hint',
    minWidth: 220,
    render: (row) => {
      const hint = describeReleaseSupportHint(row, baselineVersion.value, props.errorReason)
      return h(
        'span',
        { class: row.support === 'blocked' ? 'blocked-hint-text' : 'normal-hint-text' },
        hint,
      )
    },
  },
  {
    title: '发布时间',
    key: 'published_at',
    width: 175,
    render: (row) => h('span', { class: 'mono' }, formatDateTime(row.published_at)),
  },
  {
    title: '平台架构',
    key: 'platforms',
    minWidth: 200,
    render: (row) => {
      const platforms = row.platforms ?? []
      if (platforms.length === 0) return '—'
      return h(
        NSpace,
        { size: 4 },
        () =>
          platforms.map((p) =>
            h(NTag, { size: 'small', bordered: false, class: 'mono' }, { default: () => p }),
          ),
      )
    },
  },
  {
    title: '发布说明',
    key: 'notes_url',
    width: 110,
    render: (row) => {
      const safe = safeExternalUrl(row.notes_url)
      if (!safe) return '—'
      return h(
        'a',
        {
          href: safe,
          target: '_blank',
          rel: 'noopener noreferrer',
          class: 'notes-link',
        },
        [
          h('span', null, 'Release'),
          h(NIcon, { component: ExternalLink, size: 13, 'aria-hidden': 'true' }),
        ],
      )
    },
  },
  {
    title: '操作',
    key: 'actions',
    width: 140,
    render: (row) =>
      h(
        NButton,
        {
          size: 'small',
          type: row.support === 'baseline' || row.support === 'tested' ? 'primary' : 'default',
          secondary: true,
          disabled: row.support === 'blocked',
          onClick: (e: MouseEvent) => {
            e.stopPropagation()
            emit('selectRelease', row)
          },
        },
        {
          icon: () => h(NIcon, { component: ArrowUpDown, 'aria-hidden': 'true' }),
          default: () => (row.support === 'blocked' ? '已禁用' : '切换至此版本'),
        },
      ),
  },
]
</script>

<template>
  <div class="catalog-panel">
    <ErrorAlert :error="error" retryable @retry="emit('refreshList')" />
    <ErrorAlert
      :error="upstreamError"
      title="同步官方仓库失败"
      closable
      @close="upstreamError = null"
    />
    <NAlert
      v-if="refreshWarning"
      type="warning"
      closable
      class="catalog-alert"
      @close="refreshWarning = null"
    >
      {{ refreshWarning }}
    </NAlert>

    <NAlert
      v-if="cacheStatus || reasonText || lastSuccessAt"
      :type="statusAlertType"
      class="catalog-alert"
    >
      <div class="catalog-status-row">
        <NTag
          v-if="cacheStatus"
          size="small"
          :type="CACHE_STATUS_META[cacheStatus].tagType"
          :bordered="false"
        >
          {{ CACHE_STATUS_META[cacheStatus].label }}
        </NTag>
        <span class="mono">
          上次完整成功：{{ lastSuccessAt ? formatDateTime(lastSuccessAt) : '暂无记录' }}
        </span>
        <span v-if="reasonText" class="catalog-reason-text">原因：{{ reasonText }}</span>
      </div>
    </NAlert>

    <ResponsiveTable
      :columns="columns"
      :data="releases"
      :row-key="(row) => row.version"
      :loading="loading"
      :scroll-x="1080"
      empty-title="暂无可用 frp 版本"
      empty-description="点击「从官方同步」获取 GitHub Release 版本与官方 SHA-256 校验值。"
    >
      <template #toolbar>
        <span class="catalog-note">
          共 {{ releases.length }} 个版本（安装或切换时始终核对官方 SHA-256）
        </span>
        <NSpace size="small">
          <NButton size="small" :loading="loading" @click="emit('refreshList')">
            <template #icon>
              <NIcon :component="RefreshCw" aria-hidden="true" />
            </template>
            刷新列表
          </NButton>
          <NButton
            size="small"
            type="primary"
            :loading="refreshingUpstream"
            @click="refreshFromUpstream"
          >
            从官方仓库同步
          </NButton>
        </NSpace>
      </template>

      <template #card="{ item }">
        <div class="release-card">
          <div class="release-card-head">
            <span class="mono release-card-ver">v{{ item.version }}</span>
            <NSpace size="small">
              <NTag :type="SUPPORT_META[item.support].type" size="small">
                {{ SUPPORT_META[item.support].label }}
              </NTag>
              <NTag v-if="item.prerelease" type="warning" size="small">预发布</NTag>
            </NSpace>
          </div>
          <div
            class="release-card-hint"
            :class="{ 'blocked-hint-text': item.support === 'blocked' }"
          >
            {{ describeReleaseSupportHint(item, baselineVersion, errorReason) }}
          </div>
          <div class="release-card-meta">
            <span class="mono">发布：{{ formatDateTime(item.published_at) }}</span>
            <a
              v-if="safeExternalUrl(item.notes_url)"
              :href="safeExternalUrl(item.notes_url) ?? undefined"
              target="_blank"
              rel="noopener noreferrer"
              class="notes-link"
            >
              <span>Release 说明</span>
              <NIcon :component="ExternalLink" :size="13" aria-hidden="true" />
            </a>
          </div>
          <div v-if="(item.platforms?.length ?? 0) > 0" class="release-card-platforms">
            <NTag
              v-for="p in item.platforms"
              :key="p"
              size="small"
              :bordered="false"
              class="mono"
            >
              {{ p }}
            </NTag>
          </div>
        </div>
      </template>

      <template #card-actions="{ item }">
        <NButton
          size="small"
          type="primary"
          secondary
          :disabled="item.support === 'blocked'"
          @click="emit('selectRelease', item)"
        >
          {{ item.support === 'blocked' ? '已禁用' : '切换至此版本' }}
        </NButton>
      </template>
    </ResponsiveTable>
  </div>
</template>

<style scoped>
.catalog-panel {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.catalog-note {
  font-size: 13px;
  color: var(--zfrp-text-muted);
}

.catalog-alert {
  margin-bottom: 0;
}

.catalog-status-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px 12px;
  font-size: 13px;
}

.catalog-reason-text {
  overflow-wrap: anywhere;
}

:deep(.blocked-hint-text),
.blocked-hint-text {
  font-size: 12.5px;
  line-height: 1.45;
  color: var(--zfrp-danger);
  overflow-wrap: anywhere;
}

:deep(.normal-hint-text) {
  font-size: 12.5px;
  line-height: 1.45;
  color: var(--zfrp-text-muted);
  overflow-wrap: anywhere;
}

:deep(.version-cell) {
  display: flex;
  align-items: center;
  gap: 6px;
}

:deep(.version-num) {
  font-weight: 600;
}

:deep(.notes-link),
.notes-link {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  color: var(--zfrp-link);
  text-decoration: none;
  font-size: 13px;
}

:deep(.notes-link:hover),
.notes-link:hover {
  text-decoration: underline;
}

.release-card {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.release-card-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.release-card-ver {
  font-size: 15px;
  font-weight: 600;
}

.release-card-hint {
  font-size: 12.5px;
  color: var(--zfrp-text-muted);
}

.release-card-meta {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 6px 12px;
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.release-card-platforms {
  display: flex;
  flex-wrap: wrap;
  gap: 4px;
}
</style>
