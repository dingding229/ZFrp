<script setup lang="ts">
import {
  AlertTriangle,
  Eye,
  KeyRound,
  Play,
  RefreshCw,
  RotateCw,
  Square,
} from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NCard,
  NCollapse,
  NCollapseItem,
  NDrawer,
  NDrawerContent,
  NIcon,
  NInput,
  NModal,
  NSpace,
  NSpin,
  NTag,
  useMessage,
} from 'naive-ui'
import { computed, ref, watch } from 'vue'
import { api, unwrap, type Schemas } from '@/api/client'
import { CopyButton, EmptyState, ErrorAlert, StatusBadge, SyncApplyNotice } from '@/components'
import { useConfirm } from '@/composables/useConfirm'
import { useLiveNow } from '@/composables/useLiveNow'
import { useViewport } from '@/composables/useViewport'
import { formatDateTime } from '@/utils/format'
import { getSyncDetailInfo } from '@/utils/syncStatus'
import { formatDeletingWait } from '../devices/instanceMeta'

type Frps = Schemas['Frps']
type Revision = Schemas['Revision']
type RevisionDetail = Schemas['RevisionDetail']

const props = defineProps<{
  show: boolean
  frps: Frps | null
  nodeName: string
  nodeOnline: boolean | null
}>()

const emit = defineEmits<{
  'update:show': [value: boolean]
  refresh: []
}>()

const message = useMessage()
const confirm = useConfirm()
const { isMobile } = useViewport()

const revisions = ref<Revision[]>([])
const revisionsLoading = ref(false)
const revisionsError = ref<unknown>(null)

const actionLoading = ref(false)
const actionError = ref<unknown>(null)

const rotateOpen = ref(false)
const customToken = ref('')
const rotating = ref(false)
const rotateError = ref<unknown>(null)

const configModalOpen = ref(false)
const configLoading = ref(false)
const configError = ref<unknown>(null)
const revisionDetail = ref<RevisionDetail | null>(null)

let revisionsSeq = 0
let configSeq = 0

const drawerWidth = computed(() => (isMobile.value ? '100%' : 580))
const nowTick = useLiveNow(() => {
  if (!props.show || !props.frps) return null
  const ins = props.frps.instance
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
  if (!props.frps) return
  const ok = await confirm({
    title: `重试删除服务端「${props.frps.name}」？`,
    content: '若上次移除失败，将重新下发移除命令；若仍有未结束的命令，将继续等待设备确认。若设备已失联且无法恢复，可在「设备」详情执行「解除管理」。',
    confirmText: '确认重试删除',
    danger: true,
  })
  if (!ok) return

  actionLoading.value = true
  actionError.value = null
  try {
    await unwrap(api.DELETE('/frps/{id}', { params: { path: { id: props.frps.id } } }))
    message.success('已重新发起删除 frps')
    emit('refresh')
  } catch (err) {
    actionError.value = err
  } finally {
    actionLoading.value = false
  }
}

const syncHelpText = computed(() => {
  const ins = props.frps?.instance
  if (!ins) return ''
  switch (ins.sync.status) {
    case 'pending':
      return '新配置已保存至面板数据库并排队下发；若节点当前离线，将在重新连上面板后自动下发。'
    case 'applying':
      return getSyncDetailInfo(ins.sync, {
        nodeOnline: props.nodeOnline,
        nowMs: nowTick.value,
      }).summaryText
    case 'failed':
      if (ins.sync.applied_revision === 0) {
        return '首次配置下发失败，当前尚无已生效修订。请核对下方失败原因（如端口冲突、参数不兼容或节点连接问题），修改配置或排查节点后重新下发。'
      }
      return `最近一次配置下发失败，设备上仍在运行修订 #${ins.sync.applied_revision}。请核对下方失败原因（如端口冲突、参数不兼容或节点连接问题），必要时修改配置后重新下发。`
    case 'synced':
      if (ins.last_error) {
        return `配置修订 #${ins.sync.applied_revision} 已下发，但进程最近运行出错，请结合下方实例错误信息排查端口占用、权限或配置问题。`
      }
      return `设备已生效最新修订 #${ins.sync.applied_revision}。`
    default:
      return ''
  }
})

async function loadRevisions() {
  if (!props.frps) return
  const targetId = props.frps.id
  const seq = ++revisionsSeq
  revisionsLoading.value = true
  revisionsError.value = null
  try {
    const res = await unwrap(
      api.GET('/instances/{id}/revisions', {
        params: { path: { id: props.frps.instance.id }, query: { page: 1, page_size: 20 } },
      }),
    )
    if (seq !== revisionsSeq || props.frps?.id !== targetId) return
    revisions.value = res.items
  } catch (err) {
    if (seq !== revisionsSeq || props.frps?.id !== targetId) return
    revisionsError.value = err
  } finally {
    if (seq === revisionsSeq) revisionsLoading.value = false
  }
}

function resetRotateState() {
  rotateOpen.value = false
  customToken.value = ''
  rotateError.value = null
}

watch(
  [() => props.show, () => props.frps?.id] as const,
  ([open, id], prev) => {
    const [prevOpen, prevId] = prev ?? [false, undefined]
    if (open === prevOpen && id === prevId) return
    resetRotateState()
    actionError.value = null
    revisions.value = []
    revisionsError.value = null
    revisionDetail.value = null
    configError.value = null
    if (open && id) {
      void loadRevisions()
    }
  },
  { immediate: true },
)

async function handleControl(action: 'start' | 'stop' | 'restart') {
  if (!props.frps) return
  if (action === 'stop') {
    const ok = await confirm({
      title: '确认停止 frps？',
      content: `停止「${props.frps.name}」后，所有经由它的隧道将无法访问，直到重新启动。`,
      confirmText: '确认停止',
      danger: true,
    })
    if (!ok) return
  } else if (action === 'restart') {
    const ok = await confirm({
      title: '确认重启 frps？',
      content: `重启「${props.frps.name}」会导致所有关联隧道短暂中断。确认继续？`,
      confirmText: '确认重启',
    })
    if (!ok) return
  }

  actionLoading.value = true
  actionError.value = null
  try {
    await unwrap(
      api.POST('/instances/{id}/control', {
        params: { path: { id: props.frps.instance.id } },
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
  if (!props.frps) return
  const ok = await confirm({
    title: '确认重新下发配置并重启 frps？',
    content: `重新下发会生成新修订并重启「${props.frps.name}」，当前关联的 ${props.frps.frpc_count} 个客户端与 ${props.frps.tunnel_count} 条隧道将短暂中断。确认继续？`,
    confirmText: '确认重新下发',
  })
  if (!ok) return

  actionLoading.value = true
  actionError.value = null
  try {
    await unwrap(
      api.POST('/instances/{id}/redeploy', {
        params: { path: { id: props.frps.instance.id } },
      }),
    )
    message.success('已触发重新下发，正在生成新修订')
    emit('refresh')
    void loadRevisions()
  } catch (err) {
    actionError.value = err
  } finally {
    actionLoading.value = false
  }
}

async function handleRotateToken() {
  if (!props.frps) return
  if (customToken.value.trim() && customToken.value.trim().length < 16) {
    rotateError.value = new Error('自定义 token 至少需要 16 个字符')
    return
  }

  const ok = await confirm({
    title: '确认更换 frp token？',
    content: `更换「${props.frps.name}」的 token 会同时下发给服务端和全部 ${props.frps.frpc_count} 个关联 frpc，期间隧道会短暂中断；当前离线的设备需重新连上面板后才能恢复连接。`,
    confirmText: '确认更换',
    danger: true,
  })
  if (!ok) return

  rotating.value = true
  rotateError.value = null
  try {
    const body: Schemas['RotateTokenRequest'] = {}
    if (customToken.value.trim()) {
      body.auth_token = customToken.value.trim()
    }
    await unwrap(
      api.POST('/frps/{id}/rotate-token', {
        params: { path: { id: props.frps.id } },
        body,
      }),
    )
    message.success('已受理更换 token，正在下发至 frps 与关联 frpc')
    rotateOpen.value = false
    customToken.value = ''
    emit('refresh')
    void loadRevisions()
  } catch (err) {
    rotateError.value = err
  } finally {
    rotating.value = false
  }
}

async function viewRevisionConfig(rev: number) {
  if (!props.frps) return
  const targetId = props.frps.id
  const seq = ++configSeq
  configModalOpen.value = true
  configLoading.value = true
  configError.value = null
  revisionDetail.value = null
  try {
    const detail = await unwrap(
      api.GET('/instances/{id}/revisions/{revision}', {
        params: { path: { id: props.frps.instance.id, revision: rev } },
      }),
    )
    if (seq !== configSeq || props.frps?.id !== targetId) return
    revisionDetail.value = detail
  } catch (err) {
    if (seq !== configSeq || props.frps?.id !== targetId) return
    configError.value = err
  } finally {
    if (seq === configSeq) configLoading.value = false
  }
}
</script>

<template>
  <NDrawer
    :show="show"
    :width="drawerWidth"
    placement="right"
    :aria-label="frps ? `服务端详情：${frps.name}` : '服务端详情'"
    @update:show="(v) => emit('update:show', v)"
  >
    <NDrawerContent :title="frps ? `服务端详情：${frps.name}` : '服务端详情'" closable>
      <div v-if="frps" class="drawer-stack">
        <ErrorAlert :error="actionError" closable @close="actionError = null" />

        <NCard size="small" title="运行与下发状态">
          <div class="status-grid">
            <div class="status-item">
              <span class="status-label">节点</span>
              <div class="status-val">
                <span>{{ nodeName }}</span>
                <StatusBadge v-if="nodeOnline !== null" kind="online" :value="nodeOnline" />
              </div>
            </div>
            <div class="status-item">
              <span class="status-label">进程状态</span>
              <div class="status-val">
                <StatusBadge kind="instance" :value="frps.instance.state" />
                <NTag v-if="frps.instance.deleting" size="small" type="warning" :bordered="false">
                  等待节点移除
                </NTag>
                <span class="mono muted">
                  期望：{{ frps.instance.desired_state === 'running' ? '运行' : '停止' }}
                </span>
              </div>
            </div>
            <div class="status-item">
              <span class="status-label">配置下发</span>
              <div class="status-val">
                <StatusBadge
                  kind="sync"
                  :sync="frps.instance.sync"
                  :node-online="nodeOnline"
                />
                <span class="mono muted">
                  已生效 #{{ frps.instance.sync.applied_revision }} / 最新 #{{
                    frps.instance.sync.latest_revision
                  }}
                </span>
              </div>
            </div>
            <div class="status-item">
              <span class="status-label">frp 版本</span>
              <span class="mono">
                {{ frps.instance.version || '未知' }}
                <template v-if="frps.instance.desired_version && frps.instance.desired_version !== frps.instance.version">
                  （目标 {{ frps.instance.desired_version }}）
                </template>
              </span>
            </div>
          </div>

          <SyncApplyNotice
            v-if="frps.instance.sync.status === 'applying' && !frps.instance.deleting"
            :sync="frps.instance.sync"
            :node-online="nodeOnline"
            :now-ms="nowTick"
            :redeploying="actionLoading"
            @redeploy="handleRedeploy"
          />

          <NAlert
            v-if="frps.instance.deleting"
            :type="formatDeletingWait(frps.instance.deleting_at, nowTick).timedOut ? 'warning' : 'info'"
            :title="`正在删除实例（${formatDeletingWait(frps.instance.deleting_at, nowTick).elapsedText}）`"
            class="sync-alert"
          >
            <div class="sync-error-box">
              <p v-if="formatDeletingWait(frps.instance.deleting_at, nowTick).timedOut" class="err-hint">
                设备尚未确认，frp 可能仍在运行。若设备永久失联，可在「设备」详情的危险操作区执行「解除管理」。
              </p>
              <p v-else class="err-hint">已通知节点停止并移除该 frps 实例，正在等待设备确认。</p>
              <p v-if="frps.instance.last_error" class="err-line">
                <strong>最近错误：</strong>{{ frps.instance.last_error }}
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
            v-if="frps.instance.sync.status === 'pending' && frps.instance.sync.error"
            type="info"
            title="正在等待下发"
            class="sync-alert"
          >
            {{ frps.instance.sync.error }}
          </NAlert>

          <NAlert
            v-if="frps.instance.sync.status === 'failed' || frps.instance.last_error"
            type="error"
            title="下发或运行异常"
            class="sync-alert"
          >
            <div class="sync-error-box">
              <p v-if="frps.instance.sync.status === 'failed' && frps.instance.sync.error" class="err-line">
                <strong>下发失败原因：</strong>{{ frps.instance.sync.error }}
              </p>
              <p v-if="frps.instance.last_error" class="err-line">
                <strong>实例最近错误：</strong>{{ frps.instance.last_error }}
              </p>
              <p class="err-hint">
                <strong>处理办法：</strong>{{ syncHelpText }}
              </p>
              <div>
                <NButton
                  size="small"
                  type="primary"
                  :loading="actionLoading"
                  :disabled="Boolean(frps.instance.deleting)"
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
                Boolean(frps.instance.deleting) ||
                (frps.instance.desired_state === 'running' && frps.instance.state === 'running')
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
              :disabled="Boolean(frps.instance.deleting) || nodeOnline === false"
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
              :disabled="Boolean(frps.instance.deleting) || frps.instance.desired_state === 'stopped'"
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
              :disabled="Boolean(frps.instance.deleting)"
              @click="handleRedeploy"
            >
              <template #icon>
                <NIcon :component="RefreshCw" aria-hidden="true" />
              </template>
              重新下发
            </NButton>
            <NButton
              size="small"
              secondary
              type="warning"
              :disabled="Boolean(frps.instance.deleting)"
              @click="rotateOpen ? resetRotateState() : (rotateOpen = true)"
            >
              <template #icon>
                <NIcon :component="KeyRound" aria-hidden="true" />
              </template>
              更换 token
            </NButton>
          </div>

          <div v-if="rotateOpen" class="rotate-box">
            <NAlert type="warning" title="更换 token 会短暂中断所有隧道">
              <template #icon>
                <NIcon :component="AlertTriangle" aria-hidden="true" />
              </template>
              新 token 会同时下发给此 frps 和关联的 frpc；当前离线的设备需重连面板后才能恢复。
            </NAlert>
            <ErrorAlert :error="rotateError" />
            <NInput
              v-model:value="customToken"
              type="password"
              show-password-on="click"
              placeholder="可选：输入新 token（至少 16 位），留空则自动生成"
            />
            <NSpace justify="end">
              <NButton size="small" @click="resetRotateState">取消</NButton>
              <NButton size="small" type="warning" :loading="rotating" @click="handleRotateToken">
                确认更换 token
              </NButton>
            </NSpace>
          </div>
        </NCard>

        <NCard size="small" title="配置参数">
          <dl class="detail-dl">
            <div class="detail-row">
              <dt>公网地址</dt>
              <dd class="mono">{{ frps.public_host }}</dd>
            </div>
            <div class="detail-row">
              <dt>监听地址与端口</dt>
              <dd class="mono">{{ frps.bind_addr }}:{{ frps.bind_port }}</dd>
            </div>
            <div class="detail-row">
              <dt>子域名根域名</dt>
              <dd class="mono">{{ frps.subdomain_host || '未设置' }}</dd>
            </div>
            <div class="detail-row">
              <dt>HTTP / HTTPS</dt>
              <dd class="mono">
                {{ frps.vhost_http_port ?? '—' }} / {{ frps.vhost_https_port ?? '—' }}
              </dd>
            </div>
            <div class="detail-row">
              <dt>KCP / QUIC / tcpmux</dt>
              <dd class="mono">
                {{ frps.kcp_bind_port ?? '—' }} / {{ frps.quic_bind_port ?? '—' }} /
                {{ frps.tcpmux_connect_port ?? '—' }}
              </dd>
            </div>
            <div class="detail-row">
              <dt>允许端口范围</dt>
              <dd class="mono">
                {{
                  (frps.allow_ports?.length ?? 0) > 0
                    ? (frps.allow_ports ?? []).map((p) => `${p.start}-${p.end}`).join(', ')
                    : '不限制'
                }}
              </dd>
            </div>
            <div class="detail-row">
              <dt>关联设备 / 隧道</dt>
              <dd class="mono">{{ frps.frpc_count }} 台 / {{ frps.tunnel_count }} 条</dd>
            </div>
            <div class="detail-row">
              <dt>创建时间</dt>
              <dd>{{ formatDateTime(frps.created_at) }}</dd>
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
        <NCollapse default-expanded-names="json">
          <NCollapseItem title="渲染后的 frp JSON 配置" name="json">
            <pre class="config-pre mono">{{ revisionDetail.config }}</pre>
          </NCollapseItem>
        </NCollapse>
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

.rotate-box {
  margin-top: 12px;
  padding: 12px;
  border-radius: 6px;
  border: 1px solid var(--zfrp-border);
  background-color: var(--zfrp-surface-muted);
  display: flex;
  flex-direction: column;
  gap: 10px;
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
