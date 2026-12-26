<script setup lang="ts">
import { Pencil, Plus, RefreshCw, Trash2 } from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NForm,
  NFormItem,
  NIcon,
  NInput,
  NInputNumber,
  NModal,
  NSelect,
  NSpace,
  NSwitch,
  NTag,
  useMessage,
  type DataTableColumns,
  type SelectOption,
} from 'naive-ui'
import { computed, h, onMounted, reactive, ref } from 'vue'
import { api, getFieldErrors, isNotImplemented, unwrap, type Schemas } from '@/api/client'
import { ErrorAlert, ResponsiveTable, StatusBadge } from '@/components'
import { useConfirm } from '@/composables/useConfirm'
import { formatBytes } from '@/utils/format'
import {
  CHANNEL_TYPE_LABELS,
  RULE_TYPE_DESCRIPTIONS,
  RULE_TYPE_LABELS,
  formatRuleCondition,
  type AlertRuleType,
} from './alertMeta'

type AlertRule = Schemas['AlertRule']
type AlertChannel = Schemas['AlertChannel']

const RULE_TYPE_OPTIONS: SelectOption[] = (Object.keys(RULE_TYPE_LABELS) as AlertRuleType[]).map(
  (key) => ({
    label: RULE_TYPE_LABELS[key],
    value: key,
  }),
)

const MB = 1024 * 1024
const GB = 1024 * 1024 * 1024
const TB = 1024 * 1024 * 1024 * 1024

const TRAFFIC_UNIT_OPTIONS: SelectOption[] = [
  { label: 'MB', value: MB },
  { label: 'GB', value: GB },
  { label: 'TB', value: TB },
]

const TRAFFIC_PERIOD_OPTIONS: SelectOption[] = [
  { label: '按自然日累计', value: 'day' },
  { label: '按自然月累计', value: 'month' },
]

const message = useMessage()
const confirm = useConfirm()

const loading = ref(false)
const saving = ref(false)
const togglingId = ref<string | null>(null)
const deletingId = ref<string | null>(null)
const error = ref<unknown>(null)

const rules = ref<AlertRule[]>([])
const channels = ref<AlertChannel[]>([])
const frpsList = ref<Schemas['Frps'][]>([])
const nodes = ref<Schemas['Node'][]>([])
const instances = ref<Schemas['Instance'][]>([])
const tunnels = ref<Schemas['Tunnel'][]>([])

const modalOpen = ref(false)
const editingRule = ref<AlertRule | null>(null)
const modalError = ref<unknown>(null)
const fieldErrors = ref<Record<string, string>>({})
const originalTrafficBytes = ref<number | null>(null)
const trafficDirty = ref(false)

const form = reactive({
  name: '',
  type: 'node_offline' as AlertRuleType,
  enabled: true,
  channelIds: [] as string[],
  forSeconds: 60 as number | null,
  cooldownSeconds: 3600 as number | null,
  notifyRecovery: true,
  targetIds: [] as string[],
  trafficValue: 10 as number | null,
  trafficUnit: GB,
  trafficPeriod: 'day' as 'day' | 'month',
  failureCount: 5 as number | null,
})

const isEdit = computed(() => editingRule.value !== null)

const channelNameMap = computed(() => {
  const map: Record<string, string> = {}
  for (const ch of channels.value) {
    map[ch.id] = `${ch.name} (${CHANNEL_TYPE_LABELS[ch.type]})`
  }
  return map
})

const channelOptions = computed<SelectOption[]>(() =>
  channels.value.map((ch) => ({
    label: `${ch.name} · ${CHANNEL_TYPE_LABELS[ch.type]}${ch.enabled ? '' : '（已停用）'}`,
    value: ch.id,
  })),
)

const targetOptions = computed<SelectOption[]>(() => {
  if (form.type === 'node_offline') {
    return nodes.value.map((n) => ({ label: `节点：${n.name} (${n.id})`, value: n.id }))
  }
  if (form.type === 'instance_down' || form.type === 'deploy_failed' || form.type === 'upgrade_failed') {
    return instances.value.map((i) => ({
      label: `实例 [${i.kind}] ${i.name} · ${i.node_name} (${i.id})`,
      value: i.id,
    }))
  }
  if (form.type === 'tunnel_error') {
    return tunnels.value.map((t) => ({ label: `隧道：${t.name} [${t.type}] (${t.id})`, value: t.id }))
  }
  if (form.type === 'traffic_threshold') {
    return [
      ...tunnels.value.map((t) => ({ label: `隧道：${t.name} (${t.id})`, value: t.id })),
      ...nodes.value.map((n) => ({ label: `节点：${n.name} (${n.id})`, value: n.id })),
      ...frpsList.value.map((f) => ({ label: `服务端 (frps)：${f.name} (${f.id})`, value: f.id })),
    ]
  }
  return []
})

const supportsTargets = computed(
  () => form.type !== 'login_failed' && form.type !== 'backup_failed',
)

function resetForm() {
  form.name = ''
  form.type = 'node_offline'
  form.enabled = true
  form.channelIds = []
  form.forSeconds = 60
  form.cooldownSeconds = 3600
  form.notifyRecovery = true
  form.targetIds = []
  form.trafficValue = 10
  form.trafficUnit = GB
  form.trafficPeriod = 'day'
  form.failureCount = 5
  originalTrafficBytes.value = null
  trafficDirty.value = false
  modalError.value = null
  fieldErrors.value = {}
}

function openCreate() {
  editingRule.value = null
  resetForm()
  modalOpen.value = true
  void refreshChannelsOnly()
  void fetchOptionalTargets()
}

function openEdit(rule: AlertRule) {
  editingRule.value = rule
  resetForm()
  form.name = rule.name ?? ''
  form.type = rule.type
  form.enabled = rule.enabled
  form.channelIds = [...(rule.channel_ids ?? [])]
  form.forSeconds = rule.for_seconds ?? 0
  form.cooldownSeconds = rule.cooldown_seconds
  form.notifyRecovery = rule.notify_recovery
  form.targetIds = [...(rule.params?.target_ids ?? [])]
  form.trafficPeriod = rule.params?.traffic_period ?? 'day'
  form.failureCount = rule.params?.failure_count ?? 5

  const bytes = rule.params?.traffic_bytes ?? 0
  if (bytes > 0) {
    originalTrafficBytes.value = bytes
    if (bytes >= TB) {
      form.trafficUnit = TB
      form.trafficValue = Number((bytes / TB).toFixed(4))
    } else if (bytes >= GB) {
      form.trafficUnit = GB
      form.trafficValue = Number((bytes / GB).toFixed(4))
    } else {
      form.trafficUnit = MB
      form.trafficValue = Number((bytes / MB).toFixed(4))
    }
  }
  trafficDirty.value = false
  modalOpen.value = true
  void refreshChannelsOnly()
  void fetchOptionalTargets()
}

function handleTypeChange(nextType: AlertRuleType) {
  if (form.type !== nextType) {
    form.type = nextType
    if (!isEdit.value) {
      form.targetIds = []
    }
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

async function fetchAllTunnels(): Promise<Schemas['Tunnel'][]> {
  const all: Schemas['Tunnel'][] = []
  let page = 1
  while (page <= 50) {
    const res = await unwrap(api.GET('/tunnels', { params: { query: { page, page_size: 100 } } }))
    all.push(...res.items)
    if (all.length >= res.total || res.items.length === 0) break
    page += 1
  }
  return all
}

async function refreshChannelsOnly() {
  try {
    const res = await unwrap(api.GET('/alert-channels'))
    channels.value = res.items
  } catch {
    // 静默忽略，列表接口另有提示
  }
}

async function fetchData() {
  loading.value = true
  error.value = null
  try {
    const [rulesRes, channelsRes] = await Promise.all([
      unwrap(api.GET('/alert-rules')),
      unwrap(api.GET('/alert-channels')).catch((err) => {
        if (isNotImplemented(err)) return { items: [] as AlertChannel[] }
        throw err
      }),
    ])
    rules.value = rulesRes.items
    channels.value = channelsRes.items
  } catch (err) {
    error.value = err
  } finally {
    loading.value = false
  }
}

async function fetchOptionalTargets() {
  const [frpsRes, nodesRes, insRes, tunRes] = await Promise.all([
    unwrap(api.GET('/frps')).catch(() => null),
    fetchAllNodes().catch(() => null),
    unwrap(api.GET('/instances')).catch(() => null),
    fetchAllTunnels().catch(() => null),
  ])
  if (frpsRes) frpsList.value = frpsRes.items
  if (nodesRes) nodes.value = nodesRes
  if (insRes) instances.value = insRes.items
  if (tunRes) tunnels.value = tunRes
}

async function handleSave() {
  modalError.value = null
  fieldErrors.value = {}

  const name = form.name.trim()
  if (!name) {
    modalError.value = new Error('请输入规则名称')
    return
  }

  if (
    form.forSeconds === null ||
    !Number.isInteger(form.forSeconds) ||
    form.forSeconds < 0 ||
    form.forSeconds > 86400
  ) {
    modalError.value = new Error('持续时间必须为 0–86400 之间的整数（秒）')
    return
  }

  if (
    form.cooldownSeconds === null ||
    !Number.isInteger(form.cooldownSeconds) ||
    form.cooldownSeconds < 0 ||
    form.cooldownSeconds > 604800
  ) {
    modalError.value = new Error('冷却时间必须为 0–604800 之间的整数（秒）')
    return
  }

  const params: NonNullable<Schemas['AlertRuleFields']['params']> = {}
  if (supportsTargets.value && form.targetIds.length > 0) {
    params.target_ids = form.targetIds
  }
  if (form.type === 'traffic_threshold') {
    let bytes: number
    if (isEdit.value && !trafficDirty.value && originalTrafficBytes.value !== null) {
      bytes = originalTrafficBytes.value
    } else {
      if (form.trafficValue === null || !Number.isFinite(form.trafficValue) || form.trafficValue <= 0) {
        modalError.value = new Error('请填写大于 0 的有效流量阈值')
        return
      }
      bytes = Math.round(form.trafficValue * form.trafficUnit)
    }
    if (!Number.isFinite(bytes) || bytes < 1) {
      modalError.value = new Error('请填写有效的流量阈值（至少 1 字节）')
      return
    }
    params.traffic_bytes = bytes
    params.traffic_period = form.trafficPeriod
  }
  if (form.type === 'login_failed') {
    if (
      form.failureCount === null ||
      !Number.isInteger(form.failureCount) ||
      form.failureCount < 1
    ) {
      modalError.value = new Error('10 分钟内失败次数阈值必须为大于等于 1 的整数')
      return
    }
    params.failure_count = form.failureCount
  }

  if (editingRule.value?.enabled && !form.enabled) {
    const ok = await confirm({
      title: '停用告警规则',
      content: `确定要停用告警规则「${name}」？停用后将会静默结束正在进行中的告警，并作废尚未发送的待发通知。`,
      confirmText: '确认停用',
      danger: true,
    })
    if (!ok) return
  }

  saving.value = true
  try {
    if (editingRule.value) {
      const body: Schemas['AlertRuleFields'] = {
        name,
        enabled: form.enabled,
        channel_ids: form.channelIds,
        for_seconds: form.forSeconds,
        cooldown_seconds: form.cooldownSeconds,
        notify_recovery: form.notifyRecovery,
        params,
      }
      await unwrap(
        api.PATCH('/alert-rules/{id}', {
          params: { path: { id: editingRule.value.id } },
          body: body as Schemas['AlertRulePatch'],
        }),
      )
      message.success('告警规则已更新')
    } else {
      const body: Schemas['AlertRuleCreate'] = {
        name,
        type: form.type,
        enabled: form.enabled,
        channel_ids: form.channelIds,
        for_seconds: form.forSeconds,
        cooldown_seconds: form.cooldownSeconds,
        notify_recovery: form.notifyRecovery,
        params,
      }
      await unwrap(api.POST('/alert-rules', { body }))
      message.success('告警规则已创建')
    }
    modalOpen.value = false
    await fetchData()
  } catch (err) {
    modalError.value = err
    fieldErrors.value = getFieldErrors(err)
  } finally {
    saving.value = false
  }
}

async function toggleEnabled(rule: AlertRule, next: boolean) {
  if (!next) {
    const ok = await confirm({
      title: '停用告警规则',
      content: `确定要停用告警规则「${rule.name}」？停用后将会静默结束正在进行中的告警，并作废尚未发送的待发通知。`,
      confirmText: '确认停用',
      danger: true,
    })
    if (!ok) return
  }
  togglingId.value = rule.id
  try {
    await unwrap(
      api.PATCH('/alert-rules/{id}', {
        params: { path: { id: rule.id } },
        body: { enabled: next } as Schemas['AlertRulePatch'],
      }),
    )
    rule.enabled = next
    message.success(next ? '规则已启用' : '规则已停用')
  } catch (err) {
    error.value = err
  } finally {
    togglingId.value = null
  }
}

async function handleDelete(rule: AlertRule) {
  const ok = await confirm({
    title: '删除告警规则',
    content: `确定要删除告警规则「${rule.name}」？删除后将会静默结束正在进行中的告警，并作废尚未发送的待发通知。`,
    confirmText: '删除',
    danger: true,
  })
  if (!ok) return

  deletingId.value = rule.id
  try {
    await unwrap(api.DELETE('/alert-rules/{id}', { params: { path: { id: rule.id } } }))
    message.success('告警规则已删除')
    await fetchData()
  } catch (err) {
    error.value = err
  } finally {
    deletingId.value = null
  }
}

const columns: DataTableColumns<AlertRule> = [
  {
    title: '名称',
    key: 'name',
    minWidth: 140,
    ellipsis: { tooltip: true },
  },
  {
    title: '触发条件类型',
    key: 'type',
    width: 140,
    render: (row) => h(NTag, { size: 'small' }, { default: () => RULE_TYPE_LABELS[row.type] }),
  },
  {
    title: '状态',
    key: 'enabled',
    width: 190,
    render: (row) => {
      const switchNode = h(NSwitch, {
        value: row.enabled,
        size: 'small',
        'aria-label': `启用规则 ${row.name}`,
        loading: togglingId.value === row.id,
        'onUpdate:value': (val: boolean) => void toggleEnabled(row, val),
      })
      if (row.source_status === 'ok') {
        return switchNode
      }
      const isUnavailable = row.source_status === 'unavailable'
      const tagLabel = row.enabled
        ? isUnavailable
          ? '当前不会触发'
          : '部分可用'
        : isUnavailable
          ? '来源不可用'
          : '来源部分可用'
      return h('div', { class: 'rule-status-cell' }, [
        h('div', { class: 'rule-status-top' }, [
          switchNode,
          h(
            NTag,
            { size: 'small', type: row.enabled ? (isUnavailable ? 'error' : 'warning') : 'default' },
            { default: () => tagLabel },
          ),
        ]),
        row.source_message
          ? h(
              'span',
              {
                class:
                  row.enabled && isUnavailable
                    ? 'rule-source-msg-err'
                    : row.enabled
                      ? 'rule-source-msg-warn'
                      : 'rule-source-msg-muted',
              },
              row.source_message,
            )
          : null,
      ])
    },
  },
  {
    title: '规则参数',
    key: 'params',
    minWidth: 220,
    render: (row) => formatRuleCondition(row),
  },
  {
    title: '通知渠道',
    key: 'channel_ids',
    minWidth: 160,
    render: (row) => {
      const ids = row.channel_ids ?? []
      if (ids.length === 0) return h('span', { class: 'muted' }, '未绑定渠道')
      return h(
        NSpace,
        { size: 4 },
        () =>
          ids.map((id) =>
            h(
              NTag,
              { size: 'small', bordered: false },
              { default: () => channelNameMap.value[id] ?? id },
            ),
          ),
      )
    },
  },
  {
    title: '操作',
    key: 'actions',
    width: 150,
    render: (row) =>
      h(NSpace, { size: 4 }, () => [
        h(
          NButton,
          {
            size: 'small',
            quaternary: true,
            onClick: (e: MouseEvent) => {
              e.stopPropagation()
              openEdit(row)
            },
          },
          { icon: () => h(NIcon, { component: Pencil, 'aria-hidden': 'true' }), default: () => '编辑' },
        ),
        h(
          NButton,
          {
            size: 'small',
            quaternary: true,
            type: 'error',
            loading: deletingId.value === row.id,
            onClick: (e: MouseEvent) => {
              e.stopPropagation()
              void handleDelete(row)
            },
          },
          { icon: () => h(NIcon, { component: Trash2, 'aria-hidden': 'true' }), default: () => '删除' },
        ),
      ]),
  },
]

onMounted(() => {
  void fetchData()
  void fetchOptionalTargets()
})

defineExpose({
  refreshChannels: refreshChannelsOnly,
})
</script>

<template>
  <div class="rules-panel">
    <ErrorAlert :error="error" retryable @retry="fetchData" />

    <ResponsiveTable
      :columns="columns"
      :data="rules"
      :row-key="(row) => row.id"
      :loading="loading"
      :scroll-x="1060"
      empty-title="暂无告警规则"
      empty-description="先创建至少一个通知渠道，再配置节点离线、隧道错误或流量超限规则。"
    >
      <template #toolbar>
        <span class="rules-count">共 {{ rules.length }} 条告警规则</span>
        <NSpace size="small">
          <NButton size="small" :loading="loading" @click="fetchData">
            <template #icon>
              <NIcon :component="RefreshCw" aria-hidden="true" />
            </template>
            刷新
          </NButton>
          <NButton size="small" type="primary" @click="openCreate">
            <template #icon>
              <NIcon :component="Plus" aria-hidden="true" />
            </template>
            新建规则
          </NButton>
        </NSpace>
      </template>

      <template #card="{ item }">
        <div class="rule-card">
          <div class="rule-card-head">
            <span class="rule-card-name">{{ item.name }}</span>
            <NSpace size="small">
              <NTag size="small">{{ RULE_TYPE_LABELS[item.type] }}</NTag>
              <StatusBadge kind="enabled" :value="item.enabled" />
              <NTag
                v-if="item.enabled && item.source_status === 'unavailable'"
                type="error"
                size="small"
              >
                当前不会触发
              </NTag>
              <NTag
                v-else-if="item.enabled && item.source_status === 'partial'"
                type="warning"
                size="small"
              >
                部分可用
              </NTag>
            </NSpace>
          </div>
          <NAlert
            v-if="item.source_status !== 'ok'"
            :type="item.enabled ? (item.source_status === 'unavailable' ? 'error' : 'warning') : 'info'"
            class="rule-card-source-alert"
          >
            <strong>
              {{
                item.enabled
                  ? item.source_status === 'unavailable'
                    ? '当前不会触发'
                    : '来源部分可用'
                  : item.source_status === 'unavailable'
                    ? '来源不可用'
                    : '来源部分可用'
              }}：
            </strong>
            <span>{{ item.source_message || '依赖的数据来源状态异常' }}</span>
          </NAlert>
          <div class="rule-card-cond">{{ formatRuleCondition(item) }}</div>
          <div class="rule-card-channels">
            <span v-if="!item.channel_ids?.length">未绑定通知渠道</span>
            <NTag
              v-for="cid in item.channel_ids ?? []"
              :key="cid"
              size="small"
              :bordered="false"
            >
              {{ channelNameMap[cid] ?? cid }}
            </NTag>
          </div>
        </div>
      </template>

      <template #card-actions="{ item }">
        <NButton
          size="small"
          secondary
          :loading="togglingId === item.id"
          @click="toggleEnabled(item, !item.enabled)"
        >
          {{ item.enabled ? '停用' : '启用' }}
        </NButton>
        <NButton size="small" secondary @click="openEdit(item)">编辑</NButton>
        <NButton size="small" type="error" secondary :loading="deletingId === item.id" @click="handleDelete(item)">
          删除
        </NButton>
      </template>
    </ResponsiveTable>

    <NModal
      :show="modalOpen"
      preset="card"
      :title="isEdit ? '编辑告警规则' : '新建告警规则'"
      :aria-label="isEdit ? '编辑告警规则' : '新建告警规则'"
      :mask-closable="!saving"
      :closable="!saving"
      style="width: min(580px, calc(100vw - 24px))"
      @update:show="(val) => !val && !saving && (modalOpen = false)"
    >
      <ErrorAlert :error="modalError" />

      <NAlert
        v-if="editingRule && editingRule.source_status !== 'ok'"
        :type="
          editingRule.enabled
            ? editingRule.source_status === 'unavailable'
              ? 'error'
              : 'warning'
            : 'info'
        "
        :title="
          editingRule.enabled
            ? editingRule.source_status === 'unavailable'
              ? '规则已启用，但当前不会触发'
              : '规则已启用，数据来源部分可用'
            : editingRule.source_status === 'unavailable'
              ? '数据来源当前不可用'
              : '数据来源部分可用'
        "
        class="rule-modal-source-alert"
      >
        {{
          editingRule.source_message ||
          (editingRule.source_status === 'unavailable'
            ? '规则依赖的数据来源当前不可用，暂不会触发告警。'
            : '规则依赖的部分数据来源不可用，仅可用部分可触发告警。')
        }}
      </NAlert>

      <NForm label-placement="top" @submit.prevent="handleSave">
        <NFormItem
          label="规则名称"
          required
          :validation-status="fieldErrors.name ? 'error' : undefined"
          :feedback="fieldErrors.name"
        >
          <NInput v-model:value="form.name" placeholder="例如：核心节点离线告警" maxlength="64" />
        </NFormItem>

        <NFormItem
          label="规则类型"
          required
          :feedback="RULE_TYPE_DESCRIPTIONS[form.type]"
        >
          <NSelect
            :value="form.type"
            :options="RULE_TYPE_OPTIONS"
            :disabled="isEdit"
            @update:value="(v) => handleTypeChange(v as AlertRuleType)"
          />
        </NFormItem>

        <NFormItem label="通知渠道（可多选）">
          <NSelect
            v-model:value="form.channelIds"
            :options="channelOptions"
            multiple
            filterable
            placeholder="选择接收通知的渠道"
          />
        </NFormItem>

        <NFormItem
          v-if="supportsTargets"
          label="限定对象（留空表示监控全部）"
        >
          <NSelect
            v-model:value="form.targetIds"
            :options="targetOptions"
            multiple
            filterable
            tag
            placeholder="留空监控全部，或选择/输入目标 ID"
          />
        </NFormItem>

        <template v-if="form.type === 'traffic_threshold'">
          <div class="threshold-row">
            <NFormItem label="统计周期" required class="threshold-period">
              <NSelect v-model:value="form.trafficPeriod" :options="TRAFFIC_PERIOD_OPTIONS" />
            </NFormItem>
            <NFormItem label="流量阈值" required class="threshold-val">
              <NInputNumber
                :value="form.trafficValue"
                :min="0.01"
                :precision="4"
                style="width: 100%"
                @update:value="(v) => { form.trafficValue = v; trafficDirty = true }"
              />
            </NFormItem>
            <NFormItem label="单位" required class="threshold-unit">
              <NSelect
                :value="form.trafficUnit"
                :options="TRAFFIC_UNIT_OPTIONS"
                @update:value="(v) => { form.trafficUnit = v; trafficDirty = true }"
              />
            </NFormItem>
          </div>
          <p v-if="isEdit && !trafficDirty && originalTrafficBytes !== null" class="threshold-exact-hint">
            当前精确阈值：{{ formatBytes(originalTrafficBytes) }}（{{ originalTrafficBytes.toLocaleString() }} 字节）；未修改阈值数值或单位时将保持原精确字节数不变。
          </p>
        </template>

        <NFormItem v-if="form.type === 'login_failed'" label="10 分钟内失败次数阈值" required>
          <NInputNumber
            v-model:value="form.failureCount"
            :min="1"
            :max="1000"
            :precision="0"
            style="width: 100%"
          />
        </NFormItem>

        <div class="timing-row">
          <NFormItem label="持续时间（秒）" feedback="避免瞬时抖动误报，0 为立即触发" class="timing-col">
            <NInputNumber
              v-model:value="form.forSeconds"
              :min="0"
              :max="86400"
              :precision="0"
              style="width: 100%"
            />
          </NFormItem>
          <NFormItem label="冷却时间（秒）" feedback="同一对象重复告警最小间隔" class="timing-col">
            <NInputNumber
              v-model:value="form.cooldownSeconds"
              :min="0"
              :max="604800"
              :precision="0"
              style="width: 100%"
            />
          </NFormItem>
        </div>

        <div class="switches-row">
          <NFormItem label="启用规则">
            <NSwitch v-model:value="form.enabled" aria-label="启用规则" />
          </NFormItem>
          <NFormItem label="恢复时发送通知">
            <NSwitch v-model:value="form.notifyRecovery" aria-label="恢复时发送通知" />
          </NFormItem>
        </div>
      </NForm>

      <template #footer>
        <NSpace justify="end">
          <NButton :disabled="saving" @click="modalOpen = false">取消</NButton>
          <NButton type="primary" :loading="saving" @click="handleSave">
            {{ isEdit ? '保存修改' : '创建规则' }}
          </NButton>
        </NSpace>
      </template>
    </NModal>
  </div>
</template>

<style scoped>
.rules-panel {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.rules-count {
  font-size: 13px;
  color: var(--zfrp-text-muted);
}

:deep(.rule-status-cell) {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

:deep(.rule-status-top) {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
}

:deep(.rule-source-msg-err) {
  font-size: 12px;
  line-height: 1.4;
  color: var(--zfrp-danger);
  overflow-wrap: anywhere;
}

:deep(.rule-source-msg-warn) {
  font-size: 12px;
  line-height: 1.4;
  color: var(--zfrp-warning);
  overflow-wrap: anywhere;
}

:deep(.rule-source-msg-muted) {
  font-size: 12px;
  line-height: 1.4;
  color: var(--zfrp-text-muted);
  overflow-wrap: anywhere;
}

.rule-card-source-alert {
  margin: 2px 0;
}

.rule-modal-source-alert {
  margin-bottom: 12px;
}

.rule-card {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.rule-card-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.rule-card-name {
  font-weight: 600;
  font-size: 14px;
}

.rule-card-cond {
  font-size: 13px;
  color: var(--zfrp-text-muted);
  overflow-wrap: anywhere;
}

.rule-card-channels {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.threshold-row,
.timing-row {
  display: flex;
  gap: 12px;
}

.threshold-period {
  flex: 1 1 150px;
}

.threshold-val {
  flex: 1 1 130px;
}

.threshold-unit {
  flex: 0 0 96px;
}

.threshold-exact-hint {
  margin: -8px 0 12px;
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.timing-col {
  flex: 1 1 50%;
}

.switches-row {
  display: flex;
  flex-wrap: wrap;
  gap: 8px 32px;
}

@media (max-width: 767px) {
  .threshold-row,
  .timing-row {
    flex-direction: column;
    gap: 0;
  }

  .threshold-period,
  .threshold-val,
  .threshold-unit,
  .timing-col {
    flex: initial;
  }
}
</style>
