<script setup lang="ts">
import { Pencil, Plus, RefreshCw, Send, Trash2 } from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NCheckbox,
  NDynamicTags,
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
import { api, getErrorMessage, getFieldErrors, unwrap, type Schemas } from '@/api/client'
import { ErrorAlert, ResponsiveTable, StatusBadge } from '@/components'
import { useConfirm } from '@/composables/useConfirm'
import { formatDateTime } from '@/utils/format'
import {
  buildAlertChannelPayload,
  isEmailConnChanged,
  isWebhookUrlChanged,
  type AlertChannelFormState,
  type AlertChannelWithError,
} from './alertChannelPayload'
import {
  CHANNEL_TYPE_LABELS,
  EMAIL_SECURITY_LABELS,
  type AlertChannelType,
} from './alertMeta'

type AlertChannel = AlertChannelWithError

const emit = defineEmits<{
  changed: []
}>()

const TYPE_OPTIONS: SelectOption[] = [
  { label: 'Telegram 机器人', value: 'telegram' },
  { label: '邮件（SMTP）', value: 'email' },
  { label: 'Webhook 回调', value: 'webhook' },
]

const SECURITY_OPTIONS: SelectOption[] = [
  { label: 'STARTTLS（推荐，常用端口 587）', value: 'starttls' },
  { label: 'SSL / TLS（常用端口 465）', value: 'tls' },
  { label: '不加密（仅内网调试）', value: 'none' },
]

const message = useMessage()
const confirm = useConfirm()

const loading = ref(false)
const saving = ref(false)
const testingIds = reactive<Record<string, boolean>>({})
const deletingId = ref<string | null>(null)
const error = ref<unknown>(null)
const testFailure = ref<{ channelName: string; err: unknown } | null>(null)
const channels = ref<AlertChannel[]>([])

const modalOpen = ref(false)
const editingChannel = ref<AlertChannel | null>(null)
const modalError = ref<unknown>(null)
const fieldErrors = ref<Record<string, string>>({})

const form = reactive<AlertChannelFormState>({
  name: '',
  type: 'telegram' as AlertChannelType,
  enabled: true,
  // Telegram
  tgChatId: '',
  tgBotToken: '',
  // Email
  emailHost: '',
  emailPort: 587 as number | null,
  emailSecurity: 'starttls' as 'starttls' | 'tls' | 'none',
  emailUsername: '',
  emailPassword: '',
  emailClearPassword: false,
  emailFrom: '',
  emailTo: [] as string[],
  // Webhook
  webhookUrl: '',
  webhookSecret: '',
  webhookClearSecret: false,
})

const isEdit = computed(() => editingChannel.value !== null)

const emailConnChanged = computed(() => isEmailConnChanged(form, editingChannel.value))

const emailMustReenterPassword = computed(
  () => emailConnChanged.value && Boolean(editingChannel.value?.email?.has_password),
)

const webhookUrlChanged = computed(() => isWebhookUrlChanged(form, editingChannel.value))

const webhookMustReenterSecret = computed(
  () => webhookUrlChanged.value && Boolean(editingChannel.value?.webhook?.has_signing_secret),
)

function resetForm() {
  form.name = ''
  form.type = 'telegram'
  form.enabled = true
  form.tgChatId = ''
  form.tgBotToken = ''
  form.emailHost = ''
  form.emailPort = 587
  form.emailSecurity = 'starttls'
  form.emailUsername = ''
  form.emailPassword = ''
  form.emailClearPassword = false
  form.emailFrom = ''
  form.emailTo = []
  form.webhookUrl = ''
  form.webhookSecret = ''
  form.webhookClearSecret = false
  modalError.value = null
  fieldErrors.value = {}
}

function openCreate() {
  editingChannel.value = null
  resetForm()
  modalOpen.value = true
}

function openEdit(channel: AlertChannel) {
  editingChannel.value = channel
  resetForm()
  form.name = channel.name ?? ''
  form.type = channel.type
  form.enabled = channel.enabled

  if (channel.type === 'telegram' && channel.telegram) {
    form.tgChatId = channel.telegram.chat_id
  } else if (channel.type === 'email' && channel.email) {
    form.emailHost = channel.email.host
    form.emailPort = channel.email.port
    form.emailSecurity = channel.email.security
    form.emailUsername = channel.email.username ?? ''
    form.emailFrom = channel.email.from
    form.emailTo = [...channel.email.to]
  }
  modalOpen.value = true
}

async function fetchChannels() {
  loading.value = true
  error.value = null
  try {
    const res = await unwrap(api.GET('/alert-channels'))
    channels.value = res.items
  } catch (err) {
    error.value = err
  } finally {
    loading.value = false
  }
}

function buildPayload(): Record<string, unknown> | null {
  const { payload, errorMessage } = buildAlertChannelPayload(form, editingChannel.value)
  if (errorMessage) {
    modalError.value = new Error(errorMessage)
    return null
  }
  return payload ?? null
}

async function handleSave() {
  modalError.value = null
  fieldErrors.value = {}
  const payload = buildPayload()
  if (!payload) return

  saving.value = true
  try {
    if (editingChannel.value) {
      await unwrap(
        api.PATCH('/alert-channels/{id}', {
          params: { path: { id: editingChannel.value.id } },
          body: payload as Schemas['AlertChannelPatch'],
        }),
      )
      message.success('通知渠道已更新')
    } else {
      await unwrap(
        api.POST('/alert-channels', {
          body: payload as unknown as Schemas['AlertChannelCreate'],
        }),
      )
      message.success('通知渠道已创建')
    }
    modalOpen.value = false
    emit('changed')
    await fetchChannels()
  } catch (err) {
    modalError.value = err
    fieldErrors.value = getFieldErrors(err)
  } finally {
    saving.value = false
  }
}

async function handleTest(channel: AlertChannel) {
  testingIds[channel.id] = true
  const chName = channel.name || channel.id
  if (testFailure.value?.channelName === chName) {
    testFailure.value = null
  }
  let testSucceeded = false
  try {
    await unwrap(
      api.POST('/alert-channels/{id}/test', {
        params: { path: { id: channel.id } },
      }),
    )
    testSucceeded = true
  } catch (err) {
    testFailure.value = { channelName: chName, err }
    message.error(`渠道「${chName}」测试发送失败：${getErrorMessage(err)}`)
  } finally {
    delete testingIds[channel.id]
  }
  await fetchChannels()
  if (testSucceeded) {
    const refreshed = channels.value.find((c) => c.id === channel.id)
    if (refreshed?.last_error) {
      message.warning(`渠道「${chName}」测试投递存在异常：${refreshed.last_error}`)
    } else {
      message.success(`渠道「${chName}」测试通知发送成功`)
    }
  }
}

async function handleDelete(channel: AlertChannel) {
  const ok = await confirm({
    title: '删除通知渠道',
    content: `确定要删除通知渠道「${channel.name}」？已关联该渠道的告警规则将不再通过此渠道发送通知。`,
    confirmText: '删除',
    danger: true,
  })
  if (!ok) return

  deletingId.value = channel.id
  try {
    await unwrap(
      api.DELETE('/alert-channels/{id}', {
        params: { path: { id: channel.id } },
      }),
    )
    message.success('通知渠道已删除')
    emit('changed')
    await fetchChannels()
  } catch (err) {
    error.value = err
  } finally {
    deletingId.value = null
  }
}

function renderChannelSummary(ch: AlertChannel): string {
  if (ch.type === 'telegram' && ch.telegram) {
    return `Chat ID: ${ch.telegram.chat_id}`
  }
  if (ch.type === 'email' && ch.email) {
    return `${ch.email.host}:${ch.email.port} (${EMAIL_SECURITY_LABELS[ch.email.security]}) → ${ch.email.to.join(', ')}`
  }
  if (ch.type === 'webhook' && ch.webhook) {
    return ch.webhook.url_host ? `目标主机：${ch.webhook.url_host}` : '已配置回调地址'
  }
  return '—'
}

function renderSecretStatus(ch: AlertChannel): { label: string; set: boolean } {
  if (ch.type === 'telegram') {
    const set = Boolean(ch.telegram?.has_bot_token)
    return { label: set ? 'Bot Token：已设置' : 'Bot Token：未设置', set }
  }
  if (ch.type === 'email') {
    const set = Boolean(ch.email?.has_password)
    return { label: set ? 'SMTP 密码：已设置' : 'SMTP 密码：未设置', set }
  }
  const set = Boolean(ch.webhook?.has_signing_secret)
  return { label: set ? '签名密钥：已设置' : '签名密钥：未设置', set }
}

const columns: DataTableColumns<AlertChannel> = [
  {
    title: '名称',
    key: 'name',
    minWidth: 140,
    ellipsis: { tooltip: true },
  },
  {
    title: '类型',
    key: 'type',
    width: 120,
    render: (row) => h(NTag, { size: 'small' }, { default: () => CHANNEL_TYPE_LABELS[row.type] }),
  },
  {
    title: '状态',
    key: 'enabled',
    width: 96,
    render: (row) => h(StatusBadge, { kind: 'enabled', value: row.enabled }),
  },
  {
    title: '配置摘要',
    key: 'summary',
    minWidth: 220,
    render: (row) => h('span', { class: 'channel-summary' }, renderChannelSummary(row)),
  },
  {
    title: '凭据状态',
    key: 'secret',
    width: 156,
    render: (row) => {
      const s = renderSecretStatus(row)
      return h(
        NTag,
        { size: 'small', type: s.set ? 'success' : 'default', bordered: false },
        { default: () => s.label },
      )
    },
  },
  {
    title: '最近错误',
    key: 'last_error',
    minWidth: 200,
    render: (row) => {
      if (!row.last_error) {
        return h('span', { class: 'channel-err-ok' }, '无错误')
      }
      return h('div', { class: 'channel-err-cell' }, [
        h('span', { class: 'channel-err-text' }, row.last_error),
        row.last_error_at
          ? h('span', { class: 'mono channel-err-time' }, formatDateTime(row.last_error_at))
          : null,
      ])
    },
  },
  {
    title: '更新时间',
    key: 'updated_at',
    width: 170,
    render: (row) => h('span', { class: 'mono' }, formatDateTime(row.updated_at)),
  },
  {
    title: '操作',
    key: 'actions',
    width: 220,
    render: (row) =>
      h(NSpace, { size: 4 }, () => [
        h(
          NButton,
          {
            size: 'small',
            secondary: true,
            loading: Boolean(testingIds[row.id]),
            onClick: (e: MouseEvent) => {
              e.stopPropagation()
              void handleTest(row)
            },
          },
          {
            icon: () => h(NIcon, { component: Send, 'aria-hidden': 'true' }),
            default: () => '测试',
          },
        ),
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
          {
            icon: () => h(NIcon, { component: Pencil, 'aria-hidden': 'true' }),
            default: () => '编辑',
          },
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
          {
            icon: () => h(NIcon, { component: Trash2, 'aria-hidden': 'true' }),
            default: () => '删除',
          },
        ),
      ]),
  },
]

onMounted(() => {
  void fetchChannels()
})
</script>

<template>
  <div class="channels-panel">
    <ErrorAlert :error="error" retryable @retry="fetchChannels" />
    <ErrorAlert
      v-if="testFailure"
      :error="testFailure.err"
      :title="`渠道「${testFailure.channelName}」测试通知发送失败`"
      closable
      @close="testFailure = null"
    />

    <ResponsiveTable
      :columns="columns"
      :data="channels"
      :row-key="(row) => row.id"
      :loading="loading"
      :scroll-x="1040"
      empty-title="暂无通知渠道"
      empty-description="添加 Telegram、邮件或 Webhook 渠道后，可用于告警规则通知与发送测试。"
    >
      <template #toolbar>
        <span class="channels-count">共 {{ channels.length }} 个通知渠道（密钥只写不读）</span>
        <NSpace size="small">
          <NButton size="small" :loading="loading" @click="fetchChannels">
            <template #icon>
              <NIcon :component="RefreshCw" aria-hidden="true" />
            </template>
            刷新
          </NButton>
          <NButton size="small" type="primary" @click="openCreate">
            <template #icon>
              <NIcon :component="Plus" aria-hidden="true" />
            </template>
            新建渠道
          </NButton>
        </NSpace>
      </template>

      <template #card="{ item }">
        <div class="channel-card">
          <div class="channel-card-head">
            <span class="channel-card-name">{{ item.name }}</span>
            <NSpace size="small">
              <NTag size="small">{{ CHANNEL_TYPE_LABELS[item.type] }}</NTag>
              <StatusBadge kind="enabled" :value="item.enabled" />
            </NSpace>
          </div>
          <div class="channel-card-summary">{{ renderChannelSummary(item) }}</div>
          <div class="channel-card-meta">
            <NTag size="small" :type="renderSecretStatus(item).set ? 'success' : 'default'" :bordered="false">
              {{ renderSecretStatus(item).label }}
            </NTag>
            <span class="mono">{{ formatDateTime(item.updated_at) }}</span>
          </div>
          <NAlert v-if="item.last_error" type="warning" class="channel-card-err">
            <div>{{ item.last_error }}</div>
            <div v-if="item.last_error_at" class="mono channel-err-time">
              记录时间：{{ formatDateTime(item.last_error_at) }}
            </div>
          </NAlert>
        </div>
      </template>

      <template #card-actions="{ item }">
        <NButton size="small" secondary :loading="Boolean(testingIds[item.id])" @click="handleTest(item)">
          发送测试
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
      :title="isEdit ? '编辑通知渠道' : '新建通知渠道'"
      :aria-label="isEdit ? '编辑通知渠道' : '新建通知渠道'"
      :mask-closable="!saving"
      :closable="!saving"
      style="width: min(560px, calc(100vw - 24px))"
      @update:show="(val) => !val && !saving && (modalOpen = false)"
    >
      <ErrorAlert :error="modalError" />

      <NForm label-placement="top" @submit.prevent="handleSave">
        <NFormItem
          label="渠道名称"
          required
          :validation-status="fieldErrors.name ? 'error' : undefined"
          :feedback="fieldErrors.name"
        >
          <NInput v-model:value="form.name" placeholder="例如：运维 Telegram 群" maxlength="64" />
        </NFormItem>

        <NFormItem label="渠道类型" required>
          <NSelect v-model:value="form.type" :options="TYPE_OPTIONS" :disabled="isEdit" />
        </NFormItem>

        <NFormItem label="启用状态">
          <NSwitch v-model:value="form.enabled" aria-label="启用状态" />
        </NFormItem>

        <template v-if="form.type === 'telegram'">
          <NFormItem
            label="Chat ID"
            required
            :validation-status="fieldErrors['telegram.chat_id'] ? 'error' : undefined"
            :feedback="fieldErrors['telegram.chat_id']"
          >
            <NInput v-model:value="form.tgChatId" placeholder="-1001234567890 或用户 ID" />
          </NFormItem>

          <NFormItem
            label="Bot Token（只写不读）"
            :required="!isEdit"
            :validation-status="fieldErrors['telegram.bot_token'] ? 'error' : undefined"
            :feedback="fieldErrors['telegram.bot_token']"
          >
            <div class="secret-field">
              <div v-if="isEdit" class="secret-status-row">
                <NTag
                  size="small"
                  :type="editingChannel?.telegram?.has_bot_token ? 'success' : 'default'"
                >
                  {{ editingChannel?.telegram?.has_bot_token ? '已设置' : '未设置' }}
                </NTag>
              </div>
              <NInput
                v-model:value="form.tgBotToken"
                type="password"
                show-password-on="click"
                :placeholder="isEdit ? '留空表示保持原有 Token 不变' : '输入 BotFather 提供的 Token'"
              />
            </div>
          </NFormItem>
        </template>

        <template v-else-if="form.type === 'email'">
          <NFormItem
            label="SMTP 主机"
            required
            :validation-status="fieldErrors['email.host'] ? 'error' : undefined"
            :feedback="fieldErrors['email.host']"
          >
            <NInput v-model:value="form.emailHost" placeholder="smtp.example.com" />
          </NFormItem>

          <div class="email-row">
            <NFormItem label="端口" required class="email-port">
              <NInputNumber
                v-model:value="form.emailPort"
                :min="1"
                :max="65535"
                :precision="0"
                style="width: 100%"
              />
            </NFormItem>
            <NFormItem label="加密方式" required class="email-sec">
              <NSelect v-model:value="form.emailSecurity" :options="SECURITY_OPTIONS" />
            </NFormItem>
          </div>

          <NFormItem label="SMTP 用户名">
            <NInput v-model:value="form.emailUsername" placeholder="可选，留空表示无需认证" />
          </NFormItem>

          <NFormItem
            label="SMTP 密码（只写不读）"
            :required="emailMustReenterPassword && !form.emailClearPassword"
            :validation-status="
              fieldErrors['email.password']
                ? 'error'
                : emailMustReenterPassword
                  ? 'warning'
                  : undefined
            "
            :feedback="
              fieldErrors['email.password'] ||
              (emailMustReenterPassword
                ? '已修改邮件主机、端口、加密方式或用户名，必须重新输入密码（或勾选清除密码）'
                : emailConnChanged
                  ? '已修改邮件连接参数；未启用密码时将提交空字符串，如需认证请填写密码'
                  : undefined)
            "
          >
            <div class="secret-field">
              <div v-if="isEdit" class="secret-status-row">
                <NTag
                  size="small"
                  :type="editingChannel?.email?.has_password ? 'success' : 'default'"
                >
                  {{ editingChannel?.email?.has_password ? '已设置' : '未设置' }}
                </NTag>
                <NCheckbox
                  v-if="editingChannel?.email?.has_password"
                  v-model:checked="form.emailClearPassword"
                >
                  清除已保存的密码
                </NCheckbox>
              </div>
              <NInput
                v-model:value="form.emailPassword"
                type="password"
                show-password-on="click"
                :disabled="form.emailClearPassword"
                :placeholder="
                  emailMustReenterPassword
                    ? '已修改邮件配置，请重新输入 SMTP 密码（或勾选清除）'
                    : emailConnChanged
                      ? '输入 SMTP 密码（留空则显式提交空字符串，适用于无认证 SMTP）'
                      : isEdit
                        ? '留空表示保持原有密码不变'
                        : '输入 SMTP 密码或授权码'
                "
              />
            </div>
          </NFormItem>

          <NFormItem
            label="发件人邮箱"
            required
            :validation-status="fieldErrors['email.from'] ? 'error' : undefined"
            :feedback="fieldErrors['email.from']"
          >
            <NInput v-model:value="form.emailFrom" placeholder="alerts@example.com" />
          </NFormItem>

          <NFormItem
            label="收件人列表（按回车添加多个）"
            required
            :validation-status="fieldErrors['email.to'] ? 'error' : undefined"
            :feedback="fieldErrors['email.to']"
          >
            <NDynamicTags v-model:value="form.emailTo" />
          </NFormItem>
        </template>

        <template v-else>
          <NFormItem
            label="Webhook 地址（只写不读）"
            :required="!isEdit"
            :validation-status="fieldErrors['webhook.url'] ? 'error' : undefined"
            :feedback="fieldErrors['webhook.url']"
          >
            <div class="secret-field">
              <div v-if="isEdit" class="secret-status-row">
                <NTag
                  size="small"
                  :type="editingChannel?.webhook?.url_host ? 'success' : 'default'"
                >
                  {{
                    editingChannel?.webhook?.url_host
                      ? `已设置（目标主机：${editingChannel.webhook.url_host}）`
                      : '已设置'
                  }}
                </NTag>
              </div>
              <NInput
                v-model:value="form.webhookUrl"
                :placeholder="isEdit ? '留空保持原地址不变；输入新 URL 将覆盖（地址可能含密钥）' : 'https://hooks.example.com/...'"
              />
            </div>
          </NFormItem>

          <NFormItem
            label="HMAC 签名密钥（只写不读，可选）"
            :required="webhookMustReenterSecret && !form.webhookClearSecret"
            :validation-status="
              fieldErrors['webhook.signing_secret']
                ? 'error'
                : webhookMustReenterSecret
                  ? 'warning'
                  : undefined
            "
            :feedback="
              fieldErrors['webhook.signing_secret'] ||
              (webhookMustReenterSecret
                ? '已修改 Webhook 地址，必须重新输入签名密钥（或勾选清除签名密钥）'
                : webhookUrlChanged
                  ? '已修改 Webhook 地址；未启用签名时将提交空字符串，如需签名请填写密钥'
                  : undefined)
            "
          >
            <div class="secret-field">
              <div v-if="isEdit" class="secret-status-row">
                <NTag
                  size="small"
                  :type="editingChannel?.webhook?.has_signing_secret ? 'success' : 'default'"
                >
                  {{ editingChannel?.webhook?.has_signing_secret ? '已设置' : '未设置' }}
                </NTag>
                <NCheckbox
                  v-if="editingChannel?.webhook?.has_signing_secret"
                  v-model:checked="form.webhookClearSecret"
                >
                  清除签名密钥
                </NCheckbox>
              </div>
              <NInput
                v-model:value="form.webhookSecret"
                type="password"
                show-password-on="click"
                :disabled="form.webhookClearSecret"
                :placeholder="
                  webhookMustReenterSecret
                    ? '已修改 Webhook 地址，请重新输入签名密钥（或勾选清除）'
                    : webhookUrlChanged
                      ? '留空将显式提交空字符串（不启用签名校验）'
                      : isEdit
                        ? '留空表示保持原有签名密钥不变'
                        : '设置后请求将附带 X-ZFrp-Signature 头'
                "
              />
            </div>
          </NFormItem>
        </template>
      </NForm>

      <template #footer>
        <NSpace justify="end">
          <NButton :disabled="saving" @click="modalOpen = false">取消</NButton>
          <NButton type="primary" :loading="saving" @click="handleSave">
            {{ isEdit ? '保存修改' : '创建渠道' }}
          </NButton>
        </NSpace>
      </template>
    </NModal>
  </div>
</template>

<style scoped>
.channels-panel {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.channels-count {
  font-size: 13px;
  color: var(--zfrp-text-muted);
}

:deep(.channel-summary) {
  overflow-wrap: anywhere;
  font-size: 13px;
}

:deep(.channel-err-ok) {
  font-size: 12.5px;
  color: var(--zfrp-text-muted);
}

:deep(.channel-err-cell) {
  display: flex;
  flex-direction: column;
  gap: 2px;
}

:deep(.channel-err-text) {
  font-size: 12.5px;
  line-height: 1.45;
  color: var(--zfrp-warning);
  overflow-wrap: anywhere;
}

:deep(.channel-err-time),
.channel-err-time {
  font-size: 11.5px;
  color: var(--zfrp-text-muted);
}

.channel-card-err {
  margin-top: 2px;
}

.channel-card {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.channel-card-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.channel-card-name {
  font-weight: 600;
  font-size: 14px;
}

.channel-card-summary {
  font-size: 13px;
  color: var(--zfrp-text-muted);
  overflow-wrap: anywhere;
}

.channel-card-meta {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 6px 12px;
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.secret-field {
  width: 100%;
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.secret-status-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 10px;
}

.email-row {
  display: flex;
  gap: 12px;
}

.email-port {
  flex: 0 0 130px;
}

.email-sec {
  flex: 1 1 auto;
}

@media (max-width: 767px) {
  .email-row {
    flex-direction: column;
    gap: 0;
  }

  .email-port {
    flex: initial;
  }
}
</style>
