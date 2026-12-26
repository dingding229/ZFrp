<script setup lang="ts">
import { RotateCcw, Save } from 'lucide-vue-next'
import {
  NButton,
  NCard,
  NForm,
  NFormItem,
  NGrid,
  NGi,
  NIcon,
  NInput,
  NInputNumber,
  NSelect,
  NSpace,
  NSpin,
  useMessage,
  type FormInst,
  type FormRules,
} from 'naive-ui'
import { computed, onMounted, reactive, ref } from 'vue'
import { api, getFieldErrors, unwrap, type Schemas } from '@/api/client'
import { EmptyState, ErrorAlert } from '@/components'

const message = useMessage()
const formRef = ref<FormInst | null>(null)
const loading = ref(false)
const saving = ref(false)
const loadError = ref<unknown>(null)
const saveError = ref<unknown>(null)
const serverFieldErrors = ref<Record<string, string>>({})

const original = ref<Schemas['Settings'] | null>(null)
const form = reactive<Schemas['Settings']>({
  public_url: '',
  timezone: 'Asia/Shanghai',
  frp_download_mirror: '',
  event_retention_days: 30,
  audit_retention_days: 90,
  hourly_stats_days: 30,
  daily_stats_days: 365,
})

const COMMON_TIMEZONES = [
  'Asia/Shanghai',
  'Asia/Hong_Kong',
  'Asia/Taipei',
  'Asia/Tokyo',
  'Asia/Singapore',
  'UTC',
  'Europe/London',
  'Europe/Berlin',
  'America/New_York',
  'America/Los_Angeles',
].map((tz) => ({ label: tz, value: tz }))

const rules: FormRules = {
  timezone: [{ required: true, message: '请选择或输入 IANA 时区', trigger: ['blur', 'change'] }],
  event_retention_days: [
    { type: 'number', required: true, min: 1, max: 3650, message: '范围 1–3650 天', trigger: 'blur' },
  ],
  audit_retention_days: [
    { type: 'number', required: true, min: 1, max: 3650, message: '范围 1–3650 天', trigger: 'blur' },
  ],
  hourly_stats_days: [
    { type: 'number', required: true, min: 1, max: 365, message: '范围 1–365 天', trigger: 'blur' },
  ],
  daily_stats_days: [
    { type: 'number', required: true, min: 1, max: 3650, message: '范围 1–3650 天', trigger: 'blur' },
  ],
}

const dirtyPatch = computed<Schemas['SettingsPatch']>(() => {
  const base = original.value
  if (!base) return {}
  const patch: Schemas['SettingsPatch'] = {}
  if (form.public_url !== base.public_url) patch.public_url = form.public_url.trim()
  if (form.timezone !== base.timezone) patch.timezone = form.timezone.trim()
  if (form.frp_download_mirror !== base.frp_download_mirror) {
    patch.frp_download_mirror = form.frp_download_mirror.trim()
  }
  if (form.event_retention_days !== base.event_retention_days) {
    patch.event_retention_days = form.event_retention_days
  }
  if (form.audit_retention_days !== base.audit_retention_days) {
    patch.audit_retention_days = form.audit_retention_days
  }
  if (form.hourly_stats_days !== base.hourly_stats_days) {
    patch.hourly_stats_days = form.hourly_stats_days
  }
  if (form.daily_stats_days !== base.daily_stats_days) {
    patch.daily_stats_days = form.daily_stats_days
  }
  return patch
})

const hasChanges = computed(() => Object.keys(dirtyPatch.value).length > 0)

function applyData(data: Schemas['Settings']) {
  original.value = { ...data }
  Object.assign(form, data)
}

async function fetchSettings() {
  loading.value = true
  loadError.value = null
  try {
    const data = await unwrap(api.GET('/settings'))
    applyData(data)
  } catch (err) {
    loadError.value = err
  } finally {
    loading.value = false
  }
}

function resetForm() {
  if (!original.value) return
  Object.assign(form, original.value)
  saveError.value = null
  serverFieldErrors.value = {}
}

async function handleSave() {
  if (!hasChanges.value) return
  saveError.value = null
  serverFieldErrors.value = {}
  try {
    await formRef.value?.validate()
  } catch {
    return
  }

  saving.value = true
  try {
    const updated = await unwrap(api.PATCH('/settings', { body: dirtyPatch.value }))
    applyData(updated)
    message.success('全局设置已保存')
  } catch (err) {
    saveError.value = err
    serverFieldErrors.value = getFieldErrors(err)
  } finally {
    saving.value = false
  }
}

onMounted(() => {
  void fetchSettings()
})
</script>

<template>
  <NSpin :show="loading">
    <ErrorAlert :error="loadError" retryable @retry="fetchSettings" />
    <ErrorAlert :error="saveError" />

    <NForm
      v-if="original"
      ref="formRef"
      :model="form"
      :rules="rules"
      label-placement="top"
      @submit.prevent="handleSave"
    >
      <div class="settings-stack">
        <NCard title="接入与下载" size="small">
          <NGrid cols="1 m:2" :x-gap="16" responsive="screen">
            <NGi>
              <NFormItem
                label="面板外部访问地址"
                path="public_url"
                :label-props="{ for: 'settings-public-url' }"
                :validation-status="serverFieldErrors.public_url ? 'error' : undefined"
                :feedback="
                  serverFieldErrors.public_url ||
                  'agent 连接面板使用的地址，仅用于生成安装命令；留空时使用启动配置 ZFRP_PUBLIC_URL'
                "
              >
                <NInput
                  v-model:value="form.public_url"
                  :input-props="{ id: 'settings-public-url', autocomplete: 'url' }"
                  placeholder="https://frp.example.com"
                  :disabled="saving"
                />
              </NFormItem>
            </NGi>

            <NGi>
              <NFormItem
                label="面板时区"
                path="timezone"
                :label-props="{ for: 'settings-timezone' }"
                :validation-status="serverFieldErrors.timezone ? 'error' : undefined"
                :feedback="serverFieldErrors.timezone || 'IANA 时区标识，影响按天统计与定时备份'"
              >
                <NSelect
                  v-model:value="form.timezone"
                  :options="COMMON_TIMEZONES"
                  :input-props="{ id: 'settings-timezone' }"
                  filterable
                  tag
                  placeholder="选择或输入时区（如 Asia/Shanghai）"
                  :disabled="saving"
                />
              </NFormItem>
            </NGi>

            <NGi span="1 m:2">
              <NFormItem
                label="frp 下载镜像前缀"
                path="frp_download_mirror"
                :label-props="{ for: 'settings-frp-mirror' }"
                :validation-status="serverFieldErrors.frp_download_mirror ? 'error' : undefined"
                :feedback="
                  serverFieldErrors.frp_download_mirror ||
                  '留空则直接从 GitHub 官方 Release 下载；校验值始终取自官方'
                "
              >
                <NInput
                  v-model:value="form.frp_download_mirror"
                  :input-props="{ id: 'settings-frp-mirror', autocomplete: 'url' }"
                  placeholder="留空使用官方地址，或填写加速前缀"
                  :disabled="saving"
                />
              </NFormItem>
            </NGi>
          </NGrid>
        </NCard>

        <NCard title="数据保留策略" size="small">
          <NGrid cols="1 s:2 m:4" :x-gap="16" responsive="screen">
            <NGi>
              <NFormItem
                label="节点事件保留（天）"
                path="event_retention_days"
                :label-props="{ for: 'settings-event-days' }"
                :validation-status="serverFieldErrors.event_retention_days ? 'error' : undefined"
                :feedback="serverFieldErrors.event_retention_days"
              >
                <NInputNumber
                  v-model:value="form.event_retention_days"
                  :input-props="{ id: 'settings-event-days' }"
                  :show-button="false"
                  :min="1"
                  :max="3650"
                  :precision="0"
                  style="width: 100%"
                  :disabled="saving"
                />
              </NFormItem>
            </NGi>

            <NGi>
              <NFormItem
                label="审计日志保留（天）"
                path="audit_retention_days"
                :label-props="{ for: 'settings-audit-days' }"
                :validation-status="serverFieldErrors.audit_retention_days ? 'error' : undefined"
                :feedback="serverFieldErrors.audit_retention_days"
              >
                <NInputNumber
                  v-model:value="form.audit_retention_days"
                  :input-props="{ id: 'settings-audit-days' }"
                  :show-button="false"
                  :min="1"
                  :max="3650"
                  :precision="0"
                  style="width: 100%"
                  :disabled="saving"
                />
              </NFormItem>
            </NGi>

            <NGi>
              <NFormItem
                label="小时流量保留（天）"
                path="hourly_stats_days"
                :label-props="{ for: 'settings-hourly-days' }"
                :validation-status="serverFieldErrors.hourly_stats_days ? 'error' : undefined"
                :feedback="serverFieldErrors.hourly_stats_days"
              >
                <NInputNumber
                  v-model:value="form.hourly_stats_days"
                  :input-props="{ id: 'settings-hourly-days' }"
                  :show-button="false"
                  :min="1"
                  :max="365"
                  :precision="0"
                  style="width: 100%"
                  :disabled="saving"
                />
              </NFormItem>
            </NGi>

            <NGi>
              <NFormItem
                label="按天流量保留（天）"
                path="daily_stats_days"
                :label-props="{ for: 'settings-daily-days' }"
                :validation-status="serverFieldErrors.daily_stats_days ? 'error' : undefined"
                :feedback="serverFieldErrors.daily_stats_days"
              >
                <NInputNumber
                  v-model:value="form.daily_stats_days"
                  :input-props="{ id: 'settings-daily-days' }"
                  :show-button="false"
                  :min="1"
                  :max="3650"
                  :precision="0"
                  style="width: 100%"
                  :disabled="saving"
                />
              </NFormItem>
            </NGi>
          </NGrid>
        </NCard>

        <div class="settings-actions">
          <NSpace>
            <NButton
              type="primary"
              attr-type="submit"
              :loading="saving"
              :disabled="!hasChanges"
            >
              <template #icon>
                <NIcon :component="Save" aria-hidden="true" />
              </template>
              保存设置
            </NButton>
            <NButton :disabled="!hasChanges || saving" @click="resetForm">
              <template #icon>
                <NIcon :component="RotateCcw" aria-hidden="true" />
              </template>
              重置更改
            </NButton>
          </NSpace>
        </div>
      </div>
    </NForm>

    <EmptyState
      v-else-if="!loading && !loadError"
      title="暂无设置数据"
      description="未能获取到当前全局配置。"
      compact
    />
  </NSpin>
</template>

<style scoped>
.settings-stack {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.settings-actions {
  display: flex;
  justify-content: flex-start;
}
</style>
