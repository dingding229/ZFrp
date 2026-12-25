<script setup lang="ts">
import { KeyRound, Link2, RefreshCw, ShieldOff } from 'lucide-vue-next'
import {
  NButton,
  NCard,
  NDrawer,
  NDrawerContent,
  NForm,
  NFormItem,
  NIcon,
  NInput,
  NSpace,
  NSpin,
  NTag,
  useMessage,
} from 'naive-ui'
import { computed, reactive, ref, watch } from 'vue'
import { api, unwrap, type Schemas } from '@/api/client'
import { EmptyState, ErrorAlert, StatusBadge } from '@/components'
import { useConfirm } from '@/composables/useConfirm'
import { useViewport } from '@/composables/useViewport'
import { formatDateTime, formatRelativeTime } from '@/utils/format'

type NodeItem = Schemas['Node']
type Frpc = Schemas['Frpc']
type NodeEvent = Schemas['NodeEvent']

const props = defineProps<{
  show: boolean
  node: NodeItem | null
  frpcList: Frpc[]
}>()

const emit = defineEmits<{
  'update:show': [value: boolean]
  refresh: []
  reEnroll: [node: NodeItem]
  connectFrps: [node: NodeItem]
  inspectFrpc: [frpc: Frpc]
}>()

const message = useMessage()
const confirm = useConfirm()
const { isMobile } = useViewport()

const editForm = reactive({
  name: '',
  remark: '',
})
const savingProfile = ref(false)
const profileError = ref<unknown>(null)

const credLoading = ref(false)
const credError = ref<unknown>(null)

const events = ref<NodeEvent[]>([])
const eventsLoading = ref(false)
const eventsError = ref<unknown>(null)

const drawerWidth = computed(() => (isMobile.value ? '100%' : 560))

const nodeFrpcList = computed(() =>
  props.node ? props.frpcList.filter((c) => c.node_id === props.node?.id) : [],
)

async function loadEvents() {
  if (!props.node) return
  eventsLoading.value = true
  eventsError.value = null
  try {
    const res = await unwrap(
      api.GET('/events', {
        params: { query: { node_id: props.node.id, page: 1, page_size: 10 } },
      }),
    )
    events.value = res.items
  } catch (err) {
    eventsError.value = err
  } finally {
    eventsLoading.value = false
  }
}

watch(
  () => [props.show, props.node] as const,
  ([open, node]) => {
    if (open && node) {
      editForm.name = node.name
      editForm.remark = node.remark
      profileError.value = null
      credError.value = null
      void loadEvents()
    }
  },
)

async function saveProfile() {
  if (!props.node) return
  if (!editForm.name.trim()) {
    profileError.value = new Error('节点名称不能为空')
    return
  }
  savingProfile.value = true
  profileError.value = null
  try {
    await unwrap(
      api.PATCH('/nodes/{id}', {
        params: { path: { id: props.node.id } },
        body: {
          name: editForm.name.trim(),
          remark: editForm.remark.trim(),
        },
      }),
    )
    message.success('节点信息已更新')
    emit('refresh')
  } catch (err) {
    profileError.value = err
  } finally {
    savingProfile.value = false
  }
}

async function handleRotateCredential() {
  if (!props.node) return
  const ok = await confirm({
    title: '确认更换节点凭证？',
    content: `将通知「${props.node.name}」的 agent 生成新密钥并重连，新密钥生效后旧凭证自动作废。`,
    confirmText: '确认更换',
  })
  if (!ok) return

  credLoading.value = true
  credError.value = null
  try {
    await unwrap(
      api.POST('/nodes/{id}/credential/rotate', {
        params: { path: { id: props.node.id } },
      }),
    )
    message.success('已发起更换节点凭证，请等待 agent 重连完成')
    emit('refresh')
  } catch (err) {
    credError.value = err
  } finally {
    credLoading.value = false
  }
}

async function handleRevokeCredential() {
  if (!props.node) return
  const ok = await confirm({
    title: '确认吊销节点凭证？',
    content: `吊销「${props.node.name}」的凭证会立即断开 agent 并拒绝其重连。注意：设备上已运行的 frp 进程不会停止；如需彻底阻止，请同时更换对应 frps 的 token。`,
    confirmText: '确认吊销',
    danger: true,
  })
  if (!ok) return

  credLoading.value = true
  credError.value = null
  try {
    await unwrap(
      api.POST('/nodes/{id}/credential/revoke', {
        params: { path: { id: props.node.id } },
      }),
    )
    message.success('已吊销节点凭证')
    emit('refresh')
  } catch (err) {
    credError.value = err
  } finally {
    credLoading.value = false
  }
}
</script>

<template>
  <NDrawer
    :show="show"
    :width="drawerWidth"
    placement="right"
    @update:show="(v) => emit('update:show', v)"
  >
    <NDrawerContent :title="node ? `设备详情：${node.name}` : '设备详情'" closable>
      <div v-if="node" class="drawer-stack">
        <NCard size="small" title="设备状态与信息">
          <dl class="detail-dl">
            <div class="detail-row">
              <dt>在线状态</dt>
              <dd><StatusBadge kind="online" :value="node.online" /></dd>
            </div>
            <div class="detail-row">
              <dt>凭证状态</dt>
              <dd><StatusBadge kind="credential" :value="node.credential_status" /></dd>
            </div>
            <div class="detail-row">
              <dt>用途</dt>
              <dd><NTag size="small" :bordered="false">{{ node.role }}</NTag></dd>
            </div>
            <div class="detail-row">
              <dt>主机名 / 平台</dt>
              <dd class="mono">{{ node.hostname || '—' }}（{{ node.os }}/{{ node.arch }}）</dd>
            </div>
            <div class="detail-row">
              <dt>Agent 版本</dt>
              <dd class="mono">{{ node.agent_version || '—' }}</dd>
            </div>
            <div class="detail-row">
              <dt>最近来源 IP</dt>
              <dd class="mono">{{ node.last_ip || '—' }}</dd>
            </div>
            <div class="detail-row">
              <dt>最近通信</dt>
              <dd :title="formatDateTime(node.last_seen_at)">
                {{ formatRelativeTime(node.last_seen_at) }}
              </dd>
            </div>
          </dl>

          <ErrorAlert :error="credError" class="mt-block" />

          <div class="cred-actions">
            <NButton
              size="small"
              secondary
              :loading="credLoading"
              :disabled="!node.online"
              @click="handleRotateCredential"
            >
              <template #icon>
                <NIcon :component="KeyRound" />
              </template>
              更换凭证
            </NButton>
            <NButton
              size="small"
              secondary
              @click="emit('reEnroll', node)"
            >
              <template #icon>
                <NIcon :component="RefreshCw" />
              </template>
              生成重新接入码
            </NButton>
            <NButton
              size="small"
              type="error"
              secondary
              :loading="credLoading"
              :disabled="node.credential_status === 'revoked'"
              @click="handleRevokeCredential"
            >
              <template #icon>
                <NIcon :component="ShieldOff" />
              </template>
              吊销凭证
            </NButton>
          </div>
        </NCard>

        <NCard size="small" title="名称与备注">
          <ErrorAlert :error="profileError" />
          <NForm label-placement="top" :disabled="savingProfile" @submit.prevent="saveProfile">
            <NFormItem label="显示名称" required>
              <NInput v-model:value="editForm.name" maxlength="64" />
            </NFormItem>
            <NFormItem label="备注">
              <NInput
                v-model:value="editForm.remark"
                type="textarea"
                :autosize="{ minRows: 2, maxRows: 4 }"
                maxlength="500"
              />
            </NFormItem>
            <NSpace justify="end">
              <NButton type="primary" size="small" :loading="savingProfile" @click="saveProfile">
                保存名称与备注
              </NButton>
            </NSpace>
          </NForm>
        </NCard>

        <NCard
          v-if="node.role === 'frpc' || node.role === 'hybrid'"
          size="small"
          title="已连接的 frps（frpc 实例）"
        >
          <template #header-extra>
            <NButton size="tiny" type="primary" secondary @click="emit('connectFrps', node)">
              <template #icon>
                <NIcon :component="Link2" />
              </template>
              连接 frps
            </NButton>
          </template>
          <EmptyState
            v-if="nodeFrpcList.length === 0"
            title="尚未连接任何 frps"
            description="点击右上角「连接 frps」，即可在这台设备上新建隧道。"
            compact
          />
          <div v-else class="frpc-mini-list">
            <div v-for="c in nodeFrpcList" :key="c.id" class="frpc-mini-item">
              <div class="frpc-mini-top">
                <div class="frpc-mini-title">
                  <strong>{{ c.name }}</strong>
                  <span class="mono muted">→ {{ c.frps_name }}（{{ c.transport_protocol }}）</span>
                </div>
                <div class="frpc-mini-badges">
                  <StatusBadge kind="instance" :value="c.instance.state" />
                  <StatusBadge kind="sync" :value="c.instance.sync.status" />
                </div>
              </div>
              <div class="frpc-mini-bottom">
                <span class="mono muted">隧道 {{ c.tunnel_count }} 条</span>
                <NButton size="tiny" secondary @click="emit('inspectFrpc', c)">查看详情</NButton>
              </div>
            </div>
          </div>
        </NCard>

        <NCard size="small" title="最近节点事件">
          <template #header-extra>
            <NButton size="tiny" quaternary :loading="eventsLoading" @click="loadEvents">
              刷新
            </NButton>
          </template>
          <ErrorAlert :error="eventsError" />
          <NSpin :show="eventsLoading">
            <EmptyState v-if="!eventsLoading && events.length === 0" title="暂无事件" compact />
            <div v-else class="event-list">
              <div v-for="ev in events" :key="ev.id" class="event-item">
                <div class="event-head">
                  <div class="event-left">
                    <StatusBadge kind="level" :value="ev.level" />
                    <span class="mono muted">{{ ev.type }}</span>
                  </div>
                  <span class="muted">{{ formatRelativeTime(ev.occurred_at) }}</span>
                </div>
                <p class="event-msg">{{ ev.message }}</p>
              </div>
            </div>
          </NSpin>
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

.mt-block {
  margin-top: 10px;
}

.cred-actions {
  margin-top: 12px;
  padding-top: 12px;
  border-top: 1px solid var(--zfrp-border);
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.muted {
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.frpc-mini-list,
.event-list {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.frpc-mini-item,
.event-item {
  padding-bottom: 10px;
  border-bottom: 1px solid var(--zfrp-border);
}

.frpc-mini-item:last-child,
.event-item:last-child {
  padding-bottom: 0;
  border-bottom: none;
}

.frpc-mini-top,
.frpc-mini-bottom,
.event-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 6px 10px;
}

.frpc-mini-title {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  gap: 6px;
}

.frpc-mini-badges,
.event-left {
  display: inline-flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
}

.frpc-mini-bottom {
  margin-top: 6px;
}

.event-msg {
  margin: 4px 0 0;
  font-size: 13px;
  line-height: 1.5;
  overflow-wrap: anywhere;
}
</style>
