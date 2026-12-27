<script setup lang="ts">
import { ArrowRight, Eye, Play, RefreshCw, RotateCw, Square } from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NCard,
  NDrawer,
  NDrawerContent,
  NIcon,
  NModal,
  NSpin,
  NTag,
  useMessage,
} from 'naive-ui'
import { computed, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { api, unwrap, type Schemas } from '@/api/client'
import { CopyButton, EmptyState, ErrorAlert, StatusBadge, SyncApplyNotice } from '@/components'
import { useConfirm } from '@/composables/useConfirm'
import { useLiveNow } from '@/composables/useLiveNow'
import { useViewport } from '@/composables/useViewport'
import { formatDateTime } from '@/utils/format'
import { getSyncDetailInfo } from '@/utils/syncStatus'
import { formatDeletingWait } from './instanceMeta'

type Frpc = Schemas['Frpc']
type Revision = Schemas['Revision']
type RevisionDetail = Schemas['RevisionDetail']

const props = defineProps<{
  show: boolean
  frpc: Frpc | null
  nodeName: string
  nodeOnline: boolean | null
}>()

const emit = defineEmits<{
  'update:show': [value: boolean]
  refresh: []
}>()

const router = useRouter()
const message = useMessage()
const confirm = useConfirm()
const { isMobile } = useViewport()

const revisions = ref<Revision[]>([])
const revisionsLoading = ref(false)
const revisionsError = ref<unknown>(null)

const actionLoading = ref(false)
const actionError = ref<unknown>(null)

const configModalOpen = ref(false)
const configLoading = ref(false)
const configError = ref<unknown>(null)
const revisionDetail = ref<RevisionDetail | null>(null)

let revisionsSeq = 0
let configSeq = 0

const drawerWidth = computed(() => (isMobile.value ? '100%' : 560))
const nowTick = useLiveNow(() => {
  if (!props.show || !props.frpc) return null
  const ins = props.frpc.instance
  const sync = ins.sync
  if (
    props.nodeOnline === true &&
    sync.status === 'applying' &&
    sync.stage === 'downloading' &&
    sync.stage_at
  ) {
    return 1000
  }
  if (ins.deleting) return 30000
  return null
})

async function handleRetryDelete() {
  if (!props.frpc) return
  const ok = await confirm({
    title: `重试删除 frpc「${props.frpc.name}」？`,
    content: '若上次移除失败，将重新下发移除命令；若仍有未结束的命令，将继续等待设备确认。若设备已失联且无法恢复，可在设备详情执行「解除管理」。',
    confirmText: '确认重试删除',
    danger: true,
  })
  if (!ok) return

  actionLoading.value = true
  actionError.value = null
  try {
    await unwrap(api.DELETE('/frpc/{id}', { params: { path: { id: props.frpc.id } } }))
    message.success('已重新发起删除 frpc')
    emit('refresh')
  } catch (err) {
    actionError.value = err
  } finally {
    actionLoading.value = false
  }
}

const syncHelpText = computed(() => {
  const ins = props.frpc?.instance
  if (!ins) return ''
  switch (ins.sync.status) {
    case 'pending':
      return '配置已保存并排队下发，若设备当前离线，将在重连面板后自动下发。'
    case 'applying':
      return getSyncDetailInfo(ins.sync, {
        nodeOnline: props.nodeOnline,
        nowMs: nowTick.value,
      }).summaryText
    case 'failed':
      if (ins.sync.applied_revision === 0) {
        return '首次配置下发失败，当前尚无已生效修订。请核对失败原因并修复后点击「重新下发」。'
      }
      return `最近一次配置下发失败，设备仍在运行修订 #${ins.sync.applied_revision}。请核对失败原因（如本地配置格式、端口冲突或 frp 版本不兼容），修复后点击「重新下发」。`
    case 'synced':
      if (ins.last_error) {
        return `配置修订 #${ins.sync.applied_revision} 已下发，但进程最近运行出错，请排查下方实例错误信息。`
      }
      return `设备已生效最新修订 #${ins.sync.applied_revision}。`
    default:
      return ''
  }
})

async function loadRevisions() {
  if (!props.frpc) return
  const targetId = props.frpc.id
  const seq = ++revisionsSeq
  revisionsLoading.value = true
  revisionsError.value = null
  try {
    const res = await unwrap(
      api.GET('/instances/{id}/revisions', {
        params: { path: { id: props.frpc.instance.id }, query: { page: 1, page_size: 20 } },
      }),
    )
    if (seq !== revisionsSeq || props.frpc?.id !== targetId) return
    revisions.value = res.items
  } catch (err) {
    if (seq !== revisionsSeq || props.frpc?.id !== targetId) return
    revisionsError.value = err
  } finally {
    if (seq === revisionsSeq) revisionsLoading.value = false
  }
}

watch(
  [() => props.show, () => props.frpc?.id] as const,
  ([open, id], prev) => {
    const [prevOpen, prevId] = prev ?? [false, undefined]
    if (open === prevOpen && id === prevId) return
    revisions.value = []
    revisionsError.value = null
    revisionDetail.value = null
    configError.value = null
    configModalOpen.value = false
    actionError.value = null
    if (open && id) {
      void loadRevisions()
    } else {
      revisionsSeq += 1
      configSeq += 1
    }
  },
  { immediate: true },
)

async function handleControl(action: 'start' | 'stop' | 'restart') {
  if (!props.frpc) return
  if (action === 'stop') {
    const ok = await confirm({
      title: '确认停止 frpc？',
      content: `停止「${props.frpc.name}」后，该连接上的 ${props.frpc.tunnel_count} 条隧道都将离线。`,
      confirmText: '确认停止',
      danger: true,
    })
    if (!ok) return
  } else if (action === 'restart') {
    const ok = await confirm({
      title: '确认重启 frpc？',
      content: `重启「${props.frpc.name}」会导致经由该连接的隧道短暂中断。`,
      confirmText: '确认重启',
    })
    if (!ok) return
  }

  actionLoading.value = true
  actionError.value = null
  try {
    await unwrap(
      api.POST('/instances/{id}/control', {
        params: { path: { id: props.frpc.instance.id } },
        body: { action },
      }),
    )
    message.success('控制指令已下发')
    emit('refresh')
  } catch (err) {
    actionError.value = err
  } finally {
    actionLoading.value = false
  }
}

async function handleRedeploy() {
  if (!props.frpc) return
  actionLoading.value = true
  actionError.value = null
  try {
    await unwrap(
      api.POST('/instances/{id}/redeploy', {
        params: { path: { id: props.frpc.instance.id } },
      }),
    )
    message.success('已触发重新下发')
    emit('refresh')
    void loadRevisions()
  } catch (err) {
    actionError.value = err
  } finally {
    actionLoading.value = false
  }
}

async function viewRevisionConfig(rev: number) {
  if (!props.frpc) return
  const targetId = props.frpc.id
  const seq = ++configSeq
  configModalOpen.value = true
  configLoading.value = true
  configError.value = null
  revisionDetail.value = null
  try {
    const detail = await unwrap(
      api.GET('/instances/{id}/revisions/{revision}', {
        params: { path: { id: props.frpc.instance.id, revision: rev } },
      }),
    )
    if (seq !== configSeq || props.frpc?.id !== targetId) return
    revisionDetail.value = detail
  } catch (err) {
    if (seq !== configSeq || props.frpc?.id !== targetId) return
    configError.value = err
  } finally {
    if (seq === configSeq) configLoading.value = false
  }
}

function goTunnels() {
  if (!props.frpc) return
  emit('update:show', false)
  void router.push({ name: 'tunnels', query: { frpc_id: props.frpc.id, action: 'create' } })
}
</script>

<template>
  <NDrawer
    :show="show"
    :width="drawerWidth"
    placement="right"
    :aria-label="frpc ? `frpc 连接详情：${frpc.name}` : 'frpc 详情'"
    @update:show="(v) => emit('update:show', v)"
  >
    <NDrawerContent :title="frpc ? `frpc 连接详情：${frpc.name}` : 'frpc 详情'" closable>
      <div v-if="frpc" class="drawer-stack">
        <ErrorAlert :error="actionError" closable @close="actionError = null" />

        <NCard size="small" title="运行与下发状态">
          <div class="status-grid">
            <div class="status-item">
              <span class="status-label">所属设备</span>
              <div class="status-val">
                <span>{{ nodeName }}</span>
                <StatusBadge v-if="nodeOnline !== null" kind="online" :value="nodeOnline" />
              </div>
            </div>
            <div class="status-item">
              <span class="status-label">目标服务端</span>
              <span class="status-val">{{ frpc.frps_name }}</span>
            </div>
            <div class="status-item">
              <span class="status-label">进程状态</span>
              <div class="status-val">
                <StatusBadge kind="instance" :value="frpc.instance.state" />
                <NTag v-if="frpc.instance.deleting" size="small" type="warning" :bordered="false">
                  等待节点移除
                </NTag>
                <span class="mono muted">
                  期望：{{ frpc.instance.desired_state === 'running' ? '运行' : '停止' }}
                </span>
              </div>
            </div>
            <div class="status-item">
              <span class="status-label">配置下发</span>
              <div class="status-val">
                <StatusBadge
                  kind="sync"
                  :sync="frpc.instance.sync"
                  :node-online="nodeOnline"
                />
                <span class="mono muted">
                  已生效 #{{ frpc.instance.sync.applied_revision }} / 最新 #{{
                    frpc.instance.sync.latest_revision
                  }}
                </span>
              </div>
            </div>
          </div>

          <SyncApplyNotice
            v-if="frpc.instance.sync.status === 'applying' && !frpc.instance.deleting"
            :sync="frpc.instance.sync"
            :node-online="nodeOnline"
            :now-ms="nowTick"
            :redeploying="actionLoading"
            @redeploy="handleRedeploy"
          />

          <NAlert
            v-if="frpc.instance.deleting"
            :type="formatDeletingWait(frpc.instance.deleting_at, nowTick).timedOut ? 'warning' : 'info'"
            :title="`正在删除实例（${formatDeletingWait(frpc.instance.deleting_at, nowTick).elapsedText}）`"
            class="sync-alert"
          >
            <div class="sync-error-box">
              <p v-if="formatDeletingWait(frpc.instance.deleting_at, nowTick).timedOut" class="err-hint">
                设备尚未确认，frp 可能仍在运行。若设备永久失联，可在「设备」详情的危险操作区执行「解除管理」。
              </p>
              <p v-else class="err-hint">已通知节点停止并移除该 frpc 实例，正在等待设备确认。</p>
              <p v-if="frpc.instance.last_error" class="err-line">
                <strong>最近错误：</strong>{{ frpc.instance.last_error }}
              </p>
              <div>
                <NButton
                  size="small"
                  type="warning"
                  secondary
                  :loading="actionLoading"
                  @click="handleRetryDelete"
                >
                  <template #icon><NIcon :component="RotateCw" aria-hidden="true" /></template>
                  重试删除
                </NButton>
              </div>
            </div>
          </NAlert>

          <NAlert
            v-if="frpc.instance.sync.status === 'pending' && frpc.instance.sync.error"
            type="info"
            title="正在等待下发"
            class="sync-alert"
          >
            {{ frpc.instance.sync.error }}
          </NAlert>

          <NAlert
            v-if="frpc.instance.sync.status === 'failed' || frpc.instance.last_error"
            type="error"
            title="下发或运行异常"
            class="sync-alert"
          >
            <div class="sync-error-box">
              <p v-if="frpc.instance.sync.status === 'failed' && frpc.instance.sync.error" class="err-line">
                <strong>失败原因：</strong>{{ frpc.instance.sync.error }}
              </p>
              <p v-if="frpc.instance.last_error" class="err-line">
                <strong>实例错误：</strong>{{ frpc.instance.last_error }}
              </p>
              <p class="err-hint">
                <strong>处理办法：</strong>{{ syncHelpText }}
              </p>
              <div>
                <NButton
                  size="small"
                  type="primary"
                  :loading="actionLoading"
                  :disabled="Boolean(frpc.instance.deleting)"
                  @click="handleRedeploy"
                >
                  <template #icon>
                    <NIcon :component="RefreshCw" aria-hidden="true" />
                  </template>
                  重新下发当前配置
                </NButton>
              </div>
            </div>
          </NAlert>
          <p v-else-if="syncHelpText" class="sync-note">{{ syncHelpText }}</p>

          <div class="control-actions">
            <NButton
              size="small"
              secondary
              :loading="actionLoading"
              :disabled="
                Boolean(frpc.instance.deleting) ||
                (frpc.instance.desired_state === 'running' && frpc.instance.state === 'running')
              "
              @click="handleControl('start')"
            >
              <template #icon>
                <NIcon :component="Play" aria-hidden="true" />
              </template>
              启动
            </NButton>
            <NButton
              size="small"
              secondary
              :loading="actionLoading"
              :disabled="Boolean(frpc.instance.deleting) || nodeOnline === false"
              @click="handleControl('restart')"
            >
              <template #icon>
                <NIcon :component="RotateCw" aria-hidden="true" />
              </template>
              重启
            </NButton>
            <NButton
              size="small"
              secondary
              type="error"
              :loading="actionLoading"
              :disabled="Boolean(frpc.instance.deleting) || frpc.instance.desired_state === 'stopped'"
              @click="handleControl('stop')"
            >
              <template #icon>
                <NIcon :component="Square" aria-hidden="true" />
              </template>
              停止
            </NButton>
            <NButton
              size="small"
              secondary
              :loading="actionLoading"
              :disabled="Boolean(frpc.instance.deleting)"
              @click="handleRedeploy"
            >
              <template #icon>
                <NIcon :component="RefreshCw" aria-hidden="true" />
              </template>
              重新下发
            </NButton>
            <NButton
              size="small"
              type="primary"
              secondary
              :disabled="Boolean(frpc.instance.deleting)"
              @click="goTunnels"
            >
              新建隧道
              <template #icon>
                <NIcon :component="ArrowRight" aria-hidden="true" />
              </template>
            </NButton>
          </div>
        </NCard>

        <NCard size="small" title="连接参数">
          <dl class="detail-dl">
            <div class="detail-row">
              <dt>传输协议</dt>
              <dd class="mono">{{ frpc.transport_protocol }}</dd>
            </div>
            <div class="detail-row">
              <dt>frp 版本</dt>
              <dd class="mono">{{ frpc.instance.version || frpc.instance.desired_version || '—' }}</dd>
            </div>
            <div class="detail-row">
              <dt>隧道数</dt>
              <dd class="mono">{{ frpc.tunnel_count }} 条</dd>
            </div>
            <div class="detail-row">
              <dt>地址覆盖</dt>
              <dd class="mono">{{ frpc.options?.server_addr_override || '使用 frps 公网地址' }}</dd>
            </div>
            <div class="detail-row">
              <dt>创建时间</dt>
              <dd>{{ formatDateTime(frpc.created_at) }}</dd>
            </div>
          </dl>
        </NCard>

        <NCard size="small" title="配置修订历史">
          <template #header-extra>
            <NButton size="small" quaternary :loading="revisionsLoading" @click="loadRevisions">
              刷新
            </NButton>
          </template>
          <ErrorAlert :error="revisionsError" />
          <NSpin :show="revisionsLoading">
            <EmptyState
              v-if="!revisionsLoading && revisions.length === 0"
              title="暂无修订记录"
              compact
            />
            <div v-else class="revision-list">
              <div v-for="rev in revisions" :key="rev.revision" class="revision-item">
                <div class="revision-head">
                  <div class="revision-left">
                    <span class="mono revision-num">#{{ rev.revision }}</span>
                    <StatusBadge kind="revision" :value="rev.status" />
                    <span class="mono muted">{{ rev.frp_version }}</span>
                  </div>
                  <NButton size="small" secondary @click="viewRevisionConfig(rev.revision)">
                    <template #icon>
                      <NIcon :component="Eye" aria-hidden="true" />
                    </template>
                    查看配置
                  </NButton>
                </div>
                <div class="revision-meta">
                  <span>原因：{{ rev.reason || '—' }}</span>
                  <span>{{ formatDateTime(rev.created_at) }}</span>
                </div>
                <p v-if="rev.error_message" class="revision-err">
                  {{ rev.error_code ? `[${rev.error_code}] ` : '' }}{{ rev.error_message }}
                </p>
              </div>
            </div>
          </NSpin>
        </NCard>
      </div>
    </NDrawerContent>
  </NDrawer>

  <NModal
    v-model:show="configModalOpen"
    preset="card"
    :title="revisionDetail ? `修订 #${revisionDetail.revision} 配置内容（已脱敏）` : '修订配置'"
    :aria-label="revisionDetail ? `修订 #${revisionDetail.revision} 配置内容（已脱敏）` : '修订配置'"
    style="width: min(720px, calc(100vw - 24px))"
  >
    <ErrorAlert :error="configError" />
    <NSpin :show="configLoading">
      <div v-if="revisionDetail" class="config-view">
        <div class="config-toolbar">
          <StatusBadge kind="revision" :value="revisionDetail.status" />
          <CopyButton :text="revisionDetail.config" label="复制配置 JSON" />
        </div>
        <pre class="config-pre mono">{{ revisionDetail.config }}</pre>
      </div>
    </NSpin>
  </NModal>
</template>

<style scoped>
.drawer-stack {
  display: flex;
  flex-direction: column;
  gap: 14px;
}

.status-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 10px 12px;
}

@media (max-width: 520px) {
  .status-grid {
    grid-template-columns: 1fr;
  }
}

.status-item {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.status-label {
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.status-val {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
  font-size: 13px;
}

.muted {
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.sync-alert {
  margin-top: 12px;
}

.sync-error-box {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.err-line,
.err-hint {
  margin: 0;
  font-size: 13px;
  line-height: 1.5;
  overflow-wrap: anywhere;
}

.sync-note {
  margin: 10px 0 0;
  font-size: 12.5px;
  line-height: 1.5;
  color: var(--zfrp-text-muted);
}

.control-actions {
  margin-top: 12px;
  padding-top: 12px;
  border-top: 1px solid var(--zfrp-border);
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.detail-dl {
  margin: 0;
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.detail-row {
  display: flex;
  justify-content: space-between;
  align-items: baseline;
  gap: 12px;
  font-size: 13px;
  padding-bottom: 6px;
  border-bottom: 1px solid var(--zfrp-border);
}

.detail-row:last-child {
  padding-bottom: 0;
  border-bottom: none;
}

.detail-row dt {
  color: var(--zfrp-text-muted);
  flex-shrink: 0;
}

.detail-row dd {
  margin: 0;
  text-align: right;
  overflow-wrap: anywhere;
}

.revision-list {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.revision-item {
  padding-bottom: 10px;
  border-bottom: 1px solid var(--zfrp-border);
}

.revision-item:last-child {
  padding-bottom: 0;
  border-bottom: none;
}

.revision-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.revision-left {
  display: inline-flex;
  align-items: center;
  gap: 8px;
}

.revision-num {
  font-weight: 600;
}

.revision-meta {
  margin-top: 4px;
  display: flex;
  flex-wrap: wrap;
  justify-content: space-between;
  gap: 4px 12px;
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.revision-err {
  margin: 4px 0 0;
  font-size: 12.5px;
  color: var(--zfrp-danger);
  overflow-wrap: anywhere;
}

.config-view {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.config-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.config-pre {
  margin: 0;
  padding: 12px;
  border-radius: 6px;
  background-color: var(--zfrp-surface-muted);
  border: 1px solid var(--zfrp-border);
  font-size: 12px;
  line-height: 1.5;
  overflow-x: auto;
  max-height: 55vh;
}
</style>
