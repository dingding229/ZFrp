<script setup lang="ts">
import { Edit3, Plus, RefreshCw } from 'lucide-vue-next'
import { NAlert, NButton, NCard, NDrawer, NDrawerContent, NIcon, NSpace, NTag, useMessage } from 'naive-ui'
import { computed, ref } from 'vue'
import { api, unwrap, type Schemas } from '@/api/client'
import { CopyButton, ErrorAlert, StatusBadge, SyncApplyNotice } from '@/components'
import { useLiveNow } from '@/composables/useLiveNow'
import { useViewport } from '@/composables/useViewport'
import { formatDateTime } from '@/utils/format'
import {
  formatTrafficToday,
  getTunnelStatusAdvice,
  getTunnelTypeMeta,
  type Tunnel,
} from './tunnelMeta'

type Visitor = Schemas['Visitor']

const props = withDefaults(
  defineProps<{
    show: boolean
    tunnel: Tunnel | null
    visitors: Visitor[]
    nodeOnline?: boolean | null
    getNodeOnline: (id: string) => boolean | null
  }>(),
  {
    nodeOnline: null,
  },
)

const emit = defineEmits<{
  'update:show': [value: boolean]
  edit: [tunnel: Tunnel]
  createVisitor: [tunnel: Tunnel]
  refresh: []
}>()

const message = useMessage()
const { isMobile } = useViewport()

const redeploying = ref(false)
const actionError = ref<unknown>(null)

const nowTick = useLiveNow(() => {
  if (!props.show || !props.tunnel) return null
  const sync = props.tunnel.sync
  if (
    props.nodeOnline === true &&
    sync.status === 'applying' &&
    sync.stage === 'downloading' &&
    sync.stage_at
  ) {
    return 1000
  }
  return null
})

const drawerWidth = computed(() => (isMobile.value ? '100%' : 540))
const typeMeta = computed(() => (props.tunnel ? getTunnelTypeMeta(props.tunnel.type) : null))
const linkedVisitors = computed(() =>
  props.tunnel ? props.visitors.filter((v) => v.tunnel_id === props.tunnel?.id) : [],
)
const statusAdvice = computed(() =>
  props.tunnel
    ? getTunnelStatusAdvice(props.tunnel, {
        nodeOnline: props.nodeOnline,
        nowMs: nowTick.value,
      })
    : '',
)
const showErrorBox = computed(() => {
  const t = props.tunnel
  if (!t) return false
  return (
    t.sync.status === 'failed' ||
    (t.enabled && t.sync.status === 'synced' && t.status === 'error')
  )
})

async function handleRedeploy() {
  if (!props.tunnel) return
  redeploying.value = true
  actionError.value = null
  try {
    await unwrap(
      api.POST('/instances/{id}/redeploy', {
        params: { path: { id: props.tunnel.frpc_id } },
      }),
    )
    message.success('已触发所属 frpc 重新下发配置')
    emit('refresh')
  } catch (err) {
    actionError.value = err
  } finally {
    redeploying.value = false
  }
}
</script>

<template>
  <NDrawer
    :show="show"
    :width="drawerWidth"
    placement="right"
    :aria-label="tunnel ? `隧道详情：${tunnel.name}` : '隧道详情'"
    @update:show="(v) => emit('update:show', v)"
  >
    <NDrawerContent :title="tunnel ? `隧道详情：${tunnel.name}` : '隧道详情'" closable>
      <div v-if="tunnel" class="drawer-stack">
        <ErrorAlert :error="actionError" closable @close="actionError = null" />

        <NCard size="small" title="运行与下发状态">
          <div class="badge-bar">
            <NTag size="small" :bordered="false">{{ tunnel.type.toUpperCase() }}</NTag>
            <StatusBadge kind="enabled" :value="tunnel.enabled" />
            <StatusBadge kind="tunnel" :value="tunnel.status" />
            <StatusBadge
              kind="sync"
              :sync="tunnel.sync"
              :node-online="nodeOnline"
            />
            <span class="mono muted">
              修订 #{{ tunnel.sync.applied_revision }} / 最新 #{{ tunnel.sync.latest_revision }}
            </span>
          </div>

          <SyncApplyNotice
            v-if="tunnel.sync.status === 'applying'"
            :sync="tunnel.sync"
            :node-online="nodeOnline"
            :now-ms="nowTick"
            :redeploying="redeploying"
            @redeploy="handleRedeploy"
          />

          <NAlert
            v-if="tunnel.sync.status === 'pending' && tunnel.sync.error"
            type="info"
            title="正在等待下发"
            class="mt-block"
          >
            {{ tunnel.sync.error }}
          </NAlert>

          <NAlert
            v-if="showErrorBox"
            type="error"
            :title="tunnel.sync.status === 'failed' ? '配置下发失败' : '隧道运行错误'"
            class="mt-block"
          >
            <div class="err-box">
              <p v-if="tunnel.sync.status === 'failed' && tunnel.sync.error" class="err-p">
                <strong>下发失败原因：</strong>{{ tunnel.sync.error }}
              </p>
              <p v-if="tunnel.status_error" class="err-p">
                <strong>隧道错误原因：</strong>{{ tunnel.status_error }}
              </p>
              <p class="err-p">
                <strong>处理办法：</strong>{{ statusAdvice }}
              </p>
              <NSpace>
                <NButton size="small" type="primary" :loading="redeploying" @click="handleRedeploy">
                  <template #icon><NIcon :component="RefreshCw" aria-hidden="true" /></template>
                  重新下发
                </NButton>
                <NButton size="small" secondary @click="emit('edit', tunnel)">
                  <template #icon><NIcon :component="Edit3" aria-hidden="true" /></template>
                  编辑隧道
                </NButton>
              </NSpace>
            </div>
          </NAlert>
          <p v-else class="sync-note">{{ statusAdvice }}</p>
        </NCard>

        <NCard size="small" title="访问地址">
          <div v-if="tunnel.access_addresses.length > 0" class="addr-list">
            <div v-for="addr in tunnel.access_addresses" :key="addr" class="addr-row">
              <span class="mono addr-text">{{ addr }}</span>
              <CopyButton :text="addr" label="复制" />
            </div>
          </div>
          <div v-else-if="typeMeta?.isPrivate" class="private-tip">
            <p class="muted-p">
              {{ tunnel.type.toUpperCase() }} 为私有安全隧道，无公开访问地址。需要在访问端设备创建「访问端（Visitor）」并在本地端口访问。
            </p>
            <NButton size="small" type="primary" secondary @click="emit('createVisitor', tunnel)">
              <template #icon><NIcon :component="Plus" aria-hidden="true" /></template>
              为此隧道新建访问端
            </NButton>
          </div>
          <p v-else class="muted-p">暂无生成的访问地址（请确认已设置域名或远程端口且已下发）。</p>
        </NCard>

        <NCard size="small" title="配置参数">
          <dl class="detail-dl">
            <div class="detail-row">
              <dt>所属设备 / 连接</dt>
              <dd>{{ tunnel.node_name }} / {{ tunnel.frpc_name }}</dd>
            </div>
            <div class="detail-row">
              <dt>目标服务端</dt>
              <dd>{{ tunnel.frps_name }}</dd>
            </div>
            <div v-if="tunnel.options?.plugin" class="detail-row">
              <dt>客户端插件</dt>
              <dd class="mono">{{ tunnel.options.plugin.type }}</dd>
            </div>
            <div v-else class="detail-row">
              <dt>本地目标</dt>
              <dd class="mono">{{ tunnel.local_ip }}:{{ tunnel.local_port ?? '—' }}</dd>
            </div>
            <div v-if="tunnel.remote_port" class="detail-row">
              <dt>远程端口</dt>
              <dd class="mono">{{ tunnel.remote_port }}</dd>
            </div>
            <div v-if="(tunnel.custom_domains?.length ?? 0) > 0" class="detail-row">
              <dt>自定义域名</dt>
              <dd class="mono">{{ (tunnel.custom_domains ?? []).join(', ') }}</dd>
            </div>
            <div v-if="tunnel.subdomain" class="detail-row">
              <dt>子域名</dt>
              <dd class="mono">{{ tunnel.subdomain }}</dd>
            </div>
            <div v-if="tunnel.lb_group" class="detail-row">
              <dt>负载均衡组</dt>
              <dd class="mono">{{ tunnel.lb_group }}</dd>
            </div>
            <div class="detail-row">
              <dt>今日流量</dt>
              <dd class="mono">{{ formatTrafficToday(tunnel.traffic_today) }}</dd>
            </div>
            <div class="detail-row">
              <dt>已设密钥</dt>
              <dd class="mono">
                {{ tunnel.secrets_set.length > 0 ? tunnel.secrets_set.join(', ') : '无' }}
              </dd>
            </div>
            <div v-if="(tunnel.header_names?.request_headers?.length ?? 0) > 0" class="detail-row">
              <dt>已设请求头名</dt>
              <dd class="mono">{{ tunnel.header_names.request_headers.join(', ') }}（值已隐藏）</dd>
            </div>
            <div v-if="(tunnel.header_names?.response_headers?.length ?? 0) > 0" class="detail-row">
              <dt>已设响应头名</dt>
              <dd class="mono">{{ tunnel.header_names.response_headers.join(', ') }}（值已隐藏）</dd>
            </div>
            <div
              v-if="(tunnel.header_names?.plugin_request_headers?.length ?? 0) > 0"
              class="detail-row"
            >
              <dt>已设插件请求头名</dt>
              <dd class="mono">
                {{ tunnel.header_names.plugin_request_headers.join(', ') }}（值已隐藏）
              </dd>
            </div>
            <div v-if="tunnel.remark" class="detail-row">
              <dt>备注</dt>
              <dd>{{ tunnel.remark }}</dd>
            </div>
            <div class="detail-row">
              <dt>更新时间</dt>
              <dd>{{ formatDateTime(tunnel.updated_at) }}</dd>
            </div>
          </dl>
        </NCard>

        <NCard v-if="typeMeta?.isPrivate" size="small" :title="`关联访问端 (${linkedVisitors.length})`">
          <div v-if="linkedVisitors.length === 0" class="muted-p">尚未创建指向此隧道的访问端。</div>
          <div v-else class="visitor-list">
            <div v-for="v in linkedVisitors" :key="v.id" class="visitor-item">
              <div class="visitor-top">
                <strong>{{ v.name }}</strong>
                <StatusBadge
                  kind="sync"
                  :sync="v.sync"
                  :node-online="getNodeOnline(v.node_id)"
                />
              </div>
              <div class="visitor-bottom">
                <span class="mono muted">{{ v.node_name }} · {{ v.bind_addr }}:{{ v.bind_port }}</span>
                <CopyButton :text="`${v.bind_addr}:${v.bind_port}`" size="small" label="复制地址" />
              </div>
            </div>
          </div>
        </NCard>
      </div>
    </NDrawerContent>
  </NDrawer>
</template>

<style scoped>
.drawer-stack {
  display: flex;
  flex-direction: column;
  gap: 14px;
}

.badge-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
}

.muted {
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.muted-p {
  margin: 0 0 8px;
  font-size: 13px;
  line-height: 1.5;
  color: var(--zfrp-text-muted);
}

.mt-block {
  margin-top: 10px;
}

.err-box {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.err-p {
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

.addr-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.addr-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  padding: 6px 10px;
  border-radius: 6px;
  border: 1px solid var(--zfrp-border);
  background-color: var(--zfrp-surface-muted);
}

.addr-text {
  font-size: 13px;
  overflow-wrap: anywhere;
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

.visitor-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.visitor-item {
  padding-bottom: 8px;
  border-bottom: 1px solid var(--zfrp-border);
}

.visitor-item:last-child {
  padding-bottom: 0;
  border-bottom: none;
}

.visitor-top,
.visitor-bottom {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 6px;
}

.visitor-bottom {
  margin-top: 4px;
}
</style>
