<script setup lang="ts">
import { NTabPane, NTabs } from 'naive-ui'
import { onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { api, unwrap, type Schemas } from '@/api/client'
import { ErrorAlert, PageHeader } from '@/components'
import { useTabKeyboard } from '@/composables/useTabKeyboard'
import { defineRetryableAsyncComponent } from '@/utils/asyncComponent'
import ReleaseCatalogPanel from './releases/ReleaseCatalogPanel.vue'
import type UpgradeJobsPanelType from './releases/UpgradeJobsPanel.vue'
import type {
  FrpReleaseListPayload,
  ReleaseCacheStatus,
  ReleaseErrorReason,
} from './releases/releaseMeta'

const UpgradeConfirmModal = defineRetryableAsyncComponent(
  () => import('./releases/UpgradeConfirmModal.vue'),
  { overlay: true, label: '版本切换确认弹窗' },
)
const UpgradeJobsPanel = defineRetryableAsyncComponent(() => import('./releases/UpgradeJobsPanel.vue'), {
  label: '切换任务列表',
})

type ReleaseTab = 'catalog' | 'jobs'

const route = useRoute()
const router = useRouter()

function parseTab(raw: unknown): ReleaseTab {
  if (raw === 'jobs') return 'jobs'
  return 'catalog'
}

const RELEASE_TAB_NAMES = ['catalog', 'jobs'] as const
const activeTab = ref<ReleaseTab>(parseTab(route.query.tab))

const { getTabProps, getTabId, getPanelId } = useTabKeyboard(RELEASE_TAB_NAMES, activeTab, {
  idPrefix: 'releases-tab',
  label: 'frp 版本分类',
  onActivate: handleTabChange,
})
const loadingReleases = ref(false)
const releasesError = ref<unknown>(null)
const loadingInstances = ref(false)
const instancesError = ref<unknown>(null)
const releases = ref<Schemas['FrpRelease'][]>([])
const cacheStatus = ref<ReleaseCacheStatus | null>(null)
const lastSuccessAt = ref<string | null>(null)
const errorReason = ref<ReleaseErrorReason>(null)
const instances = ref<Schemas['Instance'][]>([])
const nodesMap = ref<Record<string, Schemas['Node']>>({})

const confirmOpen = ref(false)
const confirmModalLoaded = ref(false)
const selectedRelease = ref<Schemas['FrpRelease'] | null>(null)
const focusJobId = ref<string | null>(null)
const jobsPanelRef = ref<InstanceType<typeof UpgradeJobsPanelType> | null>(null)

watch(
  () => route.query.tab,
  (val) => {
    activeTab.value = parseTab(val)
  },
)

function handleTabChange(next: string) {
  const tab = parseTab(next)
  activeTab.value = tab
  void router.replace({
    query: {
      ...route.query,
      tab: tab === 'catalog' ? undefined : tab,
    },
  })
}

function applyCatalogPayload(res: FrpReleaseListPayload) {
  releases.value = res.items
  cacheStatus.value = res.cache_status ?? null
  lastSuccessAt.value = res.last_success_at ?? null
  errorReason.value = res.error_reason ?? null
}

async function fetchReleases() {
  loadingReleases.value = true
  releasesError.value = null
  try {
    const res = (await unwrap(api.GET('/frp-releases'))) as FrpReleaseListPayload
    applyCatalogPayload(res)
  } catch (err) {
    releasesError.value = err
  } finally {
    loadingReleases.value = false
  }
}

async function fetchAllNodes(): Promise<Schemas['Node'][]> {
  const all: Schemas['Node'][] = []
  let page = 1
  while (page <= 50) {
    const res = await unwrap(api.GET('/nodes', { params: { query: { page, page_size: 100 } } }))
    all.push(...res.items)
    if (all.length >= res.total || res.items.length === 0) break
    page += 1
  }
  return all
}

async function fetchInstancesAndNodes() {
  loadingInstances.value = true
  instancesError.value = null
  const [insRes, nodesRes] = await Promise.all([
    unwrap(api.GET('/instances')).catch((err) => {
      instancesError.value = err
      return null
    }),
    fetchAllNodes().catch(() => null),
  ])
  if (insRes) instances.value = insRes.items
  if (nodesRes) {
    const map: Record<string, Schemas['Node']> = {}
    for (const node of nodesRes) {
      map[node.id] = node
    }
    nodesMap.value = map
  }
  loadingInstances.value = false
}

function openUpgradeModal(release: Schemas['FrpRelease']) {
  confirmModalLoaded.value = true
  selectedRelease.value = release
  confirmOpen.value = true
  void fetchInstancesAndNodes()
}

function handleJobCreated(job: Schemas['UpgradeJob']) {
  focusJobId.value = job.id
  handleTabChange('jobs')
  jobsPanelRef.value?.insertOrRefreshJob(job)
}

onMounted(() => {
  void fetchReleases()
  void fetchInstancesAndNodes()
})
</script>

<template>
  <section class="releases-page">
    <PageHeader
      title="frp 版本"
      subtitle="查看官方 frp 版本与支持等级，批量升级或降级实例并追踪切换进度与自动回退状态。"
    />

    <ErrorAlert :error="instancesError" retryable @retry="fetchInstancesAndNodes" />

    <NTabs
      :value="activeTab"
      type="line"
      animated
      class="releases-tabs"
      @update:value="handleTabChange"
    >
      <NTabPane
        :id="getPanelId('catalog')"
        name="catalog"
        tab="可用版本"
        role="tabpanel"
        :aria-labelledby="getTabId('catalog')"
        :tab-props="getTabProps('catalog')"
        display-directive="show:lazy"
      >
        <ReleaseCatalogPanel
          :releases="releases"
          :cache-status="cacheStatus"
          :last-success-at="lastSuccessAt"
          :error-reason="errorReason"
          :loading="loadingReleases"
          :error="releasesError"
          @refresh-list="fetchReleases"
          @updated-catalog="applyCatalogPayload"
          @select-release="openUpgradeModal"
        />
      </NTabPane>

      <NTabPane
        :id="getPanelId('jobs')"
        name="jobs"
        tab="切换任务与进度"
        role="tabpanel"
        :aria-labelledby="getTabId('jobs')"
        :tab-props="getTabProps('jobs')"
        display-directive="show:lazy"
      >
        <UpgradeJobsPanel ref="jobsPanelRef" :focus-job-id="focusJobId" />
      </NTabPane>
    </NTabs>

    <UpgradeConfirmModal
      v-if="confirmModalLoaded || confirmOpen"
      v-model:show="confirmOpen"
      :release="selectedRelease"
      :instances="instances"
      :nodes-map="nodesMap"
      :instances-loading="loadingInstances"
      :instances-error="instancesError"
      @retry-instances="fetchInstancesAndNodes"
      @created="handleJobCreated"
    />
  </section>
</template>

<style scoped>
.releases-page {
  display: flex;
  flex-direction: column;
}

@media (max-width: 767px) {
  .releases-tabs :deep(.n-tabs-tab-pad) {
    width: 14px;
  }

  .releases-tabs :deep(.n-tabs-tab) {
    font-size: 13px;
  }
}
</style>
